package cmd

import (
	"context"
	"sync"
	"time"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/store"
)

const (
	watchClearanceInterval       = 60 * time.Second
	watchBackfillDelay           = 100 * time.Millisecond
	watchSyncLockWait            = 2 * time.Second
	watchHydrateWorkers          = 3
	watchHydrateCooldown         = 60 * time.Second
	watchHydrateMaxFailedEntries = 1024
)

type watchSyncer struct {
	store     *store.Store
	rootSDK   *hey.Client
	scopedSDK *hey.Client
	authMgr   *auth.Manager
	cfg       *config.Config

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	priorityMu     sync.Mutex
	priorityQueue  []int64
	priorityQueued map[int64]bool
	hydrateWake    chan struct{}
	clearanceWake  chan struct{}
	avatarWake     chan struct{}
}

func newWatchSyncer(s *store.Store, rSDK, sSDK *hey.Client, aMgr *auth.Manager, c *config.Config) *watchSyncer {
	return &watchSyncer{
		store:          s,
		rootSDK:        rSDK,
		scopedSDK:      sSDK,
		authMgr:        aMgr,
		cfg:            c,
		priorityQueued: make(map[int64]bool),
		hydrateWake:    make(chan struct{}, 1),
		clearanceWake:  make(chan struct{}, 1),
		avatarWake:     make(chan struct{}, 1),
	}
}

func (ws *watchSyncer) Start(parentCtx context.Context) {
	ws.ctx, ws.cancel = context.WithCancel(parentCtx)

	ws.wg.Add(2)
	go func() {
		defer ws.wg.Done()
		ws.runSyncLoop()
	}()
	go func() {
		defer ws.wg.Done()
		ws.runHydrateLoop()
	}()
}

func (ws *watchSyncer) Stop() {
	if ws.cancel != nil {
		ws.cancel()
	}
	ws.wg.Wait()
}

func (ws *watchSyncer) OnCatchUp() {
	select {
	case ws.clearanceWake <- struct{}{}:
	default:
	}
}

func (ws *watchSyncer) OnPostingUpsert(box *watchedBox, posting generated.Posting) {
	if ws == nil || ws.store == nil || box == nil {
		return
	}
	ctx := ws.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	accID := posting.AccountId
	if accID == 0 {
		if b, ok, err := ws.store.BoxByID(ctx, box.id); err == nil && ok {
			accID = b.AccountID
		}
	}
	if contacts := contactsFromPosting(posting, accID); len(contacts) > 0 {
		_ = ws.store.UpsertContacts(ctx, contacts)
	}
	rec := postingToStoreRecord(posting, box.id, box.kind, accID)
	_ = ws.store.UpsertPostings(ctx, []store.PostingRecord{rec})

	if topicID := resolvePostingTopicID(posting); topicID > 0 && posting.Kind != "bundle" {
		ws.enqueuePriorityTopic(topicID)
	}
	select {
	case ws.avatarWake <- struct{}{}:
	default:
	}
}

func (ws *watchSyncer) OnPostingDelete(postingID int64) {
	if ws == nil || ws.store == nil || postingID <= 0 {
		return
	}
	ctx := ws.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	_ = ws.store.DeletePostings(ctx, []int64{postingID})
}

func (ws *watchSyncer) OnBoxResync(box *watchedBox) {
	if ws == nil || ws.store == nil || box == nil {
		return
	}
	ctx := ws.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	var accID int64
	if b, ok, err := ws.store.BoxByID(ctx, box.id); err == nil && ok {
		accID = b.AccountID
	}
	client, err := ws.clientForAccount(ctx, accID)
	if err != nil {
		return
	}
	resp, err := readBoxPageForSync(ctx, client, generated.Box{Id: box.id, Kind: box.kind, Name: box.name}, "")
	if err != nil || resp == nil {
		return
	}
	_ = upsertBoxPageToStore(ctx, ws.store, accID, generated.Box{Id: box.id, Kind: box.kind, Name: box.name}, resp)
	ws.signalHydrate()
}

func (ws *watchSyncer) enqueuePriorityTopic(topicID int64) {
	ws.priorityMu.Lock()
	if !ws.priorityQueued[topicID] {
		ws.priorityQueued[topicID] = true
		ws.priorityQueue = append(ws.priorityQueue, topicID)
	}
	ws.priorityMu.Unlock()
	ws.signalHydrate()
}

func (ws *watchSyncer) popPriorityTopic() (int64, bool) {
	ws.priorityMu.Lock()
	defer ws.priorityMu.Unlock()
	if len(ws.priorityQueue) == 0 {
		return 0, false
	}
	tid := ws.priorityQueue[0]
	ws.priorityQueue = ws.priorityQueue[1:]
	delete(ws.priorityQueued, tid)
	return tid, true
}

func (ws *watchSyncer) signalHydrate() {
	select {
	case ws.hydrateWake <- struct{}{}:
	default:
	}
}

func (ws *watchSyncer) clientForAccount(ctx context.Context, accountID int64) (*hey.Client, error) {
	if accountID > 0 && ws.rootSDK != nil {
		return ws.rootSDK.ForAccount(ctx, accountID)
	}
	if ws.scopedSDK != nil {
		return ws.scopedSDK, nil
	}
	return ws.rootSDK, nil
}

func (ws *watchSyncer) runSyncLoop() {
	accounts := ws.initialCatchUp()
	ws.signalHydrate()

	// Run throttled history backfill while any box remains unsynced.
	ws.backfillHistory(accounts)

	// Keep clearances and avatars refreshed on catch-up/reconnect and every 60s.
	ticker := time.NewTicker(watchClearanceInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ws.ctx.Done():
			return
		case <-ws.clearanceWake:
			ws.refreshClearances(accounts)
			ws.syncAvatars()
		case <-ws.avatarWake:
			ws.syncAvatars()
		case <-ticker.C:
			ws.refreshClearances(accounts)
			ws.syncAvatars()
		}
	}
}

func (ws *watchSyncer) initialCatchUp() []int64 {
	var accounts []int64
	if ws.rootSDK != nil {
		if identity, err := ws.rootSDK.Identity().GetIdentity(ws.ctx); err == nil && identity != nil {
			_ = syncIdentityToStore(ws.ctx, ws.store, identity)
			accounts = syncTargetAccounts(identity)
		}
	}
	if len(accounts) == 0 {
		accounts = syncTargetAccounts(nil)
	}

	for _, accID := range accounts {
		if ws.ctx.Err() != nil {
			return accounts
		}
		client, err := ws.clientForAccount(ws.ctx, accID)
		if err != nil {
			continue
		}
		listed, err := client.Boxes().List(ws.ctx)
		if err != nil || listed == nil {
			continue
		}
		sorted := sortedBoxesForSync(*listed)
		boxRecords := make([]store.BoxRecord, 0, len(sorted))
		for _, b := range sorted {
			boxRecords = append(boxRecords, store.BoxRecord{
				ID:        b.Id,
				AccountID: accID,
				Kind:      b.Kind,
				Name:      b.Name,
			})
		}
		_ = ws.store.UpsertBoxes(ws.ctx, boxRecords)
		_ = ws.store.ReconcileLegacyAccounts(ws.ctx)

		for _, b := range sorted {
			if ws.ctx.Err() != nil {
				return accounts
			}
			resp, err := readBoxPageForSync(ws.ctx, client, b, "")
			if err != nil || resp == nil {
				continue
			}
			_ = upsertBoxPageToStore(ws.ctx, ws.store, accID, b, resp)

			dbBox, found, _ := ws.store.BoxByID(ws.ctx, b.Id)
			if !found || !dbBox.FullySynced {
				nextURL := resp.NextHistoryUrl
				if found && dbBox.NextHistoryURL != "" {
					nextURL = dbBox.NextHistoryURL
				}
				fully := nextURL == ""
				_ = ws.store.UpdateBoxSyncState(ws.ctx, b.Id, nextURL, resp.NextIncrementalSyncUrl, fully, time.Now().UTC().Format(time.RFC3339))
			}
		}
	}

	ws.refreshClearances(accounts)
	ws.syncAvatars()
	return accounts
}

func (ws *watchSyncer) backfillHistory(accounts []int64) {
	for _, accID := range accounts {
		if ws.ctx.Err() != nil {
			return
		}
		client, err := ws.clientForAccount(ws.ctx, accID)
		if err != nil {
			continue
		}
		boxes, err := ws.store.Boxes(ws.ctx, accID)
		if err != nil {
			continue
		}
		for _, b := range boxes {
			if ws.ctx.Err() != nil {
				return
			}
			if b.FullySynced || b.NextHistoryURL == "" {
				continue
			}
			seen := map[string]bool{"": true}
			cursor := boxPageCursor(b.NextHistoryURL)
			if cursor == "" {
				cursor = b.NextHistoryURL
			}
			seen[cursor] = true

			for cursor != "" && ws.ctx.Err() == nil {
				// Service any pending clearance/avatar wakes between backfill batches.
				select {
				case <-ws.clearanceWake:
					ws.refreshClearances(accounts)
				default:
				}

				fl, locked := trySyncLock(ws.store.Path())
				if !locked {
					if !ws.sleep(watchSyncLockWait) {
						return
					}
					continue
				}

				// Re-read box state under lock in case hey sync advanced or completed it.
				latest, ok, err := ws.store.BoxByID(ws.ctx, b.ID)
				if err == nil && ok && latest.FullySynced {
					_ = fl.Unlock()
					break
				}
				if err == nil && ok && latest.NextHistoryURL != "" {
					if c := boxPageCursor(latest.NextHistoryURL); c != "" {
						cursor = c
					}
				}

				resp, pageErr := readBoxPageForSync(ws.ctx, client, generated.Box{Id: b.ID, Kind: b.Kind, Name: b.Name}, cursor)
				if pageErr != nil {
					_ = fl.Unlock()
					break
				}
				_ = upsertBoxPageToStore(ws.ctx, ws.store, accID, generated.Box{Id: b.ID, Kind: b.Kind, Name: b.Name}, resp)
				nextURL := ""
				count := 0
				if resp != nil {
					nextURL = resp.NextHistoryUrl
					count = len(resp.Postings)
				}
				nextCursor := boxPageCursor(nextURL)
				if nextCursor == "" || count == 0 || seen[nextCursor] {
					_ = ws.store.UpdateBoxSyncState(ws.ctx, b.ID, "", b.NextIncrementalURL, true, time.Now().UTC().Format(time.RFC3339))
					_ = fl.Unlock()
					ws.signalHydrate()
					break
				}
				seen[nextCursor] = true
				_ = ws.store.UpdateBoxSyncState(ws.ctx, b.ID, nextURL, b.NextIncrementalURL, false, time.Now().UTC().Format(time.RFC3339))
				_ = fl.Unlock()

				cursor = nextCursor
				ws.signalHydrate()

				if !ws.sleep(watchBackfillDelay) {
					return
				}
			}
		}
	}
}

func (ws *watchSyncer) refreshClearances(accounts []int64) {
	for _, accID := range accounts {
		if ws.ctx.Err() != nil {
			return
		}
		client, err := ws.clientForAccount(ws.ctx, accID)
		if err != nil {
			continue
		}
		_, _ = syncClearancesForAccount(ws.ctx, ws.store, client, accID)
	}
}

func (ws *watchSyncer) syncAvatars() {
	if ws.ctx.Err() != nil || ws.authMgr == nil {
		return
	}
	baseURL := ""
	if ws.cfg != nil {
		baseURL = ws.cfg.BaseURL
	}
	_, _ = ws.store.SyncAvatars(ws.ctx, store.AvatarSyncOptions{
		BaseURL:      baseURL,
		Authenticate: ws.authMgr.AuthenticateRequest,
	})
}

func (ws *watchSyncer) runHydrateLoop() {
	failedUntil := make(map[int64]time.Time)
	for {
		if ws.ctx.Err() != nil {
			return
		}

		// Always drain priority-0 live events first.
		if tid, ok := ws.popPriorityTopic(); ok {
			if ws.hydrateOneTopic(tid) {
				delete(failedUntil, tid)
			} else {
				recordFailedHydration(failedUntil, tid, time.Now())
			}
			ws.syncAvatars()
			continue
		}

		now := time.Now()
		for tid, until := range failedUntil {
			if !now.Before(until) {
				delete(failedUntil, tid)
			}
		}

		candidates, err := ws.store.NextUnhydratedTopics(ws.ctx, 0, watchHydrateWorkers+len(failedUntil))
		if err == nil {
			var batch []int64
			for _, tid := range candidates {
				if until, cooling := failedUntil[tid]; cooling && now.Before(until) {
					continue
				}
				batch = append(batch, tid)
				if len(batch) >= watchHydrateWorkers {
					break
				}
			}
			if len(batch) > 0 {
				results := make([]bool, len(batch))
				var wg sync.WaitGroup
				for i, tid := range batch {
					if ws.ctx.Err() != nil {
						break
					}
					wg.Add(1)
					go func(idx int, topicID int64) {
						defer wg.Done()
						results[idx] = ws.hydrateOneTopic(topicID)
					}(i, tid)
				}
				wg.Wait()
				failNow := time.Now()
				for i, tid := range batch {
					if results[i] {
						delete(failedUntil, tid)
					} else {
						recordFailedHydration(failedUntil, tid, failNow)
					}
				}
				ws.syncAvatars()
				if !ws.sleep(watchBackfillDelay) {
					return
				}
				continue
			}
		}

		select {
		case <-ws.ctx.Done():
			return
		case <-ws.hydrateWake:
		case <-time.After(5 * time.Second):
		}
	}
}

func recordFailedHydration(failedUntil map[int64]time.Time, topicID int64, now time.Time) {
	if topicID <= 0 {
		return
	}
	if _, exists := failedUntil[topicID]; !exists && len(failedUntil) >= watchHydrateMaxFailedEntries {
		var oldestID int64
		var oldestAt time.Time
		first := true
		for id, until := range failedUntil {
			if !now.Before(until) {
				delete(failedUntil, id)
				continue
			}
			if first || until.Before(oldestAt) {
				oldestID = id
				oldestAt = until
				first = false
			}
		}
		if len(failedUntil) >= watchHydrateMaxFailedEntries && oldestID != 0 {
			delete(failedUntil, oldestID)
		}
	}
	failedUntil[topicID] = now.Add(watchHydrateCooldown)
}

func (ws *watchSyncer) hydrateOneTopic(topicID int64) bool {
	if ws.ctx.Err() != nil || topicID <= 0 {
		return false
	}
	var accID int64
	if p, ok, err := ws.store.PostingByTopicID(ws.ctx, topicID); err == nil && ok {
		accID = p.AccountID
	}
	client, err := ws.clientForAccount(ws.ctx, accID)
	if err != nil {
		return false
	}
	n, err := hydrateTopicToStore(ws.ctx, ws.store, client, topicID, accID)
	return err == nil && n > 0
}

func (ws *watchSyncer) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ws.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
