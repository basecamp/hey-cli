package cmd

import (
	"reflect"
	"strings"
	"testing"
)

func TestAccountSettingsShowsTheIdentitysSettings(t *testing.T) {
	response, err := runJSONCommand(t, &settingsHEY{}, "account", "settings")
	if err != nil {
		t.Fatalf("account settings: %v", err)
	}
	want := map[string]any{
		"time_zone": "Europe/Zagreb", "time_zone_name": "Zagreb", "auto_time_zone": false, "time_format": "24h",
		"week_start": "monday", "undo_send": true, "default_sender": map[string]any{"id": float64(12), "email": "ada@example.com"},
	}
	if !reflect.DeepEqual(response.Data, want) {
		t.Errorf("data = %v", response.Data)
	}

	styled, err := runStyledCommand(t, &settingsHEY{}, "account", "settings")
	if err != nil {
		t.Fatalf("account settings --styled: %v", err)
	}
	for _, line := range []string{"Europe/Zagreb", "24h", "monday", "ada@example.com"} {
		if !strings.Contains(styled, line) {
			t.Errorf("styled output lacks %q:\n%s", line, styled)
		}
	}
}

func TestAccountSettingWrites(t *testing.T) {
	writes := []struct {
		args    []string
		summary string
		data    any
		request settingsRequest
	}{
		{[]string{"account", "time-zone", "auto"}, "Time zone set to automatic", map[string]any{"auto_time_zone": true},
			settingsRequest{Method: "PUT", Path: "/identity/auto_time_zone", Body: map[string]any{"auto_time_zone_enabled": true}}},
		{[]string{"account", "time-zone", "America/Chicago"}, "Time zone set to America/Chicago", map[string]any{"auto_time_zone": false, "time_zone": "America/Chicago"},
			settingsRequest{Method: "PUT", Path: "/identity/auto_time_zone", Body: map[string]any{"auto_time_zone_enabled": false, "time_zone": "America/Chicago"}}},
		{[]string{"account", "time-format", "12h"}, "Time format set to 12h", map[string]any{"time_format": "12h"},
			settingsRequest{Method: "PUT", Path: "/identity/time_format", Body: map[string]any{"twenty_four_hour_time_format": false}}},
		{[]string{"account", "week-start", "sunday"}, "Weeks start on sunday", map[string]any{"week_start": "sunday"},
			settingsRequest{Method: "PUT", Path: "/calendar/identity/first_week_day", Body: map[string]any{"identity_preference": map[string]any{"first_week_day": "sunday"}}}},
		{[]string{"account", "undo-send", "off"}, "Undo send turned off", map[string]any{"undo_send": false},
			settingsRequest{Method: "PUT", Path: "/identity/undo_send", Body: map[string]any{"undo_send_enabled": false}}},
		{[]string{"account", "senders", "default", "13"}, "New mail goes out from ada@example.org", map[string]any{"default_sender": map[string]any{"id": float64(13), "email": "ada@example.org"}},
			settingsRequest{Method: "PUT", Path: "/identity/default_sender", Body: map[string]any{"identity_default_sender": map[string]any{"contact_id": float64(13)}}}},
		{[]string{"account", "senders", "default", "--last-used"}, "New mail goes out from the address last used", map[string]any{"default_sender": nil},
			settingsRequest{Method: "PUT", Path: "/identity/default_sender", Body: map[string]any{"identity_default_sender": map[string]any{"contact_id": nil}}}},
		{[]string{"account", "name", "Ada L.", "--account", "6"}, "Name changed to Ada L.", map[string]any{"account_id": float64(6), "contact_id": float64(13), "name": "Ada L."},
			settingsRequest{Method: "PUT", Path: "/contacts/13/user", Body: map[string]any{"user": map[string]any{"contact_attributes": map[string]any{"name": "Ada L."}}}}},
		{[]string{"account", "name-tag", "Founder", "--account", "5"}, "Name tag set", map[string]any{"account_id": float64(5), "contact_id": float64(12), "enabled": true, "content": "<p>Founder</p>"},
			settingsRequest{Method: "PUT", Path: "/contacts/12/user", Body: map[string]any{"user": map[string]any{"name_tag_attributes": map[string]any{"content": "<p>Founder</p>", "enabled": true}}}}},
		{[]string{"account", "name-tag", "--off", "--account", "5"}, "Name tag turned off", map[string]any{"account_id": float64(5), "contact_id": float64(12), "enabled": false},
			settingsRequest{Method: "PUT", Path: "/contacts/12/user", Body: map[string]any{"user": map[string]any{"name_tag_attributes": map[string]any{"enabled": false}}}}},
		{[]string{"account", "autoresponder", "on", "--message", "Away until *Monday*", "--audience", "screened_only", "--account", "5"}, "Autoresponder turned on",
			map[string]any{"user_id": float64(3), "account_id": float64(5), "active": true, "audience": "screened_only", "content": "<p>Away until <em>Monday</em></p>"},
			settingsRequest{Method: "PUT", Path: "/my/users/3/auto_responder", Body: map[string]any{"auto_responder": map[string]any{"active": true, "audience": "screened_only", "content": "<p>Away until <em>Monday</em></p>"}}}},
		{[]string{"account", "autoresponder", "off", "--account", "5"}, "Autoresponder turned off",
			map[string]any{"user_id": float64(3), "account_id": float64(5), "active": false},
			settingsRequest{Method: "PUT", Path: "/my/users/3/auto_responder", Body: map[string]any{"auto_responder": map[string]any{"active": false}}}},
	}
	for _, write := range writes {
		t.Run(strings.Join(write.args, " "), func(t *testing.T) {
			hey := &settingsHEY{}
			response, err := runJSONCommand(t, hey, write.args...)
			if err != nil {
				t.Fatalf("%v", err)
			}
			if response.Summary != write.summary || !reflect.DeepEqual(response.Data, write.data) {
				t.Errorf("answered %q %v, want %q %v", response.Summary, response.Data, write.summary, write.data)
			}
			if got := hey.writes(); len(got) != 1 || !reflect.DeepEqual(got[0], write.request) {
				t.Errorf("sent %+v, want %+v", got, write.request)
			}
		})
	}
}

func TestAccountAutoresponderShowsTheSelectedAccounts(t *testing.T) {
	response, err := runJSONCommand(t, &settingsHEY{}, "account", "autoresponder", "--account", "5")
	if err != nil {
		t.Fatalf("account autoresponder: %v", err)
	}
	data := response.Data.(map[string]any)
	if response.Summary != "Autoresponder on" || data["user_id"] != float64(3) || data["content"] != "<div>Away until Monday.</div>" {
		t.Errorf("answered %q %v", response.Summary, data)
	}
}

func TestAccountAutorespondersPages(t *testing.T) {
	hey := &settingsHEY{}
	response, err := runJSONCommand(t, hey, "account", "autoresponders", "--all")
	if err != nil {
		t.Fatalf("account autoresponders --all: %v", err)
	}
	if pages := hey.pagesRead("/my/auto_responders"); !reflect.DeepEqual(pages, []string{"", "2"}) {
		t.Errorf("pages read = %v", pages)
	}
	if items := response.Data.([]any); len(items) != 2 || items[1].(map[string]any)["user_id"] != float64(4) {
		t.Errorf("data = %v", response.Data)
	}

	response, err = runJSONCommand(t, &settingsHEY{}, "account", "autoresponders")
	if err != nil || response.Meta["next_page"] != "2" {
		t.Errorf("one page answered meta %v, %v; want next_page 2", response.Meta, err)
	}
}

func TestAccountSettingRefusalsSendNothing(t *testing.T) {
	refusals := map[string][]string{
		"one linked mail account": {"account", "name", "Ada L."},
		"12h or 24h":              {"account", "time-format", "military"},
		"day of the week":         {"account", "week-start", "someday"},
		"on or off":               {"account", "undo-send", "maybe"},
		"--last-used":             {"account", "senders", "default", "13", "--last-used"},
		"no single sender":        {"account", "senders", "default", "nobody@example.com"},
		"--off":                   {"account", "name-tag", "--account", "5"},
		"go with on or off":       {"account", "autoresponder", "--message", "Away"},
		"audience must be":        {"account", "autoresponder", "on", "--audience", "everyone", "--account", "5"},
		"--message is empty":      {"account", "autoresponder", "on", "--message= ", "--account", "5"},
		"give one sender address": {"account", "senders", "default", ""},
	}
	for want, args := range refusals {
		t.Run(want, func(t *testing.T) {
			hey := &settingsHEY{}
			_, err := runJSONCommand(t, hey, args...)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want one naming %q", err, want)
			}
			if writes := hey.writes(); len(writes) != 0 {
				t.Errorf("sent %+v", writes)
			}
		})
	}
}

func TestSettingsListsPrintTheIDsTheirCommandsTake(t *testing.T) {
	lists := map[string][]string{
		"imbox-sgid\ngrace-sgid\n": {"notifications"},
		"5\n":                      {"account", "autoresponders"},
	}
	for want, args := range lists {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			ids, err := runFormattedCommand(t, &settingsHEY{}, []string{"--ids-only"}, args...)
			if err != nil || ids != want {
				t.Errorf("--ids-only printed %q, %v; want %q", ids, err, want)
			}
		})
	}

	ids, err := runFormattedCommand(t, &settingsHEY{}, []string{"--ids-only"}, "recycling", "--account", "5")
	if err != nil || !strings.HasPrefix(ids, "feed-sgid\n") {
		t.Errorf("recycling --ids-only printed %q, %v; want recyclable_sgids, the Feed first", ids, err)
	}
}
