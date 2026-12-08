package heybrain

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/store"
)

func TestWorldPostTokenFromURL(t *testing.T) {
	if got := WorldPostTokenFromURL("https://app.hey.com/world/posts/a63b03cc"); got != "a63b03cc" {
		t.Fatalf("got %q, want a63b03cc", got)
	}
	if got := WorldPostTokenFromURL("/world/posts/30DB1962"); got != "30db1962" {
		t.Fatalf("got %q, want 30db1962", got)
	}
	if got := WorldPostTokenFromURL("https://app.hey.com/topics/12345"); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

func TestHydrateWorldPostsBatchAndStorePersistence(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "mail.db")
	st, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.UpsertBoxes(ctx, []store.BoxRecord{
		{ID: 1, AccountID: 0, Kind: "imbox", Name: "Imbox"},
	}); err != nil {
		t.Fatalf("upsert boxes: %v", err)
	}
	if err := st.CommitBoxPage(ctx, store.BoxPageCommit{
		BoxID:       1,
		FullySynced: true,
		Postings: []store.PostingRecord{
			{
				ID:          1269851403,
				AccountID:   326597,
				BoxID:       1,
				BoxKind:     "imbox",
				TopicID:     0,
				Kind:        "world/post",
				Subject:     "Seven years from China",
				Summary:     "I first went to China in 2011...",
				SenderName:  "David Heinemeier Hansson",
				SenderEmail: "dhh@hey.com",
				ActiveAt:    "2026-10-24T12:53:44Z",
				CreatedAt:   "2026-10-24T12:53:44Z",
				AppURL:      "https://app.hey.com/world/posts/a63b03cc",
			},
		},
	}); err != nil {
		t.Fatalf("commit box page: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/identity.json" || r.URL.Path == "/identity" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   1,
				"name": "David Heinemeier Hansson",
				"accounts": []map[string]any{
					{"id": 326597, "name": "DHH", "status": "active"},
				},
			})
			return
		}
		if r.URL.Path != "/world/posts/a63b03cc.json" && r.URL.Path != "/world/posts/a63b03cc" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"post": map[string]any{
				"id":                 49649,
				"token":              "a63b03cc",
				"subject":            "Seven years from China",
				"summary":            "I first went to China in 2011...",
				"content":            `<div class="trix-content"><div>Full post body about Shenzhen.</div></div>`,
				"list_email_address": "dhh@hey.com",
				"delivered":          true,
				"deliverable":        false,
				"created_at":         "2026-10-24T12:53:44Z",
				"updated_at":         "2026-10-24T15:53:37Z",
				"url":                "https://world.hey.com/dhh/seven-years-from-china-a63b03cc",
			},
		})
	}))
	defer srv.Close()

	client := hey.NewClient(&hey.Config{BaseURL: srv.URL}, &hey.StaticTokenProvider{Token: "test-token"})
	syncer := NewSyncer(st, client, client, nil, nil, nil, srv.URL, "")

	skip := map[int64]bool{}
	didWork, hydrated, err := syncer.HydrateWorldPostsBatch(ctx, []int64{326597}, skip)
	if err != nil {
		t.Fatalf("HydrateWorldPostsBatch error: %v", err)
	}
	if !didWork || hydrated != 1 {
		t.Fatalf("didWork=%v hydrated=%d, want true, 1", didWork, hydrated)
	}

	rec, found, err := st.WorldPostByToken(ctx, "a63b03cc")
	if err != nil || !found {
		t.Fatalf("WorldPostByToken found=%v err=%v", found, err)
	}
	if !rec.Hydrated || !rec.Delivered || rec.ListEmail != "dhh@hey.com" || rec.PublicURL != "https://world.hey.com/dhh/seven-years-from-china-a63b03cc" {
		t.Fatalf("unexpected world post record: %+v", rec)
	}
	if rec.BodyText != "Full post body about Shenzhen." {
		t.Fatalf("BodyText = %q, want plain text extracted from HTML", rec.BodyText)
	}

	p, ok, err := st.PostingByID(ctx, 1269851403)
	if err != nil || !ok || !p.Hydrated {
		t.Fatalf("expected posting 1269851403 marked hydrated=true, got ok=%v hydrated=%v err=%v", ok, p.Hydrated, err)
	}

	remaining, err := st.NextUnhydratedWorldPosts(ctx, 0, 10)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected 0 remaining unhydrated world posts, got %d err=%v", len(remaining), err)
	}
}
