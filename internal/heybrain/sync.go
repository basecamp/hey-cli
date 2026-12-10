package heybrain

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/htmlutil"
	"github.com/basecamp/hey-cli/internal/mail"
	"github.com/basecamp/hey-cli/internal/store"
	"github.com/basecamp/hey-cli/internal/terminal"
	"github.com/basecamp/hey-cli/internal/threadload"
)

const (
	SyncHydrateBatchSize = 3
	syncHydrateWorkers   = 4
	maxScreenerPages     = 100
)

// ErrIncompleteClearances indicates Screener pagination did not reach completion.
var ErrIncompleteClearances = errors.New("screener clearance snapshot incomplete")

var errStaleWatchBatch = errors.New("watch batch superseded by newer checkpoint")

// SyncThreadLimits bounds topic hydration during background sync.
var SyncThreadLimits = threadload.Limits{
	MaxPages:           threadload.DefaultLimits.MaxPages,
	MaxEntries:         threadload.DefaultLimits.MaxEntries,
	MaxMessageRequests: threadload.DefaultLimits.MaxMessageRequests,
	MaxRetries:         1,
	Concurrency:        syncHydrateWorkers,
	MaxRetainedBytes:   threadload.DefaultLimits.MaxRetainedBytes,
	Deadline:           threadload.DefaultLimits.Deadline,
}

var boxPriorityOrder = map[string]int{
	hey.BoxKindImbox:    0,
	hey.BoxKindLater:    1,
	hey.BoxKindSetAside: 2,
	hey.BoxKindBubbleUp: 3,
	hey.BoxKindFeed:     4,
	hey.BoxKindTrail:    5,
}

// WatchedBox tracks a mailbox cursor for incremental watch sync.
type WatchedBox struct {
	ID        int64
	AccountID int64
	Kind      string
	Name      string
	Cursor    hey.PostingChangesCursor
}

// Syncer owns mailbox discovery, feed application, history stepping, clearance sync,
// and avatar sync over a store.Store with per-box + flock serialization.
type Syncer struct {
	Store           *store.Store
	sdkMu           sync.RWMutex
	RootSDK         *hey.Client
	ScopedSDK       *hey.Client
	SDKCfg          *hey.Config
	SDKOpts         []hey.ClientOption
	AuthMgr         *auth.Manager
	BaseURL         string
	AccountID       string
	ExportPollBase  time.Duration
	OnCommitted     func(ChangeEvent)
	HydrateFn       func(ctx context.Context, client *hey.Client, topicID, accID int64, complete bool) (int, bool, error)
	OnTopicsMutated func(topicIDs []int64)

	boxLocksMu       sync.Mutex
	boxLocks         map[int64]*sync.Mutex
	stepSeq          atomic.Uint64
	historyBoxCursor atomic.Uint64
}

// NewSyncer creates a Syncer over s.
func NewSyncer(s *store.Store, rootSDK, scopedSDK *hey.Client, sdkCfg *hey.Config, sdkOpts []hey.ClientOption, authMgr *auth.Manager, baseURL, accountID string) *Syncer {
	return &Syncer{
		Store:     s,
		RootSDK:   rootSDK,
		ScopedSDK: scopedSDK,
		SDKCfg:    sdkCfg,
		SDKOpts:   sdkOpts,
		AuthMgr:   authMgr,
		BaseURL:   baseURL,
		AccountID: accountID,
		boxLocks:  make(map[int64]*sync.Mutex),
	}
}

func (s *Syncer) boxLock(boxID int64) *sync.Mutex {
	s.boxLocksMu.Lock()
	defer s.boxLocksMu.Unlock()
	if s.boxLocks == nil {
		s.boxLocks = make(map[int64]*sync.Mutex)
	}
	mu, ok := s.boxLocks[boxID]
	if !ok {
		mu = &sync.Mutex{}
		s.boxLocks[boxID] = mu
	}
	return mu
}

func (s *Syncer) notifyTopicsMutated(postings []store.PostingRecord) {
	if s.OnTopicsMutated == nil || len(postings) == 0 {
		return
	}
	tids := make([]int64, 0, len(postings))
	for _, p := range postings {
		if p.TopicID > 0 {
			tids = append(tids, p.TopicID)
		}
	}
	if len(tids) > 0 {
		s.OnTopicsMutated(tids)
	}
}

func (s *Syncer) notifyCommitted(ev ChangeEvent) {
	if s.OnCommitted != nil {
		s.OnCommitted(ev)
	}
}

func (s *Syncer) ResetClients(root, scoped *hey.Client) {
	s.sdkMu.Lock()
	s.RootSDK = root
	s.ScopedSDK = scoped
	s.sdkMu.Unlock()
}

func (s *Syncer) rootClient() *hey.Client {
	s.sdkMu.RLock()
	defer s.sdkMu.RUnlock()
	return s.RootSDK
}

func (s *Syncer) scopedClient() *hey.Client {
	s.sdkMu.RLock()
	defer s.sdkMu.RUnlock()
	return s.ScopedSDK
}

func (s *Syncer) ClientForAccount(ctx context.Context, accountID int64) (*hey.Client, error) {
	root := s.rootClient()
	scoped := s.scopedClient()
	if accountID > 0 && root != nil {
		client, err := root.ForAccount(ctx, accountID)
		if err != nil {
			return nil, apierr.FromSDK(err)
		}
		return client, nil
	}
	if scoped != nil {
		return scoped, nil
	}
	return root, nil
}

// VerifyAndBind verifies the authenticated user via an uncached /identity.json call,
// binds mail.db to that (origin, user_id) identity, and returns the accounts the store
// syncs: every linked one (see StoreAccounts).
func (s *Syncer) VerifyAndBind(ctx context.Context) ([]int64, error) {
	client := s.rootClient()
	if s.SDKCfg != nil {
		uncached := *s.SDKCfg
		uncached.CacheEnabled, uncached.CacheDir = false, ""
		client = hey.NewClient(&uncached, nil, s.SDKOpts...)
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
	meta := map[string]string{
		"user_name":           name,
		"user_email":          identity.PrimaryContact.EmailAddress,
		"user_avatar_url":     avatarURL,
		"user_avatar_color":   identity.PrimaryContact.AvatarBackgroundColor,
		"user_initials":       identity.PrimaryContact.Initials,
		"user_first_week_day": strconv.Itoa(int(identity.FirstWeekDay)),
	}
	if err := s.Store.BindIdentity(ctx, NormalizedBaseURL(s.BaseURL), identity.Id, meta); err != nil {
		return nil, err
	}
	return StoreAccounts(identity), nil
}

// StoreAccounts is every linked account the local store syncs, whichever account the
// CLI is set to. The store is one copy of all of them, each row carrying its own
// account_id, so a sync as one account can never leave another's history half read;
// choosing an account narrows what the store's reads return (WithAccount), never what
// is synced into it.
func StoreAccounts(identity *generated.Identity) []int64 {
	return TargetAccounts(identity, config.AllAccounts)
}

// boxClient is the client a box is read through: unscoped for 0, the boxWalk of a
// box every account shares, and that account's own client otherwise. 0 cannot go
// through ClientForAccount, which answers it with the client of the account the CLI
// is set to.
func (s *Syncer) boxClient(ctx context.Context, accountID int64) (*hey.Client, error) {
	if accountID == 0 {
		if root := s.rootClient(); root != nil {
			return root, nil
		}
	}
	return s.ClientForAccount(ctx, accountID)
}

// DiscoverAndRefreshBoxes discovers boxes per account and refreshes head pages or incremental feeds.
func (s *Syncer) DiscoverAndRefreshBoxes(ctx context.Context, accounts []int64, full bool) (int, error) {
	walks, err := s.listBoxWalks(ctx, accounts)
	if err != nil {
		return 0, err
	}

	rewalk := false
	for _, w := range walks {
		if w.accountID == 0 {
			scope, _ := s.Store.GetMeta(ctx, metaBoxWalkScope)
			rewalk = scope != boxWalkScopeAll
			break
		}
	}

	boxRecords := make([]store.BoxRecord, len(walks))
	for i, w := range walks {
		boxRecords[i] = store.BoxRecord{ID: w.box.Id, AccountID: w.accountID, Kind: w.box.Kind, Name: w.box.Name}
	}
	if err := s.Store.UpsertBoxes(ctx, boxRecords); err != nil {
		return 0, fmt.Errorf("save mailboxes: %w", err)
	}

	synced, rewalked := 0, true
	for _, w := range walks {
		if ctx.Err() != nil {
			return synced, ctx.Err()
		}
		client, err := s.boxClient(ctx, w.accountID)
		if err != nil {
			return synced, err
		}
		reset := rewalk && w.accountID == 0
		genBefore := s.boxSyncGen(ctx, w.box.Id)
		if err := s.RefreshBoxHeadOrFeed(ctx, client, w.accountID, w.box, full || reset); err != nil {
			return synced, err
		}
		// A head that could not take sync.lock was skipped, not reset, so the re-walk
		// is recorded only once every shared box has started a new generation.
		if reset && s.boxSyncGen(ctx, w.box.Id) <= genBefore {
			rewalked = false
		}
		synced++
	}
	if rewalk && rewalked {
		if err := s.Store.SetMeta(ctx, metaBoxWalkScope, boxWalkScopeAll); err != nil {
			return synced, err
		}
	}
	return synced, nil
}

// boxWalk is a box and the account its history is read as.
//
// HEY's boxes belong to the identity, not to an account: every linked account lists
// the same box ids, and filtered_account_id narrows a page to that account's postings.
// The store keeps one row, one cursor and one fully_synced flag per box, so a shared
// box walked once per account ended for all of them at the end of the first
// account's history, and the others never read past their head page. A box more
// than one account lists is walked once, unscoped (0), where HEY serves every
// account's postings in one history, each carrying its own account_id. A box only one
// account lists is walked as that account.
type boxWalk struct {
	box       generated.Box
	accountID int64
}

func (s *Syncer) listBoxWalks(ctx context.Context, accounts []int64) ([]boxWalk, error) {
	listers := make(map[int64][]int64)
	var listed []generated.Box
	for _, accID := range accounts {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		client, err := s.ClientForAccount(ctx, accID)
		if err != nil {
			return nil, err
		}
		boxes, err := client.Boxes().List(ctx)
		if err != nil {
			return nil, apierr.FromSDK(err)
		}
		if boxes == nil {
			continue
		}
		for _, b := range *boxes {
			if len(listers[b.Id]) == 0 {
				listed = append(listed, b)
			}
			listers[b.Id] = append(listers[b.Id], accID)
		}
	}

	sorted := SortedBoxesForSync(listed)
	walks := make([]boxWalk, len(sorted))
	for i, b := range sorted {
		accID := listers[b.Id][0]
		if len(listers[b.Id]) > 1 {
			accID = 0
		}
		walks[i] = boxWalk{box: b, accountID: accID}
	}
	return walks, nil
}

// priorityAvatarMax is how many Imbox senders' avatars a sync fetches before it
// returns; the rest download in the background.
const priorityAvatarMax = 50

// metaBoxWalkScope records that shared boxes were walked unscoped. A store without
// it was walked per account and may hold shared boxes marked fully synced after one
// account's history, so the next discovery re-walks them from the head.
const (
	metaBoxWalkScope = "box_walk_scope"
	boxWalkScopeAll  = "all"
)

func (s *Syncer) boxSyncGen(ctx context.Context, boxID int64) int64 {
	b, _, _ := s.Store.BoxByID(ctx, boxID)
	return b.SyncGen
}

// RefreshBoxHeadOrFeed applies incremental changes when a feed cursor exists, or
// fetches and commits the head page under per-box + sync.lock serialization.
func (s *Syncer) RefreshBoxHeadOrFeed(ctx context.Context, client *hey.Client, accID int64, box generated.Box, full bool) error {
	boxMu := s.boxLock(box.Id)
	boxMu.Lock()

	dbBox, found, err := s.Store.BoxByID(ctx, box.Id)
	if err != nil {
		boxMu.Unlock()
		return err
	}
	headSynced := found && (dbBox.FullySynced || dbBox.NextHistoryURL != "")
	if !full && headSynced && dbBox.FeedSince != "" {
		changes, cErr := client.Postings().AllChanges(ctx, box.Id, hey.PostingChangesCursor{Since: dbBox.FeedSince, Version: dbBox.FeedVersion})
		if cErr != nil {
			boxMu.Unlock()
			return apierr.FromSDK(cErr)
		}
		if changes != nil && !changes.FullSyncRequired {
			commitErr := WithSyncLock(ctx, s.Store.Path(), func() error {
				return s.commitFeedChangesLocked(ctx, client, box.Id, box.Kind, accID, dbBox.FeedSince, changes)
			})
			boxMu.Unlock()
			if commitErr == nil {
				s.notifyCommitted(ChangeEvent{Kind: "sync", BoxKind: box.Kind})
			}
			return commitErr
		}
		full = true
	}

	fl, locked := TrySyncLock(s.Store.Path())
	if !locked {
		boxMu.Unlock()
		return nil
	}
	if full {
		if _, resetErr := s.Store.ResetBoxSync(ctx, box.Id); resetErr != nil {
			if fl != nil {
				_ = fl.Unlock()
			}
			boxMu.Unlock()
			return resetErr
		}
		dbBox, found, err = s.Store.BoxByID(ctx, box.Id)
		if err != nil {
			if fl != nil {
				_ = fl.Unlock()
			}
			boxMu.Unlock()
			return err
		}
	}
	commitErr := s.commitBoxHeadPageLocked(ctx, client, accID, box, dbBox, found, full, hey.PostingChangesCursor{})
	if fl != nil {
		_ = fl.Unlock()
	}
	boxMu.Unlock()
	if commitErr == nil {
		s.notifyCommitted(ChangeEvent{Kind: "sync", BoxKind: box.Kind})
	}
	return commitErr
}

func (s *Syncer) commitBoxHeadPageLocked(ctx context.Context, client *hey.Client, accID int64, box generated.Box, dbBox store.BoxRecord, found, full bool, fallbackCursor hey.PostingChangesCursor) error {
	topResp, err := ReadBoxPageForSync(ctx, client, box, "")
	if err != nil {
		return err
	}
	feedCursor := extractFeedCursor(topResp, box)
	if fallbackCursor.Since != "" {
		// Recovery from a 409 skip-ahead supplies an explicit server-clock floor; prefer it
		// over a quiet box's posting_changes_url so expired activity timestamps are not restored.
		feedCursor.Since = fallbackCursor.Since
		if fallbackCursor.Version != "" {
			feedCursor.Version = fallbackCursor.Version
		}
	} else if !full && dbBox.FeedSince != "" {
		// Preserve any newer watch checkpoint already persisted for this box.
		feedCursor.Since = dbBox.FeedSince
		if dbBox.FeedVersion != "" {
			feedCursor.Version = dbBox.FeedVersion
		}
	} else if feedCursor.Since == "" {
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
		if BoxPageCursor(nextHistoryURL) == "" {
			nextHistoryURL, fullySynced, reconcile = "", true, dbBox.SyncGen > 0
		}
	} else {
		fullySynced = true
	}
	headPostings := postingsFromResponse(client, topResp, box.Id, box.Kind, accID)
	s.notifyTopicsMutated(headPostings)
	if err := s.Store.CommitBoxPage(ctx, store.BoxPageCommit{
		BoxID:              box.Id,
		Postings:           headPostings,
		NextHistoryURL:     nextHistoryURL,
		NextIncrementalURL: nextIncremental,
		FeedSince:          feedCursor.Since,
		FeedVersion:        feedCursor.Version,
		SetFeedCheckpoint:  feedCursor.Since != "",
		FullySynced:        fullySynced,
		SyncGen:            dbBox.SyncGen,
		Reconcile:          reconcile,
		SyncedAt:           time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return err
	}
	if topResp != nil {
		s.syncPostingsFolders(ctx, topResp.Postings)
	}
	return nil
}

// Step interleaves box history pagination with thread hydration so recent/unread
// threads are cached immediately instead of waiting for every box's full archive
// to finish walking. Starts with history on step 0, then alternates history and
// hydration, falling through immediately whenever the preferred phase has no work.
func (s *Syncer) Step(ctx context.Context, accounts []int64, skipTopics map[int64]bool) (didWork, lockBusy bool, hydrated int, err error) {
	preferHydrate := (s.stepSeq.Add(1)-1)%2 == 1
	if preferHydrate {
		hWorked, hCount, hErr := s.stepHydrateBatch(ctx, accounts, skipTopics)
		if hWorked || hErr != nil {
			return hWorked, false, hCount, hErr
		}
		pWorked, pBusy, pErr := s.stepNextHistoryPage(ctx, accounts)
		return pWorked, pBusy, 0, pErr
	}

	pWorked, pBusy, pErr := s.stepNextHistoryPage(ctx, accounts)
	if pWorked || pBusy || pErr != nil {
		return pWorked, pBusy, 0, pErr
	}
	hWorked, hCount, hErr := s.stepHydrateBatch(ctx, accounts, skipTopics)
	return hWorked, false, hCount, hErr
}

func (s *Syncer) stepNextHistoryPage(ctx context.Context, accounts []int64) (didWork, lockBusy bool, err error) {
	// With linked accounts every box is read as the account discovery chose for its
	// row (see boxWalk); 0 lists them all.
	scopes := accounts
	if len(accounts) > 1 {
		scopes = []int64{0}
	}
	type pendingBox struct {
		box    store.BoxRecord
		walkAs int64
	}
	var pending []pendingBox
	for _, accID := range scopes {
		boxes, bErr := s.Store.Boxes(ctx, accID)
		if bErr != nil {
			return false, false, bErr
		}
		for _, b := range boxes {
			if b.FullySynced || b.NextHistoryURL == "" {
				continue
			}
			walkAs := accID
			if len(accounts) > 1 {
				walkAs = b.AccountID
			}
			pending = append(pending, pendingBox{box: b, walkAs: walkAs})
		}
	}
	if len(pending) == 0 {
		return false, false, nil
	}
	prio := func(kind string) int {
		if p, ok := boxPriorityOrder[kind]; ok {
			return p
		}
		return 6
	}
	sort.SliceStable(pending, func(i, j int) bool {
		if pi, pj := prio(pending[i].box.Kind), prio(pending[j].box.Kind); pi != pj {
			return pi < pj
		}
		return pending[i].box.ID < pending[j].box.ID
	})
	chosen := pending[(s.historyBoxCursor.Add(1)-1)%uint64(len(pending))]
	client, cErr := s.boxClient(ctx, chosen.walkAs)
	if cErr != nil {
		return false, false, cErr
	}
	locked, stepErr := s.StepBoxHistory(ctx, client, chosen.box.ID)
	if !locked {
		return false, true, nil
	}
	return true, false, stepErr
}

func (s *Syncer) stepHydrateBatch(ctx context.Context, accounts []int64, skipTopics map[int64]bool) (didWork bool, hydrated int, err error) {
	var scopeAcc int64
	if len(accounts) == 1 && accounts[0] > 0 {
		scopeAcc = accounts[0]
	}
	candidates, qErr := s.Store.NextUnhydratedTopics(ctx, scopeAcc, SyncHydrateBatchSize+len(skipTopics))
	if qErr != nil {
		return false, 0, qErr
	}
	type hydrateJob struct {
		topicID int64
		accID   int64
		client  *hey.Client
	}
	jobs := make([]hydrateJob, 0, SyncHydrateBatchSize)
	for _, tid := range candidates {
		if ctx.Err() != nil {
			return false, 0, ctx.Err()
		}
		if len(jobs) >= SyncHydrateBatchSize {
			break
		}
		if skipTopics[tid] {
			continue
		}
		accID := scopeAcc
		if id, idErr := s.Store.TopicAccountID(ctx, tid); idErr == nil && id > 0 {
			accID = id
		}
		client, cErr := s.ClientForAccount(ctx, accID)
		if cErr != nil {
			return false, 0, cErr
		}
		jobs = append(jobs, hydrateJob{topicID: tid, accID: accID, client: client})
	}
	if len(jobs) == 0 {
		return false, 0, nil
	}

	runHydrate := func(hCtx context.Context, j hydrateJob) (int, bool, error) {
		if s.HydrateFn != nil {
			return s.HydrateFn(hCtx, j.client, j.topicID, j.accID, true)
		}
		return HydrateTopicToStoreWithStatus(hCtx, s.Store, s.rootClient(), j.client, j.topicID, j.accID, true)
	}

	type hydrateOutcome struct {
		n             int
		fullyHydrated bool
		err           error
	}
	outcomes := make([]hydrateOutcome, len(jobs))
	if len(jobs) == 1 {
		outcomes[0].n, outcomes[0].fullyHydrated, outcomes[0].err = runHydrate(ctx, jobs[0])
	} else {
		batchCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var wg sync.WaitGroup
		for i, job := range jobs {
			wg.Add(1)
			go func(idx int, j hydrateJob) {
				defer wg.Done()
				n, fullyHydrated, hErr := runHydrate(batchCtx, j)
				outcomes[idx] = hydrateOutcome{n: n, fullyHydrated: fullyHydrated, err: hErr}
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
		if res.err != nil || res.n == 0 || !res.fullyHydrated {
			if ctx.Err() == nil && !errors.Is(res.err, context.Canceled) {
				skipTopics[jobs[i].topicID] = true
			}
			if res.err != nil || res.n == 0 {
				continue
			}
		}
		hydrated++
	}
	if hydrated > 0 {
		s.notifyCommitted(ChangeEvent{Kind: "hydrate"})
	}
	if systemicErr != nil {
		return true, hydrated, systemicErr
	}
	if ctx.Err() != nil {
		return true, hydrated, ctx.Err()
	}
	return true, hydrated, nil
}

// StepBoxHistory advances one box history page under per-box + sync.lock serialization.
func (s *Syncer) StepBoxHistory(ctx context.Context, client *hey.Client, boxID int64) (bool, error) {
	boxMu := s.boxLock(boxID)
	boxMu.Lock()

	fl, gotLock := TrySyncLock(s.Store.Path())
	if !gotLock {
		boxMu.Unlock()
		return false, nil
	}

	latest, found, err := s.Store.BoxByID(ctx, boxID)
	if err != nil || !found || latest.FullySynced || latest.NextHistoryURL == "" {
		if fl != nil {
			_ = fl.Unlock()
		}
		boxMu.Unlock()
		return true, err
	}
	cursor := BoxPageCursor(latest.NextHistoryURL)
	if cursor == "" {
		cursor = latest.NextHistoryURL
	}
	pageResp, pageErr := ReadBoxPageForSync(ctx, client, generated.Box{Id: latest.ID, Kind: latest.Kind, Name: latest.Name}, cursor)
	if pageErr != nil {
		if fl != nil {
			_ = fl.Unlock()
		}
		boxMu.Unlock()
		return true, pageErr
	}
	nextURL, count := "", 0
	if pageResp != nil {
		nextURL, count = pageResp.NextHistoryUrl, len(pageResp.Postings)
	}
	nextCursor := BoxPageCursor(nextURL)
	finished := nextCursor == "" || count == 0 || nextCursor == cursor
	if finished {
		nextURL = ""
	}
	pagePostings := postingsFromResponse(client, pageResp, latest.ID, latest.Kind, latest.AccountID)
	s.notifyTopicsMutated(pagePostings)
	commitErr := s.Store.CommitBoxPage(ctx, store.BoxPageCommit{
		BoxID:              latest.ID,
		Postings:           pagePostings,
		NextHistoryURL:     nextURL,
		NextIncrementalURL: latest.NextIncrementalURL,
		FullySynced:        finished,
		SyncGen:            latest.SyncGen,
		Reconcile:          finished && latest.SyncGen > 0,
		SyncedAt:           time.Now().UTC().Format(time.RFC3339),
	})
	if commitErr == nil && pageResp != nil {
		s.syncPostingsFolders(ctx, pageResp.Postings)
	}
	if fl != nil {
		_ = fl.Unlock()
	}
	boxMu.Unlock()
	if commitErr != nil {
		return true, fmt.Errorf("save %s history page: %w", terminal.SanitizeLine(latest.Name), commitErr)
	}
	s.notifyCommitted(ChangeEvent{Kind: "sync", BoxKind: latest.Kind})
	return true, nil
}

// ApplyWatchFeed commits an incremental watch delta under per-box + sync.lock serialization.
// CLI watch callers pass their separate event cursor (watchStartSince), which is allowed to
// differ from the DB's FeedSince checkpoint (store.ApplyFeedBatch guards cursor regression).
func (s *Syncer) ApplyWatchFeed(ctx context.Context, box *WatchedBox, batchStartSince string, changes *hey.PostingChanges) error {
	return s.applyWatchFeed(ctx, box, batchStartSince, changes, false)
}

// ApplyWatchFeedStrict commits a watch delta only if the DB checkpoint still matches
// batchStartSince (used by Engine.readWatchedBox whose cursor tracks the DB checkpoint).
func (s *Syncer) ApplyWatchFeedStrict(ctx context.Context, box *WatchedBox, batchStartSince string, changes *hey.PostingChanges) error {
	return s.applyWatchFeed(ctx, box, batchStartSince, changes, true)
}

func (s *Syncer) applyWatchFeed(ctx context.Context, box *WatchedBox, batchStartSince string, changes *hey.PostingChanges, strictCheckpoint bool) error {
	if box == nil || changes == nil {
		return nil
	}
	boxMu := s.boxLock(box.ID)
	boxMu.Lock()

	err := WithSyncLock(ctx, s.Store.Path(), func() error {
		var accID int64
		b, ok, bErr := s.Store.BoxByID(ctx, box.ID)
		if bErr != nil {
			return bErr
		}
		if ok {
			accID = b.AccountID
			if strictCheckpoint && b.FeedSince != "" && batchStartSince != "" &&
				(b.FeedSince != batchStartSince || (box.Cursor.Version != "" && b.FeedVersion != "" && b.FeedVersion != box.Cursor.Version)) {
				box.Cursor = hey.PostingChangesCursor{Since: b.FeedSince, Version: b.FeedVersion}
				return errStaleWatchBatch
			}
		}
		return s.commitFeedChangesLocked(ctx, s.rootClient(), box.ID, box.Kind, accID, batchStartSince, changes)
	})
	boxMu.Unlock()
	if err == nil {
		s.notifyCommitted(ChangeEvent{Kind: "watch", BoxKind: box.Kind})
	}
	return err
}

func (s *Syncer) commitFeedChangesLocked(ctx context.Context, client *hey.Client, boxID int64, boxKind string, accID int64, batchStartSince string, changes *hey.PostingChanges) error {
	upserts := make([]store.PostingRecord, 0, len(changes.Added)+len(changes.Updated))
	for _, p := range changes.Added {
		upserts = append(upserts, PostingToStoreRecord(client, p, boxID, boxKind, accID))
	}
	for _, p := range changes.Updated {
		upserts = append(upserts, PostingToStoreRecord(client, p, boxID, boxKind, accID))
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
	s.notifyTopicsMutated(upserts)
	if err := s.Store.ApplyFeedBatch(ctx, store.FeedBatchCommit{
		BoxID:           boxID,
		Upserts:         upserts,
		Deletes:         deletes,
		BatchStartSince: batchStartSince,
		NextFeedSince:   nextSince,
		NextFeedVersion: nextVersion,
		SyncedAt:        time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return err
	}
	s.syncPostingsFolders(ctx, changes.Added, changes.Updated)
	return nil
}

// ResyncWatchedBox resets a watched box and commits its head page after a 409 skip-ahead.
func (s *Syncer) ResyncWatchedBox(ctx context.Context, box *WatchedBox) error {
	if box == nil {
		return nil
	}
	boxMu := s.boxLock(box.ID)
	boxMu.Lock()

	err := WithSyncLock(ctx, s.Store.Path(), func() error {
		var accID int64
		if b, ok, bErr := s.Store.BoxByID(ctx, box.ID); bErr == nil && ok {
			accID = b.AccountID
		}
		client, err := s.ClientForAccount(ctx, accID)
		if err != nil {
			return err
		}
		newGen, err := s.Store.ResetBoxSync(ctx, box.ID)
		if err != nil {
			return err
		}
		dbBox := store.BoxRecord{ID: box.ID, AccountID: accID, Kind: box.Kind, Name: box.Name, SyncGen: newGen}
		return s.commitBoxHeadPageLocked(ctx, client, accID, generated.Box{Id: box.ID, Kind: box.Kind, Name: box.Name}, dbBox, true, true, box.Cursor)
	})
	boxMu.Unlock()
	if err == nil {
		s.notifyCommitted(ChangeEvent{Kind: "watch", BoxKind: box.Kind, Reason: "resync"})
	}
	return err
}

// RefreshClearances snapshots pending Screener clearances across accounts.
func (s *Syncer) RefreshClearances(ctx context.Context, accounts []int64) (int, error) {
	total := 0
	for _, accID := range accounts {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		client, err := s.ClientForAccount(ctx, accID)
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
				clearances = append(clearances, ClearanceToStoreRecord(c, accID))
			}
			if page.NextPage == "" {
				complete = true
				break
			}
			if seen[page.NextPage] {
				return total, ErrIncompleteClearances
			}
			seen[page.NextPage] = true
			cursor = page.NextPage
		}
		if !complete {
			return total, ErrIncompleteClearances
		}
		if err := s.Store.ReplaceClearances(ctx, accID, clearances); err != nil {
			return total, err
		}
		total += len(clearances)
	}
	s.notifyCommitted(ChangeEvent{Kind: "sync", Reason: "clearances"})
	return total, nil
}

// SyncAvatars downloads missing contact/user avatars to AvatarsDir.
func (s *Syncer) SyncAvatars(ctx context.Context) (store.AvatarStats, error) {
	if ctx.Err() != nil || s.AuthMgr == nil {
		return store.AvatarStats{}, ctx.Err()
	}
	stats, err := s.Store.SyncAvatars(ctx, store.AvatarSyncOptions{
		BaseURL:      s.BaseURL,
		Authenticate: s.AuthMgr.AuthenticateRequest,
	})
	if err == nil && stats.Downloaded > 0 {
		s.notifyCommitted(ChangeEvent{Kind: "sync", Reason: "avatars"})
	}
	return stats, err
}

// SyncPriorityAvatars downloads the user's avatar plus up to limit hot Imbox avatars.
func (s *Syncer) SyncPriorityAvatars(ctx context.Context, limit int) (store.AvatarStats, error) {
	if ctx.Err() != nil || s.AuthMgr == nil {
		return store.AvatarStats{}, ctx.Err()
	}
	stats, err := s.Store.SyncPriorityAvatars(ctx, store.AvatarSyncOptions{
		BaseURL:      s.BaseURL,
		Authenticate: s.AuthMgr.AuthenticateRequest,
	}, limit)
	if err == nil && stats.Downloaded > 0 {
		s.notifyCommitted(ChangeEvent{Kind: "sync", Reason: "avatars"})
	}
	return stats, err
}

// EnsureFeedHydrated guarantees up to limit latest feedbox threads are hydrated
// for offline reading even on legacy sync servers.
func (s *Syncer) EnsureFeedHydrated(ctx context.Context, limit int) (int, error) {
	if s.Store == nil || limit <= 0 {
		return 0, nil
	}
	var topicIDs []int64
	boxes, err := s.Store.Boxes(ctx, 0)
	if err != nil {
		return 0, err
	}
	var feedBoxIDs []int64
	for _, b := range boxes {
		if b.Kind == "feedbox" {
			feedBoxIDs = append(feedBoxIDs, b.ID)
		}
	}
	if len(feedBoxIDs) == 0 {
		return 0, nil
	}
	// Query feedbox unhydrated topics directly so 10k+ imbox/clearances never starve Feed hydration.
	topicIDs, err = s.Store.UnhydratedFeedTopics(ctx, limit)
	if err != nil || len(topicIDs) == 0 {
		return 0, err
	}
	hydrated := 0
	for _, tid := range topicIDs {
		if ctx.Err() != nil {
			return hydrated, ctx.Err()
		}
		accID, _ := s.Store.TopicAccountID(ctx, tid)
		client, cErr := s.ClientForAccount(ctx, accID)
		if cErr != nil {
			continue
		}
		var n int
		var full bool
		var hErr error
		if s.HydrateFn != nil {
			n, full, hErr = s.HydrateFn(ctx, client, tid, accID, true)
		} else {
			n, full, hErr = HydrateTopicToStoreWithStatus(ctx, s.Store, s.rootClient(), client, tid, accID, true)
		}
		if hErr == nil && n > 0 && full {
			hydrated++
		}
	}
	if hydrated > 0 {
		s.notifyCommitted(ChangeEvent{Kind: "hydrate", BoxKind: "feedbox"})
	}
	return hydrated, nil
}

func (s *Syncer) syncPostingsFolders(ctx context.Context, groups ...[]generated.Posting) {
	if s.Store == nil {
		return
	}
	folderMap := make(map[int64]store.FolderRecord)
	postingFolders := make(map[int64][]int64)
	for _, postings := range groups {
		for _, p := range postings {
			if p.Id <= 0 {
				continue
			}
			var ids []int64
			for _, f := range p.Folders {
				if f.Id <= 0 {
					continue
				}
				ids = append(ids, f.Id)
				if f.Name != "" {
					folderMap[f.Id] = store.FolderRecord{ID: f.Id, Name: f.Name}
				}
			}
			postingFolders[p.Id] = ids
		}
	}
	if len(folderMap) > 0 {
		folders := make([]store.FolderRecord, 0, len(folderMap))
		for _, f := range folderMap {
			folders = append(folders, f)
		}
		_ = s.Store.UpsertFolders(ctx, folders)
	}
	if len(postingFolders) > 0 {
		_ = s.Store.SetPostingsFoldersMap(ctx, postingFolders)
	}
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

func postingsFromResponse(client *hey.Client, resp *generated.BoxShowResponse, boxID int64, boxKind string, accID int64) []store.PostingRecord {
	if resp == nil || len(resp.Postings) == 0 {
		return nil
	}
	out := make([]store.PostingRecord, len(resp.Postings))
	for i, p := range resp.Postings {
		out[i] = PostingToStoreRecord(client, p, boxID, boxKind, accID)
	}
	return out
}

// BoxPageCursor extracts the `page` query parameter from a next_history_url.
func BoxPageCursor(nextHistoryURL string) string {
	parsed, err := url.Parse(nextHistoryURL)
	if err != nil {
		return ""
	}
	return parsed.Query().Get("page")
}

// NormalizedBaseURL normalizes an origin URL for store identity matching.
func NormalizedBaseURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if origin, err := config.Origin(raw); err == nil && origin != "" {
		return origin
	}
	return strings.TrimRight(raw, "/")
}

// OpenSyncLock prepares sync.lock beside dbPath and returns a flock handle.
func OpenSyncLock(dbPath string) (*flock.Flock, error) {
	lockPath := filepath.Join(filepath.Dir(dbPath), "sync.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	_ = os.Chmod(lockPath, 0o600)
	return flock.New(lockPath), nil
}

// TrySyncLock attempts a non-blocking flock on sync.lock beside dbPath.
func TrySyncLock(dbPath string) (*flock.Flock, bool) {
	if dbPath == "" {
		return nil, true
	}
	fl, err := OpenSyncLock(dbPath)
	if err != nil {
		return nil, false
	}
	locked, err := fl.TryLock()
	return fl, err == nil && locked
}

// LockSyncContext acquires sync.lock respecting ctx cancellation/timeout.
func LockSyncContext(ctx context.Context, dbPath string) (*flock.Flock, error) {
	if dbPath == "" {
		return nil, nil
	}
	fl, err := OpenSyncLock(dbPath)
	if err != nil {
		return nil, err
	}
	locked, err := fl.TryLockContext(ctx, 25*time.Millisecond)
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, errors.New("could not acquire sync.lock")
	}
	return fl, nil
}

// WithSyncLock runs fn while holding sync.lock.
func WithSyncLock(ctx context.Context, dbPath string, fn func() error) error {
	fl, err := LockSyncContext(ctx, dbPath)
	if err != nil {
		return err
	}
	if fl != nil {
		defer func() { _ = fl.Unlock() }()
	}
	return fn()
}

// TargetAccounts resolves the linked accounts to sync for identity and configuredAccountID.
func TargetAccounts(identity *generated.Identity, configuredAccountID string) []int64 {
	if configuredAccountID != "" && configuredAccountID != config.AllAccounts {
		if id, err := strconv.ParseInt(configuredAccountID, 10, 64); err == nil && id > 0 {
			return []int64{id}
		}
	}
	if identity != nil {
		var ids []int64
		for _, acc := range identity.Accounts {
			if acc.Id > 0 && (acc.Status == "" || acc.Status == generated.AccountStatusActive ||
				(acc.Status == generated.AccountStatusInactive && (acc.Purpose == generated.AccountPurposeWork || acc.Purpose == generated.AccountPurposeDomains))) {
				ids = append(ids, acc.Id)
			}
		}
		if len(ids) > 0 {
			return ids
		}
	}
	return []int64{0}
}

// SortedBoxesForSync orders boxes with Imbox, Reply Later, Set Aside, Bubble Up first.
func SortedBoxesForSync(boxes []generated.Box) []generated.Box {
	sorted := append([]generated.Box(nil), boxes...)
	prio := func(kind string) int {
		if p, ok := boxPriorityOrder[kind]; ok {
			return p
		}
		return 6
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		if pi, pj := prio(sorted[i].Kind), prio(sorted[j].Kind); pi != pj {
			return pi < pj
		}
		return sorted[i].Id < sorted[j].Id
	})
	return sorted
}

// ReadBoxPageForSync fetches a page from a box via named box route or /boxes/{id}.
func ReadBoxPageForSync(ctx context.Context, client *hey.Client, box generated.Box, page string) (*generated.BoxShowResponse, error) {
	if resp, named, err := mail.ReadNamedBox(ctx, client, box.Kind, page); named {
		if err != nil {
			return nil, apierr.FromSDK(err)
		}
		return resp, nil
	}
	var cursor *string
	if page != "" {
		cursor = &page
	}
	resp, err := client.Boxes().Get(ctx, box.Id, &generated.GetBoxParams{Page: cursor})
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	return resp, nil
}

// HydrateTopicToStoreWithStatus loads a topic through threadload.Load and reports
// whether it persisted a complete snapshot (hydrated=1).
func HydrateTopicToStoreWithStatus(ctx context.Context, s *store.Store, rootSDK, client *hey.Client, topicID, fallbackAccountID int64, allowComplete bool) (int, bool, error) {
	records, complete, err := FetchTopicEntries(ctx, s, rootSDK, client, topicID, fallbackAccountID)
	if err != nil || len(records) == 0 {
		return 0, false, err
	}
	fullyHydrated := allowComplete && complete
	if err := s.SaveTopicEntries(ctx, topicID, records, fullyHydrated); err != nil {
		return 0, false, err
	}
	return len(records), fullyHydrated, nil
}

// FetchTopicEntries reads entries and message bodies via threadload.Load without writing to Store.
func FetchTopicEntries(ctx context.Context, s *store.Store, rootSDK, client *hey.Client, topicID, fallbackAccountID int64) ([]store.EntryRecord, bool, error) {
	if topicID <= 0 || client == nil {
		return nil, false, nil
	}
	accID := fallbackAccountID
	posting, hasPosting, _ := s.PostingByTopicID(ctx, topicID)
	if hasPosting && posting.AccountID > 0 {
		accID = posting.AccountID
	}
	msgClient := client
	if _, scoped := client.AccountID(); !scoped && accID > 0 && rootSDK != nil {
		if c, err := rootSDK.ForAccount(ctx, accID); err == nil {
			msgClient = c
		}
	}

	thread, err := threadload.Load(ctx, threadload.NewSDKSource(msgClient), threadload.Request{
		TopicID:          topicID,
		Hydrate:          true,
		RetainRecipients: true,
		Limits:           SyncThreadLimits,
	})
	if err != nil || len(thread.Entries) == 0 {
		return nil, false, err
	}

	records := make([]store.EntryRecord, 0, len(thread.Entries))
	for i := range thread.Entries {
		le := &thread.Entries[i]
		rec := EntryToStoreRecord(topicID, accID, le.Entry, le.Message, le.State)
		if hasPosting && le.Entry.Creator.Id > 0 && le.Entry.Creator.Id == posting.SenderContactID {
			if rec.SenderAvatarURL == "" {
				rec.SenderAvatarURL = posting.SenderAvatarURL
			}
			if rec.SenderAvatarColor == "" {
				rec.SenderAvatarColor = posting.SenderAvatarColor
			}
			if rec.SenderAvatarPath == "" {
				rec.SenderAvatarPath = posting.SenderAvatarPath
			}
		}
		records = append(records, rec)
	}
	return records, thread.Complete(), nil
}

// PostingToStoreRecord converts an SDK Posting to store.PostingRecord.
func PostingToStoreRecord(client *hey.Client, p generated.Posting, boxID int64, boxKind string, accountID int64) store.PostingRecord {
	accID, bID, kind := p.AccountId, p.BoxId, p.Kind
	if accID == 0 {
		accID = accountID
	}
	if bID == 0 {
		bID = boxID
	}
	if kind == "" {
		kind = "topic"
	}
	activeAt := p.ActiveAt
	if activeAt.IsZero() {
		activeAt = p.CreatedAt
	}
	return store.PostingRecord{
		ID:                    p.Id,
		AccountID:             accID,
		BoxID:                 bID,
		BoxKind:               boxKind,
		TopicID:               mail.TopicIDOf(client, p),
		Kind:                  kind,
		Subject:               p.Name,
		Summary:               p.Summary,
		SenderName:            p.Creator.Name,
		AlternativeSenderName: strings.TrimSpace(p.AlternativeSenderName),
		SenderEmail:           p.Creator.EmailAddress,
		SenderContactID:       p.Creator.Id,
		SenderAvatarURL:       p.Creator.AvatarUrl,
		SenderAvatarColor:     p.Creator.AvatarBackgroundColor,
		Seen:                  p.Seen,
		BubbledUp:             p.BubbledUp,
		BubbleUpAt:            formatRFC3339OrEmpty(p.BubbleUpSchedule.BubbleUpAt.UTC()),
		BubbleUpSurprise:      p.BubbleUpSchedule.SurpriseMe,
		ActiveAt:              formatRFC3339OrEmpty(activeAt),
		CreatedAt:             formatRFC3339OrEmpty(p.CreatedAt),
		EntryCount:            max(int(p.VisibleEntryCount), 1),
		HasAttachments:        p.IncludesAttachments,
		BlockedTrackers:       p.BlockedTrackers,
		AppURL:                p.AppUrl,
		Bundled:               p.Bundled,
	}
}

// ClearanceToStoreRecord converts an SDK Clearance to store.ClearanceRecord.
func ClearanceToStoreRecord(c generated.Clearance, accountID int64) store.ClearanceRecord {
	accID := c.Petitioner.AccountId
	if accID == 0 {
		accID = accountID
	}
	return store.ClearanceRecord{
		ID:                c.Id,
		AccountID:         accID,
		TopicID:           c.MostRecentEntry.TopicId,
		SenderName:        c.Petitioner.Name,
		SenderEmail:       c.Petitioner.EmailAddress,
		SenderAvatarURL:   c.Petitioner.AvatarUrl,
		SenderAvatarColor: c.Petitioner.AvatarBackgroundColor,
		Subject:           c.MostRecentEntry.Subject,
		Summary:           c.MostRecentEntry.Summary,
		CreatedAt:         formatRFC3339OrEmpty(c.CreatedAt),
	}
}

// EntryToStoreRecord converts an SDK Entry + Message + State to store.EntryRecord.
func EntryToStoreRecord(topicID, accountID int64, entry generated.Entry, msg *generated.Message, state threadload.State) store.EntryRecord {
	creator, createdAt, subject := entry.Creator, entry.CreatedAt, entry.Subject
	altSenderName := strings.TrimSpace(entry.AlternativeSenderName)
	var bodyHTML, bodyText, displayHTML, toList, ccList string
	hasBody := false
	if msg != nil {
		if creator.Id == 0 {
			creator = msg.Creator
		}
		if createdAt.IsZero() {
			createdAt = msg.CreatedAt
		}
		if subject == "" {
			subject = msg.Subject
		}
		bodyHTML = msg.Content
		if bodyHTML != "" {
			bodyText = htmlutil.ToText(bodyHTML)
		}
		displayHTML = msg.DisplayContent
		hasBody = state == threadload.StateHydrated || state == threadload.StateBodyless
		toList, ccList = formatContactList(msg.Addressed.Directly), formatContactList(msg.Addressed.Copied)
	}
	return store.EntryRecord{
		ID:                    entry.Id,
		TopicID:               topicID,
		AccountID:             accountID,
		Kind:                  entry.Kind,
		SenderName:            creator.Name,
		AlternativeSenderName: altSenderName,
		SenderEmail:           creator.EmailAddress,
		SenderAvatarURL:       creator.AvatarUrl,
		SenderAvatarColor:     creator.AvatarBackgroundColor,
		ToList:                toList,
		CCList:                ccList,
		Subject:               subject,
		BodyHTML:              bodyHTML,
		BodyText:              bodyText,
		DisplayHTML:           displayHTML,
		CreatedAt:             formatRFC3339OrEmpty(createdAt),
		HasBody:               hasBody,
	}
}

func formatContactList(contacts []generated.Contact) string {
	parts := make([]string, 0, len(contacts))
	for _, c := range contacts {
		switch {
		case c.Name != "" && c.EmailAddress != "":
			parts = append(parts, c.Name+" <"+c.EmailAddress+">")
		case c.EmailAddress != "":
			parts = append(parts, c.EmailAddress)
		case c.Name != "":
			parts = append(parts, c.Name)
		}
	}
	return strings.Join(parts, ", ")
}

func formatRFC3339OrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}
