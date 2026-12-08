package cmd

import (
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

type syncCommand struct {
	cmd  *cobra.Command
	full bool
}

type syncResult struct {
	DBPath            string `json:"db_path"`
	BoxesSynced       int    `json:"boxes_synced"`
	ClearancesSynced  int    `json:"clearances_synced"`
	TopicsHydrated    int    `json:"topics_hydrated"`
	AvatarsDownloaded int    `json:"avatars_downloaded"`
}

func newSyncCommand() *syncCommand {
	sc := &syncCommand{}
	sc.cmd = &cobra.Command{
		Use:   "sync",
		Short: "Sync mail to the local store",
		Long: "Synchronize HEY mailboxes, Screener clearances, thread bodies, and contact avatars into the local SQLite store. " +
			"Incremental by default; resumes incomplete box history and hydrates newest threads first. " +
			"The store always holds every linked account, whichever account the CLI is set to. " +
			"Safe to run alongside `hey watch --sync`.",
		Annotations: map[string]string{
			"agent_notes": "Populates the local SQLite WAL + FTS5 mail store (~/.local/share/hey/mail.db). Use `--full` to re-walk full box history and reconcile membership.",
		},
		Example: "  hey sync\n  hey sync --full",
		RunE:    sc.run,
		Args:    cobra.NoArgs,
	}
	sc.cmd.Flags().BoolVar(&sc.full, "full", false, "Re-walk full mailbox history from the beginning")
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

	syncer := newSyncer(s, rootSDK, sdk, authMgr, cfg)
	accounts, err := syncer.VerifyAndBind(ctx)
	if err != nil {
		return err
	}
	boxesSynced, err := syncer.DiscoverAndRefreshBoxes(ctx, accounts, c.full)
	if err != nil {
		return err
	}
	cleared, err := syncer.RefreshClearances(ctx, accounts)
	if err != nil && !errors.Is(err, heybrain.ErrIncompleteClearances) {
		return err
	}

	topicsHydrated := 0
	skip := make(map[int64]bool)
	for {
		didWork, lockBusy, hydrated, stepErr := syncer.Step(ctx, accounts, skip)
		topicsHydrated += hydrated
		if stepErr != nil {
			return stepErr
		}
		if !didWork || lockBusy {
			break
		}
	}
	if feedHydrated, fErr := syncer.EnsureFeedHydrated(ctx, 100); fErr == nil {
		topicsHydrated += feedHydrated
	}

	avatarStats, err := syncer.SyncAvatars(ctx)
	if err != nil {
		return fmt.Errorf("sync avatars: %w", err)
	}
	res := syncResult{
		DBPath: s.Path(), BoxesSynced: boxesSynced, ClearancesSynced: cleared,
		TopicsHydrated: topicsHydrated, AvatarsDownloaded: avatarStats.Downloaded,
	}
	summary := fmt.Sprintf("Synced %d boxes, %d threads hydrated", res.BoxesSynced, res.TopicsHydrated)
	if writer.IsStyled() {
		fmt.Fprintf(cmd.OutOrStdout(), "%s\n", summary)
		return nil
	}
	return writeOK(res, output.WithSummary(summary))
}

func newSyncer(s *store.Store, rSDK, sSDK *hey.Client, aMgr *auth.Manager, c *config.Config) *heybrain.Syncer {
	origin, accountID := "", ""
	if c != nil {
		origin = c.BaseURL
		accountID = c.AccountID
	}
	return heybrain.NewSyncer(s, rSDK, sSDK, sdkClientCfg, sdkClientOpts, aMgr, origin, accountID)
}
