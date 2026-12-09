package cmd

import (
	"reflect"
	"testing"
)

func TestRedeliveryListPages(t *testing.T) {
	hey := &settingsHEY{}
	response, err := runJSONCommand(t, hey, "redelivery", "list", "--all")
	if err != nil {
		t.Fatalf("redelivery list --all: %v", err)
	}
	if pages := hey.pagesRead("/my/inbound_redeliveries"); !reflect.DeepEqual(pages, []string{"", "2"}) {
		t.Errorf("pages read = %v", pages)
	}
	want := []any{
		map[string]any{"id": float64(21), "sender_name": "News", "sender_email_address": "news@example.com", "recipient_email_address": "ada@example.org", "created_at": "2026-11-02"},
		map[string]any{"id": float64(22), "sender_name": "Deals", "sender_email_address": "deals@example.com", "recipient_email_address": "ada@example.org"},
	}
	if response.Summary != "2 redeliveries" || !reflect.DeepEqual(response.Data, want) {
		t.Errorf("answered %q %v", response.Summary, response.Data)
	}
}

func TestRedeliveryStop(t *testing.T) {
	hey := &settingsHEY{}
	response, err := runJSONCommand(t, hey, "redelivery", "stop", "21")
	if err != nil {
		t.Fatalf("redelivery stop: %v", err)
	}
	if response.Summary != "Redelivery stopped" || !reflect.DeepEqual(response.Data, map[string]any{"id": float64(21)}) {
		t.Errorf("answered %q %v", response.Summary, response.Data)
	}
	if got := hey.writes(); !reflect.DeepEqual(got, []settingsRequest{{Method: "DELETE", Path: "/my/inbound_redeliveries/21"}}) {
		t.Errorf("sent %+v", got)
	}

	hey = &settingsHEY{}
	if _, err := runJSONCommand(t, hey, "redelivery", "stop", "news"); err == nil || len(hey.writes()) != 0 {
		t.Errorf("stop news = %v, writes %+v", err, hey.writes())
	}
}
