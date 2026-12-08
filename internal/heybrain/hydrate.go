package heybrain

import (
	"context"
	"sync"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"
)

type hydrateFlight struct {
	done          chan struct{}
	complete      bool
	n             int
	fullyHydrated bool
	err           error
}

func (e *Engine) topicSaveLock(topicID int64) *sync.Mutex {
	e.topicSaveMu.Lock()
	defer e.topicSaveMu.Unlock()
	if e.topicSaveLocks == nil {
		e.topicSaveLocks = make(map[int64]*sync.Mutex)
	}
	mu, ok := e.topicSaveLocks[topicID]
	if !ok {
		mu = &sync.Mutex{}
		e.topicSaveLocks[topicID] = mu
	}
	return mu
}

// InvalidateTopic advances topicGen[topicID] so any in-flight hydration snapshot
// for topicID is discarded rather than overwriting newer entries, and resets
// hydrated=0 in SQLite.
func (e *Engine) InvalidateTopic(ctx context.Context, topicID int64, newSubject string) error {
	if topicID <= 0 {
		return nil
	}
	saveMu := e.topicSaveLock(topicID)
	saveMu.Lock()

	e.hydrateMu.Lock()
	e.topicGen[topicID]++
	e.hydrateMu.Unlock()

	err := e.store.InvalidateTopic(ctx, topicID, newSubject)
	saveMu.Unlock()

	if err == nil {
		e.scheduleNotify(ChangeEvent{Kind: "invalidate", TopicID: topicID}, true)
	}
	return err
}

// HydrateTopic performs single-flight read-only topic hydration fenced by topicGen
// and identityEpoch. When complete is false (e.g. Screener previews), entries are
// saved with complete=false so hydrated remains 0 until a full thread open warms mail.db.
func (e *Engine) HydrateTopic(ctx context.Context, topicID int64, complete bool) (int, error) {
	n, _, err := e.hydrateTopicWithClient(ctx, e.sdk(), topicID, 0, complete)
	return n, err
}

func (e *Engine) hydrateTopicWithClient(ctx context.Context, client *hey.Client, topicID, fallbackAccountID int64, complete bool) (int, bool, error) {
	if topicID <= 0 || client == nil {
		return 0, false, nil
	}

	for {
		e.hydrateMu.Lock()
		if existing, ok := e.hydrateInflight[topicID]; ok {
			e.hydrateMu.Unlock()
			select {
			case <-existing.done:
			case <-ctx.Done():
				return 0, false, ctx.Err()
			}
			// If we needed a complete hydration and the joined flight was partial, loop to run a full one.
			if complete && !existing.complete && existing.err == nil {
				continue
			}
			return existing.n, existing.fullyHydrated, existing.err
		}

		startEpoch := e.identityEpoch
		startGen := e.topicGen[topicID]
		flight := &hydrateFlight{
			done:     make(chan struct{}),
			complete: complete,
		}
		e.hydrateInflight[topicID] = flight
		e.hydrateMu.Unlock()

		n, fullyHydrated, err := e.runHydrateFlight(ctx, client, topicID, fallbackAccountID, complete, startEpoch, startGen)
		flight.n = n
		flight.fullyHydrated = fullyHydrated
		flight.err = err

		e.hydrateMu.Lock()
		delete(e.hydrateInflight, topicID)
		e.hydrateMu.Unlock()
		close(flight.done)

		if n > 0 {
			e.scheduleNotify(ChangeEvent{Kind: "hydrate", TopicID: topicID}, false)
		}
		return n, fullyHydrated, err
	}
}

func (e *Engine) runHydrateFlight(ctx context.Context, client *hey.Client, topicID, fallbackAccountID int64, allowComplete bool, startEpoch, startGen uint64) (int, bool, error) {
	if e.store != nil && e.syncer != nil {
		uid, uErr := e.store.GetMeta(ctx, "user_id")
		if uErr != nil {
			return 0, false, uErr
		}
		if uid == "" {
			if _, bErr := e.syncer.VerifyAndBind(ctx); bErr != nil {
				return 0, false, bErr
			}
		}
	}

	var beforeOK, beforeHydrated bool
	var beforeActiveAt string
	var beforeEntryCount int
	if e.store != nil {
		if p, ok, pErr := e.store.PostingByTopicID(ctx, topicID); pErr == nil && ok {
			beforeOK = true
			beforeHydrated = p.Hydrated
			beforeActiveAt = p.ActiveAt
			beforeEntryCount = p.EntryCount
		}
	}

	records, threadComplete, err := FetchTopicEntries(ctx, e.store, e.sdk(), client, topicID, fallbackAccountID)
	if err != nil || len(records) == 0 {
		return 0, false, err
	}

	if e.beforeSaveCommitHook != nil {
		e.beforeSaveCommitHook()
	}

	e.identityResetMu.RLock()
	defer e.identityResetMu.RUnlock()

	saveMu := e.topicSaveLock(topicID)
	saveMu.Lock()
	defer saveMu.Unlock()

	e.hydrateMu.Lock()
	stale := e.identityEpoch != startEpoch || e.topicGen[topicID] != startGen
	e.hydrateMu.Unlock()
	if stale {
		return 0, false, nil
	}
	if beforeOK && e.store != nil {
		if cur, curOK, cErr := e.store.PostingByTopicID(ctx, topicID); cErr == nil && curOK {
			if cur.ActiveAt > beforeActiveAt || cur.EntryCount > beforeEntryCount || (beforeHydrated && !cur.Hydrated) {
				return 0, false, nil
			}
		}
	}

	fullyHydrated := allowComplete && threadComplete
	if err := e.store.SaveTopicEntries(ctx, topicID, records, fullyHydrated); err != nil {
		return 0, false, err
	}
	return len(records), fullyHydrated, nil
}
