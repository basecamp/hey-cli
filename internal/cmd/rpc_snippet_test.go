package cmd

import (
	"encoding/json"
	"net/url"
	"reflect"
	"testing"
)

func TestRPCSnippets(t *testing.T) {
	hey, server := newSettingsHEY(t)
	s := newSettingsRPC(t, server.URL)

	listed := call(t, s, "snippet.list", `{}`)
	items, _ := listed["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["name"] != "Office hours" || items[1].(map[string]any)["content_html"] == "" {
		t.Errorf("snippet.list = %v", listed)
	}
	if _, more := listed["next_page"]; more {
		t.Errorf("snippet.list has a next_page: %v", listed)
	}

	writes := []struct {
		method, params string
		request        settingsRequest
	}{
		{"snippet.create", `{"name":" Greeting ","content_html":"<div class=\"trix-content\"><div>Hi <strong>there</strong></div></div>"}`,
			settingsRequest{Method: "POST", Path: "/snippets", Body: url.Values{"snippet[name]": {"Greeting"}, "snippet[content]": {"<div>Hi <strong>there</strong></div>"}}}},
		{"snippet.create", `{"name":"Thanks","content":"Thanks, **Ada**"}`,
			settingsRequest{Method: "POST", Path: "/snippets", Body: url.Values{"snippet[name]": {"Thanks"}, "snippet[content]": {"<p>Thanks, <strong>Ada</strong></p>"}}}},
		{"snippet.update", `{"id":3,"name":"Hours"}`,
			settingsRequest{Method: "PATCH", Path: "/snippets/3", Body: url.Values{"snippet[name]": {"Hours"}}}},
		{"snippet.update", `{"id":3,"content_html":"<div>Monday to Friday</div>"}`,
			settingsRequest{Method: "PATCH", Path: "/snippets/3", Body: url.Values{"snippet[content]": {"<div>Monday to Friday</div>"}}}},
		{"snippet.delete", `{"id":3}`,
			settingsRequest{Method: "DELETE", Path: "/snippets/3"}},
	}
	for _, w := range writes {
		answer := call(t, s, w.method, w.params)
		if items, _ := answer["items"].([]any); len(items) != 2 {
			t.Errorf("%s(%s) answered %v, not the snippets after it", w.method, w.params, answer)
		}
		sent := hey.writes()
		if got := sent[len(sent)-1]; !reflect.DeepEqual(got, w.request) {
			t.Errorf("%s(%s) sent %+v, want %+v", w.method, w.params, got, w.request)
		}
	}

	written := len(hey.writes())
	for method, params := range map[string]string{
		"snippet.create": `{"name":"Greeting","content":"Hi","content_html":"<div>Hi</div>"}`,
		"snippet.update": `{"id":3}`,
		"snippet.delete": `{"id":0}`,
	} {
		if _, err := s.dispatch(t.Context(), method, json.RawMessage(params)); err == nil {
			t.Errorf("%s(%s) was accepted", method, params)
		}
	}
	for _, params := range []string{
		`{"name":" ","content":"Hi"}`,
		`{"name":"Greeting","content_html":" "}`,
		`{"name":"Greeting","content":"","content_html":"<div>Hi</div>"}`,
	} {
		if _, err := s.dispatch(t.Context(), "snippet.create", json.RawMessage(params)); err == nil {
			t.Errorf("snippet.create(%s) was accepted", params)
		}
	}
	if _, err := s.dispatch(t.Context(), "snippet.update", json.RawMessage(`{"id":3,"content":"Hi","content_html":"<div>Hi</div>"}`)); err == nil {
		t.Error("snippet.update with content and content_html was accepted")
	}
	if got := len(hey.writes()); got != written {
		t.Errorf("rejected calls wrote to HEY %d times", got-written)
	}
}
