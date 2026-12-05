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

	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/store"
)

func TestWatchSyncHandlersUpsertDeleteResyncAndHydrate(t *testing.T) {
	t.Setenv("HEY_TOKEN", "test-token")
	t.Setenv("HEY_NO_KEYRING", "1")
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	dbPath := filepath.Join(dataHome, "hey", "mail.db")

	var updatedBody atomic.Bool
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		case "/topics/5511.json":
			_, _ = w.Write([]byte(`{"id":5511,"account_id":1,"name":"Watched thread","screened_in":true,"entries":[{"id":8801,"topic_id":5511,"kind":"message","summary":"Live body incoming","created_at":"2026-12-05T12:00:00Z","creator":{"id":77,"name":"Sender","email_address":"sender@example.com"}}]}`))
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
	syncer.Start(ctx)
	defer syncer.Stop()

	// Wait briefly for initialCatchUp to seed boxes.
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

	// Upsert + priority-0 hydration
	syncer.OnPostingUpsert(box, posting)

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
		t.Fatal("priority-0 hydration did not persist entry body within deadline")
	}

	// Delete removes posting and prunes FTS
	syncer.OnPostingDelete(9001)
	if _, ok, _ := s.PostingByID(ctx, 9001); ok {
		t.Fatal("expected posting 9001 deleted")
	}
	matches, _, err := s.Search(ctx, store.SearchQuery{Query: "Watched"})
	if err != nil || len(matches) != 0 {
		t.Fatalf("expected orphaned FTS row removed after delete, got %+v err=%v", matches, err)
	}

	// Resync reconciles top page back into mail.db
	syncer.OnBoxResync(box)
	if p, ok, _ := s.PostingByID(ctx, 9001); !ok || p.Subject != "Watched thread" {
		t.Fatalf("expected OnBoxResync to restore posting 9001 from top page, got ok=%v %+v", ok, p)
	}

	// Regression: invalidating an already-hydrated topic (e.g. after reply/comment/update)
	// resets hydrated = 0, and runHydrateLoop must re-hydrate it rather than skipping it.
	updatedBody.Store(true)
	if err := s.InvalidateTopic(ctx, 5511, ""); err != nil {
		t.Fatal(err)
	}
	syncer.signalHydrate()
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
		t.Fatal("runHydrateLoop did not re-hydrate invalidated topic 5511")
	}

	// Verify watch --sync flag is registered and accepted
	cmd := newWatchCommand()
	if f := cmd.cmd.Flags().Lookup("sync"); f == nil {
		t.Fatal("watch --sync flag missing")
	}
	_ = fmt.Sprint(&bytes.Buffer{})
}
