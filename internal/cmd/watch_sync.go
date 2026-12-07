package cmd

import (
	"context"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/heybrain"
	"github.com/basecamp/hey-cli/internal/store"
)

type watchSyncer struct {
	core *heybrain.WatchSyncer
}

func newWatchSyncer(s *store.Store, rSDK, sSDK *hey.Client, aMgr *auth.Manager, c *config.Config) *watchSyncer {
	return &watchSyncer{
		core: heybrain.NewWatchSyncer(newSyncEngine(s, rSDK, sSDK, aMgr, c).core),
	}
}

// Init verifies identity and binds mail.db before any sync writes happen.
func (ws *watchSyncer) Init(ctx context.Context) error {
	return ws.core.Init(ctx)
}

func (ws *watchSyncer) Start(parentCtx context.Context) {
	ws.core.Start(parentCtx)
}

func (ws *watchSyncer) Stop() {
	ws.core.Stop()
}

func (ws *watchSyncer) signalWake() {
	ws.core.SignalWake()
}

func (ws *watchSyncer) OnCatchUp() {
	ws.core.OnCatchUp()
}

func (ws *watchSyncer) ApplyFeedChanges(ctx context.Context, box *watchedBox, batchStartSince string, changes *hey.PostingChanges) error {
	if ws == nil || ws.core == nil {
		return nil
	}
	return ws.core.ApplyFeedChanges(ctx, box.toBrain(), batchStartSince, changes)
}

func (ws *watchSyncer) OnBoxResync(ctx context.Context, box *watchedBox) error {
	if ws == nil || ws.core == nil {
		return nil
	}
	return ws.core.OnBoxResync(ctx, box.toBrain())
}

func (b *watchedBox) toBrain() *heybrain.WatchedBox {
	if b == nil {
		return nil
	}
	return &heybrain.WatchedBox{
		ID:     b.id,
		Kind:   b.kind,
		Name:   b.name,
		Cursor: b.cursor,
	}
}
