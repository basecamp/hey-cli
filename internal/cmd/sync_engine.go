package cmd

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/store"
	"github.com/basecamp/hey-cli/internal/terminal"
)

var errIncompleteClearances = errors.New("screener clearance snapshot incomplete")

// syncEngine is the single shared mail sync engine used by both `hey sync` and
// `hey watch --sync`.
type syncEngine struct {
	store     *store.Store
	rootSDK   *hey.Client
	scopedSDK *hey.Client
	authMgr   *auth.Manager
	cfg       *config.Config
}

type syncBoxTarget struct {
	accountID int64
	box       generated.Box
}

func newSyncEngine(s *store.Store, rSDK, sSDK *hey.Client, aMgr *auth.Manager, c *config.Config) *syncEngine {
	return &syncEngine{
		store:     s,
		rootSDK:   rSDK,
		scopedSDK: sSDK,
		authMgr:   aMgr,
		cfg:       c,
	}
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

// verifyAndBind fetches verified identity from the server and binds mail.db to
// (origin, user_id), refusing cross-user or unbound populated databases.
func (e *syncEngine) verifyAndBind(ctx context.Context) ([]int64, error) {
	identity, err := fetchVerifiedIdentity(ctx, e.rootSDK)
	if err != nil {
		return nil, err
	}
	if identity == nil || identity.Id <= 0 {
		return nil, apierr.ErrAPI(0, "could not verify authenticated HEY user identity")
	}

	origin := normalizedBaseURL(e.cfg.BaseURL)
	credFP := credentialFingerprintFor(origin, e.authMgr)

	name := identity.PrimaryContact.Name
	if name == "" {
		name = identity.Name
	}
	avatarURL := identity.PrimaryContact.AvatarUrl
	if avatarURL == "" {
		avatarURL = identity.AvatarUrl
	}
	meta := map[string]string{
		"profile":           e.cfg.ActiveProfile,
		"user_name":         name,
		"user_email":        identity.PrimaryContact.EmailAddress,
		"user_avatar_url":   avatarURL,
		"user_avatar_color": identity.PrimaryContact.AvatarBackgroundColor,
		"user_initials":     identity.PrimaryContact.Initials,
	}
	if bindErr := e.store.BindIdentity(ctx, origin, identity.Id, credFP, meta); bindErr != nil {
		return nil, bindErr
	}
	if identity.PrimaryContact.Id > 0 {
		if cErr := e.store.UpsertContacts(ctx, []store.ContactRecord{
			contactToStoreRecord(identity.PrimaryContact, identity.PrimaryContact.AccountId),
		}); cErr != nil {
			return nil, cErr
		}
	}
	return syncTargetAccounts(identity), nil
}

// discoverAndRefreshBoxes lists mailboxes per account, updates coverage markers
// when unfiltered, and either consumes each box's durable feed checkpoint or
// refreshes its head page.
func (e *syncEngine) discoverAndRefreshBoxes(ctx context.Context, accounts []int64, boxFilter string, full bool) ([]syncBoxTarget, int, error) {
	var targets []syncBoxTarget
	pagesFetched := 0
	var discoveredAccounts []int64

	for _, accID := range accounts {
		if ctx.Err() != nil {
			return targets, pagesFetched, ctx.Err()
		}
		client, err := e.clientForAccount(ctx, accID)
		if err != nil {
			return targets, pagesFetched, err
		}
		listed, err := client.Boxes().List(ctx)
		if err != nil {
			return targets, pagesFetched, apierr.FromSDK(err)
		}
		if listed == nil {
			continue
		}

		sorted := sortedBoxesForSync(*listed)
		var selected []generated.Box
		for _, b := range sorted {
			if boxFilter != "" && !syncBoxMatches(b, boxFilter) {
				continue
			}
			selected = append(selected, b)
		}
		if len(selected) == 0 {
			continue
		}

		boxRecords := make([]store.BoxRecord, 0, len(selected))
		for _, b := range selected {
			boxRecords = append(boxRecords, store.BoxRecord{
				ID:        b.Id,
				AccountID: accID,
				Kind:      b.Kind,
				Name:      b.Name,
			})
		}
		if err := e.store.UpsertBoxes(ctx, boxRecords); err != nil {
			return targets, pagesFetched, fmt.Errorf("save mailboxes: %w", err)
		}
		if boxFilter == "" && accID > 0 {
			if err := e.store.SetMeta(ctx, "boxes_discovered:"+strconv.FormatInt(accID, 10), "1"); err != nil {
				return targets, pagesFetched, err
			}
			discoveredAccounts = append(discoveredAccounts, accID)
		}

		for _, b := range selected {
			if full {
				if _, resetErr := e.store.ResetBoxSync(ctx, b.Id); resetErr != nil {
					return targets, pagesFetched, fmt.Errorf("reset mailbox sync state: %w", resetErr)
				}
			}
			fetched, refreshErr := e.refreshBoxHeadOrFeed(ctx, client, accID, b, full)
			if refreshErr != nil {
				return targets, pagesFetched, refreshErr
			}
			pagesFetched += fetched
			targets = append(targets, syncBoxTarget{accountID: accID, box: b})
		}
	}

	if boxFilter == "" && len(discoveredAccounts) > 0 && (e.cfg == nil || e.cfg.AccountID == "" || e.cfg.AccountID == config.AllAccounts) {
		sort.Slice(discoveredAccounts, func(i, j int) bool { return discoveredAccounts[i] < discoveredAccounts[j] })
		parts := make([]string, len(discoveredAccounts))
		for i, id := range discoveredAccounts {
			parts[i] = strconv.FormatInt(id, 10)
		}
		if err := e.store.SetMeta(ctx, "synced_accounts", strings.Join(parts, ",")); err != nil {
			return targets, pagesFetched, err
		}
	}
	return targets, pagesFetched, nil
}

func (e *syncEngine) refreshBoxHeadOrFeed(ctx context.Context, client *hey.Client, accID int64, box generated.Box, full bool) (int, error) {
	dbBox, found, err := e.store.BoxByID(ctx, box.Id)
	if err != nil {
		return 0, err
	}

	// If we have a durable feed checkpoint and aren't doing --full, consume
	// incremental changes (including offline moves/deletions) first.
	if !full && found && dbBox.FeedSince != "" {
		cursor := hey.PostingChangesCursor{Since: dbBox.FeedSince, Version: dbBox.FeedVersion}
		changes, cErr := client.Postings().AllChanges(ctx, box.Id, cursor)
		if cErr != nil {
			return 0, apierr.FromSDK(cErr)
		}
		if changes != nil && !changes.FullSyncRequired {
			fl, lockErr := lockSyncContext(ctx, e.store.Path())
			if lockErr != nil {
				return 0, lockErr
			}
			applyErr := e.commitFeedChangesLocked(ctx, box.Id, box.Kind, accID, dbBox.FeedSince, changes)
			if fl != nil {
				_ = fl.Unlock()
			}
			return 1, applyErr
		}
		// 409 FullSyncRequired: reset sync_gen so a full walk reconciles membership.
		if _, resetErr := e.store.ResetBoxSync(ctx, box.Id); resetErr != nil {
			return 0, resetErr
		}
		dbBox, found, err = e.store.BoxByID(ctx, box.Id)
		if err != nil {
			return 0, err
		}
		full = true
	}

	return 1, e.commitBoxHeadPage(ctx, client, accID, box, dbBox, found, full, hey.PostingChangesCursor{})
}

func (e *syncEngine) commitBoxHeadPage(
	ctx context.Context,
	client *hey.Client,
	accID int64,
	box generated.Box,
	dbBox store.BoxRecord,
	found bool,
	full bool,
	fallbackCursor hey.PostingChangesCursor,
) error {
	fetchStartedAt := time.Now().UTC().Format(time.RFC3339Nano)
	topResp, err := readBoxPageForSync(ctx, client, box, "")
	if err != nil {
		return err
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	feedCursor := extractFeedCursor(topResp, box)
	if feedCursor.Since == "" {
		feedCursor = fallbackCursor
	}
	nextIncremental := ""
	if topResp != nil {
		nextIncremental = topResp.NextIncrementalSyncUrl
	}

	var nextHistoryURL string
	fullySynced := false
	reconcile := false
	if full || !found || !dbBox.FullySynced {
		if !full && found && dbBox.NextHistoryURL != "" {
			nextHistoryURL = dbBox.NextHistoryURL
		} else if topResp != nil {
			nextHistoryURL = topResp.NextHistoryUrl
		}
		if boxPageCursor(nextHistoryURL) == "" {
			nextHistoryURL = ""
			fullySynced = true
			reconcile = dbBox.SyncGen > 0
		}
	} else {
		fullySynced = true
	}

	postings, contacts := postingsAndContactsFromResponse(topResp, box.Id, box.Kind, accID)
	commit := store.BoxPageCommit{
		BoxID:              box.Id,
		Contacts:           contacts,
		Postings:           postings,
		NextHistoryURL:     nextHistoryURL,
		NextIncrementalURL: nextIncremental,
		FeedSince:          feedCursor.Since,
		FeedVersion:        feedCursor.Version,
		SetFeedCheckpoint:  feedCursor.Since != "",
		FullySynced:        fullySynced,
		SyncGen:            dbBox.SyncGen,
		Reconcile:          reconcile,
		SyncedAt:           nowStr,
		FetchStartedAt:     fetchStartedAt,
	}
	if commitErr := e.store.CommitBoxPage(ctx, commit); commitErr != nil {
		return fmt.Errorf("save %s page: %w", terminal.SanitizeLine(box.Name), commitErr)
	}
	return nil
}

// stepBoxHistory executes ONE resumable history pagination step under sync.lock:
// reads the latest checkpoint under lock, fetches one page, and atomically
// commits postings + new checkpoint (+ membership reconciliation on last page).
func (e *syncEngine) stepBoxHistory(
	ctx context.Context,
	client *hey.Client,
	boxID int64,
	seen map[string]bool,
) (done, locked bool, pages int, err error) {
	fl, gotLock := trySyncLock(e.store.Path())
	if !gotLock {
		return false, false, 0, nil
	}
	defer func() {
		if fl != nil {
			_ = fl.Unlock()
		}
	}()

	latest, found, err := e.store.BoxByID(ctx, boxID)
	if err != nil {
		return false, true, 0, err
	}
	if !found || latest.FullySynced || latest.NextHistoryURL == "" {
		return true, true, 0, nil
	}

	cursor := boxPageCursor(latest.NextHistoryURL)
	if cursor == "" {
		cursor = latest.NextHistoryURL
	}
	if seen != nil {
		seen[cursor] = true
	}

	fetchStartedAt := time.Now().UTC().Format(time.RFC3339Nano)
	boxMeta := generated.Box{Id: latest.ID, Kind: latest.Kind, Name: latest.Name}
	pageResp, pageErr := readBoxPageForSync(ctx, client, boxMeta, cursor)
	if pageErr != nil {
		return false, true, 0, pageErr
	}

	nextURL := ""
	count := 0
	if pageResp != nil {
		nextURL = pageResp.NextHistoryUrl
		count = len(pageResp.Postings)
	}
	nextCursor := boxPageCursor(nextURL)
	finished := nextCursor == "" || count == 0 || (seen != nil && seen[nextCursor])
	if !finished && seen != nil {
		seen[nextCursor] = true
	}

	commitNextURL := nextURL
	if finished {
		commitNextURL = ""
	}
	postings, contacts := postingsAndContactsFromResponse(pageResp, latest.ID, latest.Kind, latest.AccountID)
	commit := store.BoxPageCommit{
		BoxID:              latest.ID,
		Contacts:           contacts,
		Postings:           postings,
		NextHistoryURL:     commitNextURL,
		NextIncrementalURL: latest.NextIncrementalURL,
		FullySynced:        finished,
		SyncGen:            latest.SyncGen,
		Reconcile:          finished && latest.SyncGen > 0,
		SyncedAt:           time.Now().UTC().Format(time.RFC3339),
		FetchStartedAt:     fetchStartedAt,
		IsHistory:          true,
	}
	if commitErr := e.store.CommitBoxPage(ctx, commit); commitErr != nil {
		return false, true, 1, fmt.Errorf("save %s history page: %w", terminal.SanitizeLine(latest.Name), commitErr)
	}
	return finished, true, 1, nil
}

// applyWatchFeed commits a watch feed batch and advances the durable feed
// checkpoint atomically under sync.lock.
func (e *syncEngine) applyWatchFeed(ctx context.Context, box *watchedBox, batchStartSince string, changes *hey.PostingChanges) error {
	if box == nil || changes == nil {
		return nil
	}
	fl, err := lockSyncContext(ctx, e.store.Path())
	if err != nil {
		return err
	}
	defer func() {
		if fl != nil {
			_ = fl.Unlock()
		}
	}()

	var accID int64
	if b, ok, bErr := e.store.BoxByID(ctx, box.id); bErr == nil && ok {
		accID = b.AccountID
	}
	return e.commitFeedChangesLocked(ctx, box.id, box.kind, accID, batchStartSince, changes)
}

func (e *syncEngine) commitFeedChangesLocked(
	ctx context.Context,
	boxID int64,
	boxKind string,
	accID int64,
	batchStartSince string,
	changes *hey.PostingChanges,
) error {
	upserts := make([]store.PostingRecord, 0, len(changes.Added)+len(changes.Updated))
	contacts := make([]store.ContactRecord, 0, (len(changes.Added)+len(changes.Updated))*2)
	for _, p := range changes.Added {
		upserts = append(upserts, postingToStoreRecord(p, boxID, boxKind, accID))
		contacts = append(contacts, contactsFromPosting(p, accID)...)
	}
	for _, p := range changes.Updated {
		upserts = append(upserts, postingToStoreRecord(p, boxID, boxKind, accID))
		contacts = append(contacts, contactsFromPosting(p, accID)...)
	}
	deletes := make([]int64, 0, len(changes.Deleted))
	for _, d := range changes.Deleted {
		if d.Id > 0 {
			deletes = append(deletes, d.Id)
		}
	}

	var nextSince, nextVersion string
	if changes.NextCursor != nil {
		nextSince = changes.NextCursor.Since
		nextVersion = changes.NextCursor.Version
	}

	return e.store.ApplyFeedBatch(ctx, store.FeedBatchCommit{
		BoxID:           boxID,
		Contacts:        contacts,
		Upserts:         upserts,
		Deletes:         deletes,
		BatchStartSince: batchStartSince,
		NextFeedSince:   nextSince,
		NextFeedVersion: nextVersion,
		SyncedAt:        time.Now().UTC().Format(time.RFC3339),
	})
}

// resyncWatchedBox starts a full generation resync for a box that skipped ahead
// after a 409, refreshing its head page under sync.lock so background history
// backfill can finish walking and reconciling membership.
func (e *syncEngine) resyncWatchedBox(ctx context.Context, box *watchedBox) error {
	if box == nil {
		return nil
	}
	fl, err := lockSyncContext(ctx, e.store.Path())
	if err != nil {
		return err
	}
	defer func() {
		if fl != nil {
			_ = fl.Unlock()
		}
	}()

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
	boxMeta := generated.Box{Id: box.id, Kind: box.kind, Name: box.name}
	return e.commitBoxHeadPage(ctx, client, accID, boxMeta, dbBox, true, true, box.cursor)
}

// refreshClearances fetches pending Screener clearances for accounts. If a
// fetch is capped by maxScreenerPages or repeats a cursor, the prior clearance
// snapshot is left completely intact.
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
		n, err := syncClearancesForAccount(ctx, e.store, client, accID)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func syncClearancesForAccount(ctx context.Context, s *store.Store, client *hey.Client, accountID int64) (int, error) {
	var clearances []store.ClearanceRecord
	var contacts []store.ContactRecord
	seenCursors := map[string]bool{"": true}
	cursor := ""
	complete := false

	for range maxScreenerPages {
		page, err := client.Clearances().PendingPage(ctx, cursor)
		if err != nil {
			return 0, apierr.FromSDK(err)
		}
		if page == nil {
			complete = true
			break
		}
		for _, c := range page.Clearances {
			clearances = append(clearances, clearanceToStoreRecord(c, accountID))
			if c.Petitioner.Id > 0 {
				contacts = append(contacts, contactToStoreRecord(c.Petitioner, accountID))
			}
		}
		if page.NextPage == "" {
			complete = true
			break
		}
		if seenCursors[page.NextPage] {
			// Repeated cursor: leave prior snapshot intact.
			return 0, errIncompleteClearances
		}
		seenCursors[page.NextPage] = true
		cursor = page.NextPage
	}
	if !complete {
		// Hit maxScreenerPages with more pages remaining: leave prior snapshot intact.
		return 0, errIncompleteClearances
	}
	if len(contacts) > 0 {
		if err := s.UpsertContacts(ctx, contacts); err != nil {
			return 0, err
		}
	}
	if err := s.ReplaceClearances(ctx, accountID, clearances); err != nil {
		return 0, err
	}
	return len(clearances), nil
}

func (e *syncEngine) hydrateOneTopic(ctx context.Context, topicID, fallbackAccID int64) (int, error) {
	if ctx.Err() != nil || topicID <= 0 {
		return 0, ctx.Err()
	}
	accID := fallbackAccID
	if id, err := e.store.TopicAccountID(ctx, topicID); err == nil && id > 0 {
		accID = id
	}
	client, err := e.clientForAccount(ctx, accID)
	if err != nil {
		return 0, err
	}
	return hydrateTopicToStore(ctx, e.store, client, topicID, accID)
}

func (e *syncEngine) syncAvatars(ctx context.Context) (store.AvatarStats, error) {
	if ctx.Err() != nil || e.authMgr == nil {
		return store.AvatarStats{}, ctx.Err()
	}
	origin := ""
	if e.cfg != nil {
		origin = e.cfg.BaseURL
	}
	return e.store.SyncAvatars(ctx, store.AvatarSyncOptions{
		BaseURL:      origin,
		Authenticate: e.authMgr.AuthenticateRequest,
	})
}

func extractFeedCursor(resp *generated.BoxShowResponse, box generated.Box) hey.PostingChangesCursor {
	candidates := []string{box.PostingChangesUrl}
	if resp != nil {
		candidates = []string{resp.PostingChangesUrl, box.PostingChangesUrl, resp.NextIncrementalSyncUrl}
	}
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		if c, err := hey.PostingChangesCursorFrom(raw); err == nil && c.Since != "" {
			return c
		}
	}
	return hey.PostingChangesCursor{}
}

func postingsAndContactsFromResponse(resp *generated.BoxShowResponse, boxID int64, boxKind string, accID int64) ([]store.PostingRecord, []store.ContactRecord) {
	if resp == nil || len(resp.Postings) == 0 {
		return nil, nil
	}
	postings := make([]store.PostingRecord, 0, len(resp.Postings))
	contacts := make([]store.ContactRecord, 0, len(resp.Postings)*2)
	for _, p := range resp.Postings {
		postings = append(postings, postingToStoreRecord(p, boxID, boxKind, accID))
		contacts = append(contacts, contactsFromPosting(p, accID)...)
	}
	return postings, contacts
}
