package cmd

import (
	"fmt"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/store"
	"github.com/basecamp/hey-cli/internal/terminal"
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
	s, err := store.OpenPath(ctx, config.DBPath())
	if err != nil {
		return fmt.Errorf("open local mail store: %w", err)
	}
	defer func() { _ = s.Close() }()

	identity, err := rootSDK.Identity().GetIdentity(ctx)
	if err != nil {
		return apierr.FromSDK(err)
	}
	if err := syncIdentityToStore(ctx, s, identity); err != nil {
		return fmt.Errorf("save identity metadata: %w", err)
	}

	accounts := syncTargetAccounts(identity)
	res := syncResult{DBPath: s.Path()}
	matchedBoxes := 0

	for _, accID := range accounts {
		client, err := syncClientForAccount(ctx, accID)
		if err != nil {
			return err
		}

		listed, err := client.Boxes().List(ctx)
		if err != nil {
			return apierr.FromSDK(err)
		}
		if listed == nil {
			continue
		}

		sorted := sortedBoxesForSync(*listed)
		var selected []generated.Box
		for _, b := range sorted {
			if c.box != "" && !syncBoxMatches(b, c.box) {
				continue
			}
			selected = append(selected, b)
		}
		if len(selected) == 0 {
			continue
		}
		matchedBoxes += len(selected)

		boxRecords := make([]store.BoxRecord, 0, len(selected))
		for _, b := range selected {
			boxRecords = append(boxRecords, store.BoxRecord{
				ID:        b.Id,
				AccountID: accID,
				Kind:      b.Kind,
				Name:      b.Name,
			})
		}
		if err := s.UpsertBoxes(ctx, boxRecords); err != nil {
			return fmt.Errorf("save mailboxes: %w", err)
		}
		if c.full {
			for _, b := range selected {
				if err := s.ResetBoxSync(ctx, b.Id); err != nil {
					return fmt.Errorf("reset mailbox sync state: %w", err)
				}
			}
		}
		if err := s.ReconcileLegacyAccounts(ctx); err != nil {
			return fmt.Errorf("reconcile legacy accounts: %w", err)
		}

		for _, b := range selected {
			nowStr := time.Now().UTC().Format(time.RFC3339)
			topResp, err := readBoxPageForSync(ctx, client, b, "")
			if err != nil {
				return err
			}
			res.PagesFetched++
			if err := upsertBoxPageToStore(ctx, s, accID, b, topResp); err != nil {
				return fmt.Errorf("save %s page: %w", terminal.SanitizeLine(b.Name), err)
			}
			res.BoxesSynced++

			dbBox, found, err := s.BoxByID(ctx, b.Id)
			if err != nil {
				return err
			}
			nextIncremental := ""
			if topResp != nil {
				nextIncremental = topResp.NextIncrementalSyncUrl
			}

			var startCursor string
			var startHistoryURL string
			if c.full || !found || !dbBox.FullySynced {
				if !c.full && found && dbBox.NextHistoryURL != "" {
					startHistoryURL = dbBox.NextHistoryURL
				} else if topResp != nil {
					startHistoryURL = topResp.NextHistoryUrl
				}
				topNextURL := ""
				if topResp != nil {
					topNextURL = topResp.NextHistoryUrl
				}
				startCursor = boxPageCursor(startHistoryURL)
				if startCursor == "" && startHistoryURL != "" && startHistoryURL != topNextURL {
					startCursor = startHistoryURL
				}
			}

			if c.full || !found || !dbBox.FullySynced {
				if startCursor == "" {
					if err := s.UpdateBoxSyncState(ctx, b.Id, "", nextIncremental, true, nowStr); err != nil {
						return err
					}
				} else {
					if err := s.UpdateBoxSyncState(ctx, b.Id, startHistoryURL, nextIncremental, false, nowStr); err != nil {
						return err
					}
					seenCursors := map[string]bool{"": true, startCursor: true}
					cursor := startCursor
					for cursor != "" {
						fl, locked := trySyncLock(s.Path())
						if !locked {
							// Another backfill worker (e.g. hey watch --sync) holds sync.lock;
							// yield cleanly without failing one-shot sync.
							break
						}
						pageResp, pageErr := readBoxPageForSync(ctx, client, b, cursor)
						if pageErr != nil {
							_ = fl.Unlock()
							return pageErr
						}
						res.PagesFetched++
						if err := upsertBoxPageToStore(ctx, s, accID, b, pageResp); err != nil {
							_ = fl.Unlock()
							return fmt.Errorf("save %s history page: %w", terminal.SanitizeLine(b.Name), err)
						}
						nextURL := ""
						var count int
						if pageResp != nil {
							nextURL = pageResp.NextHistoryUrl
							count = len(pageResp.Postings)
						}
						nextCursor := boxPageCursor(nextURL)
						if nextCursor == "" || count == 0 || seenCursors[nextCursor] {
							err = s.UpdateBoxSyncState(ctx, b.Id, "", nextIncremental, true, time.Now().UTC().Format(time.RFC3339))
							_ = fl.Unlock()
							if err != nil {
								return err
							}
							break
						}
						seenCursors[nextCursor] = true
						err = s.UpdateBoxSyncState(ctx, b.Id, nextURL, nextIncremental, false, time.Now().UTC().Format(time.RFC3339))
						_ = fl.Unlock()
						if err != nil {
							return err
						}
						cursor = nextCursor
					}
				}
			}
		}

		cleared, err := syncClearancesForAccount(ctx, s, client, accID)
		if err != nil {
			return err
		}
		res.ClearancesSynced += cleared
	}

	if c.box != "" && matchedBoxes == 0 {
		return errBoxNotFound(c.box)
	}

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
			candidates, err := s.NextUnhydratedTopics(ctx, scopeAccountID, fetchSize+len(attempted))
			if err != nil {
				return err
			}
			var batch []int64
			for _, tid := range candidates {
				if attempted[tid] {
					continue
				}
				batch = append(batch, tid)
				if c.limit > 0 && len(batch) >= remaining {
					break
				}
				if len(batch) >= 50 {
					break
				}
			}
			if len(batch) == 0 {
				break
			}
			for _, tid := range batch {
				attempted[tid] = true
				var topicAcc int64 = scopeAccountID
				if p, ok, pErr := s.PostingByTopicID(ctx, tid); pErr == nil && ok && p.AccountID > 0 {
					topicAcc = p.AccountID
				}
				tClient, cErr := syncClientForAccount(ctx, topicAcc)
				if cErr != nil {
					return cErr
				}
				entriesCount, hErr := hydrateTopicToStore(ctx, s, tClient, tid, topicAcc)
				if hErr != nil {
					if isSystemicSyncError(hErr) {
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
		avatarStats, err := s.SyncAvatars(ctx, store.AvatarSyncOptions{
			BaseURL:      cfg.BaseURL,
			Authenticate: authMgr.AuthenticateRequest,
		})
		if err != nil {
			return fmt.Errorf("sync avatars: %w", err)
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
