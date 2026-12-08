package cmd

import (
	"bytes"
	"context"
	"database/sql"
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

func TestWatchSyncHandlersFeedApplyResyncAndHydrate(t *testing.T) {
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
				"postings":[{"id":9001,"account_id":1,"box_id":24088,"kind":"topic","name":"Watched thread","summary":"Live body","app_url":"https://app.hey.com/topics/5511","active_at":"2026-12-05T12:00:00Z","created_at":"2026-12-05T12:00:00Z","visible_entry_count":1,"creator":{"id":77,"name":"Sender","email_address":"sender@example.com"}}]
			}`))
		case "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		case "/topics/5511/entries.json":
			_, _ = w.Write([]byte(`[{"id":8801,"topic_id":5511,"kind":"message","created_at":"2026-12-05T12:00:00Z","creator":{"id":77,"name":"Sender","email_address":"sender@example.com"}}]`))
		case "/messages/8801.json":
			if updatedBody.Load() {
				_, _ = w.Write([]byte(`{"id":8801,"topic_id":5511,"content":"<p>Re-hydrated after invalidation</p>","addressed":{}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":8801,"topic_id":5511,"content":"<p>Watch hydrated body</p>","addressed":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg = config.Defaults()
	cfg.BaseURL = server.URL
	authMgr = auth.NewManager(server.URL, server.Client(), t.TempDir())
	initSDK(authMgr, server.URL)

	s, err := store.Open(t.Context(), store.Options{DBPath: dbPath})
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
		if boxes, _ := s.Boxes(ctx, 1); len(boxes) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	box := &watchedBox{id: 24088, kind: "imbox", name: "Imbox"}
	posting := generated.Posting{
		Id: 9001, AccountId: 1, BoxId: 24088, Kind: "topic",
		Name: "Watched thread", Summary: "Live body",
		AppUrl:    "https://app.hey.com/topics/5511",
		CreatedAt: time.Now().UTC(), ActiveAt: time.Now().UTC(),
		Creator: generated.Contact{Id: 77, Name: "Sender", EmailAddress: "sender@example.com"},
	}

	nextCur := &hey.PostingChangesCursor{Since: "2026-12-05T12:01:00.000Z", Version: "2"}
	if err := syncer.ApplyFeedChanges(ctx, box, "", &hey.PostingChanges{
		Added: []generated.Posting{posting}, NextCursor: nextCur,
	}); err != nil {
		t.Fatalf("ApplyFeedChanges add: %v", err)
	}
	bRow, ok, _ := s.BoxByID(ctx, 24088)
	if !ok || bRow.FeedSince != nextCur.Since || bRow.FeedVersion != "2" {
		t.Fatalf("feed checkpoint not persisted: %+v", bRow)
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()

	var bodyHTML string
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		_ = rawDB.QueryRowContext(ctx, `SELECT body_html FROM entries WHERE topic_id = 5511 AND has_body = 1`).Scan(&bodyHTML)
		if strings.Contains(bodyHTML, "Watch hydrated body") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(bodyHTML, "Watch hydrated body") {
		t.Fatalf("maintenance worker did not hydrate body: %q", bodyHTML)
	}

	// Delete via feed removes posting and prunes FTS rowid.
	if err := syncer.ApplyFeedChanges(ctx, box, nextCur.Since, &hey.PostingChanges{
		Deleted: []generated.DeletedPosting{{Id: 9001}},
	}); err != nil {
		t.Fatalf("ApplyFeedChanges delete: %v", err)
	}
	if _, exists, _ := s.PostingByTopicID(ctx, 5511); exists {
		t.Fatal("expected posting 9001 deleted")
	}
	var ftsCnt int
	_ = rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM mail_fts WHERE rowid = 5511`).Scan(&ftsCnt)
	if ftsCnt != 0 {
		t.Fatalf("expected FTS row 5511 pruned, got %d", ftsCnt)
	}

	// Resync restores posting from head page.
	if err := syncer.OnBoxResync(ctx, box); err != nil {
		t.Fatalf("OnBoxResync: %v", err)
	}
	if p, exists, _ := s.PostingByTopicID(ctx, 5511); !exists || p.Subject != "Watched thread" {
		t.Fatalf("expected OnBoxResync to restore posting 9001, got exists=%v %+v", exists, p)
	}

	// Invalidated topic re-hydrates cleanly.
	updatedBody.Store(true)
	if err := s.InvalidateTopic(ctx, 5511, ""); err != nil {
		t.Fatal(err)
	}
	syncer.signalWake()
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		_ = rawDB.QueryRowContext(ctx, `SELECT body_html FROM entries WHERE topic_id = 5511`).Scan(&bodyHTML)
		if strings.Contains(bodyHTML, "Re-hydrated after invalidation") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(bodyHTML, "Re-hydrated after invalidation") {
		t.Fatalf("maintenance loop did not re-hydrate invalidated topic 5511: %q", bodyHTML)
	}
}

func TestWatchReadBoxDoesNotAdvanceCursorOnSQLiteFailure(t *testing.T) {
	t.Setenv("HEY_TOKEN", "test-token")
	t.Setenv("HEY_NO_KEYRING", "1")
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	dbPath := filepath.Join(dataHome, "hey", "mail.db")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/boxes/11/postings/changes.json" {
			w.Header().Set("Link", `<`+r.URL.Path+`?since=2026-12-05T12%3A05%3A00.000Z&v=2>; rel="next"`)
			_, _ = w.Write([]byte(`{"added":[{"id":1,"account_id":1,"box_id":11,"kind":"topic","name":"New"}],"updated":[],"deleted":[]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	cfg = config.Defaults()
	cfg.BaseURL = server.URL
	authMgr = auth.NewManager(server.URL, server.Client(), t.TempDir())
	initSDK(authMgr, server.URL)

	// Open and close store so ApplyFeedChanges fails on closed DB.
	closedStore, err := store.Open(t.Context(), store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	_ = closedStore.Close()

	initCursor := hey.PostingChangesCursor{Since: "2026-12-05T12:00:00.000Z", Version: "2"}
	box := &watchedBox{id: 11, kind: "imbox", name: "Imbox", cursor: initCursor, reported: true}
	var outBuf, errBuf bytes.Buffer
	w := &postingsWatch{
		boxes:   map[int64]*watchedBox{11: box},
		syncer:  newWatchSyncer(closedStore, rootSDK, sdk, authMgr, cfg),
		changes: map[string]bool{"added": true},
		newMail: trackNewMail(time.Now().UTC()),
		out:     &outBuf,
		errOut:  &errBuf,
		unread:  map[int64]bool{},
	}

	if err := w.readBox(t.Context(), box); err != nil {
		t.Fatalf("readBox returned fatal error: %v", err)
	}
	if box.cursor.Since != initCursor.Since || !w.unread[11] || outBuf.Len() != 0 || !strings.Contains(errBuf.String(), "apply changes to local store") {
		t.Fatalf("unexpected failure handling: cursor=%q unread=%v out=%q err=%q", box.cursor.Since, w.unread[11], outBuf.String(), errBuf.String())
	}
}

func TestSyncOfflineFeedCatchUpAndFullSyncRequiredReconciliation(t *testing.T) {
	t.Setenv("HEY_TOKEN", "test-token")
	t.Setenv("HEY_NO_KEYRING", "1")
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	dbPath := filepath.Join(dataHome, "hey", "mail.db")

	var mode atomic.Int32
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
				_, _ = fmt.Fprintf(w, `{"id":11,"kind":"imbox","name":"Imbox","posting_changes_url":"%s/boxes/11/postings/changes.json?since=2026-12-05T14%%3A00%%3A00.000Z&v=2","postings":[{"id":102,"account_id":1,"box_id":11,"kind":"topic","name":"Kept after 409","app_url":"https://app.hey.com/topics/602","active_at":"2026-12-05T12:00:00Z","created_at":"2026-12-05T12:00:00Z"}]}`, server.URL)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":11,"kind":"imbox","name":"Imbox","posting_changes_url":"%s/boxes/11/postings/changes.json?since=2026-12-05T10%%3A00%%3A00.000Z&v=2","postings":[{"id":101,"account_id":1,"box_id":11,"kind":"topic","name":"Will be deleted offline","app_url":"https://app.hey.com/topics/601","active_at":"2026-12-05T10:00:00Z","created_at":"2026-12-05T10:00:00Z"},{"id":102,"account_id":1,"box_id":11,"kind":"topic","name":"Still here","app_url":"https://app.hey.com/topics/602","active_at":"2026-12-05T09:00:00Z","created_at":"2026-12-05T09:00:00Z"}]}`, server.URL)
		case "/boxes/11/postings/changes.json":
			if mode.Load() == 2 {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"full_sync_required"}`))
				return
			}
			w.Header().Set("Link", `<`+r.URL.Path+`?since=2026-12-05T11%3A10%3A00.000Z&v=2>; rel="next"`)
			_, _ = w.Write([]byte(`{"added":[{"id":103,"account_id":1,"box_id":11,"kind":"topic","name":"Arrived offline","app_url":"https://app.hey.com/topics/603","active_at":"2026-12-05T11:00:00Z","created_at":"2026-12-05T11:00:00Z"}],"updated":[],"deleted":[{"id":101,"deleted_at":"2026-12-05T11:05:00Z"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg = config.Defaults()
	cfg.BaseURL = server.URL
	authMgr = auth.NewManager(server.URL, server.Client(), t.TempDir())
	initSDK(authMgr, server.URL)

	s, err := store.Open(t.Context(), store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	engine := newSyncEngine(s, rootSDK, sdk, authMgr, cfg)
	accounts, err := engine.verifyAndBind(t.Context())
	if err != nil {
		t.Fatalf("verifyAndBind: %v", err)
	}

	// 1. Initial sync seeds postings 101 & 102 + durable feed_since.
	if _, err := engine.discoverAndRefreshBoxes(t.Context(), accounts, false); err != nil {
		t.Fatalf("initial sync: %v", err)
	}

	// 2. Incremental feed delta deletes 101, adds 103, advances feed_since.
	mode.Store(1)
	if _, err := engine.discoverAndRefreshBoxes(t.Context(), accounts, false); err != nil {
		t.Fatalf("offline incremental sync: %v", err)
	}
	if _, exists, _ := s.PostingByTopicID(t.Context(), 601); exists {
		t.Fatal("expected offline deleted posting 101 removed")
	}
	if _, exists, _ := s.PostingByTopicID(t.Context(), 603); !exists {
		t.Fatal("expected offline added posting 103 present")
	}

	// 3. 409 FullSyncRequired reconciles away stale posting 103.
	mode.Store(2)
	if _, err := engine.discoverAndRefreshBoxes(t.Context(), accounts, false); err != nil {
		t.Fatalf("409 full resync: %v", err)
	}
	if _, exists, _ := s.PostingByTopicID(t.Context(), 603); exists {
		t.Fatal("expected stale posting 103 reconciled away after 409")
	}
	if p, exists, _ := s.PostingByTopicID(t.Context(), 602); !exists || p.Subject != "Kept after 409" {
		t.Fatalf("expected posting 102 kept, got exists=%v %+v", exists, p)
	}
}
