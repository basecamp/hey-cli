package cmd

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gofrs/flock"

	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/store"
)

func syntheticPNGBytes() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 60, G: 120, B: 200, A: 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

type syncMockState struct {
	markSeenCalls atomic.Int32
	box2Calls     atomic.Int32
	messageCalls  atomic.Int32
	clearanceLoop atomic.Bool
}

func newSyncMockServer(t *testing.T, state *syncMockState) *httptest.Server {
	t.Helper()
	pngData := syntheticPNGBytes()

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/avatars/") {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngData)
			return
		}
		if strings.Contains(r.URL.Path, "seen") {
			state.markSeenCalls.Add(1)
			http.Error(w, "MarkSeen must never be called", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		accHeader := r.URL.Query().Get("filtered_account_id")
		switch r.URL.Path {
		case "/identity.json":
			userID, userName, userEmail := 10, "Ada Lovelace", "ada@example.com"
			if r.Header.Get("Authorization") == "Bearer user-b-token" {
				userID, userName, userEmail = 20, "Bob Other", "bob@example.com"
			}
			_, _ = fmt.Fprintf(w, `{
				"id": %d, "name": "%s", "avatar_url": "%s/avatars/ada.png",
				"primary_contact": {"id": 100, "name": "%s", "email_address": "%s", "avatar_url": "%s/avatars/ada.png", "avatar_background_color": "#2A6F97", "initials": "AL"},
				"accounts": [
					{"id": 1001, "name": "Personal", "purpose": "personal", "status": "active"},
					{"id": 1002, "name": "Work", "purpose": "work", "status": "active"}
				]
			}`, userID, userName, server.URL, userName, userEmail, server.URL)
		case "/boxes.json":
			if accHeader == "1002" {
				_, _ = w.Write([]byte(`[{"id":21,"kind":"imbox","name":"Imbox"}]`))
				return
			}
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"},{"id":12,"kind":"feedbox","name":"The Feed"}]`))
		case "/imbox.json":
			if accHeader == "1002" {
				_, _ = fmt.Fprintf(w, `{
					"id":21,"kind":"imbox","name":"Imbox",
					"postings":[{"id":2001,"account_id":1002,"box_id":21,"kind":"topic","name":"Work kickoff","summary":"Welcome aboard","app_url":"https://app.hey.com/topics/5002","active_at":"2026-12-05T10:00:00Z","created_at":"2026-12-05T10:00:00Z","visible_entry_count":1,"creator":{"id":202,"name":"Grace Hopper","email_address":"grace@example.org","avatar_url":"%s/avatars/grace.png"}}]
				}`, server.URL)
				return
			}
			if r.URL.Query().Get("page") == "page-2" {
				state.box2Calls.Add(1)
				_, _ = w.Write([]byte(`{
					"id":11,"kind":"imbox","name":"Imbox",
					"postings":[{"id":1002,"account_id":1001,"box_id":11,"kind":"topic","name":"Older thread","summary":"Archived update","app_url":"https://app.hey.com/topics/5003","seen":true,"active_at":"2026-12-01T09:00:00Z","created_at":"2026-12-01T09:00:00Z","visible_entry_count":1,"creator":{"id":203,"name":"Alan Turing","email_address":"alan@example.org"}}]
				}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{
				"id":11,"kind":"imbox","name":"Imbox","next_history_url":"%s/imbox.json?page=page-2",
				"postings":[{"id":1001,"account_id":1001,"box_id":11,"kind":"topic","name":"Quarterly planning","summary":"Draft numbers","app_url":"https://app.hey.com/topics/5001","bubbled_up":true,"active_at":"2026-12-05T12:00:00Z","created_at":"2026-12-05T12:00:00Z","visible_entry_count":1,"creator":{"id":201,"name":"Linus Torvalds","email_address":"linus@example.com","avatar_url":"%s/avatars/linus.png","avatar_background_color":"#334455"}}]
			}`, server.URL, server.URL)
		case "/feedbox.json":
			_, _ = w.Write([]byte(`{"id":12,"kind":"feedbox","name":"The Feed","postings":[]}`))
		case "/clearances.json":
			if accHeader == "1002" {
				_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
				return
			}
			if state.clearanceLoop.Load() {
				w.Header().Set("Link", fmt.Sprintf(`<%s/clearances.json?page=loop>; rel="next"`, server.URL))
				_, _ = w.Write([]byte(`{"pending_clearances_count":99,"clearances":[]}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{
				"pending_clearances_count":1,
				"clearances":[{"id":901,"status":"pending","created_at":"2026-12-05T11:00:00Z","petitioner":{"id":301,"name":"Margaret Hamilton","email_address":"margaret@example.org","avatar_url":"%s/avatars/margaret.png"},"most_recent_entry":{"id":601,"topic_id":5099,"subject":"Hello from orbit","summary":"Checking in"}}]
			}`, server.URL)
		case "/topics/5001/entries.json":
			_, _ = w.Write([]byte(`[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-05T12:00:00Z","creator":{"id":201,"name":"Linus Torvalds","email_address":"linus@example.com"}}]`))
		case "/topics/5002/entries.json":
			_, _ = w.Write([]byte(`[{"id":7002,"topic_id":5002,"kind":"message","created_at":"2026-12-05T10:00:00Z","creator":{"id":202,"name":"Grace Hopper","email_address":"grace@example.org"}}]`))
		case "/topics/5003/entries.json":
			_, _ = w.Write([]byte(`[{"id":7003,"topic_id":5003,"kind":"message","created_at":"2026-12-01T09:00:00Z","creator":{"id":203,"name":"Alan Turing","email_address":"alan@example.org"}}]`))
		case "/topics/5099/entries.json":
			_, _ = w.Write([]byte(`[{"id":7099,"topic_id":5099,"kind":"message","created_at":"2026-12-05T11:00:00Z","creator":{"id":301,"name":"Margaret Hamilton","email_address":"margaret@example.org"}}]`))
		case "/messages/7001.json":
			state.messageCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"Quarterly planning","content":"<p>Please review the <strong>Q4</strong> budget.</p>","created_at":"2026-12-05T12:00:00Z","creator":{"id":201,"name":"Linus Torvalds","email_address":"linus@example.com"},"addressed":{"directly":[{"id":100,"name":"Ada Lovelace","email_address":"ada@example.com"}]}}`))
		case "/messages/7002.json":
			state.messageCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":7002,"topic_id":5002,"subject":"Work kickoff","content":"<p>Kickoff slides ready.</p>","created_at":"2026-12-05T10:00:00Z","creator":{"id":202,"name":"Grace Hopper","email_address":"grace@example.org"},"addressed":{}}`))
		case "/messages/7003.json":
			state.messageCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":7003,"topic_id":5003,"subject":"Older thread","content":"","created_at":"2026-12-01T09:00:00Z","creator":{"id":203,"name":"Alan Turing","email_address":"alan@example.org"},"addressed":{}}`))
		case "/messages/7099.json":
			state.messageCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":7099,"topic_id":5099,"subject":"Hello from orbit","content":"<p>Full Screener email body exceeding the 100 character summary cap.</p>","created_at":"2026-12-05T11:00:00Z","creator":{"id":301,"name":"Margaret Hamilton","email_address":"margaret@example.org"},"addressed":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func runSyncCommandWithToken(t *testing.T, server *httptest.Server, dataHome, token string, args ...string) (output.Response, error) {
	t.Helper()
	t.Setenv("HEY_TOKEN", token)
	t.Setenv("HEY_NO_KEYRING", "1")
	t.Setenv("HEY_BASE_URL", "")
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_STATE_HOME", cfgHome)
	t.Setenv("XDG_CACHE_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)

	root := newRootCmd()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(append([]string{"sync", "--json", "--base-url", server.URL}, args...))

	err := root.Execute()
	var resp output.Response
	if stdout.Len() > 0 {
		if uErr := json.Unmarshal(stdout.Bytes(), &resp); uErr != nil {
			t.Fatalf("decode sync output %q: %v", stdout.String(), uErr)
		}
	}
	return resp, err
}

func TestSyncFullIncrementalAvatarsClearancesAndCrossUserGuard(t *testing.T) {
	state := &syncMockState{}
	server := newSyncMockServer(t, state)
	dataHome := t.TempDir()

	resp, err := runSyncCommandWithToken(t, server, dataHome, "test-token")
	if err != nil || !resp.OK {
		t.Fatalf("hey sync failed: err=%v resp=%+v", err, resp)
	}
	if state.markSeenCalls.Load() != 0 {
		t.Fatalf("MarkSeen called %d times, want 0", state.markSeenCalls.Load())
	}

	db, err := sql.Open("sqlite", config.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	var postingsCnt, entriesCnt, clrCnt int
	_ = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM postings`).Scan(&postingsCnt)
	_ = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM entries WHERE has_body = 1`).Scan(&entriesCnt)
	_ = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM clearances`).Scan(&clrCnt)
	if postingsCnt != 3 || entriesCnt != 4 || clrCnt != 1 {
		t.Fatalf("counts postings=%d entries=%d clearances=%d, want 3/4/1", postingsCnt, entriesCnt, clrCnt)
	}

	// Verify Screener clearance topic 5099 was hydrated with full body_text & body_html.
	var clrBody string
	_ = db.QueryRowContext(t.Context(), `SELECT body_text FROM entries WHERE topic_id = 5099`).Scan(&clrBody)
	if !strings.Contains(clrBody, "exceeding the 100 character summary cap") {
		t.Fatalf("clearance topic 5099 body = %q", clrBody)
	}

	// Verify user avatar cached on disk and sender_contact_id preserved.
	var userAvatarPath string
	_ = db.QueryRowContext(t.Context(), `SELECT value FROM meta WHERE key = 'user_avatar_path'`).Scan(&userAvatarPath)
	if userAvatarPath == "" || !store.Exists(filepath.Join(config.AvatarsDir(), userAvatarPath)) {
		t.Fatalf("user avatar missing: %q", userAvatarPath)
	}
	var contactID int64
	_ = db.QueryRowContext(t.Context(), `SELECT sender_contact_id FROM postings WHERE id = 1001`).Scan(&contactID)
	if contactID != 201 {
		t.Fatalf("posting 1001 sender_contact_id = %d, want 201", contactID)
	}

	// Incremental sync should not re-fetch history page 2 or re-hydrate already-hydrated messages.
	prevPage2, prevMsgs := state.box2Calls.Load(), state.messageCalls.Load()
	if _, err := runSyncCommandWithToken(t, server, dataHome, "test-token"); err != nil {
		t.Fatalf("second sync failed: %v", err)
	}
	if state.box2Calls.Load() != prevPage2 || state.messageCalls.Load() != prevMsgs {
		t.Fatalf("incremental sync re-fetched page2 (%d->%d) or msgs (%d->%d)", prevPage2, state.box2Calls.Load(), prevMsgs, state.messageCalls.Load())
	}

	// Incomplete/repeating clearance cursor must leave prior clearance snapshot intact.
	state.clearanceLoop.Store(true)
	if _, err := runSyncCommandWithToken(t, server, dataHome, "test-token"); err != nil {
		t.Fatalf("sync with looping clearance cursor failed: %v", err)
	}
	state.clearanceLoop.Store(false)
	_ = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM clearances`).Scan(&clrCnt)
	if clrCnt != 1 {
		t.Fatalf("incomplete clearance fetch clobbered prior snapshot, count=%d", clrCnt)
	}

	// Cross-user sync against user 10's DB must be refused.
	if _, err := runSyncCommandWithToken(t, server, dataHome, "user-b-token"); !errors.Is(err, store.ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch for cross-user sync, got %v", err)
	}

	// --full re-walks history page 2.
	if _, err := runSyncCommandWithToken(t, server, dataHome, "test-token", "--full"); err != nil {
		t.Fatalf("hey sync --full failed: %v", err)
	}
	if state.box2Calls.Load() <= prevPage2 {
		t.Fatalf("hey sync --full did not re-walk history page 2")
	}
}

func TestSyncLockCoexistenceWithWriteThrough(t *testing.T) {
	state := &syncMockState{}
	server := newSyncMockServer(t, state)
	dataHome := t.TempDir()

	// Seed DB first.
	if _, err := runSyncCommandWithToken(t, server, dataHome, "test-token"); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	// Hold sync.lock to simulate concurrent history commit: writeThroughStore
	// skips cleanly without blocking/corrupting, and releases cleanly once unlocked.
	dbDir := filepath.Join(dataHome, "hey")
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fl := flock.New(filepath.Join(dbDir, "sync.lock"))
	locked, err := fl.TryLock()
	if err != nil || !locked {
		t.Fatalf("acquire sync.lock: locked=%v err=%v", locked, err)
	}

	ranWhileLocked := false
	writeThroughStore(t.Context(), func(*store.Store) {
		ranWhileLocked = true
	})
	if ranWhileLocked {
		t.Fatal("writeThroughStore ran while sync.lock was held")
	}

	// Concurrent `hey sync --full` also yields cleanly without running page 2 or
	// clobbering box sync_gen/fully_synced while sync.lock is held.
	prevPage2 := state.box2Calls.Load()
	sBefore, err := store.Open(t.Context(), store.Options{DBPath: config.DBPath()})
	if err != nil {
		t.Fatal(err)
	}
	boxBefore, _, _ := sBefore.BoxByID(t.Context(), 11)
	_ = sBefore.Close()

	if _, err := runSyncCommandWithToken(t, server, dataHome, "test-token", "--full"); err != nil {
		t.Fatalf("sync while locked failed: %v", err)
	}
	if state.box2Calls.Load() != prevPage2 {
		t.Fatal("sync ran history page 2 while sync.lock was held")
	}
	sAfter, err := store.Open(t.Context(), store.Options{DBPath: config.DBPath()})
	if err != nil {
		t.Fatal(err)
	}
	boxAfter, _, _ := sAfter.BoxByID(t.Context(), 11)
	_ = sAfter.Close()
	if boxAfter.SyncGen != boxBefore.SyncGen || boxAfter.FullySynced != boxBefore.FullySynced {
		t.Fatalf("sync --full mutated box state while sync.lock was held: before=%+v after=%+v", boxBefore, boxAfter)
	}
	_ = fl.Unlock()

	// Once unlocked, writeThroughStore acquires sync.lock and mutates mail.db.
	ranAfterUnlock := false
	writeThroughStore(t.Context(), func(s *store.Store) {
		ranAfterUnlock = true
		_ = s.MarkSeen(t.Context(), []int64{1001})
	})
	if !ranAfterUnlock {
		t.Fatal("writeThroughStore did not run after sync.lock released")
	}
	s, err := store.Open(t.Context(), store.Options{DBPath: config.DBPath()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	p, ok, _ := s.PostingByTopicID(t.Context(), 5001)
	if !ok || !p.Seen || p.BubbledUp {
		t.Fatalf("MarkSeen write-through did not commit: %+v", p)
	}
}
