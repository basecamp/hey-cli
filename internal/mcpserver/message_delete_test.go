package mcpserver

import (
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
