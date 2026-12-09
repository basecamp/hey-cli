package heybrain

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/basecamp/hey-cli/internal/apierr"
)

func TestViewCollectionReadsOnePageAtATime(t *testing.T) {
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.TrimSuffix(r.URL.Path, ".json") != "/collections/55" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Total-Count", "3")
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Set("Link", fmt.Sprintf(`<http://%s/collections/55.json?page=2>; rel="next"`, r.Host))
			_, _ = w.Write([]byte(`{"id":55,"name":"Kitchen remodel","postings":[` +
				`{"id":1001,"account_id":1,"box_id":11,"kind":"topic","name":"Cabinet quote","app_url":"https://app.hey.com/topics/5001","active_at":"2026-12-03T10:00:00Z","created_at":"2026-12-01T10:00:00Z","visible_entry_count":2},` +
				`{"id":1002,"account_id":2,"box_id":12,"kind":"topic","name":"Tile samples","app_url":"https://app.hey.com/topics/5002","active_at":"2026-12-02T10:00:00Z","created_at":"2026-12-01T10:00:00Z","visible_entry_count":1}]}`))
		case "2":
			_, _ = w.Write([]byte(`{"id":55,"name":"Kitchen remodel","postings":[` +
				`{"id":1003,"account_id":1,"box_id":11,"kind":"topic","name":"Permit approved","app_url":"https://app.hey.com/topics/5003","active_at":"2026-12-01T10:00:00Z","created_at":"2026-12-01T10:00:00Z","visible_entry_count":1}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)

	first, err := eng.ViewCollection(t.Context(), 55, "")
	if err != nil {
		t.Fatalf("ViewCollection: %v", err)
	}
	if first.ID != 55 || first.Name != "Kitchen remodel" || first.TotalCount != 3 || first.NextPage != "2" {
		t.Fatalf("first page = %+v", first)
	}
	if got := subjectsAndTopics(first.Items); got != "Cabinet quote/5001/1 Tile samples/5002/2" {
		t.Fatalf("first page items = %s", got)
	}

	second, err := eng.ViewCollection(t.Context(), 55, first.NextPage)
	if err != nil {
		t.Fatalf("ViewCollection page 2: %v", err)
	}
	if second.NextPage != "" || subjectsAndTopics(second.Items) != "Permit approved/5003/1" {
		t.Fatalf("second page = %+v", second)
	}

	_, err = eng.ViewCollection(t.Context(), 0, "")
	var usage *apierr.Error
	if !errors.As(err, &usage) || usage.Code != apierr.CodeUsage {
		t.Fatalf("collection 0 error = %v, want a usage error", err)
	}
}

func subjectsAndTopics(items []PostingDTO) string {
	parts := make([]string, len(items))
	for i, p := range items {
		parts[i] = fmt.Sprintf("%s/%d/%d", p.Subject, p.TopicID, p.AccountID)
	}
	return strings.Join(parts, " ")
}
