package mcpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/mcp/mcptest"
)

// The Catch-all pages by its own next, passed back as after. hey-mcp-server withholds
// get_topic_nettings because its result cap cuts a large page to partial_json, which
// drops next. hey mcp applies no result cap, so a large page comes back whole, next
// with it, and the action stays served.
func TestCatchallLargePageKeepsItsNext(t *testing.T) {
	nettings := make([]string, 0, 3000)
	for i := range 3000 {
		nettings = append(nettings, fmt.Sprintf(`{"topic":{"id":%d,"subject":%q}}`, 500+i, strings.Repeat("quote ", 100)))
	}
	body := `{"nettings":[` + strings.Join(nettings, ",") + `],"next":"cur-2"}`
	api := &fakeAPI{resp: &hey.Response{StatusCode: http.StatusOK, Data: json.RawMessage(body)}}
	_, session := connect(t, api, Config{})
	text, isError := mcptest.CallText(t, session, "hey_threads", map[string]any{"action": "get_topic_nettings"})
	if isError {
		t.Fatalf("get_topic_nettings: %.300s", text)
	}
	if len(text) < len(body) || !strings.Contains(text, `"cur-2"`) || strings.Contains(text, "partial_json") {
		t.Errorf("a %d-byte page came back as %d bytes, next kept: %v", len(body), len(text), strings.Contains(text, `"cur-2"`))
	}
}
