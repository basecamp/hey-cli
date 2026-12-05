package cmd

import (
	"bytes"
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
			userID := 10
			userName := "Ada Lovelace"
			userEmail := "ada@example.com"
			if r.Header.Get("Authorization") == "Bearer user-b-token" {
				userID = 20
				userName = "Bob Other"
				userEmail = "bob@example.com"
			}
			_, _ = fmt.Fprintf(w, `{
				"id": %d,
				"name": "%s",
				"avatar_url": "%s/avatars/ada.png",
				"primary_contact": {
					"id": 100,
					"name": "%s",
					"email_address": "%s",
					"avatar_url": "%s/avatars/ada.png",
					"avatar_background_color": "#2A6F97",
					"initials": "AL"
				},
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
			_, _ = w.Write([]byte(`[
				{"id":11,"kind":"imbox","name":"Imbox"},
				{"id":12,"kind":"feedbox","name":"The Feed"}
			]`))
		case "/imbox.json":
			if accHeader == "1002" {
				_, _ = fmt.Fprintf(w, `{
					"id":21,"kind":"imbox","name":"Imbox",
					"postings":[{
						"id":2001,"account_id":1002,"box_id":21,"kind":"topic",
						"name":"Work kickoff","summary":"Welcome aboard",
						"app_url":"https://app.hey.com/topics/5002",
						"seen":false,"active_at":"2026-12-05T10:00:00Z","created_at":"2026-12-05T10:00:00Z",
						"visible_entry_count":1,
						"creator":{"id":202,"name":"Grace Hopper","email_address":"grace@example.org","avatar_url":"%s/avatars/grace.png","avatar_background_color":"#112233"}
					}]
				}`, server.URL)
				return
			}
			page := r.URL.Query().Get("page")
			if page == "page-2" {
				state.box2Calls.Add(1)
				_, _ = fmt.Fprintf(w, `{
					"id":11,"kind":"imbox","name":"Imbox",
					"postings":[{
						"id":1002,"account_id":1001,"box_id":11,"kind":"topic",
						"name":"Older thread","summary":"Archived update",
						"app_url":"https://app.hey.com/topics/5003",
						"seen":true,"active_at":"2026-12-01T09:00:00Z","created_at":"2026-12-01T09:00:00Z",
						"visible_entry_count":1,
						"creator":{"id":203,"name":"Alan Turing","email_address":"alan@example.org"}
					}]
				}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{
				"id":11,"kind":"imbox","name":"Imbox",
				"next_history_url":"%s/imbox.json?page=page-2",
				"postings":[{
					"id":1001,"account_id":1001,"box_id":11,"kind":"topic",
					"name":"Quarterly planning","summary":"Draft numbers attached",
					"alternative_sender_name":"Finance Team",
					"app_url":"https://app.hey.com/topics/5001",
					"seen":false,"bubbled_up":true,"active_at":"2026-12-05T12:00:00Z","created_at":"2026-12-05T12:00:00Z",
					"visible_entry_count":1,
					"contacts":[{"id":201,"name":"Linus Torvalds","email_address":"linus@example.com","avatar_url":"%s/avatars/linus.png"}],
					"folders":[{"id":71,"name":"Planning"}],
					"creator":{"id":201,"name":"Linus Torvalds","email_address":"linus@example.com","avatar_url":"%s/avatars/linus.png","avatar_background_color":"#334455"}
				}]
			}`, server.URL, server.URL, server.URL)
		case "/feedbox.json":
			_, _ = w.Write([]byte(`{"id":12,"kind":"feedbox","name":"The Feed","postings":[]}`))
		case "/clearances.json":
			if accHeader == "1002" {
				_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
				return
			}
			if state.clearanceLoop.Load() {
				// Simulate a server repeating the same cursor: must leave prior snapshot intact.
				w.Header().Set("Link", fmt.Sprintf(`<%s/clearances.json?page=loop-cursor>; rel="next"`, server.URL))
				_, _ = w.Write([]byte(`{"pending_clearances_count":99,"clearances":[]}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{
				"pending_clearances_count":1,
				"clearances":[{
					"id":901,"status":"pending","created_at":"2026-12-05T11:00:00Z",
					"petitioner":{"id":301,"name":"Margaret Hamilton","email_address":"margaret@example.org","avatar_url":"%s/avatars/margaret.png"},
					"most_recent_entry":{"id":601,"topic_id":5099,"subject":"Hello from orbit","summary":"Checking in"}
				}]
			}`, server.URL)
		case "/topics/5001/entries.json":
			_, _ = w.Write([]byte(`[{
				"id":7001,"topic_id":5001,"kind":"message","summary":"Draft numbers attached",
				"alternative_sender_name":"Finance Team",
				"app_url":"https://app.hey.com/topics/5001#entry_7001",
				"created_at":"2026-12-05T12:00:00Z","updated_at":"2026-12-05T12:00:00Z",
				"creator":{"id":201,"name":"Linus Torvalds","email_address":"linus@example.com"}
			}]`))
		case "/topics/5002/entries.json":
			_, _ = w.Write([]byte(`[{
				"id":7002,"topic_id":5002,"kind":"message","summary":"Welcome aboard",
				"app_url":"https://app.hey.com/topics/5002#entry_7002",
				"created_at":"2026-12-05T10:00:00Z","updated_at":"2026-12-05T10:00:00Z",
				"creator":{"id":202,"name":"Grace Hopper","email_address":"grace@example.org"}
			}]`))
		case "/topics/5003/entries.json":
			_, _ = w.Write([]byte(`[{
				"id":7003,"topic_id":5003,"kind":"message","summary":"Archived update",
				"app_url":"https://app.hey.com/topics/5003#entry_7003",
				"created_at":"2026-12-01T09:00:00Z","updated_at":"2026-12-01T09:00:00Z",
				"creator":{"id":203,"name":"Alan Turing","email_address":"alan@example.org"}
			}]`))
		case "/topics/5099/entries.json":
			_, _ = w.Write([]byte(`[{
				"id":7099,"topic_id":5099,"kind":"message","summary":"Checking in",
				"app_url":"https://app.hey.com/topics/5099#entry_7099",
				"created_at":"2026-12-05T11:00:00Z","updated_at":"2026-12-05T11:00:00Z",
				"creator":{"id":301,"name":"Margaret Hamilton","email_address":"margaret@example.org"}
			}]`))
		case "/messages/7001.json":
			state.messageCalls.Add(1)
			_, _ = w.Write([]byte(`{
				"id":7001,"topic_id":5001,"screened_in":true,"subject":"Quarterly planning",
				"content":"<p>Please review the <strong>Q4</strong> budget.</p>",
				"url":"https://app.hey.com/topics/5001#entry_7001",
				"created_at":"2026-12-05T12:00:00Z","updated_at":"2026-12-05T12:00:00Z",
				"creator":{"id":201,"name":"Linus Torvalds","email_address":"linus@example.com","contactable_type":"Person"},
				"sender":{"id":204,"name":"Linus Alias","email_address":"linus+work@example.com"},
				"addressed":{"directly":[{"id":100,"name":"Ada Lovelace","email_address":"ada@example.com","contactable_type":"Person"}]},
				"received_via":[{"email_address":"ada+budget@example.com","contact":{"id":100,"name":"Ada Lovelace","email_address":"ada@example.com","avatar_url":"https://example.com/ignored.png"}}]
			}`))
		case "/messages/7002.json":
			state.messageCalls.Add(1)
			_, _ = w.Write([]byte(`{
				"id":7002,"topic_id":5002,"screened_in":true,"subject":"Work kickoff",
				"content":"<p>Kickoff slides ready.</p>",
				"url":"https://app.hey.com/topics/5002#entry_7002",
				"created_at":"2026-12-05T10:00:00Z","updated_at":"2026-12-05T10:00:00Z",
				"creator":{"id":202,"name":"Grace Hopper","email_address":"grace@example.org"},
				"addressed":{"directly":[{"id":100,"name":"Ada Lovelace","email_address":"ada@example.com"}]}
			}`))
		case "/messages/7003.json":
			state.messageCalls.Add(1)
			_, _ = w.Write([]byte(`{
				"id":7003,"topic_id":5003,"screened_in":true,"subject":"Older thread",
				"content":"",
				"url":"https://app.hey.com/topics/5003#entry_7003",
				"created_at":"2026-12-01T09:00:00Z","updated_at":"2026-12-01T09:00:00Z",
				"creator":{"id":203,"name":"Alan Turing","email_address":"alan@example.org"},
				"addressed":{}
			}`))
		case "/messages/7099.json":
			state.messageCalls.Add(1)
			_, _ = w.Write([]byte(`{
				"id":7099,"topic_id":5099,"screened_in":false,"subject":"Hello from orbit",
				"content":"<p>Full Screener email body exceeding the 100 character summary cap.</p>",
				"url":"https://app.hey.com/topics/5099#entry_7099",
				"created_at":"2026-12-05T11:00:00Z","updated_at":"2026-12-05T11:00:00Z",
				"creator":{"id":301,"name":"Margaret Hamilton","email_address":"margaret@example.org"},
				"addressed":{"directly":[{"id":100,"name":"Ada Lovelace","email_address":"ada@example.com"}]}
			}`))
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

func runSyncCommand(t *testing.T, server *httptest.Server, dataHome string, args ...string) (output.Response, error) {
	return runSyncCommandWithToken(t, server, dataHome, "test-token", args...)
}

func TestSyncFullAndIncrementalAndAvatarsAndClearanceHydration(t *testing.T) {
	state := &syncMockState{}
	server := newSyncMockServer(t, state)
	dataHome := t.TempDir()

	resp, err := runSyncCommand(t, server, dataHome)
	if err != nil {
		t.Fatalf("hey sync failed: %v", err)
	}
	if !resp.OK {
		t.Fatalf("expected ok=true, got %+v", resp)
	}
	if state.markSeenCalls.Load() != 0 {
		t.Fatalf("MarkSeen called %d times during sync, want 0", state.markSeenCalls.Load())
	}

	s, err := store.OpenPath(t.Context(), config.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	meta, err := s.AllMeta(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if meta["user_id"] != "10" || meta["user_name"] != "Ada Lovelace" || meta["user_email"] != "ada@example.com" {
		t.Fatalf("unexpected identity meta: %#v", meta)
	}
	if meta["base_url"] != server.URL || meta["user_avatar_path"] == "" {
		t.Fatalf("expected base_url and cached user_avatar_path, got %#v", meta)
	}
	if !store.Exists(filepath.Join(config.AvatarsDir(), meta["user_avatar_path"])) {
		t.Fatalf("user avatar file missing on disk: %s", meta["user_avatar_path"])
	}

	st, err := s.Stats(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// 3 postings + 1 Screener clearance topic (5099) hydrated -> 4 total entries with bodies.
	if st.TotalPostings != 3 || st.HydratedTopics != 3 || st.TotalEntries != 4 || st.BoxesFullySynced != 3 || st.ScreenerCount != 1 {
		t.Fatalf("unexpected stats after sync: %+v", st)
	}

	// Verify Screener clearance topic 5099 was hydrated with full body_html/body_text!
	clrEntries, err := s.EntriesForTopic(t.Context(), 5099)
	if err != nil || len(clrEntries) != 1 || !clrEntries[0].HasBody || !strings.Contains(clrEntries[0].BodyText, "exceeding the 100 character summary cap") {
		t.Fatalf("expected Screener clearance topic 5099 hydrated, got %+v err=%v", clrEntries, err)
	}

	// Verify body_state and full metadata persisted.
	e1, err := s.EntriesForTopic(t.Context(), 5001)
	if err != nil || len(e1) != 1 {
		t.Fatalf("entries for 5001: %+v, err=%v", e1, err)
	}
	if !e1[0].HasBody || !e1[0].HasFullMeta || e1[0].BodyState != "hydrated" || e1[0].SenderAvatarPath == "" {
		t.Fatalf("entry 7001 missing expected fields: %+v", e1[0])
	}
	if e1[0].ScreenedIn == nil || !*e1[0].ScreenedIn || e1[0].ReceivedViaJSON == "" {
		t.Fatalf("entry 7001 missing screened_in/received_via: %+v", e1[0])
	}

	e3, err := s.EntriesForTopic(t.Context(), 5003)
	if err != nil || len(e3) != 1 || e3[0].BodyState != "bodyless" || !e3[0].HasBody {
		t.Fatalf("entry 7003 expected bodyless with has_body=1, got %+v", e3)
	}

	// Incremental sync should not re-fetch page 2 or re-hydrate already-hydrated topics.
	prevPage2 := state.box2Calls.Load()
	prevMsgs := state.messageCalls.Load()
	if _, err := runSyncCommand(t, server, dataHome); err != nil {
		t.Fatalf("second hey sync failed: %v", err)
	}
	if state.box2Calls.Load() != prevPage2 {
		t.Fatalf("incremental sync re-fetched history page 2")
	}
	if state.messageCalls.Load() != prevMsgs {
		t.Fatalf("incremental sync re-hydrated already hydrated messages")
	}

	// P1 #5: Incomplete / repeating clearance cursor must leave prior clearance snapshot intact!
	state.clearanceLoop.Store(true)
	if _, err := runSyncCommand(t, server, dataHome); err != nil {
		t.Fatalf("sync with repeating clearance cursor failed: %v", err)
	}
	state.clearanceLoop.Store(false)
	clearances, totalClr, err := s.Clearances(t.Context(), 1001, 10, 0)
	if err != nil || totalClr != 1 || len(clearances) != 1 || clearances[0].ID != 901 {
		t.Fatalf("incomplete clearance sync clobbered prior snapshot: clearances=%+v total=%d err=%v", clearances, totalClr, err)
	}

	// P0: Cross-user sync against existing user 10 mail.db MUST be refused!
	if _, err := runSyncCommandWithToken(t, server, dataHome, "user-b-token"); !errors.Is(err, store.ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch for cross-user sync, got %v", err)
	}

	// --full should re-walk history page 2.
	if _, err := runSyncCommand(t, server, dataHome, "--full"); err != nil {
		t.Fatalf("hey sync --full failed: %v", err)
	}
	if state.box2Calls.Load() <= prevPage2 {
		t.Fatalf("hey sync --full did not re-walk history page 2")
	}
}

func TestSyncFlagsNoBodiesNoAvatarsLimitBoxAndLockCoexistence(t *testing.T) {
	state := &syncMockState{}
	server := newSyncMockServer(t, state)
	dataHome := t.TempDir()

	// Pre-acquire sync.lock to simulate concurrent `hey watch --sync` backfill.
	dbDir := filepath.Join(dataHome, "hey")
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dbDir, "sync.lock")
	fl := flock.New(lockPath)
	locked, err := fl.TryLock()
	if err != nil || !locked {
		t.Fatalf("acquire test sync.lock: locked=%v err=%v", locked, err)
	}
	defer func() { _ = fl.Unlock() }()

	// Even with sync.lock held, hey sync succeeds (top-page refresh + clearances + --limit 1 hydration), skipping backfill + avatars.
	resp, err := runSyncCommand(t, server, dataHome, "--box", "imbox", "--limit", "1", "--no-avatars")
	if err != nil {
		t.Fatalf("hey sync with held lock failed: %v", err)
	}
	if !resp.OK {
		t.Fatalf("expected ok=true, got %+v", resp)
	}
	if state.box2Calls.Load() != 0 {
		t.Fatalf("expected backfill page 2 skipped while sync.lock held, got %d calls", state.box2Calls.Load())
	}

	s, err := store.OpenPath(t.Context(), config.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	st, err := s.Stats(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Two imbox top pages (account 1001 + 1002), 1 topic hydrated (--limit 1).
	if st.TotalPostings != 2 || st.HydratedTopics != 1 {
		t.Fatalf("unexpected stats with --box imbox --limit 1: %+v", st)
	}
	// P1 #5: Single-box --box imbox sync must NOT claim full mailbox coverage.
	if hasFullMailboxCoverage(t.Context(), s, 1001) {
		t.Fatal("single-box sync --box imbox falsely marked full mailbox coverage")
	}
	// --no-avatars should leave avatars dir empty / uncached.
	meta, _ := s.AllMeta(t.Context())
	if meta["user_avatar_path"] != "" {
		t.Fatalf("expected no downloaded user avatar with --no-avatars, got %q", meta["user_avatar_path"])
	}
	_ = fl.Unlock()

	// --no-bodies should not call Messages().Get.
	dataHome2 := t.TempDir()
	msgsBefore := state.messageCalls.Load()
	if _, err := runSyncCommand(t, server, dataHome2, "--no-bodies"); err != nil {
		t.Fatalf("hey sync --no-bodies failed: %v", err)
	}
	if state.messageCalls.Load() != msgsBefore {
		t.Fatalf("expected 0 message fetches with --no-bodies, got %d", state.messageCalls.Load()-msgsBefore)
	}

	// Unknown --box returns ErrNotFound.
	if _, err := runSyncCommand(t, server, dataHome2, "--box", "nonexistent-box"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found for unknown --box, got %v", err)
	}
}
