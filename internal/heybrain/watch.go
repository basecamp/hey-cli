package heybrain

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	actioncable "github.com/basecamp/actioncable-client/go/v2"
	"github.com/basecamp/hey-sdk/go/pkg/generated"
	"github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/cable"
	"github.com/basecamp/hey-cli/internal/store"
)

const (
	watchClearanceInterval = 60 * time.Second
	watchAvatarInterval    = 10 * time.Second
	watchBackfillDelay     = 100 * time.Millisecond
	watchSyncLockWait      = 2 * time.Second
	watchChangesChannel    = "Postings::ChangesChannel"
	firstWatchRetry        = 2 * time.Second
	longestWatchRetry      = 2 * time.Minute
)

// WatchSyncer coordinates background history backfill, clearance refreshes,
// avatar downloads, and Action Cable incremental deltas.
type WatchSyncer struct {
	Engine        *Syncer
	OnCatchUpHook func()

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	accounts      []int64
	wake          chan struct{}
	needClearance atomic.Bool
	needAvatars   atomic.Bool
}

// NewWatchSyncer creates a WatchSyncer around s.
func NewWatchSyncer(s *Syncer) *WatchSyncer {
	return &WatchSyncer{
		Engine: s,
		wake:   make(chan struct{}, 1),
	}
}

// Init verifies identity and binds mail.db before any sync writes happen.
func (ws *WatchSyncer) Init(ctx context.Context) error {
	accounts, err := ws.Engine.VerifyAndBind(ctx)
	if err != nil {
		return err
	}
	ws.accounts = accounts
	return nil
}

// Start launches the background maintenance loop.
func (ws *WatchSyncer) Start(parentCtx context.Context) {
	ws.ctx, ws.cancel = context.WithCancel(parentCtx)
	ws.wg.Add(1)
	go func() {
		defer ws.wg.Done()
		ws.runMaintenanceLoop()
	}()
}

// Stop cancels and waits for the maintenance loop to exit.
func (ws *WatchSyncer) Stop() {
	if ws.cancel != nil {
		ws.cancel()
	}
	ws.wg.Wait()
}

// SignalWake wakes the maintenance loop immediately.
func (ws *WatchSyncer) SignalWake() {
	select {
	case ws.wake <- struct{}{}:
	default:
	}
}

// OnCatchUp schedules clearance and avatar checks after Action Cable catch-up.
func (ws *WatchSyncer) OnCatchUp() {
	ws.needClearance.Store(true)
	ws.needAvatars.Store(true)
	ws.SignalWake()
	if ws.OnCatchUpHook != nil {
		ws.OnCatchUpHook()
	}
}

// ApplyFeedChanges commits a watch feed delta and wakes avatar sync if needed.
func (ws *WatchSyncer) ApplyFeedChanges(ctx context.Context, box *WatchedBox, batchStartSince string, changes *hey.PostingChanges) error {
	return ws.applyFeedChanges(ctx, box, batchStartSince, changes, false)
}

func (ws *WatchSyncer) applyFeedChangesStrict(ctx context.Context, box *WatchedBox, batchStartSince string, changes *hey.PostingChanges) error {
	return ws.applyFeedChanges(ctx, box, batchStartSince, changes, true)
}

func (ws *WatchSyncer) applyFeedChanges(ctx context.Context, box *WatchedBox, batchStartSince string, changes *hey.PostingChanges, strictCheckpoint bool) error {
	if ws == nil || ws.Engine == nil || box == nil || changes == nil {
		return nil
	}
	var err error
	if strictCheckpoint {
		err = ws.Engine.ApplyWatchFeedStrict(ctx, box, batchStartSince, changes)
	} else {
		err = ws.Engine.ApplyWatchFeed(ctx, box, batchStartSince, changes)
	}
	if err != nil {
		return err
	}
	if len(changes.Added) > 0 || len(changes.Updated) > 0 {
		ws.needAvatars.Store(true)
		ws.SignalWake()
	}
	return nil
}

// OnBoxResync resets and resyncs a box after a 409 skip-ahead.
func (ws *WatchSyncer) OnBoxResync(ctx context.Context, box *WatchedBox) error {
	if ws == nil || ws.Engine == nil || box == nil {
		return nil
	}
	if err := ws.Engine.ResyncWatchedBox(ctx, box); err != nil {
		return err
	}
	ws.needAvatars.Store(true)
	ws.SignalWake()
	return nil
}

func (ws *WatchSyncer) runMaintenanceLoop() {
	fastRes, _ := ws.Engine.RunFastSync(ws.ctx, FastSyncOptions{SkipIdentityVerify: true})
	fastMode := fastRes.UsedFastSync
	if !fastMode {
		_, _ = ws.Engine.DiscoverAndRefreshBoxes(ws.ctx, ws.accounts, false)
		_, _ = ws.Engine.RefreshClearances(ws.ctx, ws.accounts)
		ws.Engine.SyncSentBestEffort(ws.ctx, false)
	}
	_, _ = ws.Engine.SyncAvatars(ws.ctx)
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
				_, _ = ws.Engine.RunFastIncremental(ws.ctx)
				ws.needAvatars.Store(true)
				didWork = true
			}
			if hydrated, _ := ws.Engine.HydrateUnhydratedFast(ws.ctx); hydrated > 0 {
				ws.needAvatars.Store(true)
				stepWorked = true
				didWork = true
			}
		} else {
			if ws.needClearance.Swap(false) {
				_, _ = ws.Engine.RefreshClearances(ws.ctx, ws.accounts)
				ws.Engine.SyncSentBestEffort(ws.ctx, false)
				didWork = true
			}

			// Hydrate New For You / Bubbled Up / top recent Imbox threads ahead of
			// walking multi-year box history so opening or stepping through recent
			// mail never waits for ancient history pages to finish.
			if prioWorked, _, _ := ws.Engine.HydratePriorityImboxBatch(ws.ctx, ws.accounts, skipTopics); prioWorked {
				ws.needAvatars.Store(true)
				stepWorked = true
				didWork = true
			} else {
				stepWorked, lockBusy, _, _ = ws.Engine.Step(ws.ctx, ws.accounts, skipTopics)
				if stepWorked {
					ws.needAvatars.Store(true)
					didWork = true
				}
			}
		}
		if ws.needAvatars.Load() && (!stepWorked || time.Since(lastAvatarSync) >= watchAvatarInterval) {
			ws.needAvatars.Store(false)
			_, _ = ws.Engine.SyncAvatars(ws.ctx)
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

func (ws *WatchSyncer) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ws.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

type watchHandle struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// StartWatch starts the Action Cable Postings::ChangesChannel watcher and
// background WatchSyncer loop. Calling StartWatch while already running is a no-op.
func (e *Engine) StartWatch() error {
	e.watchMu.Lock()
	if e.activeWatch != nil {
		select {
		case <-e.activeWatch.done:
			e.activeWatch = nil
		default:
			e.watchMu.Unlock()
			return nil
		}
	}
	watchCtx, cancel := context.WithCancel(e.rootCtx)
	ws := NewWatchSyncer(e.syncer)
	ws.OnCatchUpHook = e.ScheduleOutboxFlush
	h := &watchHandle{
		cancel: cancel,
		done:   make(chan struct{}),
	}
	e.activeWatch = h
	e.watchMu.Unlock()

	go func() {
		defer func() {
			ws.Stop()
			close(h.done)
			e.watchMu.Lock()
			if e.activeWatch == h {
				e.activeWatch = nil
			}
			e.watchMu.Unlock()
		}()
		e.runWatchLoop(watchCtx, ws)
	}()
	return nil
}

// StopWatch stops the active Action Cable watcher and waits only for that watcher to exit.
func (e *Engine) StopWatch() error {
	e.watchMu.Lock()
	h := e.activeWatch
	e.activeWatch = nil
	e.watchMu.Unlock()

	if h != nil {
		h.cancel()
		<-h.done
	}
	return nil
}

func (e *Engine) runWatchLoop(ctx context.Context, ws *WatchSyncer) {
	backoff := firstWatchRetry
	for {
		if ctx.Err() != nil {
			return
		}
		if err := ws.Init(ctx); err != nil {
			if ctx.Err() != nil || isPermanentWatchError(err) {
				return
			}
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, longestWatchRetry)
			continue
		}

		ws.Start(ctx)
		err := e.runWatchSession(ctx, ws)
		ws.Stop()

		if ctx.Err() != nil || isPermanentWatchError(err) {
			return
		}
		if !sleepCtx(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, longestWatchRetry)
	}
}

func (e *Engine) runWatchSession(ctx context.Context, ws *WatchSyncer) error {
	boxes, err := e.discoverWatchedBoxes(ctx)
	if err != nil {
		return err
	}

	client, err := cable.Dial(ctx, e.cfg.BaseURL, e.authMgr)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	reconnectCh := make(chan struct{}, 1)
	sub, err := client.Subscribe(ctx, actioncable.Identifier{Channel: watchChangesChannel},
		actioncable.OnConnected(func(reconnected bool) {
			if reconnected {
				select {
				case reconnectCh <- struct{}{}:
				default:
				}
			}
		}),
	)
	if err != nil {
		return err
	}

	unread := make(map[int64]bool)
	needsBoxDiscovery := false
	var retryTimer *time.Timer
	var retryC <-chan time.Time
	retryBackoff := firstWatchRetry

	stopRetryTimer := func() {
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer = nil
			retryC = nil
		}
	}
	defer stopRetryTimer()

	scheduleRetry := func() {
		if len(unread) == 0 && !needsBoxDiscovery {
			stopRetryTimer()
			retryBackoff = firstWatchRetry
			return
		}
		if retryTimer == nil {
			retryTimer = time.NewTimer(retryBackoff)
			retryC = retryTimer.C
		}
	}

	refreshBoxes := func() error {
		added, rErr := e.refreshWatchedBoxes(ctx, boxes)
		if rErr != nil {
			if ctx.Err() != nil || isPermanentWatchError(rErr) {
				return rErr
			}
			needsBoxDiscovery = true
			scheduleRetry()
			return rErr
		}
		needsBoxDiscovery = false
		if added && ws != nil {
			ws.SignalWake()
		}
		return nil
	}

	readBoxSet := func(ids []int64) error {
		hasUnknown := false
		for _, id := range ids {
			if _, ok := boxes[id]; !ok {
				hasUnknown = true
				break
			}
		}
		if hasUnknown {
			if rErr := refreshBoxes(); rErr != nil && (ctx.Err() != nil || isPermanentWatchError(rErr)) {
				return rErr
			}
		}
		for _, id := range ids {
			box, ok := boxes[id]
			if !ok {
				if !needsBoxDiscovery {
					delete(unread, id)
				}
				continue
			}
			if err := e.readWatchedBox(ctx, ws, box); err != nil {
				if ctx.Err() != nil || isPermanentWatchError(err) {
					return err
				}
				unread[id] = true
				continue
			}
			delete(unread, id)
		}
		if len(unread) == 0 && !needsBoxDiscovery {
			stopRetryTimer()
			retryBackoff = firstWatchRetry
			ws.OnCatchUp()
		} else {
			scheduleRetry()
		}
		return nil
	}

	handleDoorbell := func(boxID int64) error {
		return dispatchBoxDoorbell(unread, boxID, scheduleRetry, func() error {
			box, ok := boxes[boxID]
			if !ok {
				if rErr := refreshBoxes(); rErr != nil {
					if ctx.Err() != nil || isPermanentWatchError(rErr) {
						return rErr
					}
					unread[boxID] = true
					scheduleRetry()
					return nil
				}
				box, ok = boxes[boxID]
			}
			if ok {
				if err := e.readWatchedBox(ctx, ws, box); err != nil {
					if ctx.Err() != nil || isPermanentWatchError(err) {
						return err
					}
					unread[boxID] = true
					scheduleRetry()
				} else {
					delete(unread, boxID)
					if len(unread) == 0 && !needsBoxDiscovery {
						stopRetryTimer()
						retryBackoff = firstWatchRetry
					}
				}
			}
			return nil
		})
	}

	readEveryBox := func() error {
		return readBoxSet(slices.Sorted(maps.Keys(boxes)))
	}

	if err := readEveryBox(); err != nil {
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-reconnectCh:
			if rErr := refreshBoxes(); rErr != nil && (ctx.Err() != nil || isPermanentWatchError(rErr)) {
				return rErr
			}
			if err := readEveryBox(); err != nil {
				return err
			}
		case <-retryC:
			retryTimer = nil
			retryC = nil
			retryBackoff = min(retryBackoff*2, longestWatchRetry)
			if needsBoxDiscovery {
				knownBefore := maps.Clone(boxes)
				if rErr := refreshBoxes(); rErr != nil && (ctx.Err() != nil || isPermanentWatchError(rErr)) {
					return rErr
				}
				if !needsBoxDiscovery {
					for id := range boxes {
						if _, existed := knownBefore[id]; !existed {
							unread[id] = true
						}
					}
				}
			}
			if err := readBoxSet(slices.Sorted(maps.Keys(unread))); err != nil {
				return err
			}
		case msg, open := <-sub.Messages():
			if !open {
				if subErr := sub.Err(); subErr != nil {
					return subErr
				}
				return errors.New("action cable subscription closed")
			}
			var notif struct {
				BoxID int64 `json:"box_id"`
			}
			if err := msg.Unmarshal(&notif); err != nil {
				continue
			}
			if err := handleDoorbell(notif.BoxID); err != nil {
				return err
			}
		}
	}
}

func dispatchBoxDoorbell(unread map[int64]bool, boxID int64, scheduleRetry func(), onReady func() error) error {
	if boxID <= 0 {
		return nil
	}
	if unread[boxID] {
		if scheduleRetry != nil {
			scheduleRetry()
		}
		return nil
	}
	return onReady()
}

func (e *Engine) refreshWatchedBoxes(ctx context.Context, boxes map[int64]*WatchedBox) (bool, error) {
	discovered, err := e.discoverWatchedBoxes(ctx)
	if err != nil {
		return false, err
	}
	added := false
	for id := range boxes {
		if _, ok := discovered[id]; !ok {
			delete(boxes, id)
		}
	}
	for id, dbBox := range discovered {
		if existing, ok := boxes[id]; ok {
			if existing.AccountID == 0 {
				existing.AccountID = dbBox.AccountID
			}
			if existing.Cursor.Since == "" {
				existing.Cursor = dbBox.Cursor
			}
			existing.Name = dbBox.Name
			existing.Kind = dbBox.Kind
			continue
		}
		boxes[id] = dbBox
		added = true
	}
	return added, nil
}

func (e *Engine) discoverWatchedBoxes(ctx context.Context) (map[int64]*WatchedBox, error) {
	type boxWithAccount struct {
		box    generated.Box
		accID  int64
		client *hey.Client
		// walked is set when listBoxWalks chose accID, 0 included: a shared box stays
		// unscoped rather than taking the account an older sync left on its row.
		walked bool
	}
	sdk := e.sdk()
	if sdk == nil {
		return nil, errors.New("SDK client is not initialized")
	}
	var discovered []boxWithAccount
	if identity, idErr := sdk.Identity().GetIdentity(ctx); idErr == nil && identity != nil {
		// A box every account shares is watched once, unscoped, so its changes cover
		// all of them; keyed by box id, a per-account watch kept only the last one's.
		walks, wErr := e.syncer.listBoxWalks(ctx, StoreAccounts(identity))
		if wErr != nil {
			return nil, wErr
		}
		for _, w := range walks {
			client, cErr := e.syncer.boxClient(ctx, w.accountID)
			if cErr != nil {
				return nil, cErr
			}
			discovered = append(discovered, boxWithAccount{box: w.box, accID: w.accountID, client: client, walked: true})
		}
	} else {
		listed, err := sdk.Boxes().List(ctx)
		if err != nil {
			return nil, apierr.FromSDK(err)
		}
		if listed != nil {
			for _, b := range *listed {
				discovered = append(discovered, boxWithAccount{box: b, client: sdk})
			}
		}
	}

	out := make(map[int64]*WatchedBox)
	if len(discovered) == 0 {
		return out, nil
	}
	dbBoxes, _ := e.store.Boxes(ctx, 0)
	byID := make(map[int64]store.BoxRecord, len(dbBoxes))
	for _, b := range dbBoxes {
		byID[b.ID] = b
	}

	var newStubs []store.BoxRecord
	for _, item := range discovered {
		b := item.box
		if _, ok := byID[b.Id]; !ok {
			newStubs = append(newStubs, store.BoxRecord{
				ID:        b.Id,
				AccountID: item.accID,
				Kind:      b.Kind,
				Name:      b.Name,
			})
		}
	}
	if len(newStubs) > 0 && e.store != nil {
		if upErr := WithSyncLock(ctx, e.store.Path(), func() error {
			return e.store.UpsertBoxes(ctx, newStubs)
		}); upErr != nil {
			return nil, upErr
		}
	}

	for _, item := range discovered {
		b := item.box
		if b.PostingChangesUrl == "" {
			continue
		}
		cur, err := hey.PostingChangesCursorFrom(b.PostingChangesUrl)
		if err != nil || cur.Since == "" {
			continue
		}
		accID := item.accID
		db, ok := byID[b.Id]
		if ok && accID == 0 && !item.walked {
			accID = db.AccountID
		}
		headSynced := ok && (db.FullySynced || db.NextHistoryURL != "")
		if !headSynced && e.syncer != nil {
			if err := e.syncer.RefreshBoxHeadOrFeed(ctx, item.client, accID, b, false); err != nil {
				return nil, err
			}
			if refreshed, found, bErr := e.store.BoxByID(ctx, b.Id); bErr == nil && found {
				db = refreshed
				ok = true
			}
			if !ok || (!db.FullySynced && db.NextHistoryURL == "") {
				return nil, fmt.Errorf("box %d head page not yet initialized", b.Id)
			}
		}
		if ok && db.FeedSince != "" {
			cur.Since = db.FeedSince
			if db.FeedVersion != "" {
				cur.Version = db.FeedVersion
			}
		}
		out[b.Id] = &WatchedBox{ID: b.Id, AccountID: accID, Kind: b.Kind, Name: b.Name, Cursor: cur}
	}
	return out, nil
}

func (e *Engine) readWatchedBox(ctx context.Context, ws *WatchSyncer, box *WatchedBox) error {
	// discoverWatchedBoxes settled the account: 0 is a box every account shares,
	// read unscoped so its changes cover all of them.
	accID := box.AccountID
	client, err := e.syncer.boxClient(ctx, accID)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		changes, err := client.Postings().AllChanges(ctx, box.ID, box.Cursor)
		if err != nil {
			return err
		}
		if changes == nil {
			return nil
		}
		if changes.FullSyncRequired {
			uncached := *e.sdkCfg
			uncached.CacheEnabled = false
			uncached.CacheDir = ""
			uncachedRoot := hey.NewClient(&uncached, nil, e.sdkOpts...)
			uncachedScoped := uncachedRoot
			if accID > 0 {
				sc, sErr := uncachedRoot.ForAccount(ctx, accID)
				if sErr != nil {
					return apierr.FromSDK(sErr)
				}
				uncachedScoped = sc
			}
			listed, lErr := uncachedScoped.Boxes().List(ctx)
			if lErr != nil {
				return apierr.FromSDK(lErr)
			}
			var nextVersion string
			if listed != nil {
				for _, b := range *listed {
					if b.Id == box.ID && b.PostingChangesUrl != "" {
						if c, cErr := hey.PostingChangesCursorFrom(b.PostingChangesUrl); cErr == nil {
							nextVersion = c.Version
						}
						break
					}
				}
			}
			// Recover expired watch cursor using server clock (Date header) + uncached box version,
			// staging on a copy so box.Cursor stays at the old cursor if clock read or rebuild fails.
			recoveredSince, cErr := serverClockCutoff(ctx, uncachedScoped)
			if cErr != nil {
				return cErr
			}
			stagedBox := *box
			stagedBox.AccountID = accID
			stagedBox.Cursor.Since = recoveredSince
			if nextVersion != "" {
				stagedBox.Cursor.Version = nextVersion
			}
			if err := ws.OnBoxResync(ctx, &stagedBox); err != nil {
				return err
			}
			box.Cursor = stagedBox.Cursor
			if dbBox, ok, bErr := e.store.BoxByID(ctx, box.ID); bErr == nil && ok && dbBox.FeedSince != "" {
				box.Cursor = hey.PostingChangesCursor{Since: dbBox.FeedSince, Version: dbBox.FeedVersion}
			}
			// Immediately verify and catch up from the committed checkpoint so recovery
			// never depends on a later broadcast arriving.
			if box.Cursor.Since != "" {
				followUp, fErr := client.Postings().AllChanges(ctx, box.ID, box.Cursor)
				if fErr != nil {
					return fErr
				}
				if followUp != nil {
					if followUp.FullSyncRequired {
						return errors.New("posting feed still requires resync after box rebuild")
					}
					startSince := box.Cursor.Since
					aErr := ws.applyFeedChangesStrict(ctx, box, startSince, followUp)
					if errors.Is(aErr, errStaleWatchBatch) {
						continue
					}
					if aErr != nil {
						return aErr
					}
					if followUp.NextCursor != nil && followUp.NextCursor.Since != "" {
						box.Cursor = *followUp.NextCursor
					}
				}
			}
			return nil
		}
		startSince := box.Cursor.Since
		if err := ws.applyFeedChangesStrict(ctx, box, startSince, changes); err != nil {
			if errors.Is(err, errStaleWatchBatch) {
				continue
			}
			return err
		}
		if changes.NextCursor != nil && changes.NextCursor.Since != "" {
			box.Cursor = *changes.NextCursor
		}
		return nil
	}
	return errors.New("watch batch superseded by concurrent checkpoint")
}

func serverClockCutoff(ctx context.Context, client *hey.Client) (string, error) {
	if client == nil {
		return "", errors.New("SDK client is not initialized")
	}
	resp, err := client.Get(ctx, "/identity.json?clock="+strconv.FormatInt(time.Now().UnixNano(), 10))
	if err != nil {
		return "", apierr.FromSDK(err)
	}
	if resp == nil || resp.FromCache {
		return "", apierr.ErrAPI(0, "could not read HEY server clock")
	}
	answered, pErr := http.ParseTime(resp.Headers.Get("Date"))
	if pErr != nil {
		return "", apierr.ErrAPI(0, "HEY answer missing Date header")
	}
	return answered.Truncate(time.Millisecond).Add(-time.Millisecond).UTC().Format("2006-01-02T15:04:05.000Z"), nil
}

func isPermanentWatchError(err error) bool {
	if err == nil {
		return false
	}
	var ae *apierr.Error
	if errors.As(err, &ae) && ae.Code == apierr.CodeAuth {
		return true
	}
	var dc *actioncable.DisconnectError
	if errors.As(err, &dc) && dc.Reason == actioncable.ReasonUnauthorized {
		return true
	}
	return errors.Is(err, actioncable.ErrRejected) || errors.Is(err, store.ErrIdentityMismatch)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
