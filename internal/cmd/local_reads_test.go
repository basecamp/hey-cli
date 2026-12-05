package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/store"
)

func runWithDataHomeToken(t *testing.T, server *httptest.Server, dataHome, token string, args ...string) (string, output.Response, error) {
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
	root.SetArgs(append(args, "--base-url", server.URL))

	err := root.Execute()
	var resp output.Response
	if stdout.Len() > 0 {
		_ = json.Unmarshal(stdout.Bytes(), &resp)
	}
	return stdout.String(), resp, err
}

func runWithDataHome(t *testing.T, server *httptest.Server, dataHome string, args ...string) (string, output.Response, error) {
	return runWithDataHomeToken(t, server, dataHome, "test-token", args...)
}

func TestLocalReadsBoxSearchThreadScreenerBubbleCrossUserAndLiveFallback(t *testing.T) {
	state := &syncMockState{}
	server := newSyncMockServer(t, state)
	dataHome := t.TempDir()

	// Seed the local store via `hey sync` as user 10.
	if _, err := runSyncCommand(t, server, dataHome); err != nil {
		t.Fatalf("seed sync failed: %v", err)
	}

	// Replace server with a strict counter server that fails if local reads hit the network.
	// Allow /identity.json for PersistentPreRunE account validation & identity verification.
	var apiHits atomic.Int32
	liveServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/identity.json" {
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("Authorization") == "Bearer user-b-token" {
				_, _ = w.Write([]byte(`{"id":20,"accounts":[{"id":1001,"name":"Personal","purpose":"personal","status":"active"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":10,"accounts":[{"id":1001,"name":"Personal","purpose":"personal","status":"active"},{"id":1002,"name":"Work","purpose":"work","status":"active"}]}`))
			return
		}
		apiHits.Add(1)
		if strings.Contains(r.URL.Path, "seen") {
			t.Errorf("MarkSeen must NEVER be called on thread read: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"},{"id":16,"kind":"bubblebox","name":"Bubble Up"}]`))
		case "/imbox.json":
			_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Imbox","postings":[{"id":9999,"kind":"topic","name":"Live thread","summary":"From live API"}]}`))
		case "/bubble_up.json":
			_, _ = w.Write([]byte(`{"id":16,"kind":"bubblebox","name":"Bubble Up","postings":[]}`))
		case "/advanced_search.json":
			_, _ = w.Write([]byte(`{"matches":[{"topic":{"id":8888,"name":"Live search"},"posting_id":8888,"entries":[{"id":1,"summary":"Live match","kind":"message"}]}]}`))
		case "/topics/5001/entries.json":
			_, _ = w.Write([]byte(`[{"id":7001,"topic_id":5001,"kind":"message","summary":"Live entry","created_at":"2026-12-05T12:00:00Z","creator":{"id":201,"name":"Linus","email_address":"linus@example.com"}}]`))
		case "/messages/7001.json":
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"screened_in":true,"content":"<p>Live message</p>","addressed":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer liveServer.Close()

	// Point DB meta base_url + fingerprint to liveServer.URL for user 10 so local reads take the 0-API fast path.
	s, err := store.OpenPath(t.Context(), filepath.Join(dataHome, "hey", "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEY_TOKEN", "test-token")
	if err := s.SetMetaMap(t.Context(), map[string]string{
		"base_url":               liveServer.URL,
		"credential_fingerprint": credentialFingerprintFor(liveServer.URL, nil),
	}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	// P0: Cross-user read with user-b-token MUST NOT serve user 10's local cache!
	beforeCross := apiHits.Load()
	_, crossResp, err := runWithDataHomeToken(t, liveServer, dataHome, "user-b-token", "box", "view", "imbox", "--json")
	if err != nil {
		t.Fatalf("cross-user box view failed: %v", err)
	}
	if apiHits.Load() == beforeCross || !strings.Contains(crossResp.Summary, "1 thread") {
		t.Fatalf("cross-user read leaked local store instead of hitting live server: hits=%d resp=%+v", apiHits.Load()-beforeCross, crossResp)
	}
	apiHits.Store(0)

	// 1. hey box list (local)
	_, boxListResp, err := runWithDataHome(t, liveServer, dataHome, "box", "list", "--json")
	if err != nil {
		t.Fatalf("local box list failed: %v", err)
	}
	if apiHits.Load() != 0 || boxListResp.Summary != "3 mailboxes" {
		t.Fatalf("box list hit API (%d) or wrong summary (%q)", apiHits.Load(), boxListResp.Summary)
	}

	// 2. hey box view imbox (local, preserves contacts/folders/alternative_sender_name)
	_, boxViewResp, err := runWithDataHome(t, liveServer, dataHome, "box", "view", "imbox", "--account", "1001", "--json")
	if err != nil {
		t.Fatalf("local box view failed: %v", err)
	}
	if apiHits.Load() != 0 {
		t.Fatalf("local box view hit API %d times", apiHits.Load())
	}
	rawBox, _ := json.Marshal(boxViewResp.Data)
	if !strings.Contains(string(rawBox), `"Planning"`) || !strings.Contains(string(rawBox), `"Finance Team"`) {
		t.Fatalf("local box view lost posting_json fidelity: %s", string(rawBox))
	}

	// 2b. hey box view --live bypasses local store
	_, liveBoxResp, err := runWithDataHome(t, liveServer, dataHome, "box", "view", "imbox", "--live", "--json")
	if err != nil {
		t.Fatalf("live box view failed: %v", err)
	}
	if apiHits.Load() != 1 || !strings.Contains(liveBoxResp.Summary, "1 thread") {
		t.Fatalf("expected --live to hit API once, hits=%d resp=%+v", apiHits.Load(), liveBoxResp)
	}
	apiHits.Store(0)

	// 2c. local: cursor with --live must NEVER be sent to the HEY API!
	if _, _, err := runWithDataHome(t, liveServer, dataHome, "box", "view", "imbox", "--live", "--page", "local:50", "--json"); err == nil {
		t.Fatal("expected usage error for --page local:50 with --live")
	}
	if apiHits.Load() != 0 {
		t.Fatalf("local: cursor hit live API %d times", apiHits.Load())
	}

	// 3. hey search (local FTS5 + exact []searchResult JSON shape + metadata)
	_, searchResp, err := runWithDataHome(t, liveServer, dataHome, "search", "budget", "--account", "1001", "--json")
	if err != nil {
		t.Fatalf("local search failed: %v", err)
	}
	if apiHits.Load() != 0 {
		t.Fatalf("local search hit API %d times", apiHits.Load())
	}
	results := decodeSearchResults(t, searchResp.Data)
	if len(results) != 1 || results[0].TopicID != 5001 || results[0].ID != 1001 || len(results[0].Messages) != 1 {
		t.Fatalf("unexpected local search results: %+v", results)
	}
	if searchResp.Meta["page"] != float64(1) || searchResp.Meta["pages_fetched"] != float64(1) {
		t.Fatalf("unexpected search meta: %#v", searchResp.Meta)
	}

	// 3b. hey search validation still refuses invalid --in before falling back
	if _, _, err := runWithDataHome(t, liveServer, dataHome, "search", "budget", "--in", "setaside", "--json"); err == nil {
		t.Fatal("expected usage error for --in setaside")
	}

	// 3c. hey search --in trash / --label / --attachment / --live fall back to live API
	for _, flag := range [][]string{{"--in", "trash"}, {"--label", "Receipts"}, {"--attachment", "pdfs"}, {"--live"}} {
		before := apiHits.Load()
		_, _, err := runWithDataHome(t, liveServer, dataHome, append([]string{"search", "budget", "--json"}, flag...)...)
		if err != nil {
			t.Fatalf("fallback search %v failed: %v", flag, err)
		}
		if apiHits.Load() == before {
			t.Fatalf("expected %v search to fall back to live API", flag)
		}
	}
	apiHits.Store(0)

	// 4. hey thread read 5001 (local JSON, HTML, Markdown, Count, IDs; never calls MarkSeen)
	threadRaw, threadResp, err := runWithDataHome(t, liveServer, dataHome, "thread", "read", "5001", "--json")
	if err != nil {
		t.Fatalf("local thread read --json failed: %v", err)
	}
	if apiHits.Load() != 0 || !threadResp.OK {
		t.Fatalf("local thread read hit API (%d) or failed: %+v", apiHits.Load(), threadResp)
	}
	if strings.Contains(threadRaw, "avatar_url") || strings.Contains(threadRaw, "contactable_type") {
		t.Fatalf("thread read --json leaked forbidden contact fields: %s", threadRaw)
	}
	if !strings.Contains(threadRaw, `"topic_id": 5001`) || !strings.Contains(threadRaw, `"screened_in": true`) ||
		!strings.Contains(threadRaw, `"email_address": "ada+budget@example.com"`) ||
		!strings.Contains(threadRaw, `"created_at": "2026-12-05T12:00"`) {
		t.Fatalf("thread read --json missing expected metadata/format: %s", threadRaw)
	}

	htmlOut, _, err := runWithDataHome(t, liveServer, dataHome, "thread", "read", "5001", "--html")
	if err != nil || apiHits.Load() != 0 {
		t.Fatalf("local thread read --html failed: err=%v hits=%d", err, apiHits.Load())
	}
	if !strings.Contains(htmlOut, "<p>Please review the <strong>Q4</strong> budget.</p>") || !strings.Contains(htmlOut, "Ada Lovelace &lt;ada@example.com&gt;") {
		t.Fatalf("unexpected local HTML output: %s", htmlOut)
	}

	countOut, _, err := runWithDataHome(t, liveServer, dataHome, "thread", "read", "5001", "--count")
	if err != nil || strings.TrimSpace(countOut) != "1" || apiHits.Load() != 0 {
		t.Fatalf("local thread read --count = %q, err=%v hits=%d", countOut, err, apiHits.Load())
	}

	// P1 #4: Thread 5001 belongs to account 1001; reading under --account 1002 must NOT serve locally!
	beforeAcc := apiHits.Load()
	if _, _, err := runWithDataHome(t, liveServer, dataHome, "thread", "read", "5001", "--account", "1002", "--count"); err != nil {
		t.Fatalf("thread read wrong account failed: %v", err)
	}
	if apiHits.Load() == beforeAcc {
		t.Fatal("thread read --account 1002 served account 1001 topic locally")
	}

	// P1 #4: After InvalidateTopic, even --count and --styled MUST fall back to live!
	sInv, _ := store.OpenPath(t.Context(), filepath.Join(dataHome, "hey", "mail.db"))
	_ = sInv.InvalidateTopic(t.Context(), 5001, "")
	_ = sInv.Close()
	beforeInv := apiHits.Load()
	if _, _, err := runWithDataHome(t, liveServer, dataHome, "thread", "read", "5001", "--count"); err != nil {
		t.Fatalf("invalidated thread read --count failed: %v", err)
	}
	if apiHits.Load() == beforeInv {
		t.Fatal("invalidated thread served stale --count from local store")
	}
	apiHits.Store(0)

	// 5. hey screener list & --count (local)
	scrCountOut, _, err := runWithDataHome(t, liveServer, dataHome, "screener", "list", "--count", "--account", "1001")
	if err != nil || strings.TrimSpace(scrCountOut) != "1" || apiHits.Load() != 0 {
		t.Fatalf("local screener list --count = %q, err=%v hits=%d", scrCountOut, err, apiHits.Load())
	}
	_, scrResp, err := runWithDataHome(t, liveServer, dataHome, "screener", "list", "--json", "--account", "1001")
	if err != nil || apiHits.Load() != 0 || scrResp.Summary != "1 sender waiting" {
		t.Fatalf("local screener list failed: err=%v hits=%d resp=%+v", err, apiHits.Load(), scrResp)
	}

	// 6. hey bubble list (local requires both imbox and bubblebox fully_synced=1; add bubblebox synced)
	s2, err := store.OpenPath(t.Context(), filepath.Join(dataHome, "hey", "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = s2.UpsertBoxes(t.Context(), []store.BoxRecord{{ID: 16, AccountID: 1001, Kind: "bubblebox", Name: "Bubble Up", FullySynced: true}})
	_ = s2.Close()

	_, bubResp, err := runWithDataHome(t, liveServer, dataHome, "bubble", "list", "--account", "1001", "--json")
	if err != nil || apiHits.Load() != 0 || !strings.Contains(bubResp.Summary, "1 bubbled up") {
		t.Fatalf("local bubble list failed: err=%v hits=%d resp=%+v", err, apiHits.Load(), bubResp)
	}

	// Under --account all, bubble list must fall back to live if any account's imbox/bubblebox is unsynced.
	s3, err := store.OpenPath(t.Context(), filepath.Join(dataHome, "hey", "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = s3.UpsertBoxes(t.Context(), []store.BoxRecord{{ID: 26, AccountID: 1002, Kind: "bubblebox", Name: "Bubble Up", FullySynced: false}})
	_ = s3.Close()

	beforeBubbleHits := apiHits.Load()
	if _, _, err := runWithDataHome(t, liveServer, dataHome, "bubble", "list", "--account", "all", "--json"); err != nil {
		t.Fatalf("bubble list --account all fallback failed: %v", err)
	}
	if apiHits.Load() == beforeBubbleHits {
		t.Fatalf("expected bubble list --account all to fall back to live when account 1002 bubblebox is unsynced")
	}
}

func TestLocalBoxPaginationAndThreadEnrichAndWriteThrough(t *testing.T) {
	dataHome := t.TempDir()
	dbPath := filepath.Join(dataHome, "hey", "mail.db")

	var threadServerCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/topics/777/entries.json":
			threadServerCalls.Add(1)
			_, _ = w.Write([]byte(`[{"id":7771,"kind":"message","summary":"Enriched","created_at":"2026-12-05T12:00:00Z","creator":{"id":10,"name":"Sender","email_address":"sender@example.com"}}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/messages/7771.json":
			threadServerCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":7771,"topic_id":777,"screened_in":true,"content":"<p>Freshly enriched body</p>","addressed":{"directly":[{"id":11,"name":"Recip","email_address":"recip@example.com"}]}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/postings/seen.json":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/postings/seen.json":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/postings/bulk_bubble_up_now.json":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/postings/bubble_up.json":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/postings/1.json/mute":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/postings/1.json/mute":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":1,"kind":"imbox","name":"Imbox"},{"id":2,"kind":"feedbox","name":"The Feed"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/postings/moves.json":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/postings/trash.json":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPatch && r.URL.Path == "/clearances/55.json":
			_, _ = w.Write([]byte(`{"id":55,"status":"approved","petitioner":{"id":80,"name":"Petitioner","email_address":"pet@example.com"}}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/topics/777.json":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	s, err := store.OpenPath(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEY_TOKEN", "test-token")
	if err := s.BindIdentity(t.Context(), server.URL, 10, credentialFingerprintFor(server.URL, nil), nil); err != nil {
		t.Fatal(err)
	}
	_ = s.UpsertBoxes(t.Context(), []store.BoxRecord{
		{ID: 1, AccountID: 1, Kind: "imbox", Name: "Imbox", FullySynced: true},
		{ID: 2, AccountID: 1, Kind: "feedbox", Name: "The Feed", FullySynced: true},
	})
	var postings []store.PostingRecord
	for i := 1; i <= 55; i++ {
		postings = append(postings, store.PostingRecord{
			ID:        int64(i),
			AccountID: 1,
			BoxID:     1,
			BoxKind:   "imbox",
			TopicID:   int64(700 + i),
			Kind:      "topic",
			Subject:   "Thread subject",
			BubbledUp: i == 1,
			ActiveAt:  "2026-12-05T12:00:00Z",
			Hydrated:  true,
		})
	}
	_ = s.UpsertPostings(t.Context(), postings)
	_ = s.ReplaceClearances(t.Context(), 1, []store.ClearanceRecord{{ID: 55, AccountID: 1, TopicID: 901, SenderName: "Pet", SenderEmail: "pet@example.com"}})
	_ = s.Close()

	// Local box pagination: page 1 (50 items) -> next_page = "local:50" -> page 2 (5 items)
	_, p1, err := runWithDataHome(t, server, dataHome, "box", "view", "imbox", "--json")
	if err != nil {
		t.Fatalf("box page 1 failed: %v", err)
	}
	p1Data := p1.Data.(map[string]any)
	if len(p1Data["postings"].([]any)) != 50 || p1Data["next_page"] != "local:50" {
		t.Fatalf("unexpected page 1 pagination: count=%d next_page=%v", len(p1Data["postings"].([]any)), p1Data["next_page"])
	}
	_, p2, err := runWithDataHome(t, server, dataHome, "box", "view", "imbox", "--page", "local:50", "--json")
	if err != nil {
		t.Fatalf("box page 2 failed: %v", err)
	}
	p2Data := p2.Data.(map[string]any)
	if len(p2Data["postings"].([]any)) != 5 || p2Data["next_page"] != nil {
		t.Fatalf("unexpected page 2 pagination: count=%d next_page=%v", len(p2Data["postings"].([]any)), p2Data["next_page"])
	}

	// Missing topic 777 falls back to live AND persists complete topic_sync + full_meta=1, so 2nd read is local!
	if _, _, err := runWithDataHome(t, server, dataHome, "thread", "read", "777", "--json"); err != nil {
		t.Fatalf("first thread read 777 failed: %v", err)
	}
	callsAfterFirst := threadServerCalls.Load()
	if callsAfterFirst == 0 {
		t.Fatal("expected first thread read 777 to hit live server")
	}
	if _, resp2, err := runWithDataHome(t, server, dataHome, "thread", "read", "777", "--json"); err != nil || !resp2.OK {
		t.Fatalf("second thread read 777 failed: %v", err)
	}
	if threadServerCalls.Load() != callsAfterFirst {
		t.Fatalf("expected second thread read 777 to serve from enriched local store, server calls grew %d -> %d", callsAfterFirst, threadServerCalls.Load())
	}

	// Write-through mutations: seen pops bubble & sets seen=1
	if _, _, err := runWithDataHome(t, server, dataHome, "seen", "1", "--json"); err != nil {
		t.Fatalf("hey seen failed: %v", err)
	}
	sRO, _ := store.Open(t.Context(), store.Options{DBPath: dbPath, ReadOnly: true})
	pRow, _, _ := sRO.PostingByID(t.Context(), 1)
	_ = sRO.Close()
	if !pRow.Seen || pRow.BubbledUp {
		t.Fatalf("seen write-through failed: %+v", pRow)
	}

	// move -> feedbox
	if _, _, err := runWithDataHome(t, server, dataHome, "move", "2", "--to", "feed", "--json"); err != nil {
		t.Fatalf("hey move failed: %v", err)
	}
	sRO, _ = store.Open(t.Context(), store.Options{DBPath: dbPath, ReadOnly: true})
	pRow, _, _ = sRO.PostingByID(t.Context(), 2)
	_ = sRO.Close()
	if pRow.BoxKind != "feedbox" || !pRow.Seen {
		t.Fatalf("move write-through failed: %+v", pRow)
	}

	// trash -> deletes posting
	if _, _, err := runWithDataHome(t, server, dataHome, "trash", "3", "--json"); err != nil {
		t.Fatalf("hey trash failed: %v", err)
	}
	sRO, _ = store.Open(t.Context(), store.Options{DBPath: dbPath, ReadOnly: true})
	_, ok, _ := sRO.PostingByID(t.Context(), 3)
	_ = sRO.Close()
	if ok {
		t.Fatalf("expected posting 3 deleted by trash write-through")
	}

	// screener approve -> deletes clearance
	if _, _, err := runWithDataHome(t, server, dataHome, "screener", "approve", "55", "--json"); err != nil {
		t.Fatalf("hey screener approve failed: %v", err)
	}
	sRO, _ = store.Open(t.Context(), store.Options{DBPath: dbPath, ReadOnly: true})
	_, totalClr, _ := sRO.Clearances(t.Context(), 1, 10, 0)
	_ = sRO.Close()
	if totalClr != 0 {
		t.Fatalf("expected clearance 55 deleted, remaining=%d", totalClr)
	}

	// thread update -> updates subject & invalidates completion
	if _, _, err := runWithDataHome(t, server, dataHome, "thread", "update", "777", "--name", "Renamed topic", "--json"); err != nil {
		t.Fatalf("hey thread update failed: %v", err)
	}
	sRO, _ = store.Open(t.Context(), store.Options{DBPath: dbPath, ReadOnly: true})
	entries777, _ := sRO.EntriesForTopic(t.Context(), 777)
	ts777, _, _ := sRO.TopicSyncState(t.Context(), 777)
	_ = sRO.Close()
	if len(entries777) == 0 || entries777[0].Subject != "Renamed topic" || entries777[0].HasFullMeta || ts777.IndexComplete {
		t.Fatalf("thread update write-through failed: entries=%+v ts=%+v", entries777, ts777)
	}
}
