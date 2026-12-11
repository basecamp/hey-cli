package mcpserver

import (
	"net/http"
	"strings"
	"testing"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"
	"github.com/basecamp/mcp/mcptest"
)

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
