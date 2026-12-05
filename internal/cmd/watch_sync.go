package cmd

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/store"
)

const (
	watchClearanceInterval       = 60 * time.Second
	watchBackfillDelay           = 100 * time.Millisecond
	watchSyncLockWait            = 2 * time.Second
	watchHydrateBatchSize        = 3
	watchHydrateCooldown         = 60 * time.Second
	watchHydrateMaxFailedEntries = 1024
)

type watchSyncer struct {
	engine *syncEngine

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	accounts      []int64
	wake          chan struct{}
	needClearance atomic.Bool
	needAvatars   atomic.Bool
}

func newWatchSyncer(s *store.Store, rSDK, sSDK *hey.Client, aMgr *auth.Manager, c *config.Config) *watchSyncer {
	return &watchSyncer{
		engine: newSyncEngine(s, rSDK, sSDK, aMgr, c),
		wake:   make(chan struct{}, 1),
	}
}

// Init verifies identity and binds mail.db before any sync writes happen.
func (ws *watchSyncer) Init(ctx context.Context) error {
	accounts, err := ws.engine.verifyAndBind(ctx)
	if err != nil {
		return err
	}
	ws.accounts = accounts
	return nil
}

func (ws *watchSyncer) Start(parentCtx context.Context) {
	ws.ctx, ws.cancel = context.WithCancel(parentCtx)
	ws.wg.Add(1)
	go func() {
		defer ws.wg.Done()
		ws.runMaintenanceLoop()
	}()
}

func (ws *watchSyncer) Stop() {
	if ws.cancel != nil {
		ws.cancel()
	}
	ws.wg.Wait()
}

func (ws *watchSyncer) signalWake() {
	select {
	case ws.wake <- struct{}{}:
	default:
	}
}

func (ws *watchSyncer) OnCatchUp() {
	ws.needClearance.Store(true)
	ws.needAvatars.Store(true)
	ws.signalWake()
}

func (ws *watchSyncer) ApplyFeedChanges(ctx context.Context, box *watchedBox, batchStartSince string, changes *hey.PostingChanges) error {
	if ws == nil || ws.engine == nil || box == nil || changes == nil {
		return nil
	}
	if err := ws.engine.applyWatchFeed(ctx, box, batchStartSince, changes); err != nil {
		return err
	}
	if len(changes.Added) > 0 || len(changes.Updated) > 0 {
		ws.needAvatars.Store(true)
		ws.signalWake()
	}
	return nil
}

func (ws *watchSyncer) OnBoxResync(ctx context.Context, box *watchedBox) error {
	if ws == nil || ws.engine == nil || box == nil {
		return nil
	}
	if err := ws.engine.resyncWatchedBox(ctx, box); err != nil {
		return err
	}
	ws.needAvatars.Store(true)
	ws.signalWake()
	return nil
}

// runMaintenanceLoop is the single background worker for `hey watch --sync`.
// It catches up offline box changes, drains resumable history pages under
// sync.lock, hydrates small batches from SQLite (which already orders newest
// imbox topics first), and refreshes clearances and avatars.
func (ws *watchSyncer) runMaintenanceLoop() {
	accounts := ws.accounts
	if len(accounts) == 0 {
		accs, err := ws.engine.verifyAndBind(ws.ctx)
		if err != nil {
			return
		}
		accounts = accs
	}

	_, _, _ = ws.engine.discoverAndRefreshBoxes(ws.ctx, accounts, "", false)
	_, _ = ws.engine.refreshClearances(ws.ctx, accounts)
	_, _ = ws.engine.syncAvatars(ws.ctx)

	failedUntil := make(map[int64]time.Time)
	seenCursors := make(map[int64]map[string]bool)
	ticker := time.NewTicker(watchClearanceInterval)
	defer ticker.Stop()

	for {
		if ws.ctx.Err() != nil {
			return
		}

		didWork := false

		// 1. Service requested clearance refresh.
		if ws.needClearance.Swap(false) {
			_, _ = ws.engine.refreshClearances(ws.ctx, accounts)
			didWork = true
		}

		// 2. Hydrate a small batch from SQLite (newest imbox topics sort first).
		hydrated := ws.hydrateSmallBatch(failedUntil)
		if hydrated > 0 {
			ws.needAvatars.Store(true)
			didWork = true
		}

		// 3. Advance one resumable history step for the next unsynced box.
		histProgressed, lockBusy := ws.stepNextHistoryPage(accounts, seenCursors)
		if histProgressed {
			ws.needAvatars.Store(true)
			didWork = true
		}

		// 4. Sync pending avatars when woken or after new rows landed.
		if ws.needAvatars.Swap(false) {
			_, _ = ws.engine.syncAvatars(ws.ctx)
		}

		if didWork {
			if !ws.sleep(watchBackfillDelay) {
				return
			}
			continue
		}
		if lockBusy {
			if !ws.sleep(watchSyncLockWait) {
				return
			}
			continue
		}

		select {
		case <-ws.ctx.Done():
			return
		case <-ws.wake:
		case <-ticker.C:
			ws.needClearance.Store(true)
			ws.needAvatars.Store(true)
		}
	}
}

func (ws *watchSyncer) stepNextHistoryPage(accounts []int64, seenCursors map[int64]map[string]bool) (progressed, lockBusy bool) {
	for _, accID := range accounts {
		if ws.ctx.Err() != nil {
			return false, false
		}
		boxes, err := ws.engine.store.Boxes(ws.ctx, accID)
		if err != nil {
			continue
		}
		for _, b := range boxes {
			if b.FullySynced || b.NextHistoryURL == "" {
				continue
			}
			client, cErr := ws.engine.clientForAccount(ws.ctx, accID)
			if cErr != nil {
				continue
			}
			seen := seenCursors[b.ID]
			if seen == nil {
				seen = map[string]bool{"": true}
				seenCursors[b.ID] = seen
			}
			done, locked, pages, stepErr := ws.engine.stepBoxHistory(ws.ctx, client, b.ID, seen)
			if !locked {
				return false, true
			}
			if done || stepErr != nil {
				delete(seenCursors, b.ID)
			}
			return pages > 0, false
		}
	}
	return false, false
}

func (ws *watchSyncer) hydrateSmallBatch(failedUntil map[int64]time.Time) int {
	now := time.Now()
	for tid, until := range failedUntil {
		if !now.Before(until) {
			delete(failedUntil, tid)
		}
	}
	candidates, err := ws.engine.store.NextUnhydratedTopics(ws.ctx, 0, watchHydrateBatchSize+len(failedUntil))
	if err != nil || len(candidates) == 0 {
		return 0
	}
	hydrated := 0
	attempted := 0
	for _, tid := range candidates {
		if ws.ctx.Err() != nil || attempted >= watchHydrateBatchSize {
			break
		}
		if until, cooling := failedUntil[tid]; cooling && now.Before(until) {
			continue
		}
		attempted++
		n, hErr := ws.engine.hydrateOneTopic(ws.ctx, tid, 0)
		if hErr == nil && n > 0 {
			delete(failedUntil, tid)
			hydrated++
		} else {
			recordFailedHydration(failedUntil, tid, time.Now())
		}
	}
	return hydrated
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
