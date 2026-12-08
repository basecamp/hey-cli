package heybrain

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basecamp/hey-sdk/go/pkg/generated"

	"github.com/basecamp/hey-cli/internal/mailhtml"
	"github.com/basecamp/hey-cli/internal/store"
)

func buildTestArchiveBytes(t *testing.T, lines []any) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	for _, line := range lines {
		b, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = gz.Write(append(b, '\n'))
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFastSyncOfflineFeedGuaranteeAndPriorityAvatars(t *testing.T) {
	pngData := testPNGBytes()
	var avatarRequests sync.Map

	archiveBytes := buildTestArchiveBytes(t, []any{
		map[string]any{"t": "header", "v": 1, "server_time": "2026-12-06T12:00:00.000Z", "changes_since": "2026-12-06T11:59:00.000Z", "changes_version": 1},
		map[string]any{"t": "box", "id": 11, "account_id": 1, "kind": "imbox", "name": "Imbox"},
		map[string]any{"t": "box", "id": 12, "account_id": 1, "kind": "feedbox", "name": "The Feed"},
		map[string]any{"t": "footer", "posting_count": 0, "entry_count": 0},
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/avatars/") {
			avatarRequests.Store(r.URL.Path, true)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngData)
			return
		}
		if r.URL.Path == "/exports/1.ndjson.gz" {
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(archiveBytes)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = fmt.Fprintf(w, `{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com","avatar_url":"%s/avatars/ada.png"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`, srv.URL)
		case "/sync/snapshot.json":
			_, _ = fmt.Fprintf(w, `{
				"server_time":"2026-12-06T12:00:00Z","changes_since":"2026-12-06T11:59:00Z","changes_version":1,
				"identity":{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com","avatar_url":"%s/avatars/ada.png"}},
				"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}],
				"boxes":[{"id":11,"account_id":1,"kind":"imbox","name":"Imbox"},{"id":12,"account_id":1,"kind":"feedbox","name":"The Feed"}],
				"folders":[{"id":50,"name":"Receipts"}],
				"clearances":{"items":[],"truncated":false}
			}`, srv.URL)
		case "/sync/boxes/11/postings.json":
			_, _ = fmt.Fprintf(w, `{
				"box_id":11,"box_kind":"imbox","has_more":false,
				"postings":[{"id":1001,"account_id":1,"box_id":11,"box_kind":"imbox","topic_id":5001,"kind":"topic","name":"Hot Imbox","active_at":"2026-12-06T12:00:00Z","created_at":"2026-12-06T12:00:00Z","visible_entry_count":1,"creator":{"id":201,"name":"Bob","email_address":"bob@example.com","avatar_url":"%s/avatars/bob.png"}}]
			}`, srv.URL)
		case "/sync/boxes/12/postings.json":
			_, _ = w.Write([]byte(`{
				"box_id":12,"box_kind":"feedbox","has_more":false,
				"postings":[{"id":1002,"account_id":1,"box_id":12,"box_kind":"feedbox","topic_id":5002,"kind":"topic","name":"Weekly Feed","seen":true,"active_at":"2026-12-06T11:00:00Z","created_at":"2026-12-06T11:00:00Z","visible_entry_count":1,"creator":{"id":202,"name":"News","email_address":"news@example.com"}}]
			}`))
		case "/sync/folders/postings.json":
			_, _ = w.Write([]byte(`{"folder_ids":[50],"postings":[]}`))
		case "/sync/entries.json":
			_, _ = w.Write([]byte(`{
				"topics":[
					{"topic_id":5001,"account_id":1,"complete":true,"entries":[{"id":7001,"topic_id":5001,"kind":"message","subject":"Hot Imbox","content":"<p>Imbox body</p>","created_at":"2026-12-06T12:00:00Z"}]},
					{"topic_id":5002,"account_id":1,"complete":true,"entries":[{"id":7002,"topic_id":5002,"kind":"message","subject":"Weekly Feed","content":"<p>Offline readable feed newsletter!</p>","created_at":"2026-12-06T11:00:00Z"}]}
				],
				"omitted_topic_ids":[],"remaining_topic_ids":[]
			}`))
		case "/sync/exports.json":
			_, _ = fmt.Fprintf(w, `{"id":1,"status":"processed","changes_since":"2026-12-06T11:59:00Z","changes_version":1,"download_url":"%s/exports/1.ndjson.gz"}`, srv.URL)
		case "/sync/changes.json":
			_, _ = w.Write([]byte(`{"next_since":"2026-12-06T12:00:00Z","postings":{"upserted":[],"deleted":[]},"folders":{"upserted":[],"all_ids":[50]},"clearances":{"upserted":[],"pending_ids":[],"truncated":false}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	eng.syncer.ExportPollBase = 2 * time.Millisecond
	if err := eng.LoginWithToken("tok"); err != nil {
		t.Fatal(err)
	}

	res, err := eng.SyncOnce(t.Context(), false)
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if res.BoxesSynced != 2 || res.TopicsHydrated < 2 {
		t.Fatalf("unexpected SyncResultDTO: %+v", res)
	}

	// Verify Feed is 100% readable offline without any further network calls.
	feedDoc, err := eng.RenderFeedHTML(t.Context(), mailhtml.ThemeTokens{}, 25, false)
	if err != nil || !strings.Contains(feedDoc.HTML, "Offline readable feed newsletter!") {
		t.Fatalf("offline RenderFeedHTML missing hydrated feed body: err=%v html=%s", err, feedDoc.HTML)
	}
	if _, ok := avatarRequests.Load("/avatars/bob.png"); !ok {
		t.Fatal("expected hot Imbox avatar /avatars/bob.png fetched in Phase 1")
	}
}

func TestOfflineOutboxPersistenceReconciliationLabelEdgeCasesAndFence(t *testing.T) {
	var (
		mu             sync.Mutex
		sendCalls      atomic.Int32
		sentSubjects   []string
		failTransient  atomic.Bool
		serverMode     atomic.Int32 // 0 = offline/503, 1 = online
		createdFolders []string
		filedPairs     []string
		deletedGone    atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serverMode.Load() == 0 {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		if failTransient.Load() && r.Method == http.MethodPost {
			http.Error(w, "temporary outage", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}],"senders":[{"id":1,"account_id":1,"name":"Ada","email_address":"ada@example.com","default":true}]}`))
		case r.URL.Path == "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"},{"id":12,"kind":"feedbox","name":"The Feed"},{"id":13,"kind":"laterbox","name":"Reply Later"},{"id":14,"kind":"trailbox","name":"Paper Trail"}]`))
		case r.URL.Path == "/imbox.json":
			_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Imbox","postings":[{"id":1001,"account_id":1,"box_id":11,"kind":"topic","name":"Original Imbox","summary":"S","app_url":"https://app.hey.com/topics/5001","seen":false,"active_at":"2026-12-06T10:00:00Z","created_at":"2026-12-06T10:00:00Z","visible_entry_count":1,"creator":{"id":201,"name":"Bob","email_address":"bob@example.com"}},{"id":1002,"account_id":1,"box_id":11,"kind":"topic","name":"Remote Gone","summary":"G","app_url":"https://app.hey.com/topics/5002","seen":false,"active_at":"2026-12-06T09:00:00Z","created_at":"2026-12-06T09:00:00Z","visible_entry_count":1,"creator":{"id":202,"name":"Carol","email_address":"carol@example.com"}}]}`))
		case r.URL.Path == "/feedbox.json", r.URL.Path == "/laterbox.json", r.URL.Path == "/reply_later.json", r.URL.Path == "/trailbox.json", r.URL.Path == "/paper_trail.json":
			_, _ = w.Write([]byte(`{"id":12,"kind":"feedbox","name":"Feed","postings":[]}`))
		case r.URL.Path == "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/topics/5001.json":
			_, _ = w.Write([]byte(`{"id":5001,"account_id":1,"name":"Renamed Subject","entries":[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T10:00:00Z"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/topics/5001/entries.json":
			_, _ = w.Write([]byte(`[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T10:00:00Z"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/topics/5002/entries.json":
			_, _ = w.Write([]byte(`[{"id":7002,"topic_id":5002,"kind":"message","created_at":"2026-12-06T09:00:00Z"}]`))
		case r.URL.Path == "/messages/7001.json":
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"Original Imbox","content":"<p>Body</p>","created_at":"2026-12-06T10:00:00Z","addressed":{"directly":[{"id":201,"name":"Bob","email_address":"bob@example.com"}]}}`))
		case r.URL.Path == "/messages.json" && r.Method == http.MethodPost:
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				Message struct {
					Subject string `json:"subject"`
				} `json:"message"`
				Subject string `json:"subject"`
			}
			_ = json.Unmarshal(raw, &payload)
			subj := payload.Subject
			if subj == "" {
				subj = payload.Message.Subject
			}
			sendCalls.Add(1)
			mu.Lock()
			sentSubjects = append(sentSubjects, subj)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":8801,"topic_id":6601,"delayed":false}`))
		case r.URL.Path == "/messages/8801/edit.json":
			http.NotFound(w, r)
		case r.URL.Path == "/postings/moves.json":
			if deletedGone.Load() {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/postings/seen.json", r.URL.Path == "/postings/unseen.json":
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/postings/folders.json":
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(raw, &body)
			if strings.EqualFold(body.Name, "ExistingDup") {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"error":"Folder name already taken"}`))
				return
			}
			mu.Lock()
			createdFolders = append(createdFolders, body.Name)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/my/navigation.json", r.URL.Path == "/navigation.json":
			_, _ = w.Write([]byte(`{"items":[{"title":"Labels","icon":{"name":"folders"},"menu_items":[{"title":"ExistingDup","app_url":"/folders/777"},{"title":"FreshOfflineLabel","app_url":"/folders/888"}]}]}`))
		case r.URL.Path == "/postings/filings.json":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			filedPairs = append(filedPairs, string(raw))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/topics/5001/comments.json" && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":9901,"topic_id":5001,"kind":"comment","content":"<p>Offline note to self</p>","collection_only":false}`))
		case r.URL.Path == "/topics/5001" || (r.URL.Path == "/topics/5001.json" && (r.Method == http.MethodPatch || r.Method == http.MethodPut)):
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/boxes/12/designations.json" && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":401}`))
		case r.URL.Path == "/contacts/201/note.json":
			_, _ = w.Write([]byte(`{"id":501,"content":"<p>VIP sender</p>"}`))
		default:
			t.Logf("unhandled mock request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Seed online first, then go offline (serverMode=0).
	serverMode.Store(1)
	filesDir := t.TempDir()
	cacheDir := t.TempDir()
	creds := newMemCredStore()
	listener := &recordingListener{}
	eng, err := Open(t.Context(), Config{BaseURL: srv.URL, FilesDir: filesDir, CacheDir: cacheDir}, creds, listener)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.LoginWithToken("tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncOnce(t.Context(), false); err != nil {
		t.Fatal(err)
	}

	// Go offline!
	serverMode.Store(0)

	// Enqueue offline mutations:
	// (a) Compose email offline -> negative temp posting/topic/entry created immediately.
	compRes, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind:         "send_compose",
		To:           []string{"alice@example.com"},
		Subject:      "Offline Compose",
		BodyMarkdown: "Written on airplane",
	})
	if err != nil || compRes.TempPostingID >= 0 || compRes.TempTopicID >= 0 {
		t.Fatalf("offline send_compose failed: res=%+v err=%v", compRes, err)
	}

	// (b) Move posting 1001 to laterbox + mark seen + rename + comment offline.
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "move", PostingID: 1001, TargetBoxKind: "laterbox",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "rename", TopicID: 5001, Name: "Renamed Offline",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "comment", TopicID: 5001, BodyMarkdown: "Offline note to self",
	}); err != nil {
		t.Fatal(err)
	}

	// (c) Label edge cases:
	// - Create "UnfiledBeforeFlush" on 1001 then remove it before flush -> must coalesce to 0 server calls!
	lDropRes, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "label_create", Name: "UnfiledBeforeFlush", PostingID: 1001,
	})
	if err != nil || lDropRes.TempFolderID >= 0 {
		t.Fatalf("label_create 1: %+v err=%v", lDropRes, err)
	}
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "label_remove", PostingID: 1001, FolderID: lDropRes.TempFolderID,
	}); err != nil {
		t.Fatal(err)
	}
	// - Create "existingdup" (case-insensitive 422 duplicate of ExistingDup=777) on 1001
	//   + queue a second label_add for 1002 using its negative temp_folder_id -> must remap to 777!
	lDupRes, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "label_create", Name: "existingdup", PostingID: 1001,
	})
	if err != nil || lDupRes.TempFolderID >= 0 {
		t.Fatalf("label_create dup: %+v err=%v", lDupRes, err)
	}
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "label_add", PostingID: 1002, FolderID: lDupRes.TempFolderID,
	}); err != nil {
		t.Fatal(err)
	}

	// (d) Contact offline mutations.
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "contact_deliver", ContactID: 201, Destination: "feed",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "contact_note", ContactID: 201, NoteMarkdown: "VIP sender",
	}); err != nil {
		t.Fatal(err)
	}

	// Verify Sync-vs-Outbox Fence BEFORE flush:
	// ApplySyncChanges / ImportArchive / CommitBoxPage Reconcile must NOT clobber 1001's laterbox move,
	// renamed subject, offline comment, or offline label!
	if _, err := eng.Store().ApplySyncChanges(t.Context(), store.SyncChangesCommit{
		UpsertedPostings: []store.PostingRecord{
			{ID: 1001, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5001, Kind: "topic", Subject: "Original Imbox", ActiveAt: "2026-12-06T10:00:00Z", EntryCount: 1},
		},
		PostingFolders:  map[int64][]int64{1001: {}},
		AllFolderIDs:    []int64{},
		HasAllFolderIDs: true,
	}); err != nil {
		t.Fatalf("ApplySyncChanges fence: %v", err)
	}
	p1001, ok, _ := eng.Store().PostingByTopicID(t.Context(), 5001)
	if !ok || p1001.BoxKind != "laterbox" || p1001.Subject != "Renamed Offline" {
		t.Fatalf("Sync-vs-Outbox fence broken: p1001=%+v", p1001)
	}
	fids1001, _ := eng.Store().PostingFolderIDs(t.Context(), 1001)
	if len(fids1001) != 1 || fids1001[0] != lDupRes.TempFolderID {
		t.Fatalf("Sync-vs-Outbox folder fence broken: fids=%v want [%d]", fids1001, lDupRes.TempFolderID)
	}
	thread5001, err := eng.GetThread(t.Context(), 5001)
	if err != nil || len(thread5001.Entries) < 2 {
		t.Fatalf("expected optimistic offline comment in thread 5001, got %+v err=%v", thread5001, err)
	}

	// Verify persistence across engine restart!
	pendingBeforeRestart, _ := eng.PendingOutboxCount(t.Context())
	if pendingBeforeRestart == 0 {
		t.Fatal("expected pending outbox items before restart")
	}
	_ = eng.Close()

	// Simulate an interrupted in_flight send row BEFORE reopening to verify idempotent DraftStore recovery!
	rawDB, err := sql.Open("sqlite", eng.Store().Path())
	if err != nil {
		t.Fatal(err)
	}
	var inFlightTempPosting, inFlightTempTopic, inFlightTempEntry int64 = -901, -902, -903
	if _, err := rawDB.ExecContext(t.Context(), `
		INSERT INTO postings(id, account_id, box_id, box_kind, topic_id, kind, subject, active_at, created_at, hydrated)
		VALUES(?, 1, 11, 'imbox', ?, 'topic', 'Interrupted Send', '2026-12-06T12:00:00Z', '2026-12-06T12:00:00Z', 1)
	`, inFlightTempPosting, inFlightTempTopic); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(t.Context(), `
		INSERT INTO entries(id, topic_id, account_id, kind, subject, body_html, body_text, created_at, has_body)
		VALUES(?, ?, 1, 'message', 'Interrupted Send', '<p>Crash body</p>', 'Crash body', '2026-12-06T12:00:00Z', 1)
	`, inFlightTempEntry, inFlightTempTopic); err != nil {
		t.Fatal(err)
	}
	inFlightPayload, _ := json.Marshal(store.OutboxPayload{
		Kind:          "compose",
		To:            []string{"bob@example.com"},
		Subject:       "Interrupted Send",
		BodyMarkdown:  "Crash body",
		TempPostingID: inFlightTempPosting,
		TempTopicID:   inFlightTempTopic,
		TempEntryID:   inFlightTempEntry,
	})
	if _, err := rawDB.ExecContext(t.Context(), `
		INSERT INTO pending_mutations(client_op_id, kind, posting_id, payload_json, created_at, attempts, status)
		VALUES('op-crashed-send', 'send_compose', ?, ?, '2026-12-06T12:00:00Z', 1, 'in_flight')
	`, inFlightTempPosting, string(inFlightPayload)); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	// Reopen engine (offline) -> interrupted in_flight send MUST move to DraftStore and revert optimistic entry!
	listener2 := &recordingListener{}
	eng2, err := Open(t.Context(), Config{BaseURL: srv.URL, FilesDir: filesDir, CacheDir: cacheDir}, creds, listener2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng2.Close() }()

	drafts, err := eng2.ListLocalDrafts()
	if err != nil || len(drafts) != 1 || drafts[0].Subject != "Interrupted Send" {
		t.Fatalf("expected interrupted in_flight send moved to DraftStore, got %+v err=%v", drafts, err)
	}
	if _, exists, _ := eng2.Store().PostingByTopicID(t.Context(), inFlightTempTopic); exists {
		t.Fatal("expected interrupted send optimistic posting reverted from SQLite")
	}

	// Verify restart preserved Offline Compose + outbox items.
	if _, exists, _ := eng2.Store().PostingByTopicID(t.Context(), compRes.TempTopicID); !exists {
		t.Fatal("expected offline compose optimistic posting preserved across restart")
	}

	// Go back online and FlushOutbox!
	serverMode.Store(1)
	flushRes, err := eng2.FlushOutbox(t.Context())
	if err != nil {
		t.Fatalf("FlushOutbox: %v", err)
	}
	if flushRes.Remaining != 0 || flushRes.Failed != 0 || flushRes.Coalesced < 1 {
		failedRows, _ := eng2.Store().PendingMutations(t.Context())
		afterDrafts, _ := eng2.ListLocalDrafts()
		t.Fatalf("unexpected FlushOutbox result: %+v allRows=%+v drafts=%+v", flushRes, failedRows, afterDrafts)
	}

	// Verify interrupted send was NEVER sent, while Offline Compose WAS sent exactly once!
	if sendCalls.Load() != 1 {
		t.Fatalf("sendCalls = %d, want 1 (interrupted send must not duplicate-send)", sendCalls.Load())
	}
	mu.Lock()
	gotSubjects := append([]string(nil), sentSubjects...)
	gotFolders := append([]string(nil), createdFolders...)
	gotFilings := strings.Join(filedPairs, "\n")
	mu.Unlock()
	if len(gotSubjects) != 1 || gotSubjects[0] != "Offline Compose" {
		t.Fatalf("sentSubjects = %v, want [Offline Compose]", gotSubjects)
	}
	for _, f := range gotFolders {
		if f == "UnfiledBeforeFlush" {
			t.Fatal("UnfiledBeforeFlush should have been coalesced and never sent to server")
		}
	}
	if !strings.Contains(gotFilings, "777") {
		t.Fatalf("expected 422 duplicate label_create remapped to folder 777 for queued label_add, filings=%s", gotFilings)
	}

	// Verify local posting_folders remapped from negative temp ID to 777!
	f1001After, _ := eng2.Store().PostingFolderIDs(t.Context(), 1001)
	f1002After, _ := eng2.Store().PostingFolderIDs(t.Context(), 1002)
	if len(f1001After) != 1 || f1001After[0] != 777 || len(f1002After) != 1 || f1002After[0] != 777 {
		t.Fatalf("expected remapped folder 777 on 1001 & 1002, got 1001=%v 1002=%v", f1001After, f1002After)
	}
}

func TestSyncVsOutboxFenceAllPaths(t *testing.T) {
	var return409 atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}],"senders":[{"id":1,"account_id":1,"name":"Ada","email_address":"ada@example.com","default":true}]}`))
		case "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"},{"id":12,"kind":"feedbox","name":"The Feed"},{"id":13,"kind":"laterbox","name":"Reply Later"},{"id":14,"kind":"trailbox","name":"Paper Trail"}]`))
		case "/imbox.json":
			_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Imbox","posting_changes_url":"https://app.hey.com/boxes/11/postings/changes.json?since=v1","postings":[{"id":1001,"account_id":1,"box_id":11,"kind":"topic","name":"Server Original","summary":"S","app_url":"https://app.hey.com/topics/5001","seen":false,"active_at":"2026-12-06T10:00:00Z","created_at":"2026-12-06T10:00:00Z","visible_entry_count":1,"creator":{"id":201,"name":"Bob","email_address":"bob@example.com"}},{"id":1002,"account_id":1,"box_id":11,"kind":"topic","name":"Untouched Posting","summary":"U","app_url":"https://app.hey.com/topics/5002","seen":false,"active_at":"2026-12-06T09:00:00Z","created_at":"2026-12-06T09:00:00Z","visible_entry_count":1,"creator":{"id":202,"name":"Carol","email_address":"carol@example.com"}}]}`))
		case "/boxes/11/postings/changes.json":
			if return409.Load() {
				http.Error(w, "cursor expired", http.StatusConflict)
				return
			}
			_, _ = w.Write([]byte(`{"added":[],"updated":[],"deleted":[]}`))
		case "/feedbox.json", "/laterbox.json", "/reply_later.json", "/trailbox.json", "/paper_trail.json":
			_, _ = w.Write([]byte(`{"id":12,"kind":"feedbox","name":"Feed","postings":[]}`))
		case "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		case "/topics/5001/entries.json":
			_, _ = w.Write([]byte(`[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T10:00:00Z"}]`))
		case "/topics/5002/entries.json":
			_, _ = w.Write([]byte(`[{"id":7002,"topic_id":5002,"kind":"message","created_at":"2026-12-06T09:00:00Z"}]`))
		case "/messages/7001.json", "/messages/7002.json":
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"Server Original","content":"<p>Body</p>","created_at":"2026-12-06T10:00:00Z","addressed":{"directly":[{"id":201,"name":"Bob","email_address":"bob@example.com"}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng, err := Open(t.Context(), Config{BaseURL: srv.URL, FilesDir: t.TempDir(), CacheDir: t.TempDir()}, newMemCredStore(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()
	if err := eng.LoginWithToken("tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncOnce(t.Context(), false); err != nil {
		t.Fatal(err)
	}

	// Enqueue local outbox overlays on 1001 & 1002.
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "move", PostingID: 1001, TargetBoxKind: "laterbox",
	}); err != nil {
		t.Fatal(err)
	}
	seenTrue := true
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "seen", PostingID: 1001, Seen: &seenTrue,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "trash", PostingID: 1002,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "rename", TopicID: 5001, Name: "Outbox Renamed",
	}); err != nil {
		t.Fatal(err)
	}
	lbl, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "label_create", Name: "FencedLabel", PostingID: 1001,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1) CommitBoxPage with Reconcile: true attempting to revert 1001 to imbox unseen and restore 1002!
	if err := eng.Store().CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID:     11,
		Reconcile: true,
		Postings: []store.PostingRecord{
			{ID: 1001, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5001, Kind: "topic", Subject: "Reconcile Stale", Seen: false, ActiveAt: "2026-12-06T10:00:00Z"},
			{ID: 1002, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5002, Kind: "topic", Subject: "Untouched Posting", Seen: false, ActiveAt: "2026-12-06T09:00:00Z"},
		},
	}); err != nil {
		t.Fatalf("CommitBoxPage Reconcile: %v", err)
	}

	// 2) ImportArchive stream claiming 1001 is imbox/unseen and introducing brand-new 1003.
	archiveBytes := buildTestArchiveBytes(t, []any{
		map[string]any{"t": "header", "v": 1, "server_time": "2026-12-06T12:00:00Z", "changes_since": "2026-12-06T11:59:00Z", "changes_version": 1},
		map[string]any{"t": "box", "id": 11, "account_id": 1, "kind": "imbox", "name": "Imbox"},
		map[string]any{"t": "posting", "id": 1001, "account_id": 1, "box_id": 11, "box_kind": "imbox", "topic_id": 5001, "kind": "topic", "name": "Archive Stale", "seen": false, "active_at": "2026-12-06T10:00:00Z", "folder_ids": []int{}},
		map[string]any{"t": "posting", "id": 1003, "account_id": 1, "box_id": 11, "box_kind": "imbox", "topic_id": 5003, "kind": "topic", "name": "Brand New From Archive", "seen": false, "active_at": "2026-12-06T11:00:00Z"},
		map[string]any{"t": "entry", "id": 7003, "topic_id": 5003, "account_id": 1, "kind": "message", "subject": "Brand New From Archive", "content": "<p>Archive entry</p>", "created_at": "2026-12-06T11:00:00Z"},
		map[string]any{"t": "footer", "posting_count": 2, "entry_count": 1},
	})
	if _, err := eng.Store().ImportArchive(t.Context(), bytes.NewReader(archiveBytes)); err != nil {
		t.Fatalf("ImportArchive fence: %v", err)
	}
	if p1003, ok, _ := eng.Store().PostingByTopicID(t.Context(), 5003); !ok || p1003.Subject != "Brand New From Archive" {
		t.Fatalf("expected non-conflicting archive posting 1003 imported, got %+v ok=%v", p1003, ok)
	}

	// 3) RefreshBoxHeadOrFeed hitting HTTP 409 conflict -> full page 1 reconcile fallback.
	return409.Store(true)
	accClient, err := eng.Syncer().ClientForAccount(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Syncer().RefreshBoxHeadOrFeed(t.Context(), accClient, 1, generated.Box{Id: 11, Kind: "imbox", Name: "Imbox"}, false); err != nil {
		t.Fatalf("RefreshBoxHeadOrFeed 409 fallback: %v", err)
	}

	// Assert ALL fences held!
	p1001, ok, _ := eng.Store().PostingByTopicID(t.Context(), 5001)
	if !ok || p1001.BoxKind != "laterbox" || !p1001.Seen || p1001.Subject != "Outbox Renamed" {
		t.Fatalf("p1001 fence violated after CommitBoxPage/ImportArchive/RefreshBoxHeadOrFeed: %+v", p1001)
	}
	if _, ok, _ := eng.Store().PostingByTopicID(t.Context(), 5002); ok {
		t.Fatalf("p1002 trash fence violated: trashed posting resurrected")
	}
	fids, _ := eng.Store().PostingFolderIDs(t.Context(), 1001)
	if len(fids) != 1 || fids[0] != lbl.TempFolderID {
		t.Fatalf("p1001 folder fence violated: got %v want [%d]", fids, lbl.TempFolderID)
	}
}

func TestOutboxRemoteDeleteTransientBackoffAndPermanentSendFallback(t *testing.T) {
	var (
		transientMode atomic.Bool
		perm422Mode   atomic.Bool
		notFoundMode  atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			if transientMode.Load() {
				http.Error(w, "rate limited", http.StatusTooManyRequests)
				return
			}
			if notFoundMode.Load() {
				http.Error(w, "gone", http.StatusGone)
				return
			}
			if perm422Mode.Load() {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"error":"Recipient blocked or invalid"}`))
				return
			}
		}
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}],"senders":[{"id":1,"account_id":1,"name":"Ada","email_address":"ada@example.com","default":true}]}`))
		case "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"},{"id":12,"kind":"feedbox","name":"The Feed"},{"id":13,"kind":"laterbox","name":"Reply Later"},{"id":14,"kind":"trailbox","name":"Paper Trail"}]`))
		case "/imbox.json":
			_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Imbox","postings":[{"id":1001,"account_id":1,"box_id":11,"kind":"topic","name":"Active Topic","summary":"S","app_url":"https://app.hey.com/topics/5001","seen":false,"active_at":"2026-12-06T10:00:00Z","created_at":"2026-12-06T10:00:00Z","visible_entry_count":1,"creator":{"id":201,"name":"Bob","email_address":"bob@example.com"}},{"id":1002,"account_id":1,"box_id":11,"kind":"topic","name":"Deleted Remotely","summary":"D","app_url":"https://app.hey.com/topics/5002","seen":false,"active_at":"2026-12-06T09:00:00Z","created_at":"2026-12-06T09:00:00Z","visible_entry_count":1,"creator":{"id":202,"name":"Carol","email_address":"carol@example.com"}}]}`))
		case "/feedbox.json", "/laterbox.json", "/reply_later.json", "/trailbox.json", "/paper_trail.json":
			_, _ = w.Write([]byte(`{"id":12,"kind":"feedbox","name":"Feed","postings":[]}`))
		case "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		case "/topics/5001.json":
			_, _ = w.Write([]byte(`{"id":5001,"account_id":1,"name":"Active Topic","entries":[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T10:00:00Z"}]}`))
		case "/topics/5001/entries.json":
			_, _ = w.Write([]byte(`[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T10:00:00Z"}]`))
		case "/topics/5002/entries.json":
			_, _ = w.Write([]byte(`[{"id":7002,"topic_id":5002,"kind":"message","created_at":"2026-12-06T09:00:00Z"}]`))
		case "/messages/7001.json":
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"Active Topic","content":"<p>Body</p>","created_at":"2026-12-06T10:00:00Z","addressed":{"directly":[{"id":201,"name":"Bob","email_address":"bob@example.com"}]}}`))
		case "/messages/7002.json":
			_, _ = w.Write([]byte(`{"id":7002,"topic_id":5002,"subject":"Deleted Remotely","content":"<p>Body2</p>","created_at":"2026-12-06T09:00:00Z","addressed":{"directly":[{"id":202,"name":"Carol","email_address":"carol@example.com"}]}}`))
		case "/entries/7001/replies/new.json":
			_, _ = w.Write([]byte(`{"subject":"Re: Active Topic","acting_sender_id":1,"addressed":{"directly":[{"id":201,"name":"Bob","email_address":"bob@example.com"}]}}`))
		case "/entries/7001/forwards/new.json":
			_, _ = w.Write([]byte(`{"subject":"Fwd: Active Topic","content":"<blockquote>Body</blockquote>"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	listener := &recordingListener{}
	eng, err := Open(t.Context(), Config{BaseURL: srv.URL, FilesDir: t.TempDir(), CacheDir: t.TempDir()}, newMemCredStore(), listener)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()
	if err := eng.LoginWithToken("tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncOnce(t.Context(), false); err != nil {
		t.Fatal(err)
	}

	// 1. Transient 429 backoff + FIFO block check:
	transientMode.Store(true)
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "move", PostingID: 1002, TargetBoxKind: "laterbox",
	}); err != nil {
		t.Fatal(err)
	}
	seenTrue2 := true
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "seen", PostingID: 1001, Seen: &seenTrue2,
	}); err != nil {
		t.Fatal(err)
	}
	res1, err := eng.FlushOutbox(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res1.Deferred != 1 || res1.Remaining != 2 {
		t.Fatalf("expected FIFO to stop at deferred item 1 leaving 2 remaining, got %+v", res1)
	}
	rows, _ := eng.Store().PendingMutations(t.Context(), "pending")
	if len(rows) != 2 || rows[0].Attempts != 1 || rows[0].NextRetryAt == "" || rows[1].Attempts != 0 {
		t.Fatalf("expected attempt=1 & next_retry_at on head row only, got %+v", rows)
	}

	// 2. 410 Gone remote-delete reconciliation: drop second item's effect, verify 1002 reconciles cleanly when 410 returns!
	transientMode.Store(false)
	notFoundMode.Store(true)
	res2, err := eng.FlushOutbox(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res2.Remaining != 0 || res2.Failed != 0 {
		t.Fatalf("expected 410 remote delete to reconcile cleanly, got %+v", res2)
	}
	if _, stillThere, _ := eng.Store().PostingByTopicID(t.Context(), 5002); stillThere {
		t.Fatal("expected remotely deleted posting 1002 purged after 410 reconciliation")
	}

	// 3. Permanent 422 on send_reply & send_forward -> DraftStore + revert optimistic entries!
	notFoundMode.Store(false)
	perm422Mode.Store(true)
	replyRes, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "send_reply", TopicID: 5001, EntryID: 7001, To: []string{"bob@example.com"}, BodyMarkdown: "Reply body",
	})
	if err != nil || replyRes.TempEntryID >= 0 {
		t.Fatalf("enqueue send_reply: %+v err=%v", replyRes, err)
	}
	fwdRes, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "send_forward", TopicID: 5001, EntryID: 7001, To: []string{"dan@example.com"}, BodyMarkdown: "Fwd body",
	})
	if err != nil || fwdRes.TempEntryID >= 0 {
		t.Fatalf("enqueue send_forward: %+v err=%v", fwdRes, err)
	}

	res3, err := eng.FlushOutbox(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res3.Failed != 2 || res3.Remaining != 0 {
		t.Fatalf("expected 2 permanent send failures moved to Drafts, got %+v", res3)
	}
	drafts, err := eng.ListLocalDrafts()
	if err != nil || len(drafts) != 2 {
		t.Fatalf("expected 2 drafts saved after permanent 422 send failure, got %+v err=%v", drafts, err)
	}
	thread5001, err := eng.GetThread(t.Context(), 5001)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range thread5001.Entries {
		if ent.ID == replyRes.TempEntryID || ent.ID == fwdRes.TempEntryID {
			t.Fatalf("optimistic entry %d should have been reverted after 422 fallback", ent.ID)
		}
	}
}

func TestContactDetailToListOfflineReplyPrefillFeedQueryAndRemoveAllCoalesce(t *testing.T) {
	var offline atomic.Bool
	var fileCalls, unfileCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			http.Error(w, "offline", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"},{"id":12,"kind":"feedbox","name":"The Feed"}]`))
		case "/imbox.json":
			_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Imbox","postings":[{"id":1001,"account_id":1,"box_id":11,"kind":"topic","name":"Sent To Bob","summary":"S","app_url":"https://app.hey.com/topics/5001","seen":true,"active_at":"2026-12-06T10:00:00Z","created_at":"2026-12-06T10:00:00Z","visible_entry_count":1,"creator":{"id":100,"name":"Ada","email_address":"ada@example.com"}}]}`))
		case "/feedbox.json":
			_, _ = w.Write([]byte(`{"id":12,"kind":"feedbox","name":"The Feed","postings":[]}`))
		case "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		case "/topics/5001/entries.json":
			_, _ = w.Write([]byte(`[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T10:00:00Z"}]`))
		case "/messages/7001.json":
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"Sent To Bob","content":"<p>Hi Bob</p>","created_at":"2026-12-06T10:00:00Z","creator":{"id":100,"name":"Ada","email_address":"ada@example.com"},"addressed":{"directly":[{"id":201,"name":"Bob","email_address":"bob@example.com"}]}}`))
		case "/postings/filings.json":
			if r.Method == http.MethodDelete {
				unfileCalls.Add(1)
			} else {
				fileCalls.Add(1)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng, err := Open(t.Context(), Config{BaseURL: srv.URL, FilesDir: t.TempDir(), CacheDir: t.TempDir()}, newMemCredStore(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()
	if err := eng.LoginWithToken("tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncOnce(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	_ = eng.Store().UpsertContacts(t.Context(), []store.ContactRecord{
		{ID: 201, AccountID: 1, Name: "Bob", EmailAddress: "bob@example.com"},
		{ID: 299, AccountID: 1, Name: "NotBob", EmailAddress: "notbob@example.com"},
	})

	offline.Store(true)

	// 1. GetContactDetail includes posting 1001 where Bob is in entries.to_list, while NotBob does not substring-match!
	bobDetail, err := eng.GetContactDetail(t.Context(), 201)
	if err != nil {
		t.Fatal(err)
	}
	if len(bobDetail.Threads) != 1 || bobDetail.Threads[0].ID != 1001 {
		t.Fatalf("expected Bob GetContactDetail to include to_list thread 1001, got %+v", bobDetail.Threads)
	}
	notBobDetail, err := eng.GetContactDetail(t.Context(), 299)
	if err != nil {
		t.Fatal(err)
	}
	if len(notBobDetail.Threads) != 0 {
		t.Fatalf("expected NotBob not to substring-match bob@example.com, got %+v", notBobDetail.Threads)
	}

	// 2. Offline ReplyPrefill falls back to local SQLite!
	prefill, err := eng.ReplyPrefill(t.Context(), 5001)
	if err != nil {
		t.Fatalf("offline ReplyPrefill failed: %v", err)
	}
	if prefill.Subject != "Re: Sent To Bob" || len(prefill.To) != 1 || prefill.To[0] != "bob@example.com" {
		t.Fatalf("unexpected offline ReplyPrefill: %+v", prefill)
	}

	// 3. UnhydratedFeedTopics returns feedbox topic even behind unhydrated imbox rows!
	_ = eng.Store().CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID: 12,
		Postings: []store.PostingRecord{
			{ID: 1099, AccountID: 1, BoxID: 12, BoxKind: "feedbox", TopicID: 5099, Kind: "topic", Subject: "Feed Item", ActiveAt: "2026-12-06T08:00:00Z", Hydrated: false},
		},
	})
	feedIDs, err := eng.Store().UnhydratedFeedTopics(t.Context(), 10)
	if err != nil || len(feedIDs) != 1 || feedIDs[0] != 5099 {
		t.Fatalf("UnhydratedFeedTopics = %v err=%v, want [5099]", feedIDs, err)
	}

	// 4. label_add + label_remove --from all (FolderID=0) must NOT coalesce away!
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "label_add", PostingID: 1001, FolderID: 77,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind: "label_remove", PostingID: 1001, FolderID: 0,
	}); err != nil {
		t.Fatal(err)
	}
	offline.Store(false)
	flushRes, err := eng.FlushOutbox(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if flushRes.Coalesced != 0 || fileCalls.Load() != 1 || unfileCalls.Load() != 1 {
		t.Fatalf("label_remove --from all should not coalesce with label_add: res=%+v fileCalls=%d unfileCalls=%d", flushRes, fileCalls.Load(), unfileCalls.Load())
	}
}

func TestCollectPhase1TopicIDsGuaranteesFeedAndClearances(t *testing.T) {
	postings := make([]store.PostingRecord, 0, 1350)
	for i := 1; i <= 1200; i++ {
		postings = append(postings, store.PostingRecord{
			ID: int64(i), BoxKind: "imbox", TopicID: int64(10000 + i), Kind: "topic",
		})
	}
	for i := 1; i <= 150; i++ {
		postings = append(postings, store.PostingRecord{
			ID: int64(20000 + i), BoxKind: "feedbox", TopicID: int64(30000 + i), Kind: "topic",
		})
	}
	clearances := make([]store.ClearanceRecord, 0, 20)
	for i := 1; i <= 20; i++ {
		clearances = append(clearances, store.ClearanceRecord{
			ID: int64(40000 + i), TopicID: int64(50000 + i),
		})
	}

	got := collectPhase1TopicIDs(postings, clearances)
	if len(got) != syncFastPhase1Target {
		t.Fatalf("len(collectPhase1TopicIDs) = %d, want %d", len(got), syncFastPhase1Target)
	}
	gotSet := make(map[int64]bool, len(got))
	for _, id := range got {
		gotSet[id] = true
	}

	imboxCount, feedCount, clrCount := 0, 0, 0
	for i := 1; i <= 1200; i++ {
		if gotSet[int64(10000+i)] {
			imboxCount++
		}
	}
	for i := 1; i <= 150; i++ {
		if gotSet[int64(30000+i)] {
			feedCount++
		}
	}
	for i := 1; i <= 20; i++ {
		if gotSet[int64(50000+i)] {
			clrCount++
		}
	}
	if feedCount != 150 || clrCount != 20 || imboxCount != 830 {
		t.Fatalf("distribution mismatch: feed=%d (want 150) clearances=%d (want 20) imbox=%d (want 830)", feedCount, clrCount, imboxCount)
	}
}
