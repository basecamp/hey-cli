package heybrain

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func openStickiesTestEngine(t *testing.T, handler http.Handler) (*Engine, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	eng, err := Open(context.Background(), Config{
		BaseURL:    srv.URL,
		DBPath:     filepath.Join(dir, "mail.db"),
		AvatarsDir: filepath.Join(dir, "avatars"),
		CacheDir:   filepath.Join(dir, "cache"),
	}, newMemCredStore(), nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	if err := eng.LoginWithToken("test-token"); err != nil {
		t.Fatalf("LoginWithToken: %v", err)
	}
	if _, err := eng.AuthStatus(context.Background()); err != nil {
		t.Fatalf("AuthStatus: %v", err)
	}
	return eng, srv
}

func TestStickiesListCacheAndOutboxCRUD(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	var createdID int64 = 500
	online := true

	eng, _ := openStickiesTestEngine(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		isOnline := online
		mu.Unlock()

		if r.URL.Path == "/identity.json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"}}`))
			return
		}
		if !isOnline {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}

		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path+" "+strings.TrimSpace(string(body)))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/stickies.json":
			_, _ = w.Write([]byte(`[{"id":1,"body":"First note","size":"small","created_at":"2026-12-09T10:00:00Z","updated_at":"2026-12-09T10:00:00Z"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/stickies.json":
			mu.Lock()
			id := createdID
			createdID++
			mu.Unlock()
			var req struct {
				Sticky struct {
					Body string `json:"body"`
					Size string `json:"size"`
				} `json:"sticky"`
			}
			_ = json.Unmarshal(body, &req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         id,
				"body":       req.Sticky.Body,
				"size":       req.Sticky.Size,
				"created_at": "2026-12-09T12:00:00Z",
				"updated_at": "2026-12-09T12:00:00Z",
			})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/stickies/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         500,
				"body":       "Edited offline",
				"size":       "large",
				"created_at": "2026-12-09T12:00:00Z",
				"updated_at": "2026-12-09T12:05:00Z",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/stickies/moves.json":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/stickies/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))

	ctx := context.Background()

	items, err := eng.ListStickies(ctx, 100)
	if err != nil {
		t.Fatalf("ListStickies: %v", err)
	}
	if len(items) != 1 || items[0].ID != 1 || items[0].Body != "First note" {
		t.Fatalf("unexpected initial stickies: %+v", items)
	}

	// Go offline: create, update, move, and delete a second temp sticky.
	mu.Lock()
	online = false
	mu.Unlock()

	createRes, err := eng.EnqueueAndApplyMutation(ctx, MutationRequest{
		Kind:       "sticky_create",
		StickyBody: "Created offline",
		StickySize: "medium",
	})
	if err != nil {
		t.Fatalf("enqueue sticky_create: %v", err)
	}
	if createRes.TempStickyID >= 0 {
		t.Fatalf("expected negative temp sticky id, got %d", createRes.TempStickyID)
	}

	if _, err := eng.EnqueueAndApplyMutation(ctx, MutationRequest{
		Kind:       "sticky_update",
		StickyID:   createRes.TempStickyID,
		StickyBody: "Edited offline",
		StickySize: "large",
	}); err != nil {
		t.Fatalf("enqueue sticky_update: %v", err)
	}

	pos := 1
	if _, err := eng.EnqueueAndApplyMutation(ctx, MutationRequest{
		Kind:           "sticky_move",
		StickyID:       createRes.TempStickyID,
		StickyPosition: &pos,
	}); err != nil {
		t.Fatalf("enqueue sticky_move: %v", err)
	}

	// Create and delete a transient sticky before flushing -> should coalesce completely.
	ephemeralRes, err := eng.EnqueueAndApplyMutation(ctx, MutationRequest{
		Kind:       "sticky_create",
		StickyBody: "Never synced",
		StickySize: "small",
	})
	if err != nil {
		t.Fatalf("enqueue ephemeral sticky_create: %v", err)
	}
	if _, err := eng.EnqueueAndApplyMutation(ctx, MutationRequest{
		Kind:     "sticky_delete",
		StickyID: ephemeralRes.TempStickyID,
	}); err != nil {
		t.Fatalf("enqueue ephemeral sticky_delete: %v", err)
	}

	offlineItems, err := eng.ListStickies(ctx, 100)
	if err != nil {
		t.Fatalf("offline ListStickies: %v", err)
	}
	if len(offlineItems) != 2 {
		t.Fatalf("expected 2 cached stickies offline, got %+v", offlineItems)
	}
	if offlineItems[0].ID != 1 || offlineItems[1].ID != createRes.TempStickyID || offlineItems[1].Body != "Edited offline" || offlineItems[1].Size != "large" {
		t.Fatalf("unexpected offline stickies order/state: %+v", offlineItems)
	}

	// Come back online and flush outbox: temp ID 500 should remap for update + move, ephemeral should coalesce.
	mu.Lock()
	online = true
	calls = nil
	mu.Unlock()

	flushRes, err := eng.FlushOutbox(ctx)
	if err != nil {
		t.Fatalf("FlushOutbox: %v", err)
	}
	if flushRes.Succeeded != 3 || flushRes.Coalesced != 1 || flushRes.Remaining != 0 {
		t.Fatalf("unexpected flush result: %+v", flushRes)
	}

	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()
	if len(gotCalls) != 3 {
		t.Fatalf("expected 3 server calls (create, patch 500, move 500), got %v", gotCalls)
	}
	if !strings.HasPrefix(gotCalls[0], "POST /stickies.json ") {
		t.Fatalf("expected POST /stickies.json first, got %s", gotCalls[0])
	}
	if !strings.HasPrefix(gotCalls[1], "PATCH /stickies/500") {
		t.Fatalf("expected remapped PATCH /stickies/500 second, got %s", gotCalls[1])
	}
	if !strings.HasPrefix(gotCalls[2], "POST /stickies/moves.json ") || !strings.Contains(gotCalls[2], `"id":500`) {
		t.Fatalf("expected remapped move for 500 third, got %s", gotCalls[2])
	}
}
