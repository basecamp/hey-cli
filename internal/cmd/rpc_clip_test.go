package cmd

import (
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestRPCClips(t *testing.T) {
	hey, server := newSettingsHEY(t)
	s := newSettingsRPC(t, server.URL)

	first := call(t, s, "clip.list", `{}`)
	items, _ := first["items"].([]any)
	if len(items) != 1 || first["next_page"] != "2" {
		t.Fatalf("clip.list = %v", first)
	}
	clip := items[0].(map[string]any)
	if clip["content"] != "The cabinets arrive on Tuesday" || clip["entry_id"] != float64(5512) {
		t.Errorf("clip.list first clip = %v", clip)
	}
	if creator, _ := clip["creator"].(map[string]any); creator["name"] != "Grace Hopper" {
		t.Errorf("clip.list creator = %v", clip["creator"])
	}
	second := call(t, s, "clip.list", `{"page":"2"}`)
	if items, _ := second["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != float64(40) {
		t.Errorf("clip.list page 2 = %v", second)
	}
	if _, more := second["next_page"]; more {
		t.Errorf("clip.list page 2 has a next_page: %v", second)
	}

	if got := hey.accountsRead("/clips"); !reflect.DeepEqual(got, []string{"", ""}) {
		t.Errorf("clip.list with no account read %v, want every account", got)
	}
	call(t, s, "clip.list", `{"account_id":6}`)
	if got := hey.accountsRead("/clips"); got[len(got)-1] != "6" {
		t.Errorf("clip.list on account 6 read %v", got)
	}

	created := call(t, s, "clip.create", `{"entry_id":5512,"content":"The cabinets arrive on Tuesday"}`)
	if items, _ := created["items"].([]any); len(items) != 1 {
		t.Errorf("clip.create answered %v, not the newest clips", created)
	}
	writes := hey.writes()
	want := settingsRequest{Method: "POST", Path: "/clips", Body: url.Values{"clip[entry_id]": {"5512"}, "clip[content]": {"The cabinets arrive on Tuesday"}}}
	if got := writes[len(writes)-1]; !reflect.DeepEqual(got, want) {
		t.Errorf("clip.create sent %+v, want %+v", got, want)
	}

	deleted := call(t, s, "clip.delete", `{"id":41}`)
	if deleted["id"] != float64(41) {
		t.Errorf("clip.delete = %v", deleted)
	}
	writes = hey.writes()
	if got := writes[len(writes)-1]; !reflect.DeepEqual(got, settingsRequest{Method: "DELETE", Path: "/clips/41"}) {
		t.Errorf("clip.delete sent %+v", got)
	}

	written := len(hey.writes())
	for method, params := range map[string]string{
		"clip.create": `{"entry_id":5512,"content":"  "}`,
		"clip.delete": `{"id":0}`,
	} {
		if _, err := s.dispatch(t.Context(), method, json.RawMessage(params)); err == nil {
			t.Errorf("%s(%s) was accepted", method, params)
		}
	}
	for _, params := range []string{
		`{"content":"The cabinets arrive on Tuesday"}`,
		`{"entry_id":5512,"content":"` + strings.Repeat("a", maxClipContentBytes+1) + `"}`,
	} {
		if _, err := s.dispatch(t.Context(), "clip.create", json.RawMessage(params)); err == nil {
			t.Errorf("clip.create(%.60s) was accepted", params)
		}
	}
	if got := len(hey.writes()); got != written {
		t.Errorf("rejected calls wrote to HEY %d times", got-written)
	}
}
