package cmd

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/store"
	"github.com/basecamp/hey-cli/internal/threadload"
)

type syncCommand struct {
	cmd       *cobra.Command
	full      bool
	box       string
	noBodies  bool
	noAvatars bool
	limit     int
}

type syncResult struct {
	DBPath           string `json:"db_path"`
	BoxesSynced      int    `json:"boxes_synced"`
	PagesFetched     int    `json:"pages_fetched"`
	ClearancesSynced int    `json:"clearances_synced"`
	TopicsHydrated   int    `json:"topics_hydrated"`
	EntriesHydrated  int    `json:"entries_hydrated"`
	AvatarsCached    int    `json:"avatars_cached"`
	TotalThreads     int    `json:"total_threads"`
	TotalEntries     int    `json:"total_entries"`
	HydratedTopics   int    `json:"hydrated_topics"`
	BoxesFullySynced int    `json:"boxes_fully_synced"`
	TotalBoxes       int    `json:"total_boxes"`
	FTSRows          int    `json:"fts_rows"`
}

func newSyncCommand() *syncCommand {
	sc := &syncCommand{}
	sc.cmd = &cobra.Command{
		Use:   "sync",
		Short: "Sync mail to the local store for instant search and reading",
		Long: "Synchronize HEY mailboxes, Screener clearances, thread bodies, and contact avatars into the local SQLite store. " +
			"Incremental by default; resumes incomplete box history and hydrates newest threads first. " +
			"Safe to run alongside `hey watch --sync`.",
		Annotations: map[string]string{
			"agent_notes": "Populates the local SQLite WAL + FTS5 mail store so `hey search`, `hey box view`, and `hey thread read` run locally without hitting the HEY API. Use `--no-bodies` for a fast index-only pass, `--limit N` to bound thread body hydration, or `--full` to re-walk full box history.",
		},
		Example: `  hey sync
  hey sync --box imbox --limit 50
  hey sync --no-bodies
  hey sync --full`,
		RunE: sc.run,
		Args: cobra.NoArgs,
	}

	flags := sc.cmd.Flags()
	flags.BoolVar(&sc.full, "full", false, "Re-walk full mailbox history from the beginning")
	flags.StringVar(&sc.box, "box", "", "Sync only this mailbox (name, kind, or ID)")
	flags.BoolVar(&sc.noBodies, "no-bodies", false, "Sync mailboxes, clearances, and avatars without fetching message bodies")
	flags.BoolVar(&sc.noAvatars, "no-avatars", false, "Skip downloading contact avatar images")
	flags.IntVar(&sc.limit, "limit", 0, "Maximum number of threads to hydrate (0 for all)")

	return sc
}

func (c *syncCommand) run(cmd *cobra.Command, _ []string) error {
	if err := requireAuth(); err != nil {
		return err
	}
	if c.limit < 0 {
		return apierr.ErrUsage("--limit must be 0 or positive")
	}

	ctx := cmd.Context()
	s, err := store.Open(ctx, store.Options{})
	if err != nil {
		return fmt.Errorf("open local mail store: %w", err)
	}
	defer func() { _ = s.Close() }()

	engine := newSyncEngine(s, rootSDK, sdk, authMgr, cfg)
	accounts, err := engine.verifyAndBind(ctx)
	if err != nil {
		return err
	}

	res := syncResult{DBPath: s.Path()}
	targets, headPages, err := engine.discoverAndRefreshBoxes(ctx, accounts, c.box, c.full)
	if err != nil {
		return err
	}
	if c.box != "" && len(targets) == 0 {
		return errBoxNotFound(c.box)
	}
	res.BoxesSynced = len(targets)
	res.PagesFetched += headPages

	for _, t := range targets {
		client, cErr := engine.clientForAccount(ctx, t.accountID)
		if cErr != nil {
			return cErr
		}
		seen := map[string]bool{"": true}
		for {
			done, locked, fetched, stepErr := engine.stepBoxHistory(ctx, client, t.box.Id, seen)
			res.PagesFetched += fetched
			if stepErr != nil {
				return stepErr
			}
			if done || !locked {
				break
			}
		}
	}

	cleared, clrErr := engine.refreshClearances(ctx, accounts)
	if clrErr != nil && !errors.Is(clrErr, errIncompleteClearances) {
		return clrErr
	}
	res.ClearancesSynced = cleared

	if !c.noBodies {
		var scopeAccountID int64
		if len(accounts) == 1 && accounts[0] > 0 {
			scopeAccountID = accounts[0]
		}
		attempted := make(map[int64]bool)
		remaining := c.limit
		for {
			fetchSize := 50
			if c.limit > 0 && remaining < fetchSize {
				fetchSize = remaining
			}
			candidates, qErr := s.NextUnhydratedTopics(ctx, scopeAccountID, fetchSize+len(attempted))
			if qErr != nil {
				return qErr
			}
			var batch []int64
			for _, tid := range candidates {
				if attempted[tid] {
					continue
				}
				batch = append(batch, tid)
				if (c.limit > 0 && len(batch) >= remaining) || len(batch) >= 50 {
					break
				}
			}
			if len(batch) == 0 {
				break
			}
			for _, tid := range batch {
				attempted[tid] = true
				entriesCount, hErr := engine.hydrateOneTopic(ctx, tid, scopeAccountID)
				if hErr != nil {
					if errors.Is(hErr, threadload.ErrSystemic) {
						return hErr
					}
					continue
				}
				res.TopicsHydrated++
				res.EntriesHydrated += entriesCount
			}
			if c.limit > 0 {
				remaining -= len(batch)
				if remaining <= 0 {
					break
				}
			}
		}
	}

	if !c.noAvatars {
		avatarStats, avErr := engine.syncAvatars(ctx)
		if avErr != nil {
			return fmt.Errorf("sync avatars: %w", avErr)
		}
		res.AvatarsCached = avatarStats.Cached
	}

	st, err := s.Stats(ctx)
	if err != nil {
		return err
	}
	res.TotalThreads = st.TotalPostings
	res.TotalEntries = st.TotalEntries
	res.HydratedTopics = st.HydratedTopics
	res.BoxesFullySynced = st.BoxesFullySynced
	res.TotalBoxes = st.TotalBoxes
	res.FTSRows = st.FTSRows

	summary := fmt.Sprintf("Synced %d boxes, %d threads hydrated (%d total in store)",
		res.BoxesSynced, res.TopicsHydrated, res.TotalThreads)

	if writer.IsStyled() {
		fmt.Fprintf(cmd.OutOrStdout(), "%s\n", summary)
		return nil
	}
	return writeOK(res, output.WithSummary(summary))
}

func syncBoxMatches(b generated.Box, wanted string) bool {
	if id, err := strconv.ParseInt(wanted, 10, 64); err == nil {
		return b.Id == id
	}
	k := boxKindFor(wanted)
	return boxKindFor(b.Kind) == k || boxKindFor(b.Name) == k
}
