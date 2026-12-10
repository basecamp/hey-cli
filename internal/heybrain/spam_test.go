package heybrain

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/store"
)

func TestListSpamReadsOnePageAtATime(t *testing.T) {
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/topics/spam.json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Total-Count", "2")
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Set("Link", fmt.Sprintf(`<http://%s/topics/spam.json?page=2>; rel="next"`, r.Host))
			_, _ = w.Write([]byte(`{"title":"Spam","topics":[{"id":5001,"account_id":1,"name":"You won a prize","app_url":"https://app.hey.com/topics/5001",` +
				`"active_at":"2026-12-03T10:00:00Z","created_at":"2026-12-02T10:00:00Z",` +
				`"creator":{"id":77,"name":"Prize Desk","email_address":"prizes@example.com","initials":"PD","avatar_background_color":"#f00"},` +
				`"latest_entry":{"id":9001,"summary":"Claim it now"}}]}`))
		case "2":
			_, _ = w.Write([]byte(`{"title":"Spam","topics":[{"id":5002,"account_id":2,"name":"Cheap watches","creator":{"id":78,"name":"Watch Shop"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)

	first, err := eng.ListSpam(t.Context(), "")
	if err != nil {
		t.Fatalf("ListSpam: %v", err)
	}
	if first.TotalCount != 2 || first.NextPage != "2" || len(first.Items) != 1 {
		t.Fatalf("first page = %+v", first)
	}
	got := first.Items[0]
	want := PostingDTO{
		ID: 5001, AccountID: 1, TopicID: 5001, Kind: "topic", Subject: "You won a prize", Summary: "Claim it now",
		SenderName: "Prize Desk", SenderEmail: "prizes@example.com", SenderContactID: 77, SenderAvatarColor: "#f00",
		SenderInitials: "PD", Seen: true, ActiveAt: "2026-12-03T10:00:00Z", CreatedAt: "2026-12-02T10:00:00Z",
		AppURL: srv.URL + "/topics/5001",
	}
	if got != want {
		t.Fatalf("row = %+v\nwant  %+v", got, want)
	}

	second, err := eng.ListSpam(t.Context(), first.NextPage)
	if err != nil {
		t.Fatalf("ListSpam page 2: %v", err)
	}
	if second.NextPage != "" || len(second.Items) != 1 || second.Items[0].Subject != "Cheap watches" || second.Items[0].AccountID != 2 {
		t.Fatalf("second page = %+v", second)
	}
}

func TestNotSpamAndEmptySpam(t *testing.T) {
	var requests []string
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/topics/5001/status/ham.json",
			r.Method == http.MethodDelete && r.URL.Path == "/topics/spam/all.json":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)
	before := len(requests)

	if err := eng.MarkNotSpam(t.Context(), 5001); err != nil {
		t.Fatalf("MarkNotSpam: %v", err)
	}
	// A spam thread opened here leaves its messages in the cache; emptying Spam takes them out.
	if err := eng.store.SaveTopicEntries(t.Context(), 5002, []store.EntryRecord{
		{ID: 9002, TopicID: 5002, AccountID: 1, Kind: "message", BodyText: "Claim it now", HasBody: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := eng.EmptySpam(t.Context()); err != nil {
		t.Fatalf("EmptySpam: %v", err)
	}
	if left, err := eng.store.UnboxedTopicIDs(t.Context()); err != nil || len(left) != 0 {
		t.Fatalf("cached spam threads after emptying = %v, %v", left, err)
	}
	if got := strings.Join(requests[before:], ", "); got != "PUT /topics/5001/status/ham.json, DELETE /topics/spam/all.json" {
		t.Fatalf("requests = %s", got)
	}

	err := eng.MarkNotSpam(t.Context(), 0)
	var usage *apierr.Error
	if !errors.As(err, &usage) || usage.Code != apierr.CodeUsage {
		t.Fatalf("topic 0 error = %v, want a usage error", err)
	}
}

func TestSpamWaitsForAVerifiedIdentity(t *testing.T) {
	var requests int
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.NotFound(w, r)
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(false)
	before := requests

	_, listErr := eng.ListSpam(t.Context(), "")
	for name, err := range map[string]error{
		"list":     listErr,
		"not spam": eng.MarkNotSpam(t.Context(), 5001),
		"empty":    eng.EmptySpam(t.Context()),
	} {
		var authErr *apierr.Error
		if !errors.As(err, &authErr) || authErr.Code != apierr.CodeAuth {
			t.Errorf("%s error = %v, want an auth error", name, err)
		}
	}
	if requests != before {
		t.Errorf("unverified calls sent %d requests", requests-before)
	}
}
