package heybrain

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basecamp/hey-sdk/go/pkg/generated"

	"github.com/basecamp/hey-cli/internal/store"
)

func TestSentTopicToStoreRecordMapping(t *testing.T) {
	activeAt := time.Date(2026, 12, 8, 15, 30, 0, 0, time.UTC)
	updatedAt := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)

	t.Run("non-user recipients with primary avatar and multi-recipient name", func(t *testing.T) {
		topic := generated.Topic{
			Id:        9001,
			AccountId: 42,
			Name:      "Q4 Roadmap",
			AppUrl:    "https://app.hey.com/topics/9001",
			ActiveAt:  activeAt,
			UpdatedAt: updatedAt,
			Creator: generated.Contact{
				Id:              100,
				Name:            "David",
				EmailAddress:    "david@example.com",
				ContactableType: "User",
			},
			Contacts: []generated.Contact{
				{
					Id:              100,
					Name:            "David",
					EmailAddress:    "david@example.com",
					ContactableType: "User",
				},
				{
					Id:                    201,
					Name:                  "Laura Cantos",
					EmailAddress:          "laura@example.com",
					ContactableType:       "Contact",
					AvatarUrl:             "https://app.hey.com/avatars/201.png",
					AvatarBackgroundColor: "#2563eb",
				},
				{
					Id:              202,
					Name:            "Jason Fried",
					EmailAddress:    "jason@example.com",
					ContactableType: "Contact",
				},
			},
			LatestEntry: generated.Entry{
				Id:      7001,
				Summary: "Here is the updated Q4 roadmap.",
			},
		}

		rec := SentTopicToStoreRecord(topic, 1)
		if rec.ID != store.SentPostingID(9001) || rec.ID >= 0 {
			t.Fatalf("unexpected synthetic ID: %d", rec.ID)
		}
		if rec.BoxID != store.SentBoxID || rec.BoxKind != store.BoxKindSent {
			t.Fatalf("unexpected box: id=%d kind=%q", rec.BoxID, rec.BoxKind)
		}
		if rec.TopicID != 9001 || rec.AccountID != 42 || rec.Kind != "topic" {
			t.Fatalf("unexpected topic/account/kind: %+v", rec)
		}
		if !rec.Seen || rec.Bundled || rec.BubbledUp {
			t.Fatalf("sent posting flags wrong: seen=%v bundled=%v bubbled=%v", rec.Seen, rec.Bundled, rec.BubbledUp)
		}
		if rec.SenderName != "Laura Cantos, Jason Fried" {
			t.Fatalf("SenderName = %q, want %q", rec.SenderName, "Laura Cantos, Jason Fried")
		}
		if rec.SenderEmail != "laura@example.com" || rec.SenderContactID != 201 {
			t.Fatalf("primary recipient wrong: email=%q id=%d", rec.SenderEmail, rec.SenderContactID)
		}
		if rec.SenderAvatarURL != "https://app.hey.com/avatars/201.png" || rec.SenderAvatarColor != "#2563eb" {
			t.Fatalf("avatar wrong: url=%q color=%q", rec.SenderAvatarURL, rec.SenderAvatarColor)
		}
		if rec.Subject != "Q4 Roadmap" || rec.Summary != "Here is the updated Q4 roadmap." {
			t.Fatalf("subject/summary wrong: %q / %q", rec.Subject, rec.Summary)
		}
		if rec.ActiveAt != "2026-12-08T15:30:00Z" || rec.CreatedAt != "2026-12-08T15:30:00Z" {
			t.Fatalf("timestamps wrong: active=%q created=%q", rec.ActiveAt, rec.CreatedAt)
		}
		if rec.AppURL != "https://app.hey.com/topics/9001" {
			t.Fatalf("AppURL = %q", rec.AppURL)
		}

		dto := postingRecordToDTO(rec)
		if dto.SenderInitials != "LC" {
			t.Fatalf("SenderInitials = %q, want LC for primary recipient Laura Cantos", dto.SenderInitials)
		}
	})

	t.Run("falls back to creator and updated_at when contacts empty and active_at zero", func(t *testing.T) {
		topic := generated.Topic{
			Id:        9002,
			Name:      "Note to self",
			UpdatedAt: updatedAt,
			Creator: generated.Contact{
				Id:                    100,
				AccountId:             7,
				Name:                  "David",
				EmailAddress:          "david@example.com",
				ContactableType:       "User",
				AvatarUrl:             "https://app.hey.com/avatars/100.png",
				AvatarBackgroundColor: "#111111",
			},
			LatestEntry: generated.Entry{Summary: "Remember milk"},
		}
		rec := SentTopicToStoreRecord(topic, 99)
		if rec.SenderName != "David" || rec.SenderEmail != "david@example.com" || rec.AccountID != 7 {
			t.Fatalf("creator fallback failed: %+v", rec)
		}
		if rec.ActiveAt != "2026-12-08T14:00:00Z" || rec.CreatedAt != "2026-12-08T14:00:00Z" {
			t.Fatalf("updated_at fallback failed: active=%q created=%q", rec.ActiveAt, rec.CreatedAt)
		}
	})
}

func TestCanonicalBoxKindSentAndGuards(t *testing.T) {
	for _, raw := range []string{"sent", "Sent", "sentbox", "SENTBOX", "sent mail"} {
		if got := canonicalBoxKind(raw); got != store.BoxKindSent {
			t.Fatalf("canonicalBoxKind(%q) = %q, want %q", raw, got, store.BoxKindSent)
		}
	}

	tmp := t.TempDir()
	eng, err := Open(t.Context(), Config{
		BaseURL:  "http://127.0.0.1:1",
		FilesDir: filepath.Join(tmp, "files"),
		CacheDir: filepath.Join(tmp, "cache"),
	}, newMemCredStore(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind:          "move",
		PostingID:     1001,
		TargetBoxKind: "sent",
	}); err == nil {
		t.Fatal("expected move to sentbox to be rejected")
	}
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind:          "screen",
		ClearanceID:   10,
		Decision:      "approved",
		TargetBoxKind: "sentbox",
	}); err == nil {
		t.Fatal("expected screen destination sentbox to be rejected")
	}
}

func TestSyncSentCoexistsWithImboxWithoutCollisionOrPollution(t *testing.T) {
	var sentHits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"David","primary_contact":{"id":100,"name":"David","email_address":"david@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case r.URL.Path == "/sync/snapshot.json":
			_, _ = w.Write([]byte(`{"server_time":"2026-12-08T12:00:00.000Z","changes_since":"2026-12-08T11:59:00.000Z","changes_version":1,"identity":{"id":10,"name":"David","primary_contact":{"id":100,"name":"David","email_address":"david@example.com"}},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active","user_id":10,"contact_id":100,"owned":true}],"boxes":[{"id":11,"account_id":1,"kind":"imbox","name":"Imbox"}],"folders":[],"clearances":{"items":[],"truncated":false}}`))
		case r.URL.Path == "/sync/boxes/11/postings.json":
			// Topic 5001 is BOTH in Imbox (real posting ID 1001, unread, from Laura) AND in Sent!
			_, _ = w.Write([]byte(`{"box_id":11,"box_kind":"imbox","has_more":false,"postings":[{"id":1001,"account_id":1,"box_id":11,"box_kind":"imbox","topic_id":5001,"kind":"topic","name":"Shared Thread","summary":"Laura replied","app_url":"https://app.hey.com/topics/5001","seen":false,"bundled":false,"active_at":"2026-12-08T12:00:00Z","created_at":"2026-12-08T10:00:00Z","visible_entry_count":2,"creator":{"id":201,"name":"Laura Cantos","email_address":"laura@example.com"}}]}`))
		case r.URL.Path == "/sync/entries.json":
			_, _ = w.Write([]byte(`{"topics":[{"topic_id":5001,"account_id":1,"complete":true,"entries":[{"id":7001,"topic_id":5001,"account_id":1,"kind":"message","subject":"Shared Thread","content":"<p>Shared body</p>","created_at":"2026-12-08T12:00:00Z"}]}]}`))
		case r.URL.Path == "/sync/exports.json":
			http.Error(w, "skip export", http.StatusForbidden)
		case r.URL.Path == "/sync/changes.json":
			_, _ = w.Write([]byte(`{"next_since":"2026-12-08T12:01:00.000Z","has_more":false,"postings":{"upserted":[],"deleted":[]},"folders":{"upserted":[],"all_ids":[]},"clearances":{"upserted":[],"pending_ids":[]}}`))
		case r.URL.Path == "/topics/sent.json":
			sentHits.Add(1)
			page := r.URL.Query().Get("page")
			switch page {
			case "":
				// Page 1 has shared topic 5001 + Sent-only topic 5002, with next page cursor "p2".
				w.Header().Set("Link", fmt.Sprintf(`<%s/topics/sent.json?page=p2>; rel="next"`, srv.URL))
				_, _ = w.Write([]byte(`{
					"title":"Sent",
					"topics":[
						{
							"id":5001,
							"account_id":1,
							"name":"Shared Thread",
							"app_url":"https://app.hey.com/topics/5001",
							"active_at":"2026-12-08T12:00:00Z",
							"creator":{"id":100,"name":"David","email_address":"david@example.com","contactable_type":"User"},
							"contacts":[
								{"id":100,"name":"David","email_address":"david@example.com","contactable_type":"User"},
								{"id":201,"name":"Laura Cantos","email_address":"laura@example.com","contactable_type":"Contact","avatar_background_color":"#2563eb"}
							],
							"latest_entry":{"id":7001,"summary":"My reply on shared thread"}
						},
						{
							"id":5002,
							"account_id":1,
							"name":"Outbound Only",
							"app_url":"https://app.hey.com/topics/5002",
							"active_at":"2026-12-08T11:30:00Z",
							"creator":{"id":100,"name":"David","email_address":"david@example.com","contactable_type":"User"},
							"contacts":[
								{"id":100,"name":"David","email_address":"david@example.com","contactable_type":"User"},
								{"id":202,"name":"Sam Stephenson","email_address":"sam@example.com","contactable_type":"Contact","avatar_background_color":"#16a34a"}
							],
							"latest_entry":{"id":7002,"summary":"Sent-only message body"}
						}
					]
				}`))
			case "p2":
				// Empty intermediate Sent page (HEY filters inactive topics after paging).
				w.Header().Set("Link", fmt.Sprintf(`<%s/topics/sent.json?page=p3>; rel="next"`, srv.URL))
				_, _ = w.Write([]byte(`{"title":"Sent","topics":[]}`))
			case "p3":
				// Final history page.
				_, _ = w.Write([]byte(`{
					"title":"Sent",
					"topics":[
						{
							"id":5003,
							"account_id":1,
							"name":"Older Sent Thread",
							"app_url":"https://app.hey.com/topics/5003",
							"active_at":"2026-12-07T09:00:00Z",
							"creator":{"id":100,"name":"David","email_address":"david@example.com","contactable_type":"User"},
							"contacts":[
								{"id":203,"name":"Jason Fried","email_address":"jason@example.com","contactable_type":"Contact"}
							],
							"latest_entry":{"id":7003,"summary":"Older sent summary"}
						}
					]
				}`))
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	eng, err := Open(t.Context(), Config{
		BaseURL:  srv.URL,
		FilesDir: filepath.Join(tmp, "files"),
		CacheDir: filepath.Join(tmp, "cache"),
	}, newMemCredStore(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	if err := eng.LoginWithToken("test-token"); err != nil {
		t.Fatal(err)
	}

	// Quick sync (Phase1Only) runs SyncSent best-effort for head page.
	if _, err := eng.SyncOnceWithOptions(t.Context(), FastSyncOptions{Phase1Only: true}); err != nil {
		t.Fatalf("SyncOnce(Phase1Only): %v", err)
	}
	if sentHits.Load() == 0 {
		t.Fatal("expected SyncOnce to fetch /topics/sent.json")
	}

	// Verify synthetic sentbox row in boxes table.
	sentBox, ok, err := eng.Store().BoxByID(t.Context(), store.SentBoxID)
	if err != nil || !ok {
		t.Fatalf("expected sentbox in boxes table: ok=%v err=%v", ok, err)
	}
	if sentBox.Kind != store.BoxKindSent || sentBox.Name != "Sent" || sentBox.NextHistoryURL != "p2" || sentBox.FullySynced {
		t.Fatalf("unexpected sentbox metadata: %+v", sentBox)
	}

	// Verify ListBox("sent") returns both head-page Sent topics in descending active_at order.
	sentList, err := eng.ListBox(t.Context(), "sent", 20, 0)
	if err != nil {
		t.Fatalf("ListBox(sent): %v", err)
	}
	if sentList.BoxKind != store.BoxKindSent || sentList.TotalCount != 2 || len(sentList.Items) != 2 {
		t.Fatalf("unexpected sent list: %+v", sentList)
	}
	if sentList.Items[0].TopicID != 5001 || sentList.Items[0].ID != store.SentPostingID(5001) || !sentList.Items[0].Seen || !sentList.Items[0].Hydrated {
		t.Fatalf("unexpected first sent item (should inherit hydrated=1 from entries): %+v", sentList.Items[0])
	}
	if sentList.Items[1].TopicID != 5002 || sentList.Items[1].SenderName != "Sam Stephenson" || !sentList.Items[1].Seen {
		t.Fatalf("unexpected second sent item: %+v", sentList.Items[1])
	}

	// Verify Imbox posting for topic 5001 is completely intact (real positive ID, unseen, NOT overwritten by Sent!).
	imboxState, err := eng.GetImboxState(t.Context())
	if err != nil {
		t.Fatalf("GetImboxState: %v", err)
	}
	if len(imboxState.NewForYou) != 1 || len(imboxState.PreviouslySeen) != 0 {
		t.Fatalf("Sent rows polluted Imbox sections: new=%d prev=%d", len(imboxState.NewForYou), len(imboxState.PreviouslySeen))
	}
	if imboxState.NewForYou[0].ID != 1001 || imboxState.NewForYou[0].TopicID != 5001 || imboxState.NewForYou[0].Seen {
		t.Fatalf("Imbox posting 1001 was corrupted: %+v", imboxState.NewForYou[0])
	}

	// PostingByTopicID(5001) MUST prefer the real Imbox row (1001) over the synthetic Sent row.
	p5001, ok, err := eng.Store().PostingByTopicID(t.Context(), 5001)
	if err != nil || !ok || p5001.ID != 1001 || p5001.BoxKind != "imbox" {
		t.Fatalf("PostingByTopicID(5001) = (%+v, %v, %v), want Imbox ID 1001", p5001, ok, err)
	}
	// PostingByTopicID(5002) MUST find the Sent-only row.
	p5002, ok, err := eng.Store().PostingByTopicID(t.Context(), 5002)
	if err != nil || !ok || p5002.ID != store.SentPostingID(5002) || p5002.BoxKind != store.BoxKindSent {
		t.Fatalf("PostingByTopicID(5002) = (%+v, %v, %v), want Sent row", p5002, ok, err)
	}

	// Search must NOT duplicate topic 5001 (present in both Imbox and Sent), and MUST find Sent-only topic 5002.
	sharedHits, err := eng.Search(t.Context(), "Shared Thread", 10)
	if err != nil || len(sharedHits) != 1 || sharedHits[0].ID != 1001 {
		t.Fatalf("Search(Shared Thread) = (%+v, %v), want single Imbox hit 1001", sharedHits, err)
	}
	sentOnlyHits, err := eng.Search(t.Context(), "Outbound Only", 10)
	if err != nil || len(sentOnlyHits) != 1 || sentOnlyHits[0].TopicID != 5002 {
		t.Fatalf("Search(Outbound Only) = (%+v, %v), want single Sent hit 5002", sentOnlyHits, err)
	}

	// LoadMore via SyncBox("sent", loadMore=true) must follow empty page p2 -> p3 and finish history.
	moreRes, err := eng.SyncBox(t.Context(), "sent", true, false)
	if err != nil {
		t.Fatalf("SyncBox(sent, loadMore=true): %v", err)
	}
	if moreRes.BoxKind != store.BoxKindSent || moreRes.Synced != 1 || moreRes.HasMore {
		t.Fatalf("unexpected LoadMore result: %+v", moreRes)
	}
	sentListAfter, err := eng.ListBox(t.Context(), "sentbox", 20, 0)
	if err != nil || sentListAfter.TotalCount != 3 || len(sentListAfter.Items) != 3 {
		t.Fatalf("expected 3 sent items after LoadMore: %+v err=%v", sentListAfter, err)
	}
	if sentListAfter.Items[2].TopicID != 5003 || sentListAfter.Items[2].SenderName != "Jason Fried" {
		t.Fatalf("unexpected third sent item: %+v", sentListAfter.Items[2])
	}
	sentBoxAfter, _, _ := eng.Store().BoxByID(t.Context(), store.SentBoxID)
	if !sentBoxAfter.FullySynced || sentBoxAfter.NextHistoryURL != "" {
		t.Fatalf("expected sentbox FullySynced=true after p3: %+v", sentBoxAfter)
	}
}

func TestSendMutationFlushRefreshesSentAndPreservesTempIDNamespace(t *testing.T) {
	var sentTopicAdded atomic.Bool
	var sentRefreshes atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"David","primary_contact":{"id":100,"name":"David","email_address":"david@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}],"senders":[{"id":1,"account_id":1,"name":"David","email_address":"david@example.com","default":true}]}`))
		case r.URL.Path == "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"}]`))
		case r.URL.Path == "/imbox.json":
			_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Imbox","postings":[]}`))
		case r.URL.Path == "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		case r.URL.Path == "/messages.json" && r.Method == http.MethodPost:
			sentTopicAdded.Store(true)
			_, _ = w.Write([]byte(`{"id":8801,"topic_id":6601,"delayed":false}`))
		case r.URL.Path == "/messages/8801/edit.json":
			http.NotFound(w, r)
		case r.URL.Path == "/topics/6601/entries.json" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"id":8802,"topic_id":6601,"delayed":false}`))
		case r.URL.Path == "/messages/8801/forwards.json" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"id":8803,"topic_id":6602,"delayed":false}`))
		case r.URL.Path == "/topics/sent.json":
			sentRefreshes.Add(1)
			if sentTopicAdded.Load() {
				_, _ = w.Write([]byte(`{
					"title":"Sent",
					"topics":[
						{
							"id":6601,
							"account_id":1,
							"name":"Freshly Sent Email",
							"app_url":"https://app.hey.com/topics/6601",
							"active_at":"2026-12-08T18:00:00Z",
							"creator":{"id":100,"name":"David","email_address":"david@example.com","contactable_type":"User"},
							"contacts":[
								{"id":100,"name":"David","email_address":"david@example.com","contactable_type":"User"},
								{"id":201,"name":"Laura Cantos","email_address":"laura@example.com","contactable_type":"Contact"}
							],
							"latest_entry":{"id":8801,"summary":"Hello Laura!"}
						}
					]
				}`))
			} else {
				_, _ = w.Write([]byte(`{"title":"Sent","topics":[]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	eng, err := Open(t.Context(), Config{
		BaseURL:  srv.URL,
		FilesDir: filepath.Join(tmp, "files"),
		CacheDir: filepath.Join(tmp, "cache"),
	}, newMemCredStore(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	if err := eng.LoginWithToken("test-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncOnce(t.Context(), false); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	beforeRefreshes := sentRefreshes.Load()

	// Seed an existing Sent row first to prove NextTempIDTx ignores sentbox's -1e12 range.
	if err := eng.Store().CommitSentPage(t.Context(), store.SentPageCommit{
		Postings: []store.PostingRecord{{
			ID:        store.SentPostingID(4000),
			AccountID: 1,
			BoxID:     store.SentBoxID,
			BoxKind:   store.BoxKindSent,
			TopicID:   4000,
			Kind:      "topic",
			Subject:   "Existing Sent",
			Seen:      true,
			ActiveAt:  "2026-12-08T08:00:00Z",
			CreatedAt: "2026-12-08T08:00:00Z",
		}},
		FullySynced: true,
	}); err != nil {
		t.Fatal(err)
	}

	compRes, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind:         "send_compose",
		To:           []string{"laura@example.com"},
		Subject:      "Freshly Sent Email",
		BodyMarkdown: "Hello Laura!",
	})
	if err != nil {
		t.Fatalf("EnqueueAndApplyMutation(send_compose): %v", err)
	}
	// Temp IDs must remain small negative numbers (-1, -2, -3...), NOT below SentPostingIDBase!
	if compRes.TempPostingID >= 0 || compRes.TempPostingID < -1000 {
		t.Fatalf("TempPostingID = %d, expected small negative temp ID disjoint from SentPostingIDBase", compRes.TempPostingID)
	}

	flushRes, err := eng.FlushOutbox(t.Context())
	if err != nil || flushRes.Succeeded != 1 {
		t.Fatalf("FlushOutbox: res=%+v err=%v", flushRes, err)
	}
	if sentRefreshes.Load() <= beforeRefreshes {
		t.Fatalf("expected FlushOutbox after send_compose to refresh /topics/sent.json (before=%d after=%d)", beforeRefreshes, sentRefreshes.Load())
	}

	sentList, err := eng.ListBox(t.Context(), "sentbox", 20, 0)
	if err != nil {
		t.Fatalf("ListBox(sentbox): %v", err)
	}
	foundFresh := false
	for _, item := range sentList.Items {
		if item.TopicID == 6601 && item.Subject == "Freshly Sent Email" && item.SenderName == "Laura Cantos" {
			foundFresh = true
			break
		}
	}
	if !foundFresh {
		t.Fatalf("expected Freshly Sent Email in sentbox after flush, got %+v", sentList.Items)
	}
}
