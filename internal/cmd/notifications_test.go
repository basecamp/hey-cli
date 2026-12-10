package cmd

import (
	"reflect"
	"strings"
	"testing"
)

func TestNotificationsListTheImboxFirstAndPage(t *testing.T) {
	for _, args := range [][]string{{"notifications", "--all"}, {"notifications", "list", "--all"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			hey := &settingsHEY{}
			response, err := runJSONCommand(t, hey, args...)
			if err != nil {
				t.Fatalf("%v", err)
			}
			if pages := hey.pagesRead("/my/notification_bells"); !reflect.DeepEqual(pages, []string{"", "2"}) {
				t.Errorf("pages read = %v", pages)
			}
			want := []any{
				map[string]any{"notifiable_sgid": "imbox-sgid", "kind": "imbox", "name": "Imbox", "notifying": true},
				map[string]any{"notifiable_sgid": "grace-sgid", "kind": "contact", "name": "Grace", "account_id": float64(5), "notifying": true},
				map[string]any{"notifiable_sgid": "kitchen-sgid", "kind": "topic", "name": "Kitchen renovation", "account_id": float64(5), "notifying": true},
			}
			if response.Summary != "3 notifications" || !reflect.DeepEqual(response.Data, want) {
				t.Errorf("answered %q %v", response.Summary, response.Data)
			}
		})
	}

	response, err := runJSONCommand(t, &settingsHEY{}, "notifications")
	if err != nil || len(response.Data.([]any)) != 2 || response.Meta["next_page"] != "2" {
		t.Errorf("one page answered %v %v, %v", response.Data, response.Meta, err)
	}
}

func TestNotificationsWrites(t *testing.T) {
	writes := []struct {
		args    []string
		summary string
		data    any
		request settingsRequest
	}{
		{[]string{"notifications", "on", "grace-sgid"}, "Notifications turned on",
			map[string]any{"notifiable_sgid": "grace-sgid", "notifying": true},
			settingsRequest{Method: "PUT", Path: "/my/notification_bells/grace-sgid"}},
		{[]string{"notifications", "off", "grace-sgid"}, "Notifications turned off",
			map[string]any{"notifiable_sgid": "grace-sgid", "notifying": false},
			settingsRequest{Method: "DELETE", Path: "/my/notification_bells/grace-sgid"}},
		{[]string{"notifications", "imbox", "off"}, "Imbox notifications turned off",
			map[string]any{"notifiable_sgid": "imbox-sgid", "notifying": false},
			settingsRequest{Method: "DELETE", Path: "/my/notification_bells/imbox-sgid"}},
		{[]string{"notifications", "imbox", "on"}, "Imbox notifications turned on",
			map[string]any{"notifiable_sgid": "imbox-sgid", "notifying": true},
			settingsRequest{Method: "PUT", Path: "/my/notification_bells/imbox-sgid"}},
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

	hey := &settingsHEY{}
	if _, err := runJSONCommand(t, hey, "notifications", "imbox", "loud"); err == nil || len(hey.writes()) != 0 {
		t.Errorf("imbox loud = %v, writes %+v", err, hey.writes())
	}
}
