package heybrain

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/store"
)

func TestStepInterleavesHydrationAndRoundRobinsUnfinishedBoxes(t *testing.T) {
	var pageLog []string
	var mu sync.Mutex

	srv := newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		page := r.URL.Query().Get("page")
		record := func(s string) {
			mu.Lock()
			pageLog = append(pageLog, s)
			mu.Unlock()
		}
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Test User","accounts":[{"id":1,"name":"Main","status":"active"}]}`))
		case "/imbox.json":
			switch page {
			case "p2":
				record("imbox:p2")
				_, _ = w.Write([]byte(`{"next_history_url":"/imbox.json?page=p3","postings":[{"id":102,"account_id":1,"box_id":11,"kind":"topic","name":"Imbox P2","app_url":"https://app.hey.com/topics/5002","active_at":"2026-12-06T10:00:00Z","visible_entry_count":1}]}`))
			case "p3":
				record("imbox:p3")
				_, _ = w.Write([]byte(`{"postings":[{"id":103,"account_id":1,"box_id":11,"kind":"topic","name":"Imbox P3","app_url":"https://app.hey.com/topics/5003","active_at":"2026-12-05T10:00:00Z","visible_entry_count":1}]}`))
			default:
				http.NotFound(w, r)
			}
		case "/feedbox.json":
			switch page {
			case "f2":
				record("feedbox:f2")
				_, _ = w.Write([]byte(`{"postings":[{"id":202,"account_id":1,"box_id":12,"kind":"topic","name":"Feed P2","app_url":"https://app.hey.com/topics/6002","active_at":"2026-12-06T09:00:00Z","visible_entry_count":1}]}`))
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")

	if err := eng.store.UpsertBoxes(t.Context(), []store.BoxRecord{
		{ID: 11, AccountID: 1, Kind: "imbox", Name: "Imbox", NextHistoryURL: "/imbox.json?page=p2"},
		{ID: 12, AccountID: 1, Kind: "feedbox", Name: "The Feed", NextHistoryURL: "/feedbox.json?page=f2"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := eng.store.CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID:          11,
		NextHistoryURL: "/imbox.json?page=p2",
		Postings: []store.PostingRecord{
			{ID: 101, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5001, Kind: "topic", Subject: "Imbox P1", ActiveAt: "2026-12-07T10:00:00Z", EntryCount: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := eng.store.CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID:          12,
		NextHistoryURL: "/feedbox.json?page=f2",
		Postings: []store.PostingRecord{
			{ID: 201, AccountID: 1, BoxID: 12, BoxKind: "feedbox", TopicID: 6001, Kind: "topic", Subject: "Feed P1", ActiveAt: "2026-12-07T09:00:00Z", EntryCount: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var hydratedTopics []int64
	eng.syncer.HydrateFn = func(ctx context.Context, _ *hey.Client, topicID, accID int64, allowComplete bool) (int, bool, error) {
		mu.Lock()
		hydratedTopics = append(hydratedTopics, topicID)
		mu.Unlock()
		err := eng.store.SaveTopicEntries(ctx, topicID, []store.EntryRecord{
			{ID: topicID * 10, TopicID: topicID, AccountID: accID, Kind: "message", BodyText: "body", HasBody: true},
		}, allowComplete)
		return 1, err == nil, err
	}

	skip := map[int64]bool{}
	// Step 0: history -> imbox:p2 (imbox stays unfinished with p3)
	didWork, lockBusy, hydrated, err := eng.syncer.Step(t.Context(), []int64{1}, skip)
	if err != nil || !didWork || lockBusy || hydrated != 0 {
		t.Fatalf("step 0 = (%v, %v, %d, %v), want history page", didWork, lockBusy, hydrated, err)
	}

	// Step 1: hydrate -> hydrates unhydrated topics EVEN THOUGH imbox & feedbox are not fully synced!
	didWork, lockBusy, hydrated, err = eng.syncer.Step(t.Context(), []int64{1}, skip)
	if err != nil || !didWork || lockBusy || hydrated == 0 {
		t.Fatalf("step 1 = (%v, %v, %d, %v), want interleaved hydration while boxes remain unfinished", didWork, lockBusy, hydrated, err)
	}

	// Step 2: history -> round-robins to feedbox:f2 instead of starving it behind imbox:p3!
	didWork, lockBusy, hydrated, err = eng.syncer.Step(t.Context(), []int64{1}, skip)
	if err != nil || !didWork || lockBusy || hydrated != 0 {
		t.Fatalf("step 2 = (%v, %v, %d, %v), want feedbox:f2", didWork, lockBusy, hydrated, err)
	}

	mu.Lock()
	gotPages := append([]string(nil), pageLog...)
	gotHydrated := append([]int64(nil), hydratedTopics...)
	mu.Unlock()

	if len(gotPages) != 2 || gotPages[0] != "imbox:p2" || gotPages[1] != "feedbox:f2" {
		t.Fatalf("page order = %v, want [imbox:p2 feedbox:f2]", gotPages)
	}
	if len(gotHydrated) == 0 {
		t.Fatalf("expected topics hydrated before box history finished, got none")
	}
}

func TestGetThreadRetriesOnceAfterMidFlightTopicGenBump(t *testing.T) {
	var fetches atomic.Int32
	srv := newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/topics/7001/entries.json":
			fetches.Add(1)
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":         9001,
					"topic_id":   7001,
					"kind":       "message",
					"subject":    "Zillow Update",
					"created_at": "2026-12-07T02:36:10Z",
					"url":        "/messages/9001.json",
					"creator":    map[string]any{"id": 1, "name": "Zillow", "email_address": "updates@zillow.com"},
				},
			})
		case "/messages/9001.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         9001,
				"topic_id":   7001,
				"subject":    "Zillow Update",
				"content":    "<p>Full Zillow body</p>",
				"created_at": "2026-12-07T02:36:10Z",
				"creator":    map[string]any{"id": 1, "name": "Zillow", "email_address": "updates@zillow.com"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)
	_ = eng.store.SetMeta(t.Context(), "user_id", "10")

	if err := eng.store.CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID: 11,
		Postings: []store.PostingRecord{
			{ID: 701, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 7001, Kind: "topic", Subject: "Zillow Update", Summary: "Truncated...", ActiveAt: "2026-12-07T02:36:10Z", EntryCount: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate an Action Cable seen-update bumping topicGen during the first hydration flight.
	var bumped atomic.Bool
	eng.beforeSaveCommitHook = func() {
		if bumped.CompareAndSwap(false, true) {
			eng.bumpTopicGens([]int64{7001})
		}
	}

	thread, err := eng.GetThread(t.Context(), 7001)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if len(thread.Entries) != 1 || thread.Entries[0].BodyText != "Full Zillow body" {
		t.Fatalf("expected GetThread to retry after topicGen bump and return full body, got %+v", thread.Entries)
	}
	if fetches.Load() < 2 {
		t.Fatalf("expected 2 entry fetches (initial + retry), got %d", fetches.Load())
	}
}

func TestGetThreadKeepsTheDisplayHTMLHEYServesBesideTheEditingCopy(t *testing.T) {
	const (
		content        = `<p><action-text-attachment content-type="image" url="https://example.com/a.png" width="130" height="130"></action-text-attachment>Boosted</p>`
		displayContent = `<style>.boost{border-radius:30px}</style><p class="boost"><img src="https://example.com/a.png" width="130" height="130" style="width:30px;height:30px;border-radius:50%">Boosted</p>`
	)
	srv := newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/topics/7002/entries.json":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":         9002,
					"topic_id":   7002,
					"kind":       "message",
					"subject":    "You got boosts",
					"created_at": "2026-12-09T21:47:00Z",
					"url":        "/messages/9002.json",
					"creator":    map[string]any{"id": 1, "name": "Basecamp", "email_address": "notifications@example.com"},
				},
			})
		case "/messages/9002.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              9002,
				"topic_id":        7002,
				"subject":         "You got boosts",
				"content":         content,
				"display_content": displayContent,
				"created_at":      "2026-12-09T21:47:00Z",
				"creator":         map[string]any{"id": 1, "name": "Basecamp", "email_address": "notifications@example.com"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)
	_ = eng.store.SetMeta(t.Context(), "user_id", "10")

	if err := eng.store.CommitBoxPage(t.Context(), store.BoxPageCommit{
		BoxID: 11,
		Postings: []store.PostingRecord{
			{ID: 702, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 7002, Kind: "topic", Subject: "You got boosts", ActiveAt: "2026-12-09T21:47:00Z", EntryCount: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}

	thread, err := eng.GetThread(t.Context(), 7002)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if len(thread.Entries) != 1 {
		t.Fatalf("entries = %+v, want the one message", thread.Entries)
	}
	entry := thread.Entries[0]
	if entry.BodyHTML != content || entry.DisplayHTML != displayContent {
		t.Errorf("body_html, display_html = %q, %q; want the editing copy and the display HTML HEY served", entry.BodyHTML, entry.DisplayHTML)
	}

	encoded, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if wire["display_html"] != displayContent {
		t.Errorf("display_html on the wire = %v, want the display HTML", wire["display_html"])
	}
}
