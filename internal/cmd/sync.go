package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/heybrain"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/store"
)

var errIncompleteClearances = heybrain.ErrIncompleteClearances

type syncCommand struct {
	cmd        *cobra.Command
	full       bool
	phase1Only bool
}

type syncResult struct {
	DBPath            string `json:"db_path"`
	BoxesSynced       int    `json:"boxes_synced"`
	ClearancesSynced  int    `json:"clearances_synced"`
	TopicsHydrated    int    `json:"topics_hydrated"`
	AvatarsDownloaded int    `json:"avatars_downloaded"`
	ArchiveImported   bool   `json:"archive_imported,omitempty"`
}

func newSyncCommand() *syncCommand {
	sc := &syncCommand{}
	sc.cmd = &cobra.Command{
		Use:   "sync",
		Short: "Sync mail to the local store",
		Long: "Synchronize HEY mailboxes, Screener clearances, thread bodies, and contact avatars into the local SQLite store. " +
			"Incremental by default; resumes incomplete box history and hydrates newest threads first. " +
			"The store always holds every linked account; --account narrows what it reads back, not what is synced. " +
			"Safe to run alongside `hey watch --sync`.",
		Annotations: map[string]string{
			"agent_notes": "Populates the local SQLite WAL + FTS5 mail store (~/.local/share/hey/mail.db). Use `--full` to re-walk full box history and reconcile membership.",
		},
		Example: "  hey sync\n  hey sync --full\n  hey sync --phase1-only",
		RunE:    sc.run,
		Args:    cobra.NoArgs,
	}
	sc.cmd.Flags().BoolVar(&sc.full, "full", false, "Re-walk full mailbox history from the beginning")
	sc.cmd.Flags().BoolVar(&sc.phase1Only, "phase1-only", false, "Sync recent hot working set only (skip waiting for full archive download)")
	return sc
}

func (c *syncCommand) run(cmd *cobra.Command, _ []string) error {
	if err := requireAuth(); err != nil {
		return err
	}
	ctx := cmd.Context()
	s, err := store.Open(ctx, store.Options{})
	if err != nil {
		return fmt.Errorf("open local mail store: %w", err)
	}
	defer func() { _ = s.Close() }()

	engine := newSyncEngine(s, rootSDK, sdk, authMgr, cfg)
	fastRes, err := engine.runFastSync(ctx, heybrain.FastSyncOptions{
		Full:       c.full,
		Phase1Only: c.phase1Only,
	})
	if err != nil {
		return err
	}

	var boxesSynced, cleared, topicsHydrated int
	if fastRes.UsedFastSync {
		boxesSynced = fastRes.BoxesSynced
		cleared = fastRes.ClearancesSynced
		topicsHydrated = fastRes.TopicsHydrated
	} else {
		accounts, bindErr := engine.verifyAndBind(ctx)
		if bindErr != nil {
			return bindErr
		}
		boxesSynced, err = engine.discoverAndRefreshBoxes(ctx, accounts, c.full)
		if err != nil {
			return err
		}
		var clrErr error
		cleared, clrErr = engine.refreshClearances(ctx, accounts)
		if clrErr != nil && !errors.Is(clrErr, errIncompleteClearances) {
			return clrErr
		}
		engine.core.SyncSentBestEffort(ctx, c.full)

		skip := make(map[int64]bool)
		for {
			if prioWorked, hydrated, prioErr := engine.core.HydratePriorityImboxBatch(ctx, accounts, skip); prioErr != nil {
				return prioErr
			} else if prioWorked {
				topicsHydrated += hydrated
				continue
			}
			didWork, lockBusy, hydrated, stepErr := engine.step(ctx, accounts, skip)
			topicsHydrated += hydrated
			if stepErr != nil {
				return stepErr
			}
			if !didWork || lockBusy {
				break
			}
		}
		if feedHydrated, fErr := engine.core.EnsureFeedHydrated(ctx, 100); fErr == nil {
			topicsHydrated += feedHydrated
		}
	}

	var avatarStats store.AvatarStats
	if fastRes.UsedFastSync && c.phase1Only {
		avatarStats.Downloaded = fastRes.AvatarsDownloaded
	} else {
		avatarStats, err = engine.syncAvatars(ctx)
		if err != nil {
			return fmt.Errorf("sync avatars: %w", err)
		}
	}
	res := syncResult{
		DBPath: s.Path(), BoxesSynced: boxesSynced, ClearancesSynced: cleared,
		TopicsHydrated: topicsHydrated, AvatarsDownloaded: avatarStats.Downloaded,
		ArchiveImported: fastRes.ArchiveImported,
	}
	summary := fmt.Sprintf("Synced %d boxes, %d threads hydrated", res.BoxesSynced, res.TopicsHydrated)
	if writer.IsStyled() {
		fmt.Fprintf(cmd.OutOrStdout(), "%s\n", summary)
		return nil
	}
	return writeOK(res, output.WithSummary(summary))
}

type syncEngine struct {
	core *heybrain.Syncer
}

func newSyncEngine(s *store.Store, rSDK, sSDK *hey.Client, aMgr *auth.Manager, c *config.Config) *syncEngine {
	origin, accountID := "", ""
	if c != nil {
		origin = c.BaseURL
		accountID = c.AccountID
	}
	return &syncEngine{
		core: heybrain.NewSyncer(s, rSDK, sSDK, sdkClientCfg, sdkClientOpts, aMgr, origin, accountID),
	}
}

func (e *syncEngine) runFastSync(ctx context.Context, opts heybrain.FastSyncOptions) (heybrain.FastSyncResult, error) {
	return e.core.RunFastSync(ctx, opts)
}

func (e *syncEngine) verifyAndBind(ctx context.Context) ([]int64, error) {
	return e.core.VerifyAndBind(ctx)
}

func (e *syncEngine) discoverAndRefreshBoxes(ctx context.Context, accounts []int64, full bool) (int, error) {
	return e.core.DiscoverAndRefreshBoxes(ctx, accounts, full)
}

func (e *syncEngine) step(ctx context.Context, accounts []int64, skipTopics map[int64]bool) (didWork, lockBusy bool, hydrated int, err error) {
	return e.core.Step(ctx, accounts, skipTopics)
}

func (e *syncEngine) refreshClearances(ctx context.Context, accounts []int64) (int, error) {
	return e.core.RefreshClearances(ctx, accounts)
}

func (e *syncEngine) syncAvatars(ctx context.Context) (store.AvatarStats, error) {
	return e.core.SyncAvatars(ctx)
}
