package heybrain

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestFastAgentEngineOfflineOutboxAndReconciliation(t *testing.T) {
	var (
		offline       atomic.Bool
		moveCalls     atomic.Int32
		createFolders atomic.Int32
		screenCalls   atomic.Int32
	)

	srv := newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case r.URL.Path == "/imbox.json":
			_, _ = w.Write([]byte(`{
				"id":11,"kind":"imbox","name":"Imbox",
				"postings":[{"id":1001,"account_id":1,"box_id":11,"kind":"topic","name":"Vendor Invoice #99","summary":"Invoice attached","app_url":"https://app.hey.com/topics/5001","seen":false,"active_at":"2026-12-06T12:00:00Z","created_at":"2026-12-06T12:00:00Z","visible_entry_count":1,"creator":{"id":201,"name":"LedgerFlow","email_address":"billing@ledger.example.com"}}]
			}`))
		case r.URL.Path == "/feedbox.json", r.URL.Path == "/trailbox.json", r.URL.Path == "/paper_trail.json":
			_, _ = w.Write([]byte(`{"postings":[]}`))
		case r.URL.Path == "/clearances.json":
			_, _ = w.Write([]byte(`{
				"pending_clearances_count":1,
				"clearances":[{"id":901,"status":"pending","created_at":"2026-12-06T10:00:00Z","petitioner":{"id":301,"name":"Weekly Digest","email_address":"digest@example.net"},"most_recent_entry":{"id":8001,"topic_id":6001,"subject":"Weekly Digest","summary":"Tech digest"}}]
			}`))
		case r.URL.Path == "/topics/5001/entries.json":
			_, _ = w.Write([]byte(`[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T12:00:00Z"}]`))
		case r.URL.Path == "/messages/7001.json":
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"Vendor Invoice #99","content":"<p>Invoice total $420.00</p>","created_at":"2026-12-06T12:00:00Z"}`))
		case r.URL.Path == "/postings/moves.json" && r.Method == http.MethodPost:
			moveCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/postings/folders.json" && r.Method == http.MethodPost:
			createFolders.Add(1)
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/my/navigation.json", r.URL.Path == "/navigation.json":
			_, _ = w.Write([]byte(`{"items":[{"title":"Labels","icon":{"name":"folders"},"menu_items":[{"title":"Receipts","app_url":"https://app.hey.com/folders/50"},{"title":"Urgent","app_url":"https://app.hey.com/folders/801"}]}]}`))
		case r.URL.Path == "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"},{"id":12,"kind":"feedbox","name":"The Feed"},{"id":14,"kind":"trailbox","name":"Paper Trail"}]`))
		case r.URL.Path == "/clearances/901.json" && (r.Method == http.MethodPatch || r.Method == http.MethodPut):
			screenCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":901,"status":"approved"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	if err := eng.LoginWithToken("tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncOnce(t.Context(), false); err != nil {
		t.Fatal(err)
	}

	h := NewAgentHandler(eng)
	eng.SetAgentHandler(h)

	// Go offline.
	offline.Store(true)

	// 1. Agent Search works offline.
	searchResRaw, err := h.Search("invoice", 10)
	if err != nil {
		t.Fatalf("h.Search: %v", err)
	}
	searchJSON, _ := json.Marshal(searchResRaw)
	if !strings.Contains(string(searchJSON), "1001") {
		t.Fatalf("expected posting 1001 in agent search, got %s", string(searchJSON))
	}

	// 2. Agent Turn executes archive + new label + screener offline via outbox!
	turnRaw, err := h.Turn(json.RawMessage(`{"prompt":"archive","posting_id":1001,"execute":true}`))
	if err != nil {
		t.Fatalf("h.Turn archive: %v", err)
	}
	turnJSON, _ := json.Marshal(turnRaw)
	if !strings.Contains(string(turnJSON), `"executed":true`) || !strings.Contains(string(turnJSON), `"target":"trailbox"`) {
		t.Fatalf("expected executed archive action, got %s", string(turnJSON))
	}

	lblRaw, err := h.Turn(json.RawMessage(`{"prompt":"add label Urgent","posting_id":1001,"execute":true}`))
	if err != nil {
		t.Fatalf("h.Turn label: %v", err)
	}
	lblJSON, _ := json.Marshal(lblRaw)
	if !strings.Contains(string(lblJSON), `"executed":true`) {
		t.Fatalf("expected executed label action, got %s", string(lblJSON))
	}

	scrTurnRaw, err := h.Turn(json.RawMessage(`{"prompt":"approve Weekly Digest to feed","execute":true}`))
	if err != nil {
		t.Fatalf("h.Turn screen: %v", err)
	}
	scrTurnJSON, _ := json.Marshal(scrTurnRaw)
	if !strings.Contains(string(scrTurnJSON), `"clearance_id":901`) || !strings.Contains(string(scrTurnJSON), `"target":"feedbox"`) {
		t.Fatalf("expected executed screen action, got %s", string(scrTurnJSON))
	}

	// Verify optimistic state immediately reflected in local SQLite!
	if p, ok, err := eng.store.PostingByID(t.Context(), 1001); err != nil || !ok || p.BoxKind != "trailbox" {
		t.Fatalf("expected posting 1001 in trailbox offline, got %+v ok=%v err=%v", p, ok, err)
	}
	pending, err := eng.PendingOutboxCount(t.Context())
	if err != nil || pending != 3 {
		t.Fatalf("expected 3 pending outbox mutations, got %d (err=%v)", pending, err)
	}

	// 3. Agent Screen batch evaluation works offline.
	scrBatchRaw, err := h.Screen(json.RawMessage(`{"items":[{"clearance_id":901,"sender_name":"Weekly Digest","sender_email":"digest@example.net","subject":"Issue #12","body":"Curated newsletter"}]}`))
	if err != nil {
		t.Fatalf("h.Screen: %v", err)
	}
	scrBatchJSON, _ := json.Marshal(scrBatchRaw)
	if !strings.Contains(string(scrBatchJSON), `"decision":"feedbox"`) {
		t.Fatalf("expected feedbox decision in h.Screen, got %s", string(scrBatchJSON))
	}

	// 4. Come back online and flush outbox cleanly.
	offline.Store(false)
	flushRes, err := eng.FlushOutbox(t.Context())
	if err != nil {
		t.Fatalf("FlushOutbox: %v", err)
	}
	if flushRes.Remaining != 0 || moveCalls.Load() != 1 || createFolders.Load() != 1 || screenCalls.Load() != 1 {
		t.Fatalf("unexpected flush result %+v (moves=%d folders=%d screen=%d)", flushRes, moveCalls.Load(), createFolders.Load(), screenCalls.Load())
	}
}
