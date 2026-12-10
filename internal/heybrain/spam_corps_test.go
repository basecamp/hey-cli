package heybrain

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/store"
)

func TestSpamCorpsStatusJoinAndLeave(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	enlisted := false
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/identity.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "name": "David", "spam_spotter": enlisted})
		case r.URL.Path == "/my/spam_spotter.json" && (r.Method == http.MethodPost || r.Method == http.MethodDelete):
			requests = append(requests, r.Method)
			enlisted = r.Method == http.MethodPost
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

	if got, err := eng.SpamCorpsStatus(t.Context()); err != nil || got {
		t.Fatalf("status before joining = %v, %v", got, err)
	}
	if err := eng.JoinSpamCorps(t.Context()); err != nil {
		t.Fatalf("JoinSpamCorps: %v", err)
	}
	if got, err := eng.SpamCorpsStatus(t.Context()); err != nil || !got {
		t.Fatalf("status after joining = %v, %v", got, err)
	}
	if err := eng.LeaveSpamCorps(t.Context()); err != nil {
		t.Fatalf("LeaveSpamCorps: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(requests, ",") != "POST,DELETE" {
		t.Fatalf("requests = %v", requests)
	}
}

func TestScreenAllAsSpamScreensOutAndForgetsEachSender(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && r.URL.Path == "/clearances/bulk.json" {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, string(raw))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"clearances":[]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)
	if err := eng.store.ReplaceClearances(t.Context(), 0, []store.ClearanceRecord{
		{ID: 11, TopicID: 501, SenderName: "Prize Desk", SenderEmail: "prizes@example.com", Subject: "You won", CreatedAt: "2026-12-05T11:00:00Z"},
		{ID: 12, TopicID: 502, SenderName: "Watch Shop", SenderEmail: "watches@example.com", Subject: "Deals", CreatedAt: "2026-12-05T12:00:00Z"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := eng.ScreenAllAsSpam(t.Context(), []int64{11, 12}); err != nil {
		t.Fatalf("ScreenAllAsSpam: %v", err)
	}
	mu.Lock()
	if len(bodies) != 1 {
		t.Fatalf("bulk requests = %v", bodies)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(bodies[0]), &body); err != nil {
		t.Fatal(err)
	}
	mu.Unlock()
	if body["ids"] != "11,12" || body["status"] != "denied" || body["spam"] != true {
		t.Fatalf("bulk body = %v", body)
	}
	var left int
	if err := eng.readDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM clearances`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d clearances left after marking all as spam", left)
	}

	var usage *apierr.Error
	if err := eng.ScreenAllAsSpam(t.Context(), nil); !errors.As(err, &usage) || usage.Code != apierr.CodeUsage {
		t.Fatalf("empty ids error = %v, want a usage error", err)
	}
}

func TestScreeningOutAsSpamSendsTheSpamFlag(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/clearances/11.json" || r.URL.Path == "/clearances/11" {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, r.Method+" "+string(raw))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":11,"status":"denied"}`))
			return
		}
		if r.URL.Path == "/clearances.json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)
	if err := eng.store.ReplaceClearances(t.Context(), 0, []store.ClearanceRecord{
		{ID: 11, TopicID: 501, SenderName: "Prize Desk", SenderEmail: "prizes@example.com", Subject: "You won", CreatedAt: "2026-12-05T11:00:00Z"},
	}); err != nil {
		t.Fatal(err)
	}

	_, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{Kind: "screen", ClearanceID: 11, Decision: "approved", Spam: true})
	var usage *apierr.Error
	if !errors.As(err, &usage) || usage.Code != apierr.CodeUsage {
		t.Fatalf("approving as spam error = %v, want a usage error", err)
	}

	if _, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{Kind: "screen", ClearanceID: 11, Decision: "denied", Spam: true}); err != nil {
		t.Fatalf("screen out as spam: %v", err)
	}
	if _, err := eng.FlushOutbox(t.Context()); err != nil {
		t.Fatalf("FlushOutbox: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 || !strings.Contains(bodies[0], `"spam":true`) || !strings.Contains(bodies[0], `"denied"`) {
		t.Fatalf("screen requests = %v", bodies)
	}
}
