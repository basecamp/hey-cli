package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/store"
)

func TestWatchSyncHandlersFeedApplyResyncHydrateAndCursorFailure(t *testing.T) {
	t.Setenv("HEY_TOKEN", "test-token")
	t.Setenv("HEY_NO_KEYRING", "1")
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	dbPath := filepath.Join(dataHome, "hey", "mail.db")

	var updatedBody atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":1,"name":"User","primary_contact":{"id":10,"name":"User","email_address":"user@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":24088,"kind":"imbox","name":"Imbox"}]`))
		case "/imbox.json":
			_, _ = w.Write([]byte(`{
				"id":24088,"kind":"imbox","name":"Imbox",
				"postings":[{
					"id":9001,"account_id":1,"box_id":24088,"kind":"topic",
					"name":"Watched thread","summary":"Live body incoming",
					"app_url":"https://app.hey.com/topics/5511",
					"active_at":"2026-12-05T12:00:00Z","created_at":"2026-12-05T12:00:00Z",
					"visible_entry_count":1,
					"creator":{"id":77,"name":"Sender","email_address":"sender@example.com"}
				}]
			}`))
		case "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		case "/topics/5511/entries.json":
			_, _ = w.Write([]byte(`[{"id":8801,"topic_id":5511,"kind":"message","summary":"Live body incoming","created_at":"2026-12-05T12:00:00Z","creator":{"id":77,"name":"Sender","email_address":"sender@example.com"}}]`))
		case "/messages/8801.json":
			if updatedBody.Load() {
				_, _ = w.Write([]byte(`{"id":8801,"topic_id":5511,"screened_in":true,"content":"<p>Re-hydrated after invalidation</p>","addressed":{}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":8801,"topic_id":5511,"screened_in":true,"content":"<p>Watch hydrated body</p>","addressed":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg = config.Defaults()
	cfg.BaseURL = server.URL
	authMgr = auth.NewManager(server.URL, server.Client(), t.TempDir())
	initSDK(authMgr, server.URL)

	s, err := store.OpenPath(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	syncer := newWatchSyncer(s, rootSDK, sdk, authMgr, cfg)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := syncer.Init(ctx); err != nil {
		t.Fatalf("syncer.Init: %v", err)
	}
	syncer.Start(ctx)
	defer syncer.Stop()

	// Wait briefly for initial catch-up to seed boxes.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		boxes, _ := s.Boxes(ctx, 1)
		if len(boxes) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	box := &watchedBox{id: 24088, kind: "imbox", name: "Imbox"}
	posting := generated.Posting{
		Id:        9001,
		AccountId: 1,
		BoxId:     24088,
		Kind:      "topic",
		Name:      "Watched thread",
		Summary:   "Live body incoming",
		AppUrl:    "https://app.hey.com/topics/5511",
		CreatedAt: time.Now().UTC(),
		ActiveAt:  time.Now().UTC(),
		Creator:   generated.Contact{Id: 77, Name: "Sender", EmailAddress: "sender@example.com"},
	}

	// Atomic feed apply + durable feed checkpoint + background hydration.
	nextCur := &hey.PostingChangesCursor{Since: "2026-12-05T12:01:00.000Z", Version: "2"}
	if err := syncer.ApplyFeedChanges(ctx, box, "", &hey.PostingChanges{
		Added:      []generated.Posting{posting},
		NextCursor: nextCur,
	}); err != nil {
		t.Fatalf("ApplyFeedChanges add: %v", err)
	}
	bRow, ok, _ := s.BoxByID(ctx, 24088)
	if !ok || bRow.FeedSince != nextCur.Since || bRow.FeedVersion != "2" {
		t.Fatalf("feed checkpoint not persisted atomically: %+v", bRow)
	}

	var hydrated bool
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		entries, _ := s.EntriesForTopic(ctx, 5511)
		if len(entries) == 1 && entries[0].HasBody && strings.Contains(entries[0].BodyHTML, "Watch hydrated body") {
			hydrated = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !hydrated {
		t.Fatal("maintenance worker did not persist entry body within deadline")
	}

	// Delete via feed batch removes posting and prunes FTS.
	if err := syncer.ApplyFeedChanges(ctx, box, nextCur.Since, &hey.PostingChanges{
		Deleted: []generated.DeletedPosting{{Id: 9001}},
	}); err != nil {
		t.Fatalf("ApplyFeedChanges delete: %v", err)
	}
	if _, ok, _ := s.PostingByID(ctx, 9001); ok {
		t.Fatal("expected posting 9001 deleted")
	}
	matches, _, err := s.Search(ctx, store.SearchQuery{Query: "Watched"})
	if err != nil || len(matches) != 0 {
		t.Fatalf("expected orphaned FTS row removed after delete, got %+v err=%v", matches, err)
	}

	// Resync reconciles head page back into mail.db and prunes stale postings.
	if err := syncer.OnBoxResync(ctx, box); err != nil {
		t.Fatalf("OnBoxResync: %v", err)
	}
	if p, ok, _ := s.PostingByID(ctx, 9001); !ok || p.Subject != "Watched thread" {
		t.Fatalf("expected OnBoxResync to restore posting 9001 from head page, got ok=%v %+v", ok, p)
	}

	// Regression: invalidating an already-hydrated topic resets completion and
	// the single maintenance worker re-hydrates it.
	updatedBody.Store(true)
	if err := s.InvalidateTopic(ctx, 5511, ""); err != nil {
		t.Fatal(err)
	}
	syncer.signalWake()
	rehydrated := false
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		entries, _ := s.EntriesForTopic(ctx, 5511)
		p, ok, _ := s.PostingByTopicID(ctx, 5511)
		if ok && p.Hydrated && len(entries) == 1 && entries[0].HasFullMeta && strings.Contains(entries[0].BodyHTML, "Re-hydrated after invalidation") {
			rehydrated = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !rehydrated {
		t.Fatal("maintenance loop did not re-hydrate invalidated topic 5511")
	}

	// Verify watch --sync flag is registered and accepted.
	cmd := newWatchCommand()
	if f := cmd.cmd.Flags().Lookup("sync"); f == nil {
		t.Fatal("watch --sync flag missing")
	}
	_ = fmt.Sprint(&bytes.Buffer{})
}

func TestWatchReadBoxDoesNotAdvanceCursorOnSQLiteFailure(t *testing.T) {
	t.Setenv("HEY_TOKEN", "test-token")
	t.Setenv("HEY_NO_KEYRING", "1")
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	dbPath := filepath.Join(dataHome, "hey", "mail.db")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/boxes/11/postings/changes.json":
			w.Header().Set("Link", `<`+r.URL.Path+`?since=2026-12-05T12%3A05%3A00.000Z&v=2>; rel="next"`)
			_, _ = w.Write([]byte(`{
				"added":[{"id":1,"account_id":1,"box_id":11,"kind":"topic","name":"New","created_at":"2026-12-05T12:00:00Z","active_at":"2026-12-05T12:00:00Z"}],
				"updated":[],
				"deleted":[]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg = config.Defaults()
	cfg.BaseURL = server.URL
	authMgr = auth.NewManager(server.URL, server.Client(), t.TempDir())
	initSDK(authMgr, server.URL)

	// Open a read-only store so ApplyFeedChanges is guaranteed to fail with SQLite error.
	rw, err := store.OpenPath(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = rw.Close()
	ro, err := store.Open(t.Context(), store.Options{DBPath: dbPath, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()

	initCursor := hey.PostingChangesCursor{Since: "2026-12-05T12:00:00.000Z", Version: "2"}
	box := &watchedBox{id: 11, kind: "imbox", name: "Imbox", cursor: initCursor, reported: true}
	var outBuf, errBuf bytes.Buffer
	w := &postingsWatch{
		boxes:   map[int64]*watchedBox{11: box},
		syncer:  newWatchSyncer(ro, rootSDK, sdk, authMgr, cfg),
		changes: map[string]bool{"added": true},
		newMail: trackNewMail(time.Now().UTC()),
		out:     &outBuf,
		errOut:  &errBuf,
		unread:  map[int64]bool{},
	}

	if err := w.readBox(t.Context(), box); err != nil {
		t.Fatalf("readBox returned fatal error: %v", err)
	}
	if box.cursor.Since != initCursor.Since {
		t.Fatalf("watch advanced cursor to %q despite SQLite apply failure!", box.cursor.Since)
	}
	if !w.unread[11] {
		t.Fatal("expected box 11 queued for retry after SQLite apply failure")
	}
	if outBuf.Len() != 0 {
		t.Fatalf("expected no emitted watch events on SQLite failure, got %q", outBuf.String())
	}
	if !strings.Contains(errBuf.String(), "apply changes to local store") {
		t.Fatalf("expected SQLite apply failure warning on stderr, got %q", errBuf.String())
	}
}

func TestSyncOfflineFeedCatchUpAndFullSyncRequiredReconciliation(t *testing.T) {
	t.Setenv("HEY_TOKEN", "test-token")
	t.Setenv("HEY_NO_KEYRING", "1")
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	dbPath := filepath.Join(dataHome, "hey", "mail.db")

	var mode atomic.Int32 // 0 = initial head, 1 = incremental offline delta, 2 = 409 full sync required
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case "/boxes.json":
			_, _ = fmt.Fprintf(w, `[{"id":11,"kind":"imbox","name":"Imbox","posting_changes_url":"%s/boxes/11/postings/changes.json?since=2026-12-05T10%%3A00%%3A00.000Z&v=2"}]`, server.URL)
		case "/imbox.json":
			if mode.Load() == 2 {
				// After 409 full resync, only posting 102 remains in Imbox (103 was moved offline).
				_, _ = fmt.Fprintf(w, `{
					"id":11,"kind":"imbox","name":"Imbox",
					"posting_changes_url":"%s/boxes/11/postings/changes.json?since=2026-12-05T14%%3A00%%3A00.000Z&v=2",
					"postings":[{
						"id":102,"account_id":1,"box_id":11,"kind":"topic","name":"Kept after 409",
						"app_url":"https://app.hey.com/topics/602","active_at":"2026-12-05T12:00:00Z","created_at":"2026-12-05T12:00:00Z"
					}]
				}`, server.URL)
				return
			}
			_, _ = fmt.Fprintf(w, `{
				"id":11,"kind":"imbox","name":"Imbox",
				"posting_changes_url":"%s/boxes/11/postings/changes.json?since=2026-12-05T10%%3A00%%3A00.000Z&v=2",
				"postings":[
					{"id":101,"account_id":1,"box_id":11,"kind":"topic","name":"Will be deleted offline","app_url":"https://app.hey.com/topics/601","active_at":"2026-12-05T10:00:00Z","created_at":"2026-12-05T10:00:00Z"},
					{"id":102,"account_id":1,"box_id":11,"kind":"topic","name":"Still here","app_url":"https://app.hey.com/topics/602","active_at":"2026-12-05T09:00:00Z","created_at":"2026-12-05T09:00:00Z"}
				]
			}`, server.URL)
		case "/boxes/11/postings/changes.json":
			if mode.Load() == 2 {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"full_sync_required"}`))
				return
			}
			// Offline delta: posting 101 deleted, posting 103 added.
			w.Header().Set("Link", `<`+r.URL.Path+`?since=2026-12-05T11%3A10%3A00.000Z&v=2>; rel="next"`)
			_, _ = w.Write([]byte(`{
				"added":[{"id":103,"account_id":1,"box_id":11,"kind":"topic","name":"Arrived offline","app_url":"https://app.hey.com/topics/603","active_at":"2026-12-05T11:00:00Z","created_at":"2026-12-05T11:00:00Z"}],
				"updated":[],
				"deleted":[{"id":101,"deleted_at":"2026-12-05T11:05:00Z"}]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg = config.Defaults()
	cfg.BaseURL = server.URL
	authMgr = auth.NewManager(server.URL, server.Client(), t.TempDir())
	initSDK(authMgr, server.URL)

	s, err := store.OpenPath(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	engine := newSyncEngine(s, rootSDK, sdk, authMgr, cfg)
	accounts, err := engine.verifyAndBind(t.Context())
	if err != nil {
		t.Fatalf("verifyAndBind: %v", err)
	}

	// 1. Initial sync seeds postings 101 & 102 + durable feed_since checkpoint.
	if _, _, err := engine.discoverAndRefreshBoxes(t.Context(), accounts, "", false); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	b, ok, _ := s.BoxByID(t.Context(), 11)
	if !ok || b.FeedSince != "2026-12-05T10:00:00.000Z" || b.FeedVersion != "2" {
		t.Fatalf("expected initial durable feed checkpoint, got %+v", b)
	}

	// 2. Next sync consumes incremental feed delta: deletes 101, adds 103, advances feed_since.
	mode.Store(1)
	if _, _, err := engine.discoverAndRefreshBoxes(t.Context(), accounts, "", false); err != nil {
		t.Fatalf("offline incremental sync: %v", err)
	}
	if _, exists, _ := s.PostingByID(t.Context(), 101); exists {
		t.Fatal("expected offline deleted posting 101 removed from mail.db")
	}
	if _, exists, _ := s.PostingByID(t.Context(), 103); !exists {
		t.Fatal("expected offline added posting 103 present in mail.db")
	}
	b, _, _ = s.BoxByID(t.Context(), 11)
	if b.FeedSince != "2026-12-05T11:10:00.000Z" {
		t.Fatalf("expected feed_since advanced to 11:10, got %q", b.FeedSince)
	}

	// 3. 409 FullSyncRequired triggers full resync + membership reconciliation, removing stale 103.
	mode.Store(2)
	if _, _, err := engine.discoverAndRefreshBoxes(t.Context(), accounts, "", false); err != nil {
		t.Fatalf("409 full resync: %v", err)
	}
	if _, exists, _ := s.PostingByID(t.Context(), 103); exists {
		t.Fatal("expected stale posting 103 reconciled away after 409 full resync")
	}
	if p, exists, _ := s.PostingByID(t.Context(), 102); !exists || p.Subject != "Kept after 409" {
		t.Fatalf("expected posting 102 kept after 409 full resync, got exists=%v %+v", exists, p)
	}
}
