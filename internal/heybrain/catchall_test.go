package heybrain

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/basecamp/hey-cli/internal/apierr"
)

func TestCatchAllEnabledReadsHEYsMenu(t *testing.T) {
	menu := `{"items":[{"title":"Imbox","icon":{"name":"imbox"}},{"title":"More","menu_items":[{"title":"Spam","icon":{"name":"spam"}}]}]}`
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/my/navigation.json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(menu))
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)

	if enabled, err := eng.CatchAllEnabled(t.Context()); err != nil || enabled {
		t.Fatalf("CatchAllEnabled without the Catch-all item = %v, %v", enabled, err)
	}
	menu = strings.Replace(menu, `{"title":"Spam","icon":{"name":"spam"}}`,
		`{"title":"Spam","icon":{"name":"spam"}},{"title":"Catch-all","icon":{"name":"catchall"}}`, 1)
	if enabled, err := eng.CatchAllEnabled(t.Context()); err != nil || !enabled {
		t.Fatalf("CatchAllEnabled with the Catch-all item = %v, %v", enabled, err)
	}
}

func TestListCatchAllPagesByTheNextCursor(t *testing.T) {
	var afters []string
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/topics/nettings.json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		after := r.URL.Query().Get("after")
		afters = append(afters, after)
		switch after {
		case "":
			_, _ = w.Write([]byte(`{"nettings":[{"account_id":7,` +
				`"topic":{"id":501,"name":"Pricing question","active_at":"2026-12-03T10:00:00Z"},` +
				`"entry":{"id":9001,"created_at":"2026-12-03T09:00:00Z","subject":"Pricing question","summary":"Do you ship to Denmark?"},` +
				`"sender":{"id":77,"name":"Grace Hopper","email_address":"grace@example.com","initials":"GH"},"recipient":"sales@example.com"}],"next":"cursor-2"}`))
		case "cursor-2":
			_, _ = w.Write([]byte(`{"nettings":[{"account_id":7,"topic":{"id":502,"name":"Invoice"},"entry":{"id":9002},"recipient":"billing@example.com"}],"next":null}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)

	first, err := eng.ListCatchAll(t.Context(), "")
	if err != nil {
		t.Fatalf("ListCatchAll: %v", err)
	}
	want := PostingDTO{
		ID: 501, AccountID: 7, TopicID: 501, Kind: "topic", Subject: "Pricing question", Summary: "Do you ship to Denmark?",
		SenderName: "Grace Hopper", SenderEmail: "grace@example.com", SenderContactID: 77, SenderInitials: "GH", Seen: true,
		ActiveAt: "2026-12-03T10:00:00Z", CreatedAt: "2026-12-03T09:00:00Z", Recipient: "sales@example.com",
	}
	if first.NextPage != "cursor-2" || first.TotalCount != 0 || len(first.Items) != 1 || first.Items[0] != want {
		t.Fatalf("first page = %+v", first)
	}

	second, err := eng.ListCatchAll(t.Context(), first.NextPage)
	if err != nil {
		t.Fatalf("ListCatchAll page 2: %v", err)
	}
	if second.NextPage != "" || len(second.Items) != 1 || second.Items[0].Recipient != "billing@example.com" {
		t.Fatalf("second page = %+v", second)
	}
	if strings.Join(afters, ",") != ",cursor-2" {
		t.Fatalf("after params = %q", afters)
	}
}

func TestRestoreThreadMovesItBack(t *testing.T) {
	var requests []string
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodPut && r.URL.Path == "/topics/501/status/active.json" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)
	before := len(requests)

	if err := eng.RestoreThread(t.Context(), 501); err != nil {
		t.Fatalf("RestoreThread: %v", err)
	}
	if got := strings.Join(requests[before:], ", "); got != "PUT /topics/501/status/active.json" {
		t.Fatalf("requests = %s", got)
	}
	err := eng.RestoreThread(t.Context(), 0)
	var usage *apierr.Error
	if !errors.As(err, &usage) || usage.Code != apierr.CodeUsage {
		t.Fatalf("topic 0 error = %v, want a usage error", err)
	}
}

func TestCatchAllWaitsForAVerifiedIdentity(t *testing.T) {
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

	_, statusErr := eng.CatchAllEnabled(t.Context())
	_, listErr := eng.ListCatchAll(t.Context(), "")
	for name, err := range map[string]error{
		"status":  statusErr,
		"list":    listErr,
		"restore": eng.RestoreThread(t.Context(), 501),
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
