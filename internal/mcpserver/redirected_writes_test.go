package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// redirectedHEY answers each request with answer and records what was asked.
type redirectedHEY struct {
	mu   sync.Mutex
	hits []string
}

func (h *redirectedHEY) serve(t *testing.T, answer func(http.ResponseWriter, *http.Request)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.hits = append(h.hits, r.Method+" "+r.URL.RequestURI())
		h.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (h *redirectedHEY) called() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.hits)
}

func redirectTo(location string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusSeeOther)
	}
}

// HEY answers a restore it made with a redirect to the thread. The SDK follows no
// write's redirect, so restore_entry reads that answer through Entries().Restore.
func TestRestoreEntryReadsItsRedirect(t *testing.T) {
	var hey redirectedHEY
	url := hey.serve(t, redirectTo("/topics/5"))
	text, isError := callThreads(t, heyAt(url), "restore_entry", map[string]any{"entryId": float64(5)})
	if isError {
		t.Fatalf("a restore HEY made was reported as an error: %s", text)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("result %q: %v", text, err)
	}
	if got["restored"] != true || got["entry_id"] != float64(5) {
		t.Errorf("result = %v", got)
	}
	if want := []string{"PUT /entries/5/status/active.json"}; !slices.Equal(hey.called(), want) {
		t.Errorf("requests = %v, want %v", hey.called(), want)
	}
}

// A redirect anywhere but the thread is no restore.
func TestRestoreEntryRefusesAnotherRedirect(t *testing.T) {
	var hey redirectedHEY
	url := hey.serve(t, redirectTo("/messages/5/edit"))
	text, isError := callThreads(t, heyAt(url), "restore_entry", map[string]any{"entryId": float64(5)})
	if !isError {
		t.Fatalf("a redirect elsewhere was reported as a restore: %s", text)
	}
	if hits := hey.called(); len(hits) != 1 {
		t.Errorf("requests = %v, want the one write", hits)
	}
}

// The account filter a raw request would carry in its query rides the restore too.
func TestRestoreEntryCarriesTheAccountFilter(t *testing.T) {
	var hey redirectedHEY
	url := hey.serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/identity.json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1,"accounts":[{"id":7,"status":"active","purpose":"personal"}]}`))
			return
		}
		redirectTo("/topics/5")(w, r)
	})
	text, isError := callThreads(t, heyAt(url), "restore_entry", map[string]any{"entryId": float64(5), "filtered_account_id": float64(7)})
	if isError {
		t.Fatalf("restore: %s", text)
	}
	hits := hey.called()
	if !slices.Contains(hits, "PUT /entries/5/status/active.json?filtered_account_id=7") {
		t.Errorf("requests = %v, want the restore filtered to account 7", hits)
	}
}

// An account the identity can't reach sends nothing, and says so.
func TestRestoreEntryWithAnUnknownAccountSendsNothing(t *testing.T) {
	var hey redirectedHEY
	url := hey.serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/identity.json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1,"accounts":[{"id":7,"status":"active","purpose":"personal"}]}`))
			return
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	})
	text, isError := callThreads(t, heyAt(url), "restore_entry", map[string]any{"entryId": float64(5), "filtered_account_id": float64(8)})
	if !isError {
		t.Fatalf("restore with an unknown account: %s", text)
	}
	mustContain(t, text, "restore_entry was not sent", "account 8 isn't one hey mcp's sign-in can reach")
	if strings.Contains(text, "404") {
		t.Errorf("a local refusal reads as HEY's 404: %s", text)
	}
}

// An identity read that fails sends nothing, and says so without the transport's text.
func TestRestoreEntryWhenTheAccountCantBeCheckedSendsNothing(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	text, isError := callThreads(t, heyAt(url), "restore_entry", map[string]any{"entryId": float64(5), "filtered_account_id": float64(7)})
	if !isError {
		t.Fatalf("restore with no HEY to answer: %s", text)
	}
	mustContain(t, text, "restore_entry was not sent")
	assertNoLeak(t, text)
}

// HEY answers an undo with a redirect to the unsent message's editor; the undo reads
// the entry from it.
func TestUndoTopicSendReadsItsRedirect(t *testing.T) {
	var hey redirectedHEY
	url := hey.serve(t, redirectTo("/messages/9/edit"))
	text, isError := callThreads(t, heyAt(url), "undo_topic_send", map[string]any{"topicId": float64(3)})
	if isError {
		t.Fatalf("an undo HEY made was reported as an error: %s", text)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("result %q: %v", text, err)
	}
	if _, named := got["topic_id"]; got["undone"] != true || named || got["entry_id"] != float64(9) {
		t.Errorf("result = %v", got)
	}
	if hits := hey.called(); len(hits) != 1 {
		t.Errorf("requests = %v, want the one write", hits)
	}
}

// A redirect that names no draft, the thread alone, is no confirmed undo.
func TestUndoTopicSendWithoutADraftIsUnconfirmed(t *testing.T) {
	var hey redirectedHEY
	url := hey.serve(t, redirectTo("/topics/3"))
	text, isError := callThreads(t, heyAt(url), "undo_topic_send", map[string]any{"topicId": float64(3)})
	if !isError {
		t.Fatalf("an undo naming no draft was reported as done: %s", text)
	}
	mustContain(t, text, "may not have called the message back")
	if hits := hey.called(); len(hits) != 1 {
		t.Errorf("requests = %v, want the one write", hits)
	}
}

// An undo HEY declines is an error.
func TestUndoTopicSendDeclinedIsAnError(t *testing.T) {
	var hey redirectedHEY
	url := hey.serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) })
	text, isError := callThreads(t, heyAt(url), "undo_topic_send", map[string]any{"topicId": float64(3)})
	if !isError {
		t.Fatalf("a declined undo was reported as done: %s", text)
	}
}
