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
	watchClearanceInterval = 60 * time.Second
	watchAvatarInterval    = 10 * time.Second
	watchBackfillDelay     = 100 * time.Millisecond
	watchSyncLockWait      = 2 * time.Second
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

func (ws *watchSyncer) runMaintenanceLoop() {
	fastRes, _ := ws.engine.runFastSync(ws.ctx, fastSyncOptions{SkipIdentityVerify: true})
	fastMode := fastRes.UsedFastSync
	if !fastMode {
		_, _ = ws.engine.discoverAndRefreshBoxes(ws.ctx, ws.accounts, false)
		_, _ = ws.engine.refreshClearances(ws.ctx, ws.accounts)
	}
	_, _ = ws.engine.syncAvatars(ws.ctx)
	lastAvatarSync := time.Now()

	skipTopics := make(map[int64]bool)
	ticker := time.NewTicker(watchClearanceInterval)
	defer ticker.Stop()

	for {
		if ws.ctx.Err() != nil {
			return
		}

		didWork := false
		lockBusy := false
		stepWorked := false

		if fastMode {
			if ws.needClearance.Swap(false) {
				_, _ = ws.engine.runFastIncremental(ws.ctx)
				ws.needAvatars.Store(true)
				didWork = true
			}
			if hydrated, _ := ws.engine.hydrateUnhydratedFast(ws.ctx); hydrated > 0 {
				ws.needAvatars.Store(true)
				stepWorked = true
				didWork = true
			}
		} else {
			if ws.needClearance.Swap(false) {
				_, _ = ws.engine.refreshClearances(ws.ctx, ws.accounts)
				didWork = true
			}

			stepWorked, lockBusy, _, _ = ws.engine.step(ws.ctx, ws.accounts, skipTopics)
			if stepWorked {
				ws.needAvatars.Store(true)
				didWork = true
			}
		}
		if ws.needAvatars.Load() && (!stepWorked || time.Since(lastAvatarSync) >= watchAvatarInterval) {
			ws.needAvatars.Store(false)
			_, _ = ws.engine.syncAvatars(ws.ctx)
			lastAvatarSync = time.Now()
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
			clear(skipTopics)
			ws.needClearance.Store(true)
			ws.needAvatars.Store(true)
		}
	}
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
