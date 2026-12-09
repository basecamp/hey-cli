package heybrain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/mailhtml"
	"github.com/basecamp/hey-cli/internal/store"
	"github.com/basecamp/hey-cli/internal/threadload"
)

type memCredStore struct {
	mu       sync.Mutex
	data     map[string]string
	deleteFn func(service, user string) error
}

func newMemCredStore() *memCredStore {
	return &memCredStore{data: make(map[string]string)}
}

func (m *memCredStore) Get(service, user string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[service+"/"+user]
	if !ok {
		return "", fmt.Errorf("%s", auth.ErrCredentialsNotFound.Error())
	}
	return v, nil
}

func (m *memCredStore) Set(service, user, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[service+"/"+user] = secret
	return nil
}

func (m *memCredStore) Delete(service, user string) error {
	if m.deleteFn != nil {
		if err := m.deleteFn(service, user); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, service+"/"+user)
	return nil
}

type recordingListener struct {
	mu     sync.Mutex
	events []ChangeEvent
	onCall func(ChangeEvent)
}

func (r *recordingListener) OnStoreChanged(eventJSON string) {
	var ev ChangeEvent
	_ = json.Unmarshal([]byte(eventJSON), &ev)
	r.mu.Lock()
	r.events = append(r.events, ev)
	cb := r.onCall
	r.mu.Unlock()
	if cb != nil {
		cb(ev)
	}
}

func (r *recordingListener) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

func testPNGBytes() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 120, G: 180, B: 220, A: 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

type mockHEYState struct {
	msgCalls      atomic.Int32
	markSeenCalls atomic.Int32
	hydrateGate   chan struct{}
	onHydrate     func()
	mutations     []string
	mu            sync.Mutex
}

func (s *mockHEYState) recordMutation(m string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mutations = append(s.mutations, m)
}

func newMockHEYServer(t *testing.T, state *mockHEYState) *httptest.Server {
	t.Helper()
	pngData := testPNGBytes()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/avatars/") {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngData)
			return
		}
		if r.URL.Path == "/rails/active_storage/blobs/report.pdf" {
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4 sample"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = fmt.Fprintf(w, `{
				"id": 10, "name": "Ada Lovelace", "avatar_url": "%s/avatars/ada.png",
				"primary_contact": {"id": 100, "name": "Ada Lovelace", "email_address": "ada@example.com", "avatar_url": "%s/avatars/ada.png", "initials": "AL"},
				"accounts": [{"id": 1, "name": "Personal", "purpose": "personal", "status": "active"}],
				"senders": [
					{"id": 1, "account_id": 1, "name": "Ada Lovelace", "email_address": "ada@example.com", "default": true, "name_tag": "<p>-- Ada</p>"},
					{"id": 2, "account_id": 1, "name": "Ada Work", "email_address": "work@example.com", "default": false, "name_tag": "<p>-- Work</p>"}
				],
				"items": []
			}`, srv.URL, srv.URL)
		case "/navigation.json", "/my/navigation.json":
			_, _ = w.Write([]byte(`{"items":[{"icon":{"name":"folders"},"title":"Labels","menu_items":[{"title":"Security","app_url":"https://app.hey.com/folders/77"}]}]}`))
		case "/boxes.json":
			_, _ = w.Write([]byte(`[
				{"id":11,"kind":"imbox","name":"Imbox"},
				{"id":12,"kind":"feedbox","name":"The Feed"},
				{"id":13,"kind":"laterbox","name":"Reply Later"},
				{"id":14,"kind":"asidebox","name":"Set Aside"}
			]`))
		case "/imbox.json":
			w.Header().Set("ETag", `"etag-imbox"`)
			_, _ = fmt.Fprintf(w, `{
				"id":11,"kind":"imbox","name":"Imbox",
				"postings":[
					{"id":1001,"account_id":1,"box_id":11,"kind":"topic","name":"Security documentation","summary":"Attestation report ready","app_url":"https://app.hey.com/topics/5001","blocked_trackers":true,"includes_attachments":true,"active_at":"2026-12-06T11:24:00Z","created_at":"2026-12-06T11:24:00Z","visible_entry_count":1,"folders":[{"id":77,"name":"Security"}],"creator":{"id":201,"name":"Grace Hopper","email_address":"grace@example.org","avatar_url":"%s/avatars/grace.png"}}
				]
			}`, srv.URL)
		case "/feedbox.json":
			_, _ = w.Write([]byte(`{
				"id":12,"kind":"feedbox","name":"The Feed",
				"postings":[
					{"id":1002,"account_id":1,"box_id":12,"kind":"topic","name":"Weekly Digest","summary":"Issue 300","app_url":"https://app.hey.com/topics/5002","seen":true,"active_at":"2026-12-05T10:00:00Z","created_at":"2026-12-05T10:00:00Z","visible_entry_count":1,"creator":{"id":202,"name":"Digest","email_address":"digest@example.org"}}
				]
			}`))
		case "/laterbox.json", "/reply_later.json":
			_, _ = w.Write([]byte(`{"id":13,"kind":"laterbox","name":"Reply Later","postings":[]}`))
		case "/asidebox.json", "/set_aside.json":
			_, _ = w.Write([]byte(`{"id":14,"kind":"asidebox","name":"Set Aside","postings":[]}`))
		case "/clearances.json":
			_, _ = w.Write([]byte(`{
				"pending_clearances_count":1,
				"clearances":[{"id":901,"status":"pending","created_at":"2026-12-06T09:00:00Z","petitioner":{"id":301,"name":"New Sender","email_address":"new@example.org"},"most_recent_entry":{"id":601,"topic_id":5099,"subject":"Intro","summary":"Hi there"}}]
			}`))
		case "/topics/5001.json":
			_, _ = w.Write([]byte(`{"id":5001,"account_id":1,"name":"Security documentation","entries":[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T11:24:00Z","creator":{"id":201,"name":"Grace Hopper","email_address":"grace@example.org"}}]}`))
		case "/topics/5001/entries.json":
			if state.onHydrate != nil {
				state.onHydrate()
			}
			if state.hydrateGate != nil {
				<-state.hydrateGate
			}
			_, _ = w.Write([]byte(`[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T11:24:00Z","creator":{"id":201,"name":"Grace Hopper","email_address":"grace@example.org"}}]`))
		case "/topics/5002/entries.json":
			_, _ = w.Write([]byte(`[{"id":7002,"topic_id":5002,"kind":"message","created_at":"2026-12-05T10:00:00Z","creator":{"id":202,"name":"Digest","email_address":"digest@example.org"}}]`))
		case "/topics/5099/entries.json":
			_, _ = w.Write([]byte(`[{"id":7099,"topic_id":5099,"kind":"message","created_at":"2026-12-06T09:00:00Z","creator":{"id":301,"name":"New Sender","email_address":"new@example.org"}}]`))
		case "/messages/7001.json":
			state.msgCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"Security documentation","content":"<p>Please check the HSM report.</p><figure data-trix-attachment='{\"sgid\":\"s1\",\"url\":\"/rails/active_storage/blobs/report.pdf\",\"filename\":\"report.pdf\",\"contentType\":\"application/pdf\",\"filesize\":15}'></figure>","created_at":"2026-12-06T11:24:00Z","creator":{"id":201,"name":"Grace Hopper","email_address":"grace@example.org"},"addressed":{"directly":[{"id":100,"name":"Ada Lovelace","email_address":"ada@example.com"}]}}`))
		case "/messages/7002.json":
			state.msgCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":7002,"topic_id":5002,"subject":"Weekly Digest","content":"<p>Issue 300 body.</p>","created_at":"2026-12-05T10:00:00Z","creator":{"id":202,"name":"Digest","email_address":"digest@example.org"},"addressed":{}}`))
		case "/messages/7099.json":
			state.msgCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":7099,"topic_id":5099,"subject":"Intro","content":"<p>Check https://tracker.example.org/click</p>","created_at":"2026-12-06T09:00:00Z","creator":{"id":301,"name":"New Sender","email_address":"new@example.org"},"addressed":{}}`))
		case "/entries/7001/replies/new.json":
			_, _ = w.Write([]byte(`{"subject":"Re: Security documentation","addressed":{"directly":[{"id":201,"name":"Grace Hopper","email_address":"grace@example.org"}]}}`))
		case "/entries/7001/replies.json":
			state.recordMutation("reply")
			_, _ = w.Write([]byte(`{"id":8001,"topic_id":5001,"delayed":false}`))
		case "/messages.json":
			state.recordMutation("compose")
			_, _ = w.Write([]byte(`{"id":8002,"topic_id":5100,"delayed":false}`))
		case "/postings/seen.json":
			state.markSeenCalls.Add(1)
			state.recordMutation("seen")
			w.WriteHeader(http.StatusNoContent)
		case "/postings/moves.json":
			state.recordMutation("move")
			w.WriteHeader(http.StatusNoContent)
		case "/postings/bubble_ups.json", "/postings/bulk_bubble_up_now.json":
			state.recordMutation("bubble_up")
			w.WriteHeader(http.StatusNoContent)
		case "/postings/bubble_ups/cancel.json", "/postings/bubble_up.json":
			if r.Method == http.MethodDelete {
				state.recordMutation("bubble_pop")
			} else {
				state.recordMutation("bubble_up")
			}
			w.WriteHeader(http.StatusNoContent)
		case "/postings/trash.json":
			state.recordMutation("trash")
			w.WriteHeader(http.StatusNoContent)
		case "/clearances/901.json":
			state.recordMutation("screen")
			_, _ = w.Write([]byte(`{"id":901,"status":"approved"}`))
		case "/contacts.json":
			_, _ = w.Write([]byte(`[{"id":201,"name":"Grace Hopper","email_address":"grace@example.org"}]`))
		default:
			t.Logf("mock 404: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func openTestEngine(t *testing.T, baseURL string, listener ChangeListener) *Engine {
	t.Helper()
	t.Setenv("HEY_TOKEN", "")
	filesDir := t.TempDir()
	cacheDir := t.TempDir()
	eng, err := Open(t.Context(), Config{
		BaseURL:  baseURL,
		FilesDir: filesDir,
		CacheDir: cacheDir,
	}, newMemCredStore(), listener)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func TestEngineSyncQueriesMutationsDraftsAndCacheClear(t *testing.T) {
	state := &mockHEYState{}
	srv := newMockHEYServer(t, state)

	var eng *Engine
	var callbackReadErr error
	listener := &recordingListener{}
	listener.onCall = func(ChangeEvent) {
		// Verify OnStoreChanged fires strictly post-commit with no locks held:
		// reading ImboxState from inside the callback must never deadlock.
		if eng != nil {
			if _, err := eng.GetImboxState(context.Background()); err != nil {
				callbackReadErr = err
			}
		}
	}

	eng = openTestEngine(t, srv.URL, listener)
	if err := eng.LoginWithToken("tok-123"); err != nil {
		t.Fatalf("LoginWithToken: %v", err)
	}

	status, err := eng.AuthStatus(t.Context())
	if err != nil || !status.Authenticated || status.InstallID == "" {
		t.Fatalf("AuthStatus = %+v, err=%v", status, err)
	}

	syncRes, err := eng.SyncOnce(t.Context(), false)
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if syncRes.BoxesSynced != 4 || syncRes.ClearancesSynced != 1 {
		t.Fatalf("SyncResult = %+v", syncRes)
	}

	// Wait briefly for coalesced post-commit invalidation callback.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && listener.count() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if listener.count() == 0 {
		t.Fatal("expected ChangeListener.OnStoreChanged to fire post-commit")
	}
	if callbackReadErr != nil {
		t.Fatalf("re-entrant query inside OnStoreChanged failed: %v", callbackReadErr)
	}

	imbox, err := eng.GetImboxState(t.Context())
	if err != nil {
		t.Fatalf("GetImboxState: %v", err)
	}
	if len(imbox.NewForYou) != 1 || imbox.ScreenerPendingCount != 1 || imbox.NewForYou[0].TopicID != 5001 {
		t.Fatalf("ImboxState = %+v", imbox)
	}
	if !imbox.NewForYou[0].BlockedTrackers {
		t.Fatal("expected BlockedTrackers=true")
	}
	// Verify server-synced Folders were persisted into local thread labels.
	if syncedLabels, lErr := eng.GetThreadLabels(t.Context(), 5001); lErr != nil || len(syncedLabels) != 1 || syncedLabels[0].Name != "Security" {
		t.Fatalf("GetThreadLabels synced = %+v, err=%v", syncedLabels, lErr)
	}

	// Search via mail_fts unicode61 + syntax punctuation fallback.
	hits, err := eng.Search(t.Context(), "HSM report", 10)
	if err != nil || len(hits) != 1 || hits[0].TopicID != 5001 {
		t.Fatalf("Search('HSM report') = %+v, err=%v", hits, err)
	}
	if _, err := eng.Search(t.Context(), `foo:bar - (test) "unclosed`, 10); err != nil {
		t.Fatalf("Search with FTS syntax chars failed: %v", err)
	}

	// RenderThreadHTML & RenderFeedHTML.
	threadDoc, err := eng.RenderThreadHTML(t.Context(), ThreadHTMLRequest{TopicID: 5001})
	if err != nil || !strings.Contains(threadDoc.HTML, "Please check the HSM report.") {
		t.Fatalf("RenderThreadHTML = %v, len=%d", err, len(threadDoc.HTML))
	}
	feedDoc, err := eng.RenderFeedHTML(t.Context(), mailhtml.ThemeTokens{}, 10, false)
	if err != nil || !strings.Contains(feedDoc.HTML, "Weekly Digest") {
		t.Fatalf("RenderFeedHTML = %v", err)
	}

	// Screener excerpt.
	screener, err := eng.ListScreener(t.Context(), 10)
	if err != nil || len(screener) != 1 || !strings.Contains(screener[0].ScreenerExcerpt, "↗ tracker.example.org") {
		t.Fatalf("ListScreener = %+v, err=%v", screener, err)
	}

	// Attachment download + path traversal guard.
	if _, err := eng.DownloadAttachment(t.Context(), 7001, "1", filepath.Join(eng.cfg.CacheDir, "..", "escape.pdf")); err == nil {
		t.Fatal("expected path traversal rejection")
	}
	dlRes, err := eng.DownloadAttachment(t.Context(), 7001, "1", "")
	if err != nil || dlRes.ByteSize <= 0 || !strings.HasPrefix(dlRes.Path, eng.cfg.CacheDir) {
		t.Fatalf("DownloadAttachment = %+v, err=%v", dlRes, err)
	}

	// Drafts survive outside mail.db.
	savedDraft, err := eng.SaveLocalDraft(DraftRecord{Kind: "reply", TopicID: 5001, BodyMarkdown: "Working draft"})
	if err != nil || savedDraft.ID == "" {
		t.Fatalf("SaveLocalDraft = %+v, err=%v", savedDraft, err)
	}
	drafts, err := eng.ListLocalDrafts()
	if err != nil || len(drafts) != 1 || drafts[0].BodyMarkdown != "Working draft" {
		t.Fatalf("ListLocalDrafts = %+v, err=%v", drafts, err)
	}

	// Reply prefill & SendMessage (reply) deletes draft.
	prefill, err := eng.ReplyPrefill(t.Context(), 5001)
	if err != nil || prefill.EntryID != 7001 || len(prefill.To) != 1 {
		t.Fatalf("ReplyPrefill = %+v, err=%v", prefill, err)
	}
	sendRes, err := eng.SendMessage(t.Context(), SendMessageRequest{
		Kind:         "reply",
		TopicID:      5001,
		BodyMarkdown: "Got it, thanks.",
		DraftID:      savedDraft.ID,
	})
	if err != nil || sendRes.MessageID != 8001 {
		t.Fatalf("SendMessage = %+v, err=%v", sendRes, err)
	}
	if draftsAfter, _ := eng.ListLocalDrafts(); len(draftsAfter) != 0 {
		t.Fatalf("draft should be deleted after SendMessage: %+v", draftsAfter)
	}

	// Triage mutations.
	if err := eng.BubbleUp(t.Context(), []int64{1001}, "now", ""); err != nil {
		t.Fatalf("BubbleUp: %v", err)
	}
	if err := eng.PopBubble(t.Context(), []int64{1001}); err != nil {
		t.Fatalf("PopBubble: %v", err)
	}
	if err := eng.MovePostings(t.Context(), []int64{1001}, "laterbox"); err != nil {
		t.Fatalf("MovePostings: %v", err)
	}
	if err := eng.ScreenSender(t.Context(), 901, "approved", "imbox"); err != nil {
		t.Fatalf("ScreenSender: %v", err)
	}
	if err := eng.TrashPostings(t.Context(), []int64{1001}); err != nil {
		t.Fatalf("TrashPostings: %v", err)
	}

	// Verify HTTP ETag cache exists and Logout clears mail, drafts, and HTTP cache.
	if _, err := eng.SaveLocalDraft(DraftRecord{ID: "pre-logout-draft", Kind: "compose", BodyMarkdown: "Secret draft"}); err != nil {
		t.Fatalf("SaveLocalDraft pre-logout: %v", err)
	}
	if _, err := os.Stat(eng.httpCacheDir); err != nil {
		t.Fatalf("expected httpCacheDir %s to exist: %v", eng.httpCacheDir, err)
	}
	if err := eng.Logout(); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if entries, err := os.ReadDir(eng.httpCacheDir); err == nil && len(entries) > 0 {
		t.Fatalf("expected HTTP cache cleared on Logout, found %d entries", len(entries))
	}
	if postLogoutImbox, err := eng.GetImboxState(t.Context()); err != nil || postLogoutImbox.LocalCount != 0 || postLogoutImbox.ScreenerPendingCount != 0 {
		t.Fatalf("expected empty Imbox after Logout, got %+v, err=%v", postLogoutImbox, err)
	}
	if postLogoutDrafts, err := eng.ListLocalDrafts(); err != nil || len(postLogoutDrafts) != 0 {
		t.Fatalf("expected drafts cleared on Logout, got %+v, err=%v", postLogoutDrafts, err)
	}

	// Verify second user can sign in on the same FilesDir/CacheDir and sync cleanly without ErrIdentityMismatch.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":20,"name":"Alan Turing","primary_contact":{"id":200,"name":"Alan Turing","email_address":"alan@example.com","initials":"AT"},"accounts":[{"id":2,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":21,"kind":"imbox","name":"Imbox"}]`))
		case "/imbox.json":
			_, _ = w.Write([]byte(`{"id":21,"kind":"imbox","name":"Imbox","postings":[]}`))
		case "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv2.Close()
	eng2, err := Open(t.Context(), Config{
		BaseURL:  srv2.URL,
		FilesDir: eng.cfg.FilesDir,
		CacheDir: eng.cfg.CacheDir,
	}, newMemCredStore(), nil)
	if err != nil {
		t.Fatalf("Open eng2: %v", err)
	}
	defer func() { _ = eng2.Close() }()
	if err := eng2.LoginWithToken("tok-user-2"); err != nil {
		t.Fatalf("LoginWithToken user 2: %v", err)
	}
	if _, err := eng2.SyncOnce(t.Context(), false); err != nil {
		t.Fatalf("SyncOnce user 2 after Logout: %v", err)
	}

	// VerifySQLiteHealth probe.
	health, err := eng.VerifySQLiteHealth(t.Context(), "unicode61 café probe")
	if err != nil || health["ok"] != true {
		t.Fatalf("VerifySQLiteHealth = %+v, err=%v", health, err)
	}
}

func TestHydrationSingleFlightAndInvalidationFence(t *testing.T) {
	gate := make(chan struct{})
	entered := make(chan struct{}, 2)
	state := &mockHEYState{
		hydrateGate: gate,
		onHydrate: func() {
			select {
			case entered <- struct{}{}:
			default:
			}
		},
	}
	srv := newMockHEYServer(t, state)
	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("tok")

	// 1. Single-flight: two concurrent HydrateTopic calls coalesce into one fetch.
	var wg sync.WaitGroup
	var n1, n2 int
	var err1, err2 error
	wg.Add(2)
	go func() {
		defer wg.Done()
		n1, err1 = eng.HydrateTopic(t.Context(), 5001, true)
	}()
	go func() {
		defer wg.Done()
		n2, err2 = eng.HydrateTopic(t.Context(), 5001, true)
	}()
	<-entered
	// Give second caller time to join inflight flight before releasing gate.
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()

	if err1 != nil || err2 != nil || n1 != 1 || n2 != 1 {
		t.Fatalf("single-flight results: (%d,%v) (%d,%v)", n1, err1, n2, err2)
	}
	if got := state.msgCalls.Load(); got != 1 {
		t.Fatalf("single-flight made %d /messages calls, want 1", got)
	}

	// 2. Invalidation fence: InvalidateTopic mid-fetch discards stale snapshot.
	state.hydrateGate = make(chan struct{})
	// Seed a newer entry 9999 so a complete=true stale SaveTopicEntries would have deleted it if unfenced.
	if err := eng.store.SaveTopicEntries(t.Context(), 5001, []store.EntryRecord{
		{ID: 9999, TopicID: 5001, Kind: "message", BodyHTML: "<p>Newer</p>", BodyText: "Newer", HasBody: true},
	}, true); err != nil {
		t.Fatal(err)
	}

	var fenceN int
	var fenceErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		fenceN, fenceErr = eng.HydrateTopic(t.Context(), 5001, true)
	}()
	<-entered
	if err := eng.InvalidateTopic(t.Context(), 5001, ""); err != nil {
		t.Fatal(err)
	}
	close(state.hydrateGate)
	wg.Wait()

	if fenceErr != nil || fenceN != 0 {
		t.Fatalf("fenced hydration = (%d, %v), want (0, nil)", fenceN, fenceErr)
	}
	entries, err := eng.entriesForTopic(t.Context(), 5001)
	if err != nil {
		t.Fatal(err)
	}
	var foundNewer bool
	for _, e := range entries {
		if e.ID == 9999 {
			foundNewer = true
		}
	}
	if !foundNewer {
		t.Fatalf("stale hydration overwrote/deleted newer entry 9999: %+v", entries)
	}
}

func TestWatchRestartsAfterTerminalError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	if err := eng.LoginWithToken("expired"); err != nil {
		t.Fatal(err)
	}
	if err := eng.StartWatch(); err != nil {
		t.Fatalf("StartWatch 1: %v", err)
	}

	// Wait for watch goroutine to hit 401 permanent error and clear activeWatch.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		eng.watchMu.Lock()
		active := eng.activeWatch
		eng.watchMu.Unlock()
		if active == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	eng.watchMu.Lock()
	activeAfterErr := eng.activeWatch
	eng.watchMu.Unlock()
	if activeAfterErr != nil {
		t.Fatal("expected activeWatch cleared after permanent 401 exit")
	}

	// Restarting watch after terminal exit must actually launch a new watcher.
	if err := eng.StartWatch(); err != nil {
		t.Fatalf("StartWatch 2: %v", err)
	}
	eng.watchMu.Lock()
	activeAfterRestart := eng.activeWatch
	eng.watchMu.Unlock()
	if activeAfterRestart == nil {
		t.Fatal("expected StartWatch after terminal exit to start a new watcher")
	}
	if err := eng.StopWatch(); err != nil {
		t.Fatalf("StopWatch: %v", err)
	}
}

func TestSendMessageConfirmDeliveredAndFromSelection(t *testing.T) {
	var sentBodies []string
	var mu sync.Mutex
	var returnDraftLimit atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{
				"id": 10, "name": "Ada",
				"accounts": [{"id": 1, "name": "Personal", "purpose": "personal", "status": "active"}],
				"senders": [
					{"id": 1, "account_id": 1, "name": "Ada", "email_address": "ada@example.com", "default": true, "name_tag": "<p>-- Ada</p>"},
					{"id": 2, "account_id": 1, "name": "Alias", "email_address": "alias@example.com", "default": false, "name_tag": "<p>-- Alias</p>"}
				]
			}`))
		case "/messages.json":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			sentBodies = append(sentBodies, string(raw))
			mu.Unlock()
			if returnDraftLimit.Load() {
				// HEY sending limit: returns draft id with topic_id 0.
				_, _ = w.Write([]byte(`{"id":9501,"topic_id":0,"delayed":false}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":9502,"topic_id":5200,"delayed":false}`))
		case "/messages/9501/edit.json":
			_, _ = w.Write([]byte(`{"id":9501,"subject":"Rate limited"}`))
		case "/messages/9502/edit.json":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("tok")

	// 1. From="alias@example.com" selects ActingSenderID=2 and appends Alias name tag.
	res, err := eng.SendMessage(t.Context(), SendMessageRequest{
		Kind:         "compose",
		From:         "alias@example.com",
		To:           []string{"bob@example.com"},
		Subject:      "Via Alias",
		BodyMarkdown: "Hello",
	})
	if err != nil || res.MessageID != 9502 {
		t.Fatalf("SendMessage with From = %+v, err=%v", res, err)
	}
	mu.Lock()
	body0 := sentBodies[0]
	mu.Unlock()
	if !strings.Contains(body0, `"acting_sender_id":2`) || !strings.Contains(body0, `-- Alias`) {
		t.Fatalf("expected acting_sender_id=2 and alias name_tag in %s", body0)
	}

	// 2. ConfirmDelivered catches sending-limit draft refusal and preserves local draft.
	draft, err := eng.SaveLocalDraft(DraftRecord{ID: "keep-draft", Kind: "compose", Subject: "Hold", BodyMarkdown: "Body"})
	if err != nil {
		t.Fatal(err)
	}
	returnDraftLimit.Store(true)
	_, sendErr := eng.SendMessage(t.Context(), SendMessageRequest{
		Kind:         "compose",
		To:           []string{"bob@example.com"},
		Subject:      "Hold",
		BodyMarkdown: "Body",
		DraftID:      draft.ID,
	})
	var apiErr *apierr.Error
	if !errors.As(sendErr, &apiErr) || apiErr.Code != apierr.CodeNotDelivered {
		t.Fatalf("expected CodeNotDelivered, got %v", sendErr)
	}
	if drafts, _ := eng.ListLocalDrafts(); len(drafts) != 1 || drafts[0].ID != "keep-draft" {
		t.Fatalf("expected local draft preserved after NotDelivered, got %+v", drafts)
	}
}

func TestLogoutInvalidatesUninvalidatedInflightHydrationAndBoundedSync(t *testing.T) {
	entered := make(chan struct{}, 2)
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case r.URL.Path == "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"}]`))
		case r.URL.Path == "/imbox.json":
			var postings []string
			for i := 1; i <= 16; i++ {
				postings = append(postings, fmt.Sprintf(`{"id":%d,"account_id":1,"box_id":11,"kind":"topic","name":"Thread %d","app_url":"https://app.hey.com/topics/%d","created_at":"2026-12-06T10:00:00Z","visible_entry_count":1}`, 2000+i, i, 6000+i))
			}
			_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Imbox","postings":[` + strings.Join(postings, ",") + `]}`))
		case r.URL.Path == "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		case r.URL.Path == "/topics/5001/entries.json":
			_, _ = w.Write([]byte(`[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T10:00:00Z"}]`))
		case r.URL.Path == "/messages/7001.json":
			entered <- struct{}{}
			<-gate
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"Old user","content":"<p>Secret</p>","created_at":"2026-12-06T10:00:00Z"}`))
		case strings.HasPrefix(r.URL.Path, "/topics/") && strings.HasSuffix(r.URL.Path, "/entries.json"):
			idStr := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/topics/"), "/entries.json")
			tid, _ := strconv.ParseInt(idStr, 10, 64)
			_, _ = fmt.Fprintf(w, `[{"id":%d,"topic_id":%d,"kind":"message","created_at":"2026-12-06T10:00:00Z"}]`, tid+10000, tid)
		case strings.HasPrefix(r.URL.Path, "/messages/"):
			idStr := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/messages/"), ".json")
			mid, _ := strconv.ParseInt(idStr, 10, 64)
			// Return 404 for topic 6001 message to exercise incomplete topic skip in Step!
			if mid == 16001 {
				http.NotFound(w, r)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":%d,"topic_id":%d,"subject":"Subj","content":"<p>Body</p>","created_at":"2026-12-06T10:00:00Z"}`, mid, mid-10000)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("tok")

	// 1. Logout during in-flight HydrateTopic for un-invalidated topic (topicGen == 0) must discard result.
	var hN int
	var hErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		hN, hErr = eng.HydrateTopic(context.Background(), 5001, true)
	}()
	<-entered
	if err := eng.Logout(); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	close(gate)
	wg.Wait()
	if hErr != nil || hN != 0 {
		t.Fatalf("expected stale pre-logout hydration discarded, got (%d, %v)", hN, hErr)
	}
	if entries, _ := eng.entriesForTopic(t.Context(), 5001); len(entries) != 0 {
		t.Fatalf("old user entries leaked into store after Logout: %+v", entries)
	}

	// 2. Incomplete topic in Step is added to skipTopics so Step never loops on it,
	//    and SyncOnce(false) completes promptly with bounded steps.
	_ = eng.LoginWithToken("tok")
	res, err := eng.SyncOnce(t.Context(), false)
	if err != nil {
		t.Fatalf("SyncOnce(false): %v", err)
	}
	if res.BoxesSynced != 1 {
		t.Fatalf("SyncOnce(false) = %+v", res)
	}
	// Verify incomplete topic 6001 is skipped on subsequent Step.
	skip := map[int64]bool{}
	for i := 0; i < 6; i++ {
		didWork, _, _, sErr := eng.syncer.Step(t.Context(), []int64{1}, skip)
		if sErr != nil || !didWork {
			break
		}
	}
	if !skip[6001] {
		t.Fatalf("expected incomplete topic 6001 in skipTopics, got %+v", skip)
	}
}

func TestReadWatchedBox409BoxListFailureReturnsError(t *testing.T) {
	var boxListCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/postings/changes.json", "/boxes/11/posting_changes.json", "/boxes/11/postings/changes.json":
			w.WriteHeader(http.StatusConflict)
		case "/boxes.json":
			boxListCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusConflict)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("tok")
	ws := NewWatchSyncer(eng.syncer)
	box := &WatchedBox{ID: 11, Kind: "imbox", Name: "Imbox", Cursor: hey.PostingChangesCursor{Since: "old"}}

	err := eng.readWatchedBox(t.Context(), ws, box)
	if err == nil {
		t.Fatal("expected error when 409 box-list recovery fails")
	}
	if boxListCalls.Load() == 0 {
		t.Fatal("expected Boxes().List call on FullSyncRequired")
	}
	if box.Cursor.Since != "old" {
		t.Fatalf("cursor modified unexpectedly: %+v", box.Cursor)
	}
}

func TestIdentitySwitchWithoutLogoutCommitBoundaryCloseCancelAndListFilesPaging(t *testing.T) {
	// 1. Identity switch without Logout via both CompleteLogin and LoginWithToken wipes previous user's data.
	var activeUser atomic.Int32
	activeUser.Store(10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/tokens":
			_, _ = w.Write([]byte(`{"access_token":"oauth-tok-u2","refresh_token":"ref","token_type":"Bearer","expires_in":3600}`))
		case "/identity.json":
			if activeUser.Load() == 10 {
				_, _ = w.Write([]byte(`{"id":10,"name":"User One","primary_contact":{"id":100,"name":"User One","email_address":"one@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"id":20,"name":"User Two","primary_contact":{"id":200,"name":"User Two","email_address":"two@example.com"},"accounts":[{"id":2,"name":"Personal","purpose":"personal","status":"active"}]}`))
			}
		case "/boxes.json":
			if activeUser.Load() == 10 {
				_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"}]`))
			} else {
				_, _ = w.Write([]byte(`[{"id":21,"kind":"imbox","name":"Imbox"}]`))
			}
		case "/imbox.json":
			if activeUser.Load() == 10 {
				_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Imbox","postings":[{"id":1001,"account_id":1,"box_id":11,"kind":"topic","name":"User One Secret","app_url":"https://app.hey.com/topics/5001","created_at":"2026-12-06T10:00:00Z","visible_entry_count":1}]}`))
			} else {
				_, _ = w.Write([]byte(`{"id":21,"kind":"imbox","name":"Imbox","postings":[]}`))
			}
		case "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		case "/topics/5001/entries.json":
			_, _ = w.Write([]byte(`[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T10:00:00Z"}]`))
		case "/messages/7001.json":
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"User One Secret","content":"<p>Private</p>","created_at":"2026-12-06T10:00:00Z"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("u1-tok")
	if _, err := eng.SyncOnce(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SaveLocalDraft(DraftRecord{ID: "u1-draft", Kind: "compose", BodyMarkdown: "User 1 draft"}); err != nil {
		t.Fatal(err)
	}

	// Switch to User 20 via CompleteLogin WITHOUT calling Logout().
	authURL, err := eng.BeginLogin("heyemail://oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	q := authURL[strings.Index(authURL, "state=")+6:]
	if amp := strings.IndexByte(q, '&'); amp >= 0 {
		q = q[:amp]
	}
	activeUser.Store(20)
	if err := eng.CompleteLogin(t.Context(), "heyemail://oauth/callback?code=c2&state="+q); err != nil {
		t.Fatalf("CompleteLogin user 2: %v", err)
	}
	imboxAfter, err := eng.GetImboxState(t.Context())
	if err != nil || imboxAfter.LocalCount != 0 {
		t.Fatalf("expected User 1 mail wiped on CompleteLogin switch, got %+v, err=%v", imboxAfter, err)
	}
	if draftsAfter, _ := eng.ListLocalDrafts(); len(draftsAfter) != 0 {
		t.Fatalf("expected User 1 drafts wiped on CompleteLogin switch, got %+v", draftsAfter)
	}
	if uid, _ := eng.store.GetMeta(t.Context(), "user_id"); uid != "20" {
		t.Fatalf("user_id meta = %q, want 20", uid)
	}

	// Also verify LoginWithToken switch from User 20 back to User 10 wipes User 20's draft.
	if _, err := eng.SaveLocalDraft(DraftRecord{ID: "u2-draft", Kind: "compose", BodyMarkdown: "User 2 draft"}); err != nil {
		t.Fatal(err)
	}
	activeUser.Store(10)
	if err := eng.LoginWithToken("u1-tok-2"); err != nil {
		t.Fatalf("LoginWithToken switch: %v", err)
	}
	if draftsAfter2, _ := eng.ListLocalDrafts(); len(draftsAfter2) != 0 {
		t.Fatalf("expected User 2 drafts wiped on LoginWithToken switch, got %+v", draftsAfter2)
	}

	// 2. Hydration paused right at commit boundary must be atomic with Logout().
	commitPaused := make(chan struct{})
	commitRelease := make(chan struct{})
	eng.beforeSaveCommitHook = func() {
		close(commitPaused)
		<-commitRelease
	}
	var hN int
	var hErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		hN, hErr = eng.HydrateTopic(context.Background(), 5001, true)
	}()
	<-commitPaused
	if err := eng.Logout(); err != nil {
		t.Fatalf("Logout during commit boundary: %v", err)
	}
	close(commitRelease)
	wg.Wait()
	eng.beforeSaveCommitHook = nil
	if hErr != nil || hN != 0 {
		t.Fatalf("expected commit-boundary hydration discarded after Logout, got (%d, %v)", hN, hErr)
	}
	if entries, _ := eng.entriesForTopic(t.Context(), 5001); len(entries) != 0 {
		t.Fatalf("entries leaked past Logout at commit boundary: %+v", entries)
	}

	// 3. ListFiles pages past >100 filename-less Trix wrapper messages to reach real PDFs.
	var batch []store.EntryRecord
	for i := 1; i <= 120; i++ {
		batch = append(batch, store.EntryRecord{
			ID:        int64(90000 + i),
			TopicID:   8000,
			Kind:      "message",
			Subject:   "HTML wrapper only",
			BodyHTML:  `<action-text-attachment content-type="text/html" content="<p>hi</p>"></action-text-attachment>`,
			CreatedAt: fmt.Sprintf("2026-12-06T12:%02d:%02dZ", i/60, i%60),
			HasBody:   true,
		})
	}
	batch = append(batch,
		store.EntryRecord{
			ID:        80001,
			TopicID:   8001,
			Kind:      "message",
			Subject:   "Older PDF 1",
			BodyHTML:  `<action-text-attachment sgid="s1" url="/rails/active_storage/blobs/a.pdf" filename="a.pdf" content-type="application/pdf" filesize="100"></action-text-attachment>`,
			CreatedAt: "2026-12-01T10:00:00Z",
			HasBody:   true,
		},
		store.EntryRecord{
			ID:        80002,
			TopicID:   8002,
			Kind:      "message",
			Subject:   "Older PDF 2",
			BodyHTML:  `<action-text-attachment sgid="s2" url="/rails/active_storage/blobs/b.pdf" filename="b.pdf" content-type="application/pdf" filesize="200"></action-text-attachment>`,
			CreatedAt: "2026-11-30T10:00:00Z",
			HasBody:   true,
		},
	)
	if err := eng.store.SaveTopicEntries(t.Context(), 8000, batch, true); err != nil {
		t.Fatal(err)
	}
	files, err := eng.ListFiles(t.Context(), 2)
	if err != nil || len(files) != 2 || files[0].Filename != "a.pdf" || files[1].Filename != "b.pdf" {
		t.Fatalf("ListFiles paged = %+v, err=%v", files, err)
	}
}

func TestCloseCancelsInflightSyncOncePromptly(t *testing.T) {
	inImbox := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"}]`))
		case "/imbox.json":
			close(inImbox)
			<-r.Context().Done()
			w.WriteHeader(http.StatusRequestTimeout)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("tok")

	syncDone := make(chan error, 1)
	go func() {
		_, err := eng.SyncOnce(context.Background(), false)
		syncDone <- err
	}()
	<-inImbox

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- eng.Close()
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close hung waiting for in-flight SyncOnce")
	}
	if err := <-syncDone; err == nil {
		t.Fatal("expected canceled SyncOnce error")
	}
}

func TestReadWatchedBox409RebuildsAndResumesFromCommittedCheckpoint(t *testing.T) {
	var sinceCalls []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			w.Header().Set("Date", "Sun, 06 Dec 2026 12:00:00 GMT")
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox","posting_changes_url":"https://app.hey.com/boxes/11/postings/changes.json?since=list-since&v=2"}]`))
		case "/imbox.json":
			_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Imbox","posting_changes_url":"https://app.hey.com/boxes/11/postings/changes.json?since=quiet-old-since&v=2","postings":[]}`))
		default:
			since := r.URL.Query().Get("since")
			mu.Lock()
			sinceCalls = append(sinceCalls, since)
			mu.Unlock()
			if since == "expired-since" {
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.Header().Set("Link", `<`+r.URL.Path+`?since=2026-12-06T12%3A05%3A00Z&v=3>; rel="next"`)
			_, _ = w.Write([]byte(`{"added":[{"id":1005,"account_id":1,"box_id":11,"kind":"topic","name":"Caught up item","app_url":"https://app.hey.com/topics/5005","observed_at":"2026-12-06T12:05:00Z","active_at":"2026-12-06T12:05:00Z","created_at":"2026-12-06T12:05:00Z"}],"updated":[],"deleted":[]}`))
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("tok")
	_ = eng.store.UpsertBoxes(t.Context(), []store.BoxRecord{{ID: 11, AccountID: 1, Kind: "imbox", Name: "Imbox"}})
	ws := NewWatchSyncer(eng.syncer)
	box := &WatchedBox{ID: 11, Kind: "imbox", Name: "Imbox", Cursor: hey.PostingChangesCursor{Since: "expired-since", Version: "1"}}

	if err := eng.readWatchedBox(t.Context(), ws, box); err != nil {
		t.Fatalf("readWatchedBox: %v", err)
	}
	if box.Cursor.Since != "2026-12-06T12:05:00Z" || box.Cursor.Version != "3" {
		t.Fatalf("expected cursor resumed from rebuilt checkpoint to 2026-12-06T12:05:00Z/3, got %+v", box.Cursor)
	}
	if imbox, err := eng.GetImboxState(t.Context()); err != nil || imbox.LocalCount != 1 {
		t.Fatalf("expected immediate catch-up posting persisted, got %+v, err=%v", imbox, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sinceCalls) < 2 || sinceCalls[1] != "2026-12-06T11:59:59.999Z" {
		t.Fatalf("expected immediate catch-up from server clock 2026-12-06T11:59:59.999Z, got calls=%v", sinceCalls)
	}
}

func TestInterruptedIdentitySwitchCrashRecoveryPendingLogoutStaleWatchBatchContactsAndCallbackClose(t *testing.T) {
	// 1. Interrupted identity switch (identity_unverified = "1" on disk) purges stale user data on Open().
	filesDir := t.TempDir()
	cacheDir := t.TempDir()
	cs := newMemCredStore()
	eng1, err := Open(t.Context(), Config{BaseURL: "https://app.hey.com", FilesDir: filesDir, CacheDir: cacheDir}, cs, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = eng1.store.BindIdentity(t.Context(), "https://app.hey.com", 10, map[string]string{"user_name": "Old"})
	_ = eng1.store.CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID: 11,
		Postings: []store.PostingRecord{{
			ID: 1001, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5001,
			Kind: "topic", Subject: "Leaked Old User Mail",
		}},
	})
	if _, sErr := eng1.SaveLocalDraft(DraftRecord{ID: "old-draft", Kind: "compose", BodyMarkdown: "Secret"}); sErr != nil {
		t.Fatal(sErr)
	}
	// Simulate crash mid-switch after setting identity_unverified="1".
	_ = eng1.store.SetMeta(t.Context(), "identity_unverified", "1")
	_ = eng1.Close()

	eng2, err := Open(t.Context(), Config{BaseURL: "https://app.hey.com", FilesDir: filesDir, CacheDir: cacheDir}, cs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, iErr := eng2.GetImboxState(t.Context()); iErr == nil {
		t.Fatal("expected unverified mail blocked on Open when identity_unverified=1")
	}
	if _, dErr := eng2.ListLocalDrafts(); dErr == nil {
		t.Fatal("expected unverified drafts blocked on Open when identity_unverified=1")
	}
	_ = eng2.Close()

	// 2. Logout still purges local mail & drafts even when pending_login deletion fails.
	cs2 := newMemCredStore()
	files2 := t.TempDir()
	cache2 := t.TempDir()
	eng3, err := Open(t.Context(), Config{BaseURL: "https://app.hey.com", FilesDir: files2, CacheDir: cache2}, cs2, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = eng3.LoginWithToken("tok")
	_, _ = eng3.BeginLogin("heyemail://oauth/callback")
	_ = eng3.store.CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID: 11,
		Postings: []store.PostingRecord{{
			ID: 1002, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5002,
			Kind: "topic", Subject: "Should purge despite pending delete error",
		}},
	})
	_, _ = eng3.SaveLocalDraft(DraftRecord{ID: "d2", Kind: "compose", BodyMarkdown: "Draft"})
	cs2.deleteFn = func(_ string, user string) error {
		if strings.Contains(user, "pending_login:") {
			return errors.New("pending delete failed")
		}
		return nil
	}
	if err := eng3.Logout(); err == nil {
		t.Fatal("expected error when pending_login deletion fails")
	}
	if imbox, iErr := eng3.GetImboxState(t.Context()); iErr != nil || imbox.LocalCount != 0 {
		t.Fatalf("expected local mail purged despite pending delete error, got %+v, err=%v", imbox, iErr)
	}
	if drafts, _ := eng3.ListLocalDrafts(); len(drafts) != 0 {
		t.Fatalf("expected local drafts purged despite pending delete error, got %+v", drafts)
	}
	_ = eng3.Close()

	// 3. Stale watch batch rejection + ListContacts Q query + Close inside OnStoreChanged.
	var staleTriggered atomic.Bool
	var eng4 *Engine
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case "/contacts.json":
			if q := r.URL.Query().Get("q"); q == "zoe" {
				_, _ = w.Write([]byte(`[{"id":999,"name":"Zoe Page Two","email_address":"zoe@example.org"}]`))
				return
			}
			_, _ = w.Write([]byte(`[{"id":201,"name":"Alice Page One","email_address":"alice@example.org"}]`))
		default:
			since := r.URL.Query().Get("since")
			if since == "s1" {
				// Simulate concurrent SyncOnce advancing DB checkpoint to s2 while AllChanges("s1") is in flight.
				if staleTriggered.CompareAndSwap(false, true) {
					_ = eng4.store.CommitBoxPage(r.Context(), store.BoxPageCommit{
						BoxID:             11,
						FeedSince:         "s2",
						FeedVersion:       "v1",
						SetFeedCheckpoint: true,
					})
				}
				w.Header().Set("Link", `<`+r.URL.Path+`?since=stale-s1-next&v=1>; rel="next"`)
				_, _ = w.Write([]byte(`{"added":[{"id":9001,"account_id":1,"box_id":11,"kind":"topic","name":"Stale item","app_url":"https://app.hey.com/topics/9001","active_at":"2026-12-06T09:00:00Z","created_at":"2026-12-06T09:00:00Z"}],"updated":[],"deleted":[]}`))
				return
			}
			w.Header().Set("Link", `<`+r.URL.Path+`?since=s3&v=1>; rel="next"`)
			_, _ = w.Write([]byte(`{"added":[{"id":9002,"account_id":1,"box_id":11,"kind":"topic","name":"Fresh s2 item","app_url":"https://app.hey.com/topics/9002","active_at":"2026-12-06T12:00:00Z","created_at":"2026-12-06T12:00:00Z"}],"updated":[],"deleted":[]}`))
		}
	}))
	defer srv.Close()

	closeCalled := make(chan error, 1)
	var closeOnce sync.Once
	cbListener := &recordingListener{}
	cbListener.onCall = func(ChangeEvent) {
		closeOnce.Do(func() {
			closeCalled <- eng4.Close()
		})
	}
	eng4 = openTestEngine(t, srv.URL, cbListener)
	_ = eng4.LoginWithToken("tok")
	_ = eng4.store.UpsertBoxes(t.Context(), []store.BoxRecord{{ID: 11, AccountID: 1, Kind: "imbox", Name: "Imbox", FeedSince: "s1", FeedVersion: "v1"}})

	// Populate unfiltered cache (page 1 = Alice) then search for Zoe via Q parameter.
	unfiltered, err := eng4.ListContacts(t.Context(), "")
	if err != nil || len(unfiltered) != 1 || unfiltered[0].Name != "Alice Page One" {
		t.Fatalf("unfiltered contacts = %+v, err=%v", unfiltered, err)
	}
	searched, err := eng4.ListContacts(t.Context(), "zoe")
	if err != nil || len(searched) != 1 || searched[0].EmailAddress != "zoe@example.org" {
		t.Fatalf("searched contacts = %+v, err=%v", searched, err)
	}

	// Verify stale batch s1 -> stale-s1-next was rejected and s2 -> s3 was applied instead.
	ws := NewWatchSyncer(eng4.syncer)
	box := &WatchedBox{ID: 11, Kind: "imbox", Name: "Imbox", Cursor: hey.PostingChangesCursor{Since: "s1", Version: "1"}}
	if err := eng4.readWatchedBox(t.Context(), ws, box); err != nil {
		t.Fatalf("readWatchedBox: %v", err)
	}
	if box.Cursor.Since != "s3" {
		t.Fatalf("expected cursor s3 after stale s1 batch rejection, got %+v", box.Cursor)
	}
	dbBox, _, _ := eng4.store.BoxByID(t.Context(), 11)
	if dbBox.FeedSince != "s3" {
		t.Fatalf("dbBox.FeedSince = %q, want s3", dbBox.FeedSince)
	}
	if imbox, _ := eng4.GetImboxState(t.Context()); imbox.LocalCount != 1 || imbox.NewForYou[0].Subject != "Fresh s2 item" {
		t.Fatalf("expected only Fresh s2 item persisted, got %+v", imbox)
	}

	// Trigger callback and verify synchronous eng4.Close() inside OnStoreChanged does not deadlock.
	eng4.scheduleNotify(ChangeEvent{Kind: "auth", Reason: "test_close"}, true)
	select {
	case cErr := <-closeCalled:
		if cErr != nil {
			t.Fatalf("re-entrant Close inside OnStoreChanged returned error: %v", cErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("re-entrant Close inside OnStoreChanged deadlocked")
	}
}

func TestPreSyncDraftIsolationDuplicateCallbackWatchCursorAndReplyFallback(t *testing.T) {
	// 1. Pre-sync local draft saved before first SyncOnce must be cleared when another user signs in.
	var activeUser atomic.Int32
	activeUser.Store(10)
	tokenEntered := make(chan struct{})
	tokenRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseToken := func() { releaseOnce.Do(func() { close(tokenRelease) }) }
	t.Cleanup(releaseToken)
	var replyBody string
	var replyMu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/tokens":
			select {
			case tokenEntered <- struct{}{}:
			default:
			}
			<-tokenRelease
			_, _ = w.Write([]byte(`{"access_token":"oauth-u2","refresh_token":"ref","token_type":"Bearer","expires_in":3600}`))
		case "/identity.json":
			if activeUser.Load() == 10 {
				_, _ = w.Write([]byte(`{"id":10,"name":"U1","primary_contact":{"id":100,"name":"U1","email_address":"u1@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}],"senders":[{"id":1,"account_id":1,"name":"U1","email_address":"u1@example.com","default":true}]}`))
			} else {
				_, _ = w.Write([]byte(`{"id":20,"name":"U2","primary_contact":{"id":200,"name":"U2","email_address":"u2@example.com"},"accounts":[{"id":2,"name":"Personal","purpose":"personal","status":"active"}]}`))
			}
		case "/topics/5001.json":
			_, _ = w.Write([]byte(`{"id":5001,"account_id":1,"name":"Self Thread","entries":[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T11:00:00Z","creator":{"id":201,"name":"Grace","email_address":"grace@example.org"}}]}`))
		case "/entries/7001/replies/new.json":
			// Return empty addressing (e.g. self-addressed thread) so SendMessage falls back to ReplyRecipientsFor.
			_, _ = w.Write([]byte(`{"subject":"Re: Self Thread","addressed":{}}`))
		case "/messages/7001.json":
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"Self Thread","content":"<p>Body</p>","created_at":"2026-12-06T11:00:00Z","creator":{"id":201,"name":"Grace","email_address":"grace@example.org"},"addressed":{"directly":[{"id":201,"name":"Grace","email_address":"grace@example.org"}]}}`))
		case "/entries/7001/replies.json":
			raw, _ := io.ReadAll(r.Body)
			replyMu.Lock()
			replyBody = string(raw)
			replyMu.Unlock()
			_, _ = w.Write([]byte(`{"id":8001,"topic_id":5001,"delayed":false}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("u1-tok")
	// Save draft BEFORE any SyncOnce (no user_id bound in mail.db yet).
	if _, err := eng.SaveLocalDraft(DraftRecord{ID: "pre-sync-draft", Kind: "compose", BodyMarkdown: "User 1 pre-sync secret"}); err != nil {
		t.Fatal(err)
	}
	// User 2 signs in without Logout -> pre-sync unowned draft must be wiped.
	if err := eng.LoginWithToken("u2-tok"); err != nil {
		t.Fatalf("LoginWithToken u2: %v", err)
	}
	if drafts, err := eng.ListLocalDrafts(); err != nil || len(drafts) != 0 {
		t.Fatalf("expected pre-sync draft wiped on LoginWithToken, got %+v, err=%v", drafts, err)
	}

	// 2. Reply fallback to mail.ReplyRecipientsFor when prefill addressing is empty.
	replyRes, err := eng.SendMessage(t.Context(), SendMessageRequest{
		Kind:         "reply",
		TopicID:      5001,
		BodyMarkdown: "Replying anyway",
	})
	if err != nil || replyRes.MessageID != 8001 {
		t.Fatalf("SendMessage reply fallback = %+v, err=%v", replyRes, err)
	}
	replyMu.Lock()
	gotReplyBody := replyBody
	replyMu.Unlock()
	if !strings.Contains(gotReplyBody, "grace@example.org") {
		t.Fatalf("expected fallback recipient grace@example.org in %s", gotReplyBody)
	}

	// 3. CLI non-strict WatchSyncer.ApplyFeedChanges accepts separate event cursor (batchStartSince != dbBox.FeedSince).
	_ = eng.store.UpsertBoxes(t.Context(), []store.BoxRecord{{ID: 11, AccountID: 1, Kind: "imbox", Name: "Imbox", FeedSince: "db-s1", FeedVersion: "v1"}})
	ws := NewWatchSyncer(eng.syncer)
	cliBox := &WatchedBox{ID: 11, Kind: "imbox", Name: "Imbox", Cursor: hey.PostingChangesCursor{Since: "event-now", Version: "v1"}}
	cliChanges := &hey.PostingChanges{
		Added:      nil,
		NextCursor: &hey.PostingChangesCursor{Since: "event-next", Version: "v1"},
	}
	if err := ws.ApplyFeedChanges(t.Context(), cliBox, "event-now", cliChanges); err != nil {
		t.Fatalf("CLI non-strict ApplyFeedChanges failed on distinct event cursor: %v", err)
	}

	// 4. Duplicate concurrent CompleteLogin must NOT unlock identityVerified while first exchange is in flight.
	engDup := openTestEngine(t, srv.URL, nil)
	if err := engDup.store.BindIdentity(t.Context(), engDup.cfg.BaseURL, 10, map[string]string{"user_name": "U1"}); err != nil {
		t.Fatal(err)
	}
	authURL, err := engDup.BeginLogin("heyemail://oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	stateVal := authURL[strings.Index(authURL, "state=")+6:]
	if amp := strings.IndexByte(stateVal, '&'); amp >= 0 {
		stateVal = stateVal[:amp]
	}
	cb := "heyemail://oauth/callback?code=c1&state=" + stateVal

	activeUser.Store(20)
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- engDup.CompleteLogin(context.Background(), cb)
	}()
	<-tokenEntered

	dupDone := make(chan error, 1)
	go func() {
		dupDone <- engDup.CompleteLogin(context.Background(), cb)
	}()
	// Give second goroutine time to block on loginMu while first is still mid-exchange.
	time.Sleep(40 * time.Millisecond)
	if engDup.identityVerified.Load() {
		t.Fatal("duplicate CompleteLogin unblocked identityVerified while first CompleteLogin was still in flight")
	}
	releaseToken()
	if err := <-firstDone; err != nil {
		t.Fatalf("first CompleteLogin: %v", err)
	}
	if dupErr := <-dupDone; dupErr == nil {
		t.Fatal("expected duplicate CompleteLogin to fail cleanly")
	}
	if !engDup.identityVerified.Load() {
		t.Fatal("expected identityVerified true after serialized login completion")
	}
}

func TestTransientVerifyPreservesDraftsDirectoryCacheFenceAndDrainReentrantClose(t *testing.T) {
	// 1. Transient 5xx during same-user LoginWithToken preserves drafts while hiding reads until SyncOnce recovers.
	var failIdentity atomic.Bool
	var contactsDelay atomic.Bool
	contactsEntered := make(chan struct{}, 1)
	contactsRelease := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-contactsRelease:
		default:
			close(contactsRelease)
		}
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			if failIdentity.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"}]`))
		case "/imbox.json":
			_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Imbox","postings":[]}`))
		case "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		case "/contacts.json":
			if contactsDelay.Load() {
				select {
				case contactsEntered <- struct{}{}:
				default:
				}
				<-contactsRelease
				_, _ = w.Write([]byte(`[{"id":1,"name":"Old User Contact","email_address":"old@example.org"}]`))
				return
			}
			_, _ = w.Write([]byte(`[{"id":2,"name":"New User Contact","email_address":"new@example.org"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("tok-1")
	if _, err := eng.SyncOnce(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SaveLocalDraft(DraftRecord{ID: "keep-my-draft", Kind: "compose", BodyMarkdown: "Important unsent text"}); err != nil {
		t.Fatal(err)
	}

	// Same user re-auths while /identity.json transiently fails with 500 -> returns error, hides reads, PRESERVES draft!
	failIdentity.Store(true)
	if err := eng.LoginWithToken("tok-1-refreshed"); err == nil {
		t.Fatal("expected LoginWithToken to return transient /identity.json error")
	}
	if _, err := eng.ListLocalDrafts(); err == nil {
		t.Fatal("expected local drafts hidden while unverified")
	}
	// When /identity.json recovers for the same user, SyncOnce clears identity_unverified and restores drafts intact.
	failIdentity.Store(false)
	if _, err := eng.SyncOnce(t.Context(), false); err != nil {
		t.Fatalf("SyncOnce recovery: %v", err)
	}
	drafts, err := eng.ListLocalDrafts()
	if err != nil || len(drafts) != 1 || drafts[0].ID != "keep-my-draft" {
		t.Fatalf("expected preserved draft after transient error recovery, got %+v, err=%v", drafts, err)
	}

	// 2. Directory cache epoch fence: in-flight ListContacts cleared mid-flight by clearDirectoryCaches must NOT poison cache.
	contactsDelay.Store(true)
	staleDone := make(chan struct{})
	go func() {
		defer close(staleDone)
		_, _ = eng.ListContacts(context.Background(), "")
	}()
	<-contactsEntered
	eng.clearDirectoryCaches()
	contactsDelay.Store(false)
	close(contactsRelease)
	<-staleDone

	freshContacts, err := eng.ListContacts(t.Context(), "")
	if err != nil || len(freshContacts) != 1 || freshContacts[0].EmailAddress != "new@example.org" {
		t.Fatalf("expected fresh contact instead of stale cached contact, got %+v, err=%v", freshContacts, err)
	}

	// 3. External Close() draining queued notification whose OnStoreChanged calls Close() synchronously must not deadlock.
	var engDrain *Engine
	drainCloseDone := make(chan error, 1)
	cbCloseDone := make(chan error, 1)
	var drainOnce sync.Once
	engDrain = openTestEngine(t, srv.URL, &recordingListener{
		onCall: func(ChangeEvent) {
			drainOnce.Do(func() {
				cbCloseDone <- engDrain.Close()
			})
		},
	})
	// Enqueue debounced (non-immediate) notification so Close() enters drain while not yet in callback.
	engDrain.scheduleNotify(ChangeEvent{Kind: "sync", Reason: "queued"}, false)
	time.Sleep(10 * time.Millisecond)
	go func() {
		drainCloseDone <- engDrain.Close()
	}()
	select {
	case err := <-drainCloseDone:
		if err != nil {
			t.Fatalf("external Close during callback drain returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("external Close deadlocked on re-entrant Close during notification drain")
	}
	select {
	case err := <-cbCloseDone:
		if err != nil {
			t.Fatalf("callback Close returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("callback Close did not finish")
	}
}

func TestQuarantinePreservedOnFailedLoginMultiTargetDebounceAndSymlinkGuard(t *testing.T) {
	// 1. Existing quarantine must NOT be cleared when a subsequent login fails/cancels.
	eng := openTestEngine(t, "https://app.hey.com", nil)
	_ = eng.store.BindIdentity(t.Context(), "https://app.hey.com", 10, map[string]string{"user_name": "Old"})
	_ = eng.store.CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID: 11,
		Postings: []store.PostingRecord{{
			ID: 1001, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5001,
			Kind: "topic", Subject: "Quarantined Mail",
		}},
	})
	_ = eng.store.SetMeta(t.Context(), "identity_unverified", "1")
	eng.identityVerified.Store(false)

	// Cancelled/invalid callback must NOT unlock identityVerified.
	if err := eng.CompleteLogin(t.Context(), "heyemail://oauth/callback?code=c&state=bogus"); err == nil {
		t.Fatal("expected error for unknown state")
	}
	if eng.identityVerified.Load() {
		t.Fatal("failed CompleteLogin cleared existing identity quarantine")
	}
	if _, err := eng.GetImboxState(t.Context()); err == nil {
		t.Fatal("expected local reads still blocked under preserved quarantine")
	}

	// 2. Symlink inside CacheDir pointing outside CacheDir is rejected by DownloadAttachment.
	outsideDir := t.TempDir()
	symlinkSubdir := filepath.Join(eng.cfg.CacheDir, "escape-link")
	if err := os.Symlink(outsideDir, symlinkSubdir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	_ = eng.store.SaveTopicEntries(t.Context(), 5001, []store.EntryRecord{{
		ID:       7001,
		TopicID:  5001,
		Kind:     "message",
		BodyHTML: `<action-text-attachment sgid="s1" url="/rails/active_storage/blobs/a.pdf" filename="a.pdf" content-type="application/pdf" filesize="10"></action-text-attachment>`,
		HasBody:  true,
	}}, true)
	if _, err := eng.DownloadAttachment(t.Context(), 7001, "1", filepath.Join(symlinkSubdir, "evil.pdf")); err == nil {
		t.Fatal("expected symlink escape destination to be rejected")
	}
	_ = eng.Close()

	// 3. Debounced events for distinct boxes/topics within 75ms window preserve all targets.
	var mu sync.Mutex
	var got []ChangeEvent
	engNotif := openTestEngine(t, "https://app.hey.com", &recordingListener{
		onCall: func(ev ChangeEvent) {
			mu.Lock()
			got = append(got, ev)
			mu.Unlock()
		},
	})
	engNotif.scheduleNotify(ChangeEvent{Kind: "sync", BoxKind: "imbox"}, false)
	engNotif.scheduleNotify(ChangeEvent{Kind: "sync", BoxKind: "feedbox"}, false)
	engNotif.scheduleNotify(ChangeEvent{Kind: "hydrate", TopicID: 5001}, false)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("expected all 3 distinct box/topic invalidations preserved, got %+v", got)
	}
}

func TestCodexReviewIteration4Regressions(t *testing.T) {
	// 1. Pre-sync draft quarantine across interrupted account switch (user_id not yet bound).
	filesDir := t.TempDir()
	cacheDir := t.TempDir()
	cs := newMemCredStore()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":202,"name":"User B","primary_contact":{"id":200,"name":"User B","email_address":"b@example.com"},"accounts":[{"id":20,"name":"B Account","purpose":"personal","status":"active"}]}`))
		case "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":21,"account_id":20,"kind":"imbox","name":"Imbox"}]`))
		case "/imbox.json":
			_, _ = w.Write([]byte(`{"id":21,"kind":"imbox","name":"Imbox","postings":[]}`))
		case "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		case "/folders.json":
			_, _ = w.Write([]byte(`[{"id":55,"name":"Priority","kind":"label"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng1, err := Open(t.Context(), Config{
		BaseURL:  srv.URL,
		FilesDir: filesDir,
		CacheDir: cacheDir,
	}, cs, nil)
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	if _, err := eng1.SaveLocalDraft(DraftRecord{Kind: "compose", Subject: "User A Secret Draft", BodyMarkdown: "secret"}); err != nil {
		t.Fatalf("SaveLocalDraft: %v", err)
	}
	// Simulate prepareIdentitySwitch + credential write followed by crash before isolateIdentityOnLogin.
	st, err := eng1.prepareIdentitySwitch(t.Context())
	if err != nil {
		t.Fatalf("prepareIdentitySwitch: %v", err)
	}
	if st.hadBoundIdentity || !st.hadLocalDrafts {
		t.Fatalf("unexpected pre-sync switch state: %+v", st)
	}
	if err := eng1.authMgr.LoginWithToken("user-b-token"); err != nil {
		t.Fatalf("LoginWithToken: %v", err)
	}
	// Put a quarantined posting + label on eng1 store as well to test GetThreadLabels/ListLabels guard.
	_ = eng1.store.CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID: 21,
		Postings: []store.PostingRecord{{
			ID: 901, AccountID: 20, BoxID: 21, BoxKind: "imbox", TopicID: 9001, Kind: "topic", Subject: "Secret",
		}},
	})
	_ = eng1.store.SetMeta(t.Context(), "posting_folders:901", "[55]")
	_ = eng1.store.SetMeta(t.Context(), "folder_name:55", "SecretLabel")
	_ = eng1.Close()

	// Reopen: drafts, labels, and postings must remain quarantined until SyncOnce verifies & clears.
	eng2, err := Open(t.Context(), Config{
		BaseURL:  srv.URL,
		FilesDir: filesDir,
		CacheDir: cacheDir,
	}, cs, nil)
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	defer func() { _ = eng2.Close() }()
	if _, err := eng2.ListLocalDrafts(); err == nil {
		t.Fatal("expected ListLocalDrafts blocked after interrupted pre-sync account switch")
	}
	if _, err := eng2.GetThreadLabels(t.Context(), 9001); err == nil {
		t.Fatal("expected GetThreadLabels blocked under identity quarantine")
	}
	if _, err := eng2.ListLabels(t.Context()); err == nil {
		t.Fatal("expected ListLabels blocked under identity quarantine")
	}
	if _, err := eng2.SyncOnce(t.Context(), false); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	draftsAfter, err := eng2.ListLocalDrafts()
	if err != nil {
		t.Fatalf("ListLocalDrafts after sync: %v", err)
	}
	if len(draftsAfter) != 0 {
		t.Fatalf("expected User A pre-sync draft wiped before lifting quarantine, got %+v", draftsAfter)
	}

	// 2. Preserve quarantine when DraftStore.Clear fails during Logout.
	if _, err := eng2.SaveLocalDraft(DraftRecord{Kind: "compose", Subject: "Stay Quarantined"}); err != nil {
		t.Fatalf("SaveLocalDraft 2: %v", err)
	}
	eng2.clearDraftsHook = func() error { return errors.New("disk I/O error") }
	if err := eng2.Logout(); err == nil {
		t.Fatal("expected Logout to propagate draft clear failure")
	}
	if eng2.identityVerified.Load() {
		t.Fatal("identityVerified must stay false when DraftStore.Clear fails")
	}
	uv, _ := eng2.store.GetMeta(t.Context(), "identity_unverified")
	if uv != "1" {
		t.Fatalf("expected identity_unverified=1 preserved after failed draft clear, got %q", uv)
	}
	if _, err := eng2.ListLocalDrafts(); err == nil {
		t.Fatal("expected drafts still blocked while quarantine remains active")
	}
	eng2.clearDraftsHook = nil

	// 3. Listener queue overflow preserves coalesced full-store invalidation.
	gate := make(chan struct{})
	var gateOnce sync.Once
	releaseGate := func() { gateOnce.Do(func() { close(gate) }) }
	t.Cleanup(releaseGate)

	var overflowMu sync.Mutex
	var events []ChangeEvent
	engOverflow := openTestEngine(t, "https://app.hey.com", &recordingListener{
		onCall: func(ev ChangeEvent) {
			if ev.TopicID == 1 && ev.Reason == "blocker" {
				<-gate
			}
			overflowMu.Lock()
			events = append(events, ev)
			overflowMu.Unlock()
		},
	})
	defer func() { _ = engOverflow.Close() }()

	// Block listener on first immediate event, then overflow > 64 distinct topics.
	engOverflow.scheduleNotify(ChangeEvent{Kind: "hydrate", TopicID: 1, Reason: "blocker"}, true)
	time.Sleep(25 * time.Millisecond)
	for i := int64(2); i <= 90; i++ {
		engOverflow.scheduleNotify(ChangeEvent{Kind: "hydrate", TopicID: i, Reason: "burst"}, false)
	}
	releaseGate()

	deadline := time.Now().Add(2 * time.Second)
	sawOverflow := false
	for time.Now().Before(deadline) && !sawOverflow {
		overflowMu.Lock()
		for _, ev := range events {
			if ev.Kind == "sync" && ev.Reason == "overflow" {
				sawOverflow = true
				break
			}
		}
		overflowMu.Unlock()
		if !sawOverflow {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !sawOverflow {
		t.Fatalf("expected coalesced sync/overflow invalidation when >64 distinct events queued; got %d events", len(events))
	}
}

func TestSendMessageReplyPinnedToPrefilledEntryID(t *testing.T) {
	var repliedEntryID int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Sender","primary_contact":{"id":100,"name":"Sender","email_address":"me@example.com"},"accounts":[{"id":10,"name":"Personal","purpose":"personal","status":"active"}],"senders":[{"id":1,"account_id":10,"email_address":"me@example.com","name":"Sender"}]}`))
		case r.URL.Path == "/topics/500.json":
			// Topic already has a newer entry 5002 (and a note 5003), while user prefilled entry 5001!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         500,
				"account_id": 10,
				"name":       "Thread Subject",
				"entries": []map[string]any{
					{"id": 5001, "topic_id": 500, "kind": "message", "subject": "Original"},
					{"id": 5002, "topic_id": 500, "kind": "message", "subject": "Newer"},
					{"id": 5003, "topic_id": 500, "kind": "comment", "subject": "Internal Note"},
				},
			})
		case r.URL.Path == "/entries/5001/replies/new.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"subject": "Re: Original",
				"addressed": map[string]any{
					"to": []string{"alice@example.com"},
				},
			})
		case r.URL.Path == "/entries/5001/replies.json" && r.Method == http.MethodPost:
			repliedEntryID = 5001
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       9901,
				"topic_id": 500,
			})
		case r.URL.Path == "/entries/5002/replies.json" && r.Method == http.MethodPost:
			repliedEntryID = 5002
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       9902,
				"topic_id": 500,
			})
		case strings.HasPrefix(r.URL.Path, "/topics/500/entries"):
			_ = json.NewEncoder(w).Encode([]any{})
		case r.URL.Path == "/messages/9999.json":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 9999, "topic_id": 888})
		case r.URL.Path == "/sent_messages.json":
			_ = json.NewEncoder(w).Encode([]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	if err := eng.LoginWithToken("tok"); err != nil {
		t.Fatalf("LoginWithToken: %v", err)
	}

	// SendMessage with EntryID=5001 must reply to 5001 even though 5002 is newer!
	if _, err := eng.SendMessage(t.Context(), SendMessageRequest{
		Kind:         "reply",
		TopicID:      500,
		EntryID:      5001,
		To:           []string{"alice@example.com"},
		Subject:      "Re: Original",
		BodyMarkdown: "Hello Alice",
	}); err != nil {
		t.Fatalf("SendMessage pinned entry: %v", err)
	}
	if repliedEntryID != 5001 {
		t.Fatalf("expected reply to target prefilled entry 5001, got %d", repliedEntryID)
	}

	// Non-replyable comment entry (5003) must be rejected.
	if _, err := eng.SendMessage(t.Context(), SendMessageRequest{
		Kind:         "reply",
		TopicID:      500,
		EntryID:      5003,
		To:           []string{"alice@example.com"},
		BodyMarkdown: "Nope",
	}); err == nil {
		t.Fatal("expected non-replyable note entry 5003 to be rejected")
	}

	// Entry belonging to a different topic (9999 on topic 888) must be rejected.
	if _, err := eng.SendMessage(t.Context(), SendMessageRequest{
		Kind:         "reply",
		TopicID:      500,
		EntryID:      9999,
		To:           []string{"alice@example.com"},
		BodyMarkdown: "Wrong topic",
	}); err == nil {
		t.Fatal("expected foreign entry_id 9999 to be rejected for topic 500")
	}
}

func TestCodexReviewIteration5Regressions(t *testing.T) {
	// 1. DownloadAttachment blocked under quarantine, ReplyPrefill recipient fallback preserves subject,
	//    watch 409 preserves cursor on failed clock read and failed OnBoxResync, and SearchFiles filters before applying limit.
	var wantDate atomic.Bool
	var imboxHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			if !wantDate.Load() {
				w.Header()["Date"] = nil
			} else {
				w.Header().Set("Date", "Sun, 06 Dec 2026 12:00:00 GMT")
			}
			_, _ = w.Write([]byte(`{"id":10,"name":"Me","primary_contact":{"id":100,"name":"Me","email_address":"me@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case "/topics/5001.json":
			_, _ = w.Write([]byte(`{"id":5001,"account_id":1,"name":"Self Thread","entries":[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T11:00:00Z","creator":{"id":201,"name":"Grace","email_address":"grace@example.org"}}]}`))
		case "/entries/7001/replies/new.json":
			// ok=true with server subject, but all recipient lists empty!
			_, _ = w.Write([]byte(`{"subject":"Server Subject Kept","addressed":{}}`))
		case "/messages/7001.json":
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"Original","content":"<p>Hi</p>","created_at":"2026-12-06T11:00:00Z","creator":{"id":201,"name":"Grace","email_address":"grace@example.org"},"addressed":{"directly":[{"id":201,"name":"Grace","email_address":"grace@example.org"}]}}`))
		case "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"account_id":1,"kind":"imbox","name":"Imbox","posting_changes_url":"https://app.hey.com/boxes/11/postings/changes.json?since=2026-12-06T12:00:00Z&v=v2"}]`))
		case "/boxes/11/postings/changes.json":
			// Trigger 409 FullSyncRequired.
			w.WriteHeader(http.StatusConflict)
		case "/imbox.json":
			imboxHits.Add(1)
			// Fail resync so OnBoxResync returns error and old box.Cursor must be kept!
			http.Error(w, "resync unavailable", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	if _, err := eng.syncer.VerifyAndBind(t.Context()); err != nil {
		t.Fatalf("VerifyAndBind: %v", err)
	}

	// Seed 2 attachments (older one matches "invoice", newer one does not) and test SearchFiles(limit=1).
	_ = eng.store.SaveTopicEntries(t.Context(), 5001, []store.EntryRecord{
		{
			ID:        7002,
			TopicID:   5001,
			AccountID: 1,
			Kind:      "message",
			Subject:   "Recent Noise",
			BodyHTML:  `<action-text-attachment sgid="s2" url="/rails/active_storage/blobs/noise.txt" filename="noise.txt" content-type="text/plain" filesize="10"></action-text-attachment>`,
			CreatedAt: "2026-12-06T12:00:00Z",
			HasBody:   true,
		},
		{
			ID:        7001,
			TopicID:   5001,
			AccountID: 1,
			Kind:      "message",
			Subject:   "Older Invoice",
			BodyHTML:  `<action-text-attachment sgid="s1" url="/rails/active_storage/blobs/invoice-2026.pdf" filename="invoice-2026.pdf" content-type="application/pdf" filesize="10"></action-text-attachment>`,
			CreatedAt: "2026-12-06T10:00:00Z",
			HasBody:   true,
		},
	}, true)

	found, err := eng.SearchFiles(t.Context(), "invoice", 1)
	if err != nil || len(found) != 1 || found[0].Filename != "invoice-2026.pdf" {
		t.Fatalf("SearchFiles(invoice, 1) = %+v, err=%v", found, err)
	}

	// ReplyPrefill keeps server subject AND derives fallback recipients when prefill.Addressed is empty.
	prefill, err := eng.ReplyPrefill(t.Context(), 5001)
	if err != nil {
		t.Fatalf("ReplyPrefill: %v", err)
	}
	if prefill.Subject != "Server Subject Kept" {
		t.Fatalf("expected server subject preserved, got %q", prefill.Subject)
	}
	if len(prefill.To) != 1 || prefill.To[0] != "grace@example.org" {
		t.Fatalf("expected fallback recipient grace@example.org, got %+v", prefill.To)
	}

	// 409 recovery with failed serverClockCutoff must fail WITHOUT rebuilding box or mutating cursor.
	wb := &WatchedBox{
		ID:     11,
		Kind:   "imbox",
		Name:   "Imbox",
		Cursor: hey.PostingChangesCursor{Since: "old-cursor-since", Version: "v1"},
	}
	ws := NewWatchSyncer(eng.syncer)
	if err := eng.readWatchedBox(t.Context(), ws, wb); err == nil {
		t.Fatal("expected readWatchedBox to fail when serverClockCutoff lacks Date header")
	}
	if imboxHits.Load() != 0 {
		t.Fatalf("expected no box rebuild when server clock failed, got %d /imbox.json hits", imboxHits.Load())
	}
	if wb.Cursor.Since != "old-cursor-since" || wb.Cursor.Version != "v1" {
		t.Fatalf("expected old box.Cursor preserved after clock failure, got %+v", wb.Cursor)
	}

	// 409 recovery keeps old box.Cursor when clock succeeds and OnBoxResync fails.
	wantDate.Store(true)
	if err := eng.readWatchedBox(t.Context(), ws, wb); err == nil {
		t.Fatal("expected readWatchedBox to fail when OnBoxResync fails")
	}
	if imboxHits.Load() == 0 {
		t.Fatal("expected /imbox.json rebuild attempt when server clock succeeded")
	}
	if wb.Cursor.Since != "old-cursor-since" || wb.Cursor.Version != "v1" {
		t.Fatalf("expected old box.Cursor preserved after failed OnBoxResync, got %+v", wb.Cursor)
	}

	// DownloadAttachment must reject reads while identityVerified is false.
	eng.identityVerified.Store(false)
	if _, err := eng.DownloadAttachment(t.Context(), 7001, "1", ""); err == nil {
		t.Fatal("expected DownloadAttachment blocked under identity quarantine")
	}
	eng.identityVerified.Store(true)
}

func TestCodexReviewIteration6Regressions(t *testing.T) {
	// 1. Cancelled CompleteLogin restores durable identity_unverified across reopen.
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var relOnce sync.Once
	doRelease := func() { relOnce.Do(func() { close(release) }) }
	t.Cleanup(doRelease)

	var includeSecondBox atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/identity.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case "/oauth/tokens":
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			http.Error(w, "slow", http.StatusRequestTimeout)
		case "/rails/active_storage/blobs/p1":
			_, _ = w.Write([]byte("FIRST-IMAGE-BYTES"))
		case "/rails/active_storage/blobs/p2":
			_, _ = w.Write([]byte("SECOND-IMAGE-BYTES"))
		case "/contacts.json":
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("page") {
			case "1", "":
				_, _ = w.Write([]byte(`[{"id":1,"name":"Alice","email_address":"alice@example.org"},{"id":2,"name":"Bob","email_address":"bob@example.org"}]`))
			case "2":
				_, _ = w.Write([]byte(`[{"id":3,"name":"Zoe Page Two","email_address":"zoe@example.org"}]`))
			default:
				_, _ = w.Write([]byte(`[]`))
			}
		case "/boxes.json":
			w.Header().Set("Content-Type", "application/json")
			if includeSecondBox.Load() {
				_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox","posting_changes_url":"https://app.hey.com/boxes/11/postings/changes.json?since=server-s1&v=1"},{"id":12,"kind":"feedbox","name":"The Feed","posting_changes_url":"https://app.hey.com/boxes/12/postings/changes.json?since=feed-s1&v=1"}]`))
			} else {
				_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox","posting_changes_url":"https://app.hey.com/boxes/11/postings/changes.json?since=server-s1&v=1"}]`))
			}
		case "/imbox.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Imbox","posting_changes_url":"https://app.hey.com/boxes/11/postings/changes.json?since=server-s1&v=1","postings":[]}`))
		case "/feedbox.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":12,"kind":"feedbox","name":"The Feed","posting_changes_url":"https://app.hey.com/boxes/12/postings/changes.json?since=feed-s1&v=1","postings":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	filesDir := t.TempDir()
	cacheDir := t.TempDir()
	cs := newMemCredStore()
	eng1, err := Open(t.Context(), Config{
		BaseURL:  srv.URL,
		FilesDir: filesDir,
		CacheDir: cacheDir,
	}, cs, nil)
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	_ = eng1.LoginWithToken("existing-tok")
	_ = eng1.store.BindIdentity(t.Context(), srv.URL, 10, map[string]string{"user_name": "Ada"})
	_ = eng1.store.CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID: 11,
		Postings: []store.PostingRecord{{
			ID: 1001, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5001,
			Kind: "topic", Subject: "Existing Cached Thread",
		}},
	})

	authURL, err := eng1.BeginLogin("heyemail://oauth/callback")
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	state := authURL[strings.Index(authURL, "state=")+6:]
	if amp := strings.IndexByte(state, '&'); amp >= 0 {
		state = state[:amp]
	}
	cb := "heyemail://oauth/callback?code=c1&state=" + state

	loginCtx, cancelLogin := context.WithCancel(context.Background())
	loginDone := make(chan error, 1)
	go func() {
		loginDone <- eng1.CompleteLogin(loginCtx, cb)
	}()
	<-entered
	cancelLogin()
	if err := <-loginDone; err == nil {
		t.Fatal("expected cancelled CompleteLogin to return error")
	}
	doRelease()

	if !eng1.identityVerified.Load() {
		t.Fatal("expected identityVerified restored after cancelled CompleteLogin")
	}
	uv, _ := eng1.store.GetMeta(t.Context(), "identity_unverified")
	if uv != "" {
		t.Fatalf("expected durable identity_unverified cleared after cancelled CompleteLogin, got %q", uv)
	}
	_ = eng1.Close()

	// Reopen: returning user's cached mail must still be readable!
	eng2, err := Open(t.Context(), Config{
		BaseURL:  srv.URL,
		FilesDir: filesDir,
		CacheDir: cacheDir,
	}, cs, nil)
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	defer func() { _ = eng2.Close() }()
	if imbox, err := eng2.GetImboxState(t.Context()); err != nil || imbox.LocalCount != 1 {
		t.Fatalf("expected returning user cache readable after reopen, got %+v, err=%v", imbox, err)
	}

	// 2. Two same-named attachments in one message get distinct cache paths.
	_ = eng2.store.SaveTopicEntries(t.Context(), 5001, []store.EntryRecord{{
		ID:        7001,
		TopicID:   5001,
		AccountID: 1,
		Kind:      "message",
		Subject:   "Photos",
		BodyHTML: `<action-text-attachment sgid="a1" url="/rails/active_storage/blobs/p1" filename="photo.jpg" content-type="image/jpeg" filesize="17"></action-text-attachment>` +
			`<action-text-attachment sgid="a2" url="/rails/active_storage/blobs/p2" filename="photo.jpg" content-type="image/jpeg" filesize="18"></action-text-attachment>`,
		HasBody: true,
	}}, true)

	att1, err := eng2.DownloadAttachment(t.Context(), 7001, "1", "")
	if err != nil {
		t.Fatalf("DownloadAttachment 1: %v", err)
	}
	att2, err := eng2.DownloadAttachment(t.Context(), 7001, "2", "")
	if err != nil {
		t.Fatalf("DownloadAttachment 2: %v", err)
	}
	if att1.Path == att2.Path {
		t.Fatalf("expected distinct paths for same-named attachments, both got %q", att1.Path)
	}
	b1, err := os.ReadFile(att1.Path)
	if err != nil || string(b1) != "FIRST-IMAGE-BYTES" {
		t.Fatalf("attachment 1 corrupted or overwritten: %q, err=%v", string(b1), err)
	}
	b2, err := os.ReadFile(att2.Path)
	if err != nil || string(b2) != "SECOND-IMAGE-BYTES" {
		t.Fatalf("attachment 2 corrupted: %q, err=%v", string(b2), err)
	}

	// 3. Multi-page SearchContacts reads past page 1.
	contacts, err := eng2.SearchContacts(t.Context(), "", 3)
	if err != nil || len(contacts) != 3 {
		t.Fatalf("expected 3 contacts across page 1+2, got %+v, err=%v", contacts, err)
	}
	if contacts[2].EmailAddress != "zoe@example.org" {
		t.Fatalf("expected page 2 contact zoe@example.org, got %+v", contacts[2])
	}

	// 4. Watch box rediscovery keeps live cursors for tracked boxes while adding newly discovered boxes.
	tracked, err := eng2.discoverWatchedBoxes(t.Context())
	if err != nil || len(tracked) != 1 {
		t.Fatalf("discoverWatchedBoxes initial = %+v, err=%v", tracked, err)
	}
	tracked[11].Cursor.Since = "live-in-memory-cursor"
	includeSecondBox.Store(true)
	if added, err := eng2.refreshWatchedBoxes(t.Context(), tracked); err != nil || !added {
		t.Fatalf("refreshWatchedBoxes: added=%v err=%v", added, err)
	}
	if len(tracked) != 2 || tracked[12] == nil || tracked[12].Cursor.Since != "feed-s1" {
		t.Fatalf("expected newly discovered box 12 in tracked map, got %+v", tracked)
	}
	if tracked[11].Cursor.Since != "live-in-memory-cursor" {
		t.Fatalf("expected live cursor preserved on box 11, got %+v", tracked[11].Cursor)
	}
	if dbBox12, ok, err := eng2.store.BoxByID(t.Context(), 12); err != nil || !ok || dbBox12.FeedSince != "feed-s1" {
		t.Fatalf("expected newly discovered box 12 persisted in SQLite with FeedSince=feed-s1, got ok=%v box=%+v err=%v", ok, dbBox12, err)
	}

	// 5. Logout clears both default attachments AND custom-destination SaveAttachment downloads,
	//    while leaving unrelated files untouched.
	customDest := filepath.Join(filesDir, "exports", "custom-download.jpg")
	unrelated := filepath.Join(filesDir, "notes", "keep.txt")
	_ = os.MkdirAll(filepath.Dir(unrelated), 0o700)
	_ = os.WriteFile(unrelated, []byte("keep me"), 0o600)
	if _, err := eng2.DownloadAttachment(t.Context(), 7001, "1", customDest); err != nil {
		t.Fatalf("DownloadAttachment custom dest: %v", err)
	}
	if err := eng2.Logout(); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if _, err := os.Stat(att1.Path); !os.IsNotExist(err) {
		t.Fatalf("expected managed cached attachment %q deleted on Logout, err=%v", att1.Path, err)
	}
	if _, err := os.Stat(att2.Path); !os.IsNotExist(err) {
		t.Fatalf("expected managed cached attachment %q deleted on Logout, err=%v", att2.Path, err)
	}
	if _, err := os.Stat(customDest); !os.IsNotExist(err) {
		t.Fatalf("expected custom-dest download %q purged on Logout, err=%v", customDest, err)
	}
	if data, err := os.ReadFile(unrelated); err != nil || string(data) != "keep me" {
		t.Fatalf("expected unrelated file %q preserved across Logout, got %q err=%v", unrelated, string(data), err)
	}
}

func TestCodexReviewIteration7Regressions(t *testing.T) {
	// 1. Box initialized first by watch discovery still gets head-synced and backfilled by SyncOnce,
	//    while preserving the watch checkpoint.
	// 2. 409 recovery refreshes feed version using the box's account scope (AccountID=2).
	var scopedBoxesListHit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			w.Header().Set("Date", "Sun, 06 Dec 2026 12:00:00 GMT")
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"},{"id":2,"name":"Work","purpose":"work","status":"active"}]}`))
		case "/boxes.json":
			if strings.Contains(r.URL.RawQuery, "account_id=2") {
				scopedBoxesListHit.Store(true)
				_, _ = w.Write([]byte(`[{"id":22,"kind":"imbox","name":"Work Imbox","posting_changes_url":"https://app.hey.com/boxes/22/postings/changes.json?since=list-s2&v=v9"}]`))
				return
			}
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Personal Imbox","posting_changes_url":"https://app.hey.com/boxes/11/postings/changes.json?since=watch-t2&v=v1"}]`))
		case "/imbox.json":
			if strings.Contains(r.URL.RawQuery, "account_id=2") {
				_, _ = w.Write([]byte(`{"id":22,"kind":"imbox","name":"Work Imbox","posting_changes_url":"https://app.hey.com/boxes/22/postings/changes.json?since=old-work&v=v9","postings":[]}`))
				return
			}
			if r.URL.Query().Get("page") == "2" {
				_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Personal Imbox","postings":[{"id":1002,"account_id":1,"box_id":11,"kind":"topic","name":"Page 2 Old Mail","app_url":"https://app.hey.com/topics/5002","active_at":"2026-12-01T10:00:00Z","created_at":"2026-12-01T10:00:00Z","visible_entry_count":1}]}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":11,"kind":"imbox","name":"Personal Imbox","next_history_url":"%s/imbox.json?page=2","posting_changes_url":"https://app.hey.com/boxes/11/postings/changes.json?since=older-head&v=v1","postings":[{"id":1001,"account_id":1,"box_id":11,"kind":"topic","name":"Page 1 Existing Mail","app_url":"https://app.hey.com/topics/5001","active_at":"2026-12-05T10:00:00Z","created_at":"2026-12-05T10:00:00Z","visible_entry_count":1}]}`, "https://app.hey.com")
		case "/laterbox.json", "/reply_later.json", "/asidebox.json", "/set_aside.json", "/feedbox.json", "/trailbox.json", "/bubblebox.json", "/clearances.json":
			_, _ = w.Write([]byte(`{"postings":[],"clearances":[]}`))
		case "/boxes/11/postings/changes.json":
			w.Header().Set("Link", `<`+r.URL.Path+`?since=watch-t2&v=v1>; rel="next"`)
			_, _ = w.Write([]byte(`{"added":[],"updated":[],"deleted":[]}`))
		case "/boxes/22/postings/changes.json":
			since := r.URL.Query().Get("since")
			v := r.URL.Query().Get("v")
			if since == "expired-work" || v != "v9" {
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.Header().Set("Link", `<`+r.URL.Path+`?since=2026-12-06T12%3A01%3A00Z&v=v9>; rel="next"`)
			_, _ = w.Write([]byte(`{"added":[{"id":2001,"account_id":2,"box_id":22,"kind":"topic","name":"Work Update","app_url":"https://app.hey.com/topics/6001","observed_at":"2026-12-06T12:01:00Z","active_at":"2026-12-06T12:01:00Z","created_at":"2026-12-06T12:01:00Z"}],"updated":[],"deleted":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	if _, err := eng.syncer.VerifyAndBind(t.Context()); err != nil {
		t.Fatalf("VerifyAndBind: %v", err)
	}

	// 1. Watch discovery initializes box 11 (and 22) BEFORE head sync runs.
	tracked, err := eng.discoverWatchedBoxes(t.Context())
	if err != nil {
		t.Fatalf("discoverWatchedBoxes: %v", err)
	}
	if tracked[22] == nil || tracked[22].AccountID != 2 {
		t.Fatalf("expected linked account box 22 discovered with AccountID=2, got %+v", tracked[22])
	}

	// SyncOnce/DiscoverAndRefreshBoxes must still backfill head page + page 2 for box 11,
	// rather than taking the incremental-only branch, while preserving watch-t2 checkpoint!
	if _, err := eng.syncer.DiscoverAndRefreshBoxes(t.Context(), []int64{1}, false); err != nil {
		t.Fatalf("DiscoverAndRefreshBoxes: %v", err)
	}
	db11, ok, err := eng.store.BoxByID(t.Context(), 11)
	if err != nil || !ok || db11.FeedSince != "watch-t2" || db11.NextHistoryURL == "" {
		t.Fatalf("expected box 11 head-synced with NextHistoryURL and preserved FeedSince=watch-t2, got ok=%v box=%+v err=%v", ok, db11, err)
	}
	if imbox, err := eng.GetImboxState(t.Context()); err != nil || imbox.LocalCount < 1 {
		t.Fatalf("expected Page 1 existing mail indexed, got %+v, err=%v", imbox, err)
	}
	if didWork, _, _, sErr := eng.syncer.Step(t.Context(), []int64{1}, map[int64]bool{}); sErr != nil || !didWork {
		t.Fatalf("expected Step to backfill page 2 for watch-first box, didWork=%v err=%v", didWork, sErr)
	}
	if imbox, err := eng.GetImboxState(t.Context()); err != nil || imbox.LocalCount < 2 {
		t.Fatalf("expected Page 2 existing mail backfilled, got %+v, err=%v", imbox, err)
	}

	// 2. Linked-account 409 recovery uses account 2 scope and picks up v=v9.
	ws := NewWatchSyncer(eng.syncer)
	workBox := &WatchedBox{
		ID:        22,
		AccountID: 2,
		Kind:      "imbox",
		Name:      "Work Imbox",
		Cursor:    hey.PostingChangesCursor{Since: "expired-work", Version: "v1"},
	}
	if err := eng.readWatchedBox(t.Context(), ws, workBox); err != nil {
		t.Fatalf("readWatchedBox linked account 409 recovery: %v", err)
	}
	if !scopedBoxesListHit.Load() {
		t.Fatal("expected 409 recovery to query /boxes.json in account 2 scope")
	}
	if workBox.Cursor.Version != "v9" || workBox.Cursor.Since != "2026-12-06T12:01:00Z" {
		t.Fatalf("expected workBox cursor recovered to v9 / 2026-12-06T12:01:00Z, got %+v", workBox.Cursor)
	}
}

func TestCodexReviewIteration8Regressions(t *testing.T) {
	// 1. In-flight SaveLocalDraft paused across Logout cannot write previous user's draft back.
	// 2. Switching users on a reused Engine resets SDK's memoized DefaultSenderID.
	var activeUser atomic.Int64
	activeUser.Store(1)
	var mu sync.Mutex
	var sentBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			if activeUser.Load() == 1 {
				_, _ = w.Write([]byte(`{"id":10,"name":"User One","primary_contact":{"id":100,"name":"User One","email_address":"u1@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}],"senders":[{"id":101,"account_id":1,"name":"User One","email_address":"u1@example.com","default":true,"name_tag":"<p>-- User1</p>"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"id":20,"name":"User Two","primary_contact":{"id":200,"name":"User Two","email_address":"u2@example.com"},"accounts":[{"id":2,"name":"Personal","purpose":"personal","status":"active"}],"senders":[{"id":202,"account_id":2,"name":"User Two","email_address":"u2@example.com","default":true,"name_tag":"<p>-- User2</p>"}]}`))
			}
		case "/messages.json":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			sentBodies = append(sentBodies, string(raw))
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":9001,"topic_id":7001,"delayed":false}`))
		case "/sent_messages.json":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("u1-tok")

	// Send compose as User 1 -> memoizes DefaultSenderID=101 on SDK client.
	if _, err := eng.SendMessage(t.Context(), SendMessageRequest{
		Kind:         "compose",
		To:           []string{"bob@example.com"},
		Subject:      "U1",
		BodyMarkdown: "From U1",
	}); err != nil {
		t.Fatalf("SendMessage U1: %v", err)
	}

	// Pause SaveLocalDraft right before identityResetMu.RLock, run Logout, then resume SaveLocalDraft.
	draftEntered := make(chan struct{})
	draftRelease := make(chan struct{})
	var draftRelOnce sync.Once
	releaseDraft := func() { draftRelOnce.Do(func() { close(draftRelease) }) }
	t.Cleanup(releaseDraft)

	eng.beforeDraftSaveHook = func() {
		close(draftEntered)
		<-draftRelease
	}
	draftDone := make(chan error, 1)
	go func() {
		_, err := eng.SaveLocalDraft(DraftRecord{ID: "u1-stale", Kind: "compose", Subject: "U1 Secret"})
		draftDone <- err
	}()
	<-draftEntered
	if err := eng.Logout(); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	releaseDraft()
	if err := <-draftDone; err == nil {
		t.Fatal("expected SaveLocalDraft fenced across Logout to fail")
	}
	eng.beforeDraftSaveHook = nil

	// Switch to User 2 on the same Engine -> must NOT keep User 1's draft OR User 1's memoized DefaultSenderID=101!
	activeUser.Store(2)
	if err := eng.LoginWithToken("u2-tok"); err != nil {
		t.Fatalf("LoginWithToken U2: %v", err)
	}
	if drafts, err := eng.ListLocalDrafts(); err != nil || len(drafts) != 0 {
		t.Fatalf("expected no stale U1 draft visible to U2, got %+v, err=%v", drafts, err)
	}
	if _, err := eng.SendMessage(t.Context(), SendMessageRequest{
		Kind:         "compose",
		To:           []string{"bob@example.com"},
		Subject:      "U2",
		BodyMarkdown: "From U2",
	}); err != nil {
		t.Fatalf("SendMessage U2: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sentBodies) != 2 {
		t.Fatalf("expected 2 sent bodies, got %d", len(sentBodies))
	}
	if !strings.Contains(sentBodies[1], "User2") || strings.Contains(sentBodies[1], "User1") {
		t.Fatalf("expected User 2 message to use reset DefaultSenderID/NameTag (-- User2), got %s", sentBodies[1])
	}
}

func TestCodexReviewIteration9Regressions(t *testing.T) {
	// 1. In-flight DownloadAttachment paused across Logout cannot publish/leave file behind.
	// 2. DownloadAttachment to pre-existing unrelated file refuses overwrite and Logout leaves it intact.
	// 3. Feed update superseding in-flight HydrateTopic keeps hydrated=0 so stale snapshot is rejected.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/identity.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case "/rails/active_storage/blobs/doc.pdf":
			_, _ = w.Write([]byte("%PDF-1.4 payload"))
		case "/rails/active_storage/blobs/missing.pdf":
			http.NotFound(w, r)
		case "/topics/5001/entries.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T10:00:00Z"}]`))
		case "/messages/7001.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"Subj","content":"<p>Old snapshot</p>","created_at":"2026-12-06T10:00:00Z"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	if _, err := eng.syncer.VerifyAndBind(t.Context()); err != nil {
		t.Fatalf("VerifyAndBind: %v", err)
	}

	// Seed entry with two attachments: doc.pdf (200) and missing.pdf (404).
	_ = eng.store.UpsertBoxes(t.Context(), []store.BoxRecord{{ID: 11, AccountID: 1, Kind: "imbox", Name: "Imbox", FeedSince: "s1", FullySynced: true}})
	_ = eng.store.CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID: 11,
		Postings: []store.PostingRecord{{
			ID: 1001, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5001,
			Kind: "topic", Subject: "Subj", EntryCount: 1, ActiveAt: "2026-12-06T10:00:00Z",
		}},
	})
	_ = eng.store.SaveTopicEntries(t.Context(), 5001, []store.EntryRecord{{
		ID:        7001,
		TopicID:   5001,
		AccountID: 1,
		Kind:      "message",
		BodyHTML: `<action-text-attachment sgid="s1" url="/rails/active_storage/blobs/doc.pdf" filename="doc.pdf" content-type="application/pdf" filesize="16"></action-text-attachment>` +
			`<action-text-attachment sgid="s2" url="/rails/active_storage/blobs/missing.pdf" filename="missing.pdf" content-type="application/pdf" filesize="16"></action-text-attachment>`,
		HasBody: true,
	}}, false)

	// Case 3: In-flight hydration superseded by feed update must NOT overwrite hydrated=0 with stale snapshot.
	hEntered := make(chan struct{})
	hRelease := make(chan struct{})
	var hRelOnce sync.Once
	releaseH := func() { hRelOnce.Do(func() { close(hRelease) }) }
	t.Cleanup(releaseH)

	eng.beforeSaveCommitHook = func() {
		close(hEntered)
		<-hRelease
	}
	hDone := make(chan error, 1)
	go func() {
		_, err := eng.HydrateTopic(context.Background(), 5001, true)
		hDone <- err
	}()
	<-hEntered
	// Simulate feed update advancing entry_count & active_at -> marks hydrated=0 and advances topicGen.
	_ = eng.syncer.ApplyWatchFeedStrict(t.Context(), &WatchedBox{ID: 11, Kind: "imbox", Cursor: hey.PostingChangesCursor{Since: "s1"}}, "s1", &hey.PostingChanges{
		Added: []generated.Posting{{
			Id:                1001,
			AccountId:         1,
			BoxId:             11,
			Kind:              "topic",
			Name:              "Subj",
			AppUrl:            "https://app.hey.com/topics/5001",
			ActiveAt:          time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC),
			VisibleEntryCount: 2,
		}},
		NextCursor: &hey.PostingChangesCursor{Since: "s2"},
	})
	releaseH()
	if err := <-hDone; err != nil {
		t.Fatalf("HydrateTopic: %v", err)
	}
	eng.beforeSaveCommitHook = nil

	p, ok, _ := eng.store.PostingByTopicID(t.Context(), 5001)
	if !ok || p.Hydrated {
		t.Fatalf("expected posting hydrated=false after feed update superseded in-flight hydration, got %+v", p)
	}

	// Case 2: Existing unrelated file at custom destPath is neither overwritten nor deleted on Logout.
	existingPath := filepath.Join(eng.cfg.FilesDir, "user-important.pdf")
	_ = os.WriteFile(existingPath, []byte("KEEP-ORIGINAL"), 0o600)
	if _, err := eng.DownloadAttachment(t.Context(), 7001, "1", existingPath); err == nil {
		t.Fatal("expected DownloadAttachment to refuse overwriting existing unrelated file")
	}
	if _, err := eng.DownloadAttachment(t.Context(), 7001, "2", filepath.Join(eng.cfg.FilesDir, "missing.pdf")); err == nil {
		t.Fatal("expected failed 404 download to return error")
	}

	// Case 1: In-flight DownloadAttachment paused right before publish across Logout fails cleanly and leaves no file.
	pubEntered := make(chan struct{})
	pubRelease := make(chan struct{})
	var pubRelOnce sync.Once
	releasePub := func() { pubRelOnce.Do(func() { close(pubRelease) }) }
	t.Cleanup(releasePub)

	customOut := filepath.Join(eng.cfg.FilesDir, "exports", "post-logout.pdf")
	eng.beforeAttachmentPublishHook = func() {
		close(pubEntered)
		<-pubRelease
	}
	dlDone := make(chan error, 1)
	go func() {
		_, err := eng.DownloadAttachment(context.Background(), 7001, "1", customOut)
		dlDone <- err
	}()
	<-pubEntered
	if err := eng.Logout(); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	releasePub()
	if err := <-dlDone; err == nil {
		t.Fatal("expected in-flight DownloadAttachment fenced across Logout to fail")
	}
	eng.beforeAttachmentPublishHook = nil
	if _, err := os.Stat(customOut); !os.IsNotExist(err) {
		t.Fatalf("expected post-logout download file %q not published, err=%v", customOut, err)
	}
	if data, err := os.ReadFile(existingPath); err != nil || string(data) != "KEEP-ORIGINAL" {
		t.Fatalf("expected pre-existing file %q untouched by failed download & Logout, got %q err=%v", existingPath, string(data), err)
	}

	// Case 4: On-demand HydrateTopic/GetThread before first SyncOnce binds identity so SyncOnce preserves local drafts!
	engPreSync := openTestEngine(t, srv.URL, nil)
	defer func() { _ = engPreSync.Close() }()
	_ = engPreSync.LoginWithToken("tok-presync")
	if _, err := engPreSync.SaveLocalDraft(DraftRecord{ID: "pre-sync-keep", Kind: "compose", Subject: "Keep Me"}); err != nil {
		t.Fatalf("SaveLocalDraft: %v", err)
	}
	if n, err := engPreSync.HydrateTopic(t.Context(), 5001, true); err != nil || n == 0 {
		t.Fatalf("on-demand HydrateTopic before SyncOnce = (%d, %v)", n, err)
	}
	if uid, err := engPreSync.store.GetMeta(t.Context(), "user_id"); err != nil || uid == "" {
		t.Fatalf("expected on-demand HydrateTopic to bind store user_id, got %q, err=%v", uid, err)
	}
	// Subsequent VerifyAndBind / SyncOnce must NOT treat the on-demand entry write as ErrIdentityMismatch!
	if _, err := engPreSync.syncer.VerifyAndBind(t.Context()); err != nil {
		t.Fatalf("VerifyAndBind after on-demand HydrateTopic failed (would wipe drafts): %v", err)
	}
	if drafts, err := engPreSync.ListLocalDrafts(); err != nil || len(drafts) != 1 || drafts[0].ID != "pre-sync-keep" {
		t.Fatalf("expected pre-sync draft preserved after on-demand hydration, got %+v, err=%v", drafts, err)
	}
}

func TestFinalGate2ReAuditFixes(t *testing.T) {
	// 1. Open quarantines existing store when stored base_url != cfg.BaseURL.
	filesDir := t.TempDir()
	cacheDir := t.TempDir()
	cs := newMemCredStore()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	engA, err := Open(t.Context(), Config{
		BaseURL:  "https://server-a.example",
		FilesDir: filesDir,
		CacheDir: cacheDir,
	}, cs, nil)
	if err != nil {
		t.Fatalf("Open A: %v", err)
	}
	if err := engA.store.BindIdentity(t.Context(), "https://server-a.example", 10, map[string]string{"user_name": "Ada"}); err != nil {
		t.Fatalf("BindIdentity: %v", err)
	}
	if _, err := engA.SaveLocalDraft(DraftRecord{ID: "d-server-a", Kind: "compose", Subject: "Server A Secret"}); err != nil {
		t.Fatalf("SaveLocalDraft: %v", err)
	}
	_ = engA.store.CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID: 11,
		Postings: []store.PostingRecord{{
			ID: 1001, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5001,
			Kind: "topic", Subject: "Server A Mail",
		}},
	})
	_ = engA.Close()

	engB, err := Open(t.Context(), Config{
		BaseURL:  srv.URL,
		FilesDir: filesDir,
		CacheDir: cacheDir,
	}, cs, nil)
	if err != nil {
		t.Fatalf("Open B: %v", err)
	}
	defer func() { _ = engB.Close() }()
	if engB.identityVerified.Load() {
		t.Fatal("expected identityVerified=false on Open with mismatched base_url")
	}
	if uv, _ := engB.store.GetMeta(t.Context(), "identity_unverified"); uv != "1" {
		t.Fatalf("expected identity_unverified=1 persisted on base_url mismatch, got %q", uv)
	}
	if _, err := engB.GetImboxState(t.Context()); err == nil {
		t.Fatal("expected GetImboxState blocked under base_url mismatch quarantine")
	}
	if _, err := engB.ListLocalDrafts(); err == nil {
		t.Fatal("expected ListLocalDrafts blocked under base_url mismatch quarantine")
	}

	// 3. RenderThreadHTML propagates hydration error when no cached thread exists.
	engB.identityVerified.Store(true)
	if _, err := engB.RenderThreadHTML(t.Context(), ThreadHTMLRequest{TopicID: 9876}); err == nil {
		t.Fatal("expected RenderThreadHTML to return hydration error for missing uncached topic 9876")
	}

	// 2. Watch doorbells for boxes already waiting on retry backoff coalesce without bypassing backoff.
	unread := map[int64]bool{11: true}
	retryScheduled := false
	readCalls := 0
	if err := dispatchBoxDoorbell(unread, 11, func() { retryScheduled = true }, func() error {
		readCalls++
		return nil
	}); err != nil {
		t.Fatalf("dispatchBoxDoorbell(unread): %v", err)
	}
	if !retryScheduled || readCalls != 0 {
		t.Fatalf("expected unread doorbell coalesced onto retry timer with 0 reads, got retryScheduled=%v readCalls=%d", retryScheduled, readCalls)
	}
	if err := dispatchBoxDoorbell(unread, 12, func() { retryScheduled = true }, func() error {
		readCalls++
		return nil
	}); err != nil {
		t.Fatalf("dispatchBoxDoorbell(ready): %v", err)
	}
	if readCalls != 1 {
		t.Fatalf("expected non-unread box 12 to trigger 1 read, got %d", readCalls)
	}
}

func TestBubbleUpAtSlotSyncListAndOutbox(t *testing.T) {
	tue := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	sat := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	sun := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	mon := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	slotCases := []struct {
		now          time.Time
		slot         string
		onDate       string
		firstWeekDay time.Weekday
		want         string
	}{
		{tue, "now", "", time.Monday, ""},
		{tue, "later_today", "", time.Monday, "2026-12-08T18:00:00Z"},
		{tue, "tomorrow", "", time.Monday, "2026-12-09T08:00:00Z"},
		{tue, "weekend", "", time.Monday, "2026-12-12T08:00:00Z"},
		{sat, "weekend", "", time.Monday, "2026-12-19T08:00:00Z"},
		{tue, "next_week", "", time.Monday, "2026-12-14T08:00:00Z"},
		{tue, "next_week", "", time.Sunday, "2026-12-13T08:00:00Z"},
		{mon, "next_week", "", time.Monday, "2026-12-21T08:00:00Z"},
		{sun, "next_week", "", time.Monday, "2026-12-14T08:00:00Z"},
		{sun, "next_week", "", time.Sunday, "2026-12-20T08:00:00Z"},
		{tue, "on_date", "2026-12-08", time.Monday, "2026-12-08T18:00:00Z"},
		{tue, "on_date", "2026-12-20", time.Monday, "2026-12-20T08:00:00Z"},
	}
	for _, tc := range slotCases {
		got, err := bubbleUpAtForSlot(tc.now, tc.slot, tc.onDate, tc.firstWeekDay)
		if err != nil || got != tc.want {
			t.Fatalf("bubbleUpAtForSlot(%s, %q, %q, %v) = %q, err=%v; want %q", tc.now.Format("2006-01-02"), tc.slot, tc.onDate, tc.firstWeekDay, got, err, tc.want)
		}
	}

	sdkPosting := generated.Posting{
		Id: 501,
		BubbleUpSchedule: generated.BubbleUpSchedule{
			BubbleUpAt: time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC),
			SurpriseMe: true,
		},
	}
	if rec := PostingToStoreRecord(sdkPosting, 16, "bubblebox", 1); rec.BubbleUpAt != "2026-12-09T08:00:00Z" || !rec.BubbleUpSurprise {
		t.Fatalf("PostingToStoreRecord BubbleUp = %+v", rec)
	}

	nestedSync := syncPostingToRecord(syncPostingJSON{
		ID:               502,
		BubbleUpSchedule: &syncBubbleUpScheduleJSON{BubbleUpAt: "2026-12-10T08:00:00Z", SurpriseMe: true},
	}, 16, "bubblebox", 1)
	if nestedSync.BubbleUpAt != "2026-12-10T08:00:00Z" || !nestedSync.BubbleUpSurprise {
		t.Fatalf("syncPostingToRecord nested = %+v", nestedSync)
	}
	flatSync := syncPostingToRecord(syncPostingJSON{
		ID:               503,
		BubbleUpAt:       "2026-12-11T08:00:00Z",
		BubbleUpSurprise: true,
	}, 16, "bubblebox", 1)
	if flatSync.BubbleUpAt != "2026-12-11T08:00:00Z" || !flatSync.BubbleUpSurprise {
		t.Fatalf("syncPostingToRecord flat = %+v", flatSync)
	}

	var (
		recordedSlot string
		recordedDate string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/postings/bubble_up.json"):
			var body struct {
				Slot string `json:"slot"`
				Date string `json:"date"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			recordedSlot = body.Slot
			recordedDate = body.Date
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("HEY_TOKEN", "test-token")
	ctx := t.Context()
	tmp := t.TempDir()
	cs := newMemCredStore()
	eng, err := Open(ctx, Config{
		BaseURL:  srv.URL,
		FilesDir: filepath.Join(tmp, "files"),
		CacheDir: filepath.Join(tmp, "cache"),
	}, cs, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close() }()
	eng.identityVerified.Store(true)

	if err := eng.store.UpsertBoxes(ctx, []store.BoxRecord{
		{ID: 11, AccountID: 0, Kind: "imbox", Name: "Imbox"},
		{ID: 16, AccountID: 0, Kind: "bubblebox", Name: "Bubble Up"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := eng.store.CommitBoxPage(ctx, store.BoxPageCommit{
		BoxID: 11,
		Postings: []store.PostingRecord{
			{ID: 1001, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5001, Kind: "topic", Subject: "Now item", BubbledUp: true, ActiveAt: "2026-12-08T09:00:00Z", EntryCount: 1},
			{ID: 1002, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5002, Kind: "topic", Subject: "Will schedule", Seen: false, ActiveAt: "2026-12-08T08:00:00Z", EntryCount: 1},
			{ID: 1006, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 0, Kind: "bundle", Subject: "Bundle item", Seen: false, ActiveAt: "2026-12-08T07:00:00Z", EntryCount: 2},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := eng.store.CommitBoxPage(ctx, store.BoxPageCommit{
		BoxID: 16,
		Postings: []store.PostingRecord{
			{ID: 1005, AccountID: 1, BoxID: 16, BoxKind: "bubblebox", TopicID: 5005, Kind: "topic", Subject: "Surprise item", ActiveAt: "2026-12-08T12:00:00Z", BubbleUpAt: "2026-12-09T08:00:00Z", BubbleUpSurprise: true, EntryCount: 1},
			{ID: 1003, AccountID: 1, BoxID: 16, BoxKind: "bubblebox", TopicID: 5003, Kind: "topic", Subject: "Later scheduled", ActiveAt: "2026-12-08T11:00:00Z", BubbleUpAt: "2026-12-14T08:00:00Z", EntryCount: 1},
			{ID: 1004, AccountID: 1, BoxID: 16, BoxKind: "bubblebox", TopicID: 5004, Kind: "topic", Subject: "Sooner scheduled", ActiveAt: "2026-12-01T11:00:00Z", BubbleUpAt: "2026-12-09T08:00:00Z", EntryCount: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}

	listed, err := eng.ListBox(ctx, "bubblebox", 20, 0)
	if err != nil {
		t.Fatalf("ListBox(bubblebox): %v", err)
	}
	if len(listed.Items) != 4 || listed.Items[0].ID != 1001 || listed.Items[1].ID != 1004 || listed.Items[2].ID != 1003 || listed.Items[3].ID != 1005 {
		t.Fatalf("unexpected bubblebox order: %+v", listed.Items)
	}
	if listed.Items[1].BubbleUpAt != "2026-12-09T08:00:00Z" || listed.Items[2].BubbleUpAt != "2026-12-14T08:00:00Z" || !listed.Items[3].BubbleUpSurprise {
		t.Fatalf("unexpected BubbleUp DTOs: %+v", listed.Items)
	}

	nowUTC := time.Now().UTC()
	futureDate := nowUTC.AddDate(0, 0, 10).Format("2006-01-02")
	wantFutureAt := futureDate + "T08:00:00Z"

	if _, err := eng.EnqueueAndApplyMutation(ctx, MutationRequest{
		Kind:       "bubble_up",
		PostingIDs: []int64{1002, 1006},
		Slot:       "on_date",
		OnDate:     futureDate,
	}); err == nil {
		t.Fatal("expected bundle selection to be rejected for scheduled bubble_up")
	}

	if _, err := eng.EnqueueAndApplyMutation(ctx, MutationRequest{
		Kind:       "bubble_up",
		PostingIDs: []int64{1002},
		Slot:       "on_date",
		OnDate:     futureDate,
	}); err != nil {
		t.Fatalf("EnqueueAndApplyMutation(bubble_up): %v", err)
	}
	p1002, ok, err := eng.store.PostingByID(ctx, 1002)
	if err != nil || !ok || p1002.BoxID != 16 || p1002.BoxKind != "bubblebox" || p1002.BubbledUp || !p1002.Seen || p1002.BubbleUpAt != wantFutureAt {
		t.Fatalf("optimistic scheduled bubble_up: ok=%v err=%v p=%+v", ok, err, p1002)
	}

	if _, err := eng.EnqueueAndApplyMutation(ctx, MutationRequest{
		Kind:       "pop_bubble",
		PostingIDs: []int64{1002},
	}); err != nil {
		t.Fatalf("EnqueueAndApplyMutation(pop_bubble): %v", err)
	}
	p1002, ok, err = eng.store.PostingByID(ctx, 1002)
	if err != nil || !ok || p1002.BoxID != 11 || p1002.BoxKind != "imbox" || p1002.BubbledUp || p1002.BubbleUpAt != "" {
		t.Fatalf("optimistic pop_bubble: ok=%v err=%v p=%+v", ok, err, p1002)
	}

	staleCreated := nowUTC.AddDate(0, 0, -2)
	staleTargetDate := nowUTC.AddDate(0, 0, -1).Format("2006-01-02")
	stalePayload := store.OutboxPayload{
		PostingIDs: []int64{1002},
		Slot:       "tomorrow",
		BubbleUpAt: staleTargetDate + "T08:00:00Z",
		CreatedAt:  staleCreated.Format(time.RFC3339),
	}
	if err := eng.executeOutboxNonSend(ctx, store.PendingMutationRecord{Kind: "bubble_up"}, stalePayload); err != nil {
		t.Fatalf("executeOutboxNonSend stale relative bubble_up: %v", err)
	}
	if recordedSlot != "custom" || recordedDate != staleTargetDate {
		t.Fatalf("stale relative replay sent slot=%q date=%q, want custom %s", recordedSlot, recordedDate, staleTargetDate)
	}

	todayDate := nowUTC.Format("2006-01-02")
	explicitPayload := store.OutboxPayload{
		PostingIDs: []int64{1002},
		Slot:       "on_date",
		OnDate:     todayDate,
		BubbleUpAt: todayDate + "T08:00:00Z",
		CreatedAt:  nowUTC.AddDate(0, 0, -1).Format(time.RFC3339),
	}
	if err := eng.executeOutboxNonSend(ctx, store.PendingMutationRecord{Kind: "bubble_up"}, explicitPayload); err != nil {
		t.Fatalf("executeOutboxNonSend explicit on_date replay: %v", err)
	}
	if recordedSlot != "custom" || recordedDate != todayDate {
		t.Fatalf("explicit on_date replay sent slot=%q date=%q, want custom %s", recordedSlot, recordedDate, todayDate)
	}
}

func TestAlternativeSenderNameThreadAndSearch(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	eng, err := Open(ctx, Config{
		BaseURL:  "https://app.hey.com",
		FilesDir: filepath.Join(tmp, "files"),
		CacheDir: filepath.Join(tmp, "cache"),
	}, newMemCredStore(), nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close() }()
	eng.identityVerified.Store(true)

	sdkPosting := generated.Posting{
		Id:                    9101,
		AccountId:             1,
		BoxId:                 11,
		Kind:                  "topic",
		Name:                  "Show a placeholder for SECRET_KEY_BASE",
		AlternativeSenderName: " Copilot ",
		Creator: generated.Contact{
			Id:           63127517,
			Name:         "GitHub",
			EmailAddress: "notifications@example.org",
		},
		ActiveAt:          time.Date(2026, 12, 9, 9, 4, 0, 0, time.UTC),
		CreatedAt:         time.Date(2026, 12, 9, 9, 1, 0, 0, time.UTC),
		VisibleEntryCount: 2,
		AppUrl:            "https://app.hey.com/topics/9201",
	}
	pRec := PostingToStoreRecord(sdkPosting, 11, "imbox", 1)
	if pRec.SenderName != "GitHub" || pRec.AlternativeSenderName != "Copilot" {
		t.Fatalf("PostingToStoreRecord sender = (%q, %q)", pRec.SenderName, pRec.AlternativeSenderName)
	}

	eRec1 := EntryToStoreRecord(9201, 1, generated.Entry{
		Id:                    9301,
		Kind:                  "message",
		AlternativeSenderName: " Rosa Gutierrez ",
		Creator: generated.Contact{
			Id:           63127517,
			Name:         "GitHub",
			EmailAddress: "notifications@example.org",
		},
		CreatedAt: time.Date(2026, 12, 9, 9, 1, 0, 0, time.UTC),
	}, &generated.Message{
		Subject: "Show a placeholder for SECRET_KEY_BASE",
		Content: `<p>Docs update</p><action-text-attachment filename="guide.md" content-type="text/markdown" filesize="128" url="/rails/active_storage/blobs/redirect/abc/guide.md"></action-text-attachment>`,
	}, threadload.StateHydrated)
	eRec2 := EntryToStoreRecord(9201, 1, generated.Entry{
		Id:                    9302,
		Kind:                  "message",
		AlternativeSenderName: "Copilot",
		Creator: generated.Contact{
			Id:           63127517,
			Name:         "GitHub",
			EmailAddress: "notifications@example.org",
		},
		CreatedAt: time.Date(2026, 12, 9, 9, 4, 0, 0, time.UTC),
	}, &generated.Message{
		Subject: "Show a placeholder for SECRET_KEY_BASE",
		Content: "<p>Looks good</p>",
	}, threadload.StateHydrated)

	if err := eng.store.UpsertBoxes(ctx, []store.BoxRecord{{ID: 11, AccountID: 1, Kind: "imbox", Name: "Imbox"}}); err != nil {
		t.Fatal(err)
	}
	if err := eng.store.CommitBoxPage(ctx, store.BoxPageCommit{BoxID: 11, Postings: []store.PostingRecord{pRec}}); err != nil {
		t.Fatal(err)
	}
	if err := eng.store.SaveTopicEntries(ctx, 9201, []store.EntryRecord{eRec1, eRec2}, true); err != nil {
		t.Fatal(err)
	}

	thread, err := eng.GetThread(ctx, 9201)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if thread.Posting == nil || thread.Posting.SenderName != "GitHub" || thread.Posting.AlternativeSenderName != "Copilot" || thread.Posting.SenderInitials != "C" {
		t.Fatalf("thread.Posting = %+v", thread.Posting)
	}
	if len(thread.Entries) != 2 {
		t.Fatalf("len(thread.Entries) = %d, want 2", len(thread.Entries))
	}
	if thread.Entries[0].SenderName != "GitHub" || thread.Entries[0].AlternativeSenderName != "Rosa Gutierrez" || thread.Entries[0].SenderInitials != "RG" {
		t.Fatalf("entry[0] = %+v", thread.Entries[0])
	}
	if thread.Entries[1].SenderName != "GitHub" || thread.Entries[1].AlternativeSenderName != "Copilot" || thread.Entries[1].SenderInitials != "C" {
		t.Fatalf("entry[1] = %+v", thread.Entries[1])
	}

	hits, err := eng.Search(ctx, "Rosa Gutierrez", 10)
	if err != nil || len(hits) != 1 || hits[0].TopicID != 9201 || hits[0].AlternativeSenderName != "Copilot" {
		t.Fatalf("Search(Rosa Gutierrez) = %+v, err=%v", hits, err)
	}

	files, err := eng.SearchFiles(ctx, "Rosa", 10)
	if err != nil || len(files) != 1 || files[0].SenderName != "Rosa Gutierrez" {
		t.Fatalf("SearchFiles(Rosa) = %+v, err=%v", files, err)
	}
}
