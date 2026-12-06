package cmd

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/store"
	"github.com/basecamp/hey-cli/internal/terminal"
	"github.com/basecamp/hey-cli/internal/threadload"
)

const syncHydrateBatchSize = 3

var errIncompleteClearances = errors.New("screener clearance snapshot incomplete")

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
}

func newSyncCommand() *syncCommand {
	sc := &syncCommand{}
	sc.cmd = &cobra.Command{
		Use:   "sync",
		Short: "Sync mail to the local store",
		Long: "Synchronize HEY mailboxes, Screener clearances, thread bodies, and contact avatars into the local SQLite store. " +
			"Incremental by default; resumes incomplete box history and hydrates newest threads first. " +
			"Safe to run alongside `hey watch --sync`.",
		Annotations: map[string]string{
			"agent_notes": "Populates the local SQLite WAL + FTS5 mail store (~/.local/share/hey/mail.db). Use `--full` to re-walk full box history and reconcile membership.",
		},
		Example: "  hey sync\n  hey sync --full",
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
	fastRes, err := engine.runFastSync(ctx, fastSyncOptions{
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

		skip := make(map[int64]bool)
		for {
			didWork, lockBusy, hydrated, stepErr := engine.step(ctx, accounts, skip)
			topicsHydrated += hydrated
			if stepErr != nil {
				return stepErr
			}
			if !didWork || lockBusy {
				break
			}
		}
	}

	avatarStats, err := engine.syncAvatars(ctx)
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

type syncEngine struct {
	store          *store.Store
	rootSDK        *hey.Client
	scopedSDK      *hey.Client
	authMgr        *auth.Manager
	cfg            *config.Config
	exportPollBase time.Duration
}

func newSyncEngine(s *store.Store, rSDK, sSDK *hey.Client, aMgr *auth.Manager, c *config.Config) *syncEngine {
	return &syncEngine{store: s, rootSDK: rSDK, scopedSDK: sSDK, authMgr: aMgr, cfg: c}
}

func (e *syncEngine) clientForAccount(ctx context.Context, accountID int64) (*hey.Client, error) {
	if accountID > 0 && e.rootSDK != nil {
		client, err := e.rootSDK.ForAccount(ctx, accountID)
		if err != nil {
			return nil, apierr.FromSDK(err)
		}
		return client, nil
	}
	if e.scopedSDK != nil {
		return e.scopedSDK, nil
	}
	return e.rootSDK, nil
}

func (e *syncEngine) verifyAndBind(ctx context.Context) ([]int64, error) {
	client := e.rootSDK
	if sdkClientCfg != nil {
		uncached := *sdkClientCfg
		uncached.CacheEnabled, uncached.CacheDir = false, ""
		client = hey.NewClient(&uncached, nil, sdkClientOpts...)
	}
	if client == nil {
		return nil, errors.New("SDK client is not initialized")
	}
	identity, err := client.Identity().GetIdentity(ctx)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	if identity == nil || identity.Id <= 0 {
		return nil, apierr.ErrAPI(0, "could not verify authenticated HEY user identity")
	}
	name, avatarURL := identity.PrimaryContact.Name, identity.PrimaryContact.AvatarUrl
	if name == "" {
		name = identity.Name
	}
	if avatarURL == "" {
		avatarURL = identity.AvatarUrl
	}
	if err := e.store.BindIdentity(ctx, normalizedBaseURL(e.cfg.BaseURL), identity.Id, map[string]string{
		"user_name": name, "user_email": identity.PrimaryContact.EmailAddress,
		"user_avatar_url": avatarURL, "user_avatar_color": identity.PrimaryContact.AvatarBackgroundColor,
		"user_initials": identity.PrimaryContact.Initials,
	}); err != nil {
		return nil, err
	}
	return syncTargetAccounts(identity), nil
}

func (e *syncEngine) discoverAndRefreshBoxes(ctx context.Context, accounts []int64, full bool) (int, error) {
	synced := 0
	for _, accID := range accounts {
		if ctx.Err() != nil {
			return synced, ctx.Err()
		}
		client, err := e.clientForAccount(ctx, accID)
		if err != nil {
			return synced, err
		}
		listed, err := client.Boxes().List(ctx)
		if err != nil {
			return synced, apierr.FromSDK(err)
		}
		if listed == nil {
			continue
		}
		sorted := sortedBoxesForSync(*listed)
		boxRecords := make([]store.BoxRecord, len(sorted))
		for i, b := range sorted {
			boxRecords[i] = store.BoxRecord{ID: b.Id, AccountID: accID, Kind: b.Kind, Name: b.Name}
		}
		if err := e.store.UpsertBoxes(ctx, boxRecords); err != nil {
			return synced, fmt.Errorf("save mailboxes: %w", err)
		}
		for _, b := range sorted {
			if err := e.refreshBoxHeadOrFeed(ctx, client, accID, b, full); err != nil {
				return synced, err
			}
			synced++
		}
	}
	return synced, nil
}

func (e *syncEngine) refreshBoxHeadOrFeed(ctx context.Context, client *hey.Client, accID int64, box generated.Box, full bool) error {
	dbBox, found, err := e.store.BoxByID(ctx, box.Id)
	if err != nil {
		return err
	}
	if !full && found && dbBox.FeedSince != "" {
		changes, cErr := client.Postings().AllChanges(ctx, box.Id, hey.PostingChangesCursor{Since: dbBox.FeedSince, Version: dbBox.FeedVersion})
		if cErr != nil {
			return apierr.FromSDK(cErr)
		}
		if changes != nil && !changes.FullSyncRequired {
			return withSyncLock(ctx, e.store.Path(), func() error {
				return e.commitFeedChangesLocked(ctx, box.Id, box.Kind, accID, dbBox.FeedSince, changes)
			})
		}
		full = true
	}
	fl, locked := trySyncLock(e.store.Path())
	if !locked {
		return nil
	}
	if fl != nil {
		defer func() { _ = fl.Unlock() }()
	}
	if full {
		if _, resetErr := e.store.ResetBoxSync(ctx, box.Id); resetErr != nil {
			return resetErr
		}
		dbBox, found, err = e.store.BoxByID(ctx, box.Id)
		if err != nil {
			return err
		}
	}
	return e.commitBoxHeadPageLocked(ctx, client, accID, box, dbBox, found, full, hey.PostingChangesCursor{})
}

func (e *syncEngine) commitBoxHeadPageLocked(ctx context.Context, client *hey.Client, accID int64, box generated.Box, dbBox store.BoxRecord, found, full bool, fallbackCursor hey.PostingChangesCursor) error {
	topResp, err := readBoxPageForSync(ctx, client, box, "")
	if err != nil {
		return err
	}
	feedCursor := extractFeedCursor(topResp, box)
	if feedCursor.Since == "" {
		feedCursor = fallbackCursor
	}
	nextIncremental := ""
	if topResp != nil {
		nextIncremental = topResp.NextIncrementalSyncUrl
	}
	var nextHistoryURL string
	fullySynced, reconcile := false, false
	if full || !found || !dbBox.FullySynced {
		if !full && found && dbBox.NextHistoryURL != "" {
			nextHistoryURL = dbBox.NextHistoryURL
		} else if topResp != nil {
			nextHistoryURL = topResp.NextHistoryUrl
		}
		if boxPageCursor(nextHistoryURL) == "" {
			nextHistoryURL, fullySynced, reconcile = "", true, dbBox.SyncGen > 0
		}
	} else {
		fullySynced = true
	}
	return e.store.CommitBoxPage(ctx, store.BoxPageCommit{
		BoxID: box.Id, Postings: postingsFromResponse(topResp, box.Id, box.Kind, accID),
		NextHistoryURL: nextHistoryURL, NextIncrementalURL: nextIncremental,
		FeedSince: feedCursor.Since, FeedVersion: feedCursor.Version, SetFeedCheckpoint: feedCursor.Since != "",
		FullySynced: fullySynced, SyncGen: dbBox.SyncGen, Reconcile: reconcile,
		SyncedAt: time.Now().UTC().Format(time.RFC3339),
	})
}

func (e *syncEngine) step(ctx context.Context, accounts []int64, skipTopics map[int64]bool) (didWork, lockBusy bool, hydrated int, err error) {
	for _, accID := range accounts {
		boxes, bErr := e.store.Boxes(ctx, accID)
		if bErr != nil {
			return false, false, 0, bErr
		}
		for _, b := range boxes {
			if b.FullySynced || b.NextHistoryURL == "" {
				continue
			}
			client, cErr := e.clientForAccount(ctx, accID)
			if cErr != nil {
				return false, false, 0, cErr
			}
			locked, stepErr := e.stepBoxHistory(ctx, client, b.ID)
			if !locked {
				return false, true, 0, nil
			}
			return true, false, 0, stepErr
		}
	}

	var scopeAcc int64
	if len(accounts) == 1 && accounts[0] > 0 {
		scopeAcc = accounts[0]
	}
	candidates, qErr := e.store.NextUnhydratedTopics(ctx, scopeAcc, syncHydrateBatchSize+len(skipTopics))
	if qErr != nil {
		return false, false, 0, qErr
	}
	type hydrateJob struct {
		topicID int64
		accID   int64
		client  *hey.Client
	}
	jobs := make([]hydrateJob, 0, syncHydrateBatchSize)
	for _, tid := range candidates {
		if ctx.Err() != nil {
			return false, false, 0, ctx.Err()
		}
		if len(jobs) >= syncHydrateBatchSize {
			break
		}
		if skipTopics[tid] {
			continue
		}
		accID := scopeAcc
		if id, idErr := e.store.TopicAccountID(ctx, tid); idErr == nil && id > 0 {
			accID = id
		}
		client, cErr := e.clientForAccount(ctx, accID)
		if cErr != nil {
			return false, false, 0, cErr
		}
		jobs = append(jobs, hydrateJob{topicID: tid, accID: accID, client: client})
	}
	if len(jobs) == 0 {
		return false, false, 0, nil
	}

	type hydrateOutcome struct {
		n   int
		err error
	}
	outcomes := make([]hydrateOutcome, len(jobs))
	if len(jobs) == 1 {
		outcomes[0].n, outcomes[0].err = hydrateTopicToStore(ctx, e.store, jobs[0].client, jobs[0].topicID, jobs[0].accID)
	} else {
		batchCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var wg sync.WaitGroup
		for i, job := range jobs {
			wg.Add(1)
			go func(idx int, j hydrateJob) {
				defer wg.Done()
				n, hErr := hydrateTopicToStore(batchCtx, e.store, j.client, j.topicID, j.accID)
				outcomes[idx] = hydrateOutcome{n: n, err: hErr}
				if errors.Is(hErr, threadload.ErrSystemic) {
					cancel()
				}
			}(i, job)
		}
		wg.Wait()
	}

	var systemicErr error
	for i, res := range outcomes {
		if errors.Is(res.err, threadload.ErrSystemic) && systemicErr == nil {
			systemicErr = res.err
			continue
		}
		if res.err != nil || res.n == 0 {
			if ctx.Err() == nil && !errors.Is(res.err, context.Canceled) {
				skipTopics[jobs[i].topicID] = true
			}
			continue
		}
		hydrated++
	}
	if systemicErr != nil {
		return true, false, hydrated, systemicErr
	}
	if ctx.Err() != nil {
		return true, false, hydrated, ctx.Err()
	}
	return true, false, hydrated, nil
}

func (e *syncEngine) stepBoxHistory(ctx context.Context, client *hey.Client, boxID int64) (bool, error) {
	fl, gotLock := trySyncLock(e.store.Path())
	if !gotLock {
		return false, nil
	}
	defer func() {
		if fl != nil {
			_ = fl.Unlock()
		}
	}()

	latest, found, err := e.store.BoxByID(ctx, boxID)
	if err != nil || !found || latest.FullySynced || latest.NextHistoryURL == "" {
		return true, err
	}
	cursor := boxPageCursor(latest.NextHistoryURL)
	if cursor == "" {
		cursor = latest.NextHistoryURL
	}
	pageResp, pageErr := readBoxPageForSync(ctx, client, generated.Box{Id: latest.ID, Kind: latest.Kind, Name: latest.Name}, cursor)
	if pageErr != nil {
		return true, pageErr
	}
	nextURL, count := "", 0
	if pageResp != nil {
		nextURL, count = pageResp.NextHistoryUrl, len(pageResp.Postings)
	}
	nextCursor := boxPageCursor(nextURL)
	finished := nextCursor == "" || count == 0 || nextCursor == cursor
	if finished {
		nextURL = ""
	}
	if err := e.store.CommitBoxPage(ctx, store.BoxPageCommit{
		BoxID: latest.ID, Postings: postingsFromResponse(pageResp, latest.ID, latest.Kind, latest.AccountID),
		NextHistoryURL: nextURL, NextIncrementalURL: latest.NextIncrementalURL,
		FullySynced: finished, SyncGen: latest.SyncGen, Reconcile: finished && latest.SyncGen > 0,
		SyncedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return true, fmt.Errorf("save %s history page: %w", terminal.SanitizeLine(latest.Name), err)
	}
	return true, nil
}

func (e *syncEngine) applyWatchFeed(ctx context.Context, box *watchedBox, batchStartSince string, changes *hey.PostingChanges) error {
	if box == nil || changes == nil {
		return nil
	}
	return withSyncLock(ctx, e.store.Path(), func() error {
		var accID int64
		if b, ok, bErr := e.store.BoxByID(ctx, box.id); bErr == nil && ok {
			accID = b.AccountID
		}
		return e.commitFeedChangesLocked(ctx, box.id, box.kind, accID, batchStartSince, changes)
	})
}

func (e *syncEngine) commitFeedChangesLocked(ctx context.Context, boxID int64, boxKind string, accID int64, batchStartSince string, changes *hey.PostingChanges) error {
	upserts := make([]store.PostingRecord, 0, len(changes.Added)+len(changes.Updated))
	for _, p := range changes.Added {
		upserts = append(upserts, postingToStoreRecord(p, boxID, boxKind, accID))
	}
	for _, p := range changes.Updated {
		upserts = append(upserts, postingToStoreRecord(p, boxID, boxKind, accID))
	}
	deletes := make([]int64, 0, len(changes.Deleted))
	for _, d := range changes.Deleted {
		if d.Id > 0 {
			deletes = append(deletes, d.Id)
		}
	}
	var nextSince, nextVersion string
	if changes.NextCursor != nil {
		nextSince, nextVersion = changes.NextCursor.Since, changes.NextCursor.Version
	}
	return e.store.ApplyFeedBatch(ctx, store.FeedBatchCommit{
		BoxID: boxID, Upserts: upserts, Deletes: deletes, BatchStartSince: batchStartSince,
		NextFeedSince: nextSince, NextFeedVersion: nextVersion, SyncedAt: time.Now().UTC().Format(time.RFC3339),
	})
}

func (e *syncEngine) resyncWatchedBox(ctx context.Context, box *watchedBox) error {
	if box == nil {
		return nil
	}
	return withSyncLock(ctx, e.store.Path(), func() error {
		var accID int64
		if b, ok, bErr := e.store.BoxByID(ctx, box.id); bErr == nil && ok {
			accID = b.AccountID
		}
		client, err := e.clientForAccount(ctx, accID)
		if err != nil {
			return err
		}
		newGen, err := e.store.ResetBoxSync(ctx, box.id)
		if err != nil {
			return err
		}
		dbBox := store.BoxRecord{ID: box.id, AccountID: accID, Kind: box.kind, Name: box.name, SyncGen: newGen}
		return e.commitBoxHeadPageLocked(ctx, client, accID, generated.Box{Id: box.id, Kind: box.kind, Name: box.name}, dbBox, true, true, box.cursor)
	})
}

func (e *syncEngine) refreshClearances(ctx context.Context, accounts []int64) (int, error) {
	total := 0
	for _, accID := range accounts {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		client, err := e.clientForAccount(ctx, accID)
		if err != nil {
			return total, err
		}
		var clearances []store.ClearanceRecord
		seen := map[string]bool{"": true}
		cursor, complete := "", false
		for range maxScreenerPages {
			page, pErr := client.Clearances().PendingPage(ctx, cursor)
			if pErr != nil {
				return total, apierr.FromSDK(pErr)
			}
			if page == nil {
				complete = true
				break
			}
			for _, c := range page.Clearances {
				clearances = append(clearances, clearanceToStoreRecord(c, accID))
			}
			if page.NextPage == "" {
				complete = true
				break
			}
			if seen[page.NextPage] {
				return total, errIncompleteClearances
			}
			seen[page.NextPage] = true
			cursor = page.NextPage
		}
		if !complete {
			return total, errIncompleteClearances
		}
		if err := e.store.ReplaceClearances(ctx, accID, clearances); err != nil {
			return total, err
		}
		total += len(clearances)
	}
	return total, nil
}

func (e *syncEngine) syncAvatars(ctx context.Context) (store.AvatarStats, error) {
	if ctx.Err() != nil || e.authMgr == nil {
		return store.AvatarStats{}, ctx.Err()
	}
	origin := ""
	if e.cfg != nil {
		origin = e.cfg.BaseURL
	}
	return e.store.SyncAvatars(ctx, store.AvatarSyncOptions{BaseURL: origin, Authenticate: e.authMgr.AuthenticateRequest})
}

func extractFeedCursor(resp *generated.BoxShowResponse, box generated.Box) hey.PostingChangesCursor {
	candidates := []string{box.PostingChangesUrl}
	if resp != nil {
		candidates = []string{resp.PostingChangesUrl, box.PostingChangesUrl, resp.NextIncrementalSyncUrl}
	}
	for _, raw := range candidates {
		if raw != "" {
			if c, err := hey.PostingChangesCursorFrom(raw); err == nil && c.Since != "" {
				return c
			}
		}
	}
	return hey.PostingChangesCursor{}
}

func postingsFromResponse(resp *generated.BoxShowResponse, boxID int64, boxKind string, accID int64) []store.PostingRecord {
	if resp == nil || len(resp.Postings) == 0 {
		return nil
	}
	out := make([]store.PostingRecord, len(resp.Postings))
	for i, p := range resp.Postings {
		out[i] = postingToStoreRecord(p, boxID, boxKind, accID)
	}
	return out
}
