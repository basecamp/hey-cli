package cmd

import (
	"context"
	"strconv"
	"time"

	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/heybrain"
	"github.com/basecamp/hey-cli/internal/store"
)

const writeThroughLockWait = 200 * time.Millisecond

func openLocalStoreForWrite(ctx context.Context) (*store.Store, bool) {
	if appEndpoint() || cfg == nil || !store.Exists(config.DBPath()) {
		return nil, false
	}
	s, err := store.Open(ctx, store.Options{})
	if err != nil {
		return nil, false
	}
	dbBase, bErr := s.GetMeta(ctx, "base_url")
	dbUser, uErr := s.GetMeta(ctx, "user_id")
	if bErr != nil || uErr != nil || dbUser == "" || normalizedBaseURL(dbBase) != normalizedBaseURL(cfg.BaseURL) {
		_ = s.Close()
		return nil, false
	}
	return s, true
}

func normalizedBaseURL(raw string) string {
	return heybrain.NormalizedBaseURL(raw)
}

func withSyncLock(ctx context.Context, dbPath string, fn func() error) error {
	return heybrain.WithSyncLock(ctx, dbPath, fn)
}

// writeThroughStore runs fn against the local store under sync.lock with a
// brief wait, skipping on contention so CLI mutations never block.
func writeThroughStore(ctx context.Context, fn func(*store.Store)) {
	s, ok := openLocalStoreForWrite(ctx)
	if !ok {
		return
	}
	defer func() { _ = s.Close() }()

	lockCtx, cancel := context.WithTimeout(ctx, writeThroughLockWait)
	defer cancel()
	_ = withSyncLock(lockCtx, s.Path(), func() error {
		fn(s)
		return nil
	})
}

func invalidateTopicWriteThrough(ctx context.Context, topicIDs ...int64) {
	seen := make(map[int64]bool, len(topicIDs))
	var valid []int64
	for _, tid := range topicIDs {
		if tid > 0 && !seen[tid] {
			seen[tid] = true
			valid = append(valid, tid)
		}
	}
	if len(valid) == 0 {
		return
	}
	writeThroughStore(ctx, func(s *store.Store) {
		for _, tid := range valid {
			_ = s.InvalidateTopic(ctx, tid, "")
		}
	})
}

// rememberWeekStart keeps the store's copy of the identity's week start in step with a
// change, since scheduling a bubble-up for next week reads it, and sync refreshes it only
// with the identity.
func rememberWeekStart(ctx context.Context, s *store.Store, day time.Weekday) {
	_ = s.SetMeta(ctx, "user_first_week_day", strconv.Itoa(int(day)))
}
