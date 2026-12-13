package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"
	"github.com/basecamp/mcp/mcptest"
)

func TestMessageDeleteDoesNotFollowRedirects(t *testing.T) {
	for _, targetStatus := range []int{http.StatusOK, http.StatusNoContent} {
		t.Run(http.StatusText(targetStatus), func(t *testing.T) {
			var deletes, hops atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deletes.Add(1)
					http.Redirect(w, r, "/topics/12345", http.StatusSeeOther)
					return
				}
				hops.Add(1)
				w.WriteHeader(targetStatus)
			}))
			t.Cleanup(upstream.Close)
			_, session := connect(t, heyAt(upstream.URL), Config{})
			text, isError := mcptest.CallText(t, session, "hey_threads", map[string]any{
				"action": "delete_message", "params": map[string]any{"messageId": float64(67890)},
			})
			if !isError || deletes.Load() != 1 || hops.Load() != 0 {
				t.Fatalf("result = %q, error = %t, deletes = %d, redirect hops = %d", text, isError, deletes.Load(), hops.Load())
			}
		})
	}
}

func TestMessageDeleteUsesSDKModelAndIsAbsentReadOnly(t *testing.T) {
	api := &fakeAPI{resp: &hey.Response{StatusCode: http.StatusNoContent}}
	_, session := connect(t, api, Config{})
	params := map[string]any{"action": "delete_message", "params": map[string]any{"messageId": float64(67890)}}
	text, isError := mcptest.CallText(t, session, "hey_threads", params)
	if isError || !strings.Contains(text, "204") {
		t.Fatalf("delete result = %q, error = %t", text, isError)
	}
	if api.method != http.MethodDelete || api.path != "/messages/67890" || api.body != nil {
		t.Errorf("request = %s %s, body %#v", api.method, api.path, api.body)
	}
	readOnlyAPI := &fakeAPI{}
	_, readOnly := connect(t, readOnlyAPI, Config{ReadOnly: true})
	_, isError = mcptest.CallText(t, readOnly, "hey_threads", params)
	if !isError || readOnlyAPI.method != "" {
		t.Errorf("read-only deletion: error = %t, method = %q", isError, readOnlyAPI.method)
	}
}

// delete_message says what HEY does to a message Undo Send is still holding, and to a
// shared thread and its last active message (basecamp/hey-mcp-server#111), where a client
// reads it: the hey_threads listing and the action's describe, which also marks it
// destructive.
func TestMessageDeleteNamesUndoSendAndSharedThreadsWhereServed(t *testing.T) {
	_, session := connect(t, &fakeAPI{}, Config{})
	effect := localEffects["DeleteMessage"]
	for _, want := range []string{"Undo Send is still holding", "restore_entry brings it back as a draft, unsent", "for everyone with access", "call restore_entry first", "when the message is its only entry", "a thread in Spam with other messages stays in Spam"} {
		if !strings.Contains(effect, want) {
			t.Errorf("DeleteMessage's effect doesn't say %q", want)
		}
	}
	threads := mcptest.ListTools(t, session)["hey_threads"]
	if threads == nil || !strings.Contains(threads.Description, effect) {
		t.Errorf("hey_threads' description doesn't carry delete_message's effect")
	}
	text, isError := mcptest.CallText(t, session, "hey_threads", map[string]any{
		"action": "describe", "params": map[string]any{"action": "delete_message"},
	})
	var described struct {
		Summary     string `json:"summary"`
		Doc         string `json:"doc"`
		Destructive bool   `json:"destructive"`
	}
	if isError || json.Unmarshal([]byte(text), &described) != nil {
		t.Fatalf("describe delete_message = %q, error = %t", text, isError)
	}
	if !strings.HasPrefix(described.Doc, effect) || !strings.HasSuffix(described.Summary, effect) || !described.Destructive {
		t.Errorf("describe delete_message = %s", text)
	}
}
