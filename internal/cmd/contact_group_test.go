package cmd

import (
	"reflect"
	"strings"
	"testing"
)

func TestContactGroupListPages(t *testing.T) {
	hey := &settingsHEY{}
	response, err := runJSONCommand(t, hey, "--account", "5", "contact", "group", "list", "--all")
	if err != nil {
		t.Fatalf("contact group list --all: %v", err)
	}
	if pages := hey.pagesRead("/my/accounts/5/contact_groups"); !reflect.DeepEqual(pages, []string{"", "2"}) {
		t.Errorf("pages read = %v", pages)
	}
	want := []any{
		map[string]any{"id": float64(4), "name": "Family", "contacts_count": float64(2)},
		map[string]any{"id": float64(7), "name": "Book club", "contacts_count": float64(1)},
	}
	if response.Summary != "2 contact groups" || !reflect.DeepEqual(response.Data, want) {
		t.Errorf("answered %q %v", response.Summary, response.Data)
	}

	response, err = runJSONCommand(t, &settingsHEY{}, "--account", "5", "contact", "group", "list", "--page", "2")
	if err != nil || len(response.Data.([]any)) != 1 || response.Meta["next_page"] != nil {
		t.Errorf("--page 2 answered %v %v, %v", response.Data, response.Meta, err)
	}
}

func TestContactGroupShowPagesItsContacts(t *testing.T) {
	hey := &settingsHEY{}
	response, err := runJSONCommand(t, hey, "--account", "5", "contact", "group", "show", "4")
	if err != nil {
		t.Fatalf("contact group show: %v", err)
	}
	data := response.Data.(map[string]any)
	if data["contact_group"].(map[string]any)["name"] != "Family" || len(data["contacts"].([]any)) != 1 || response.Meta["next_page"] != "2" {
		t.Errorf("answered %v %v", data, response.Meta)
	}

	response, err = runJSONCommand(t, hey, "--account", "5", "contact", "group", "show", "4", "--all")
	if err != nil {
		t.Fatalf("contact group show --all: %v", err)
	}
	contacts := response.Data.(map[string]any)["contacts"].([]any)
	if len(contacts) != 2 || contacts[1].(map[string]any)["email_address"] != "david@example.com" {
		t.Errorf("contacts = %v", contacts)
	}
}

func TestContactGroupWrites(t *testing.T) {
	writes := []struct {
		args    []string
		summary string
		data    any
		request settingsRequest
	}{
		{[]string{"contact", "group", "create", "Book club", "--contact", "jason@example.com"}, "Contact group created",
			map[string]any{"id": float64(7), "name": "Book club", "contacts_count": float64(1)},
			settingsRequest{Method: "POST", Path: "/my/accounts/5/contact_groups", Body: map[string]any{"contact_group": map[string]any{"name": "Book club", "contacts": []any{"jason@example.com"}}}}},
		{[]string{"contact", "group", "update", "4", "--name", "Close family"}, "Contact group updated",
			map[string]any{"id": float64(4), "name": "Close family"},
			settingsRequest{Method: "PUT", Path: "/my/accounts/5/contact_groups/4", Body: map[string]any{"contact_group": map[string]any{"name": "Close family"}}}},
		{[]string{"contact", "group", "update", "4", "--contact="}, "Contact group updated",
			map[string]any{"id": float64(4), "contacts": []any{}},
			settingsRequest{Method: "PUT", Path: "/my/accounts/5/contact_groups/4", Body: map[string]any{"contact_group": map[string]any{"contacts": []any{}}}}},
		{[]string{"contact", "group", "delete", "4"}, "Contact group deleted", map[string]any{"id": float64(4)},
			settingsRequest{Method: "DELETE", Path: "/my/accounts/5/contact_groups/4"}},
	}
	for _, write := range writes {
		t.Run(strings.Join(write.args, " "), func(t *testing.T) {
			hey := &settingsHEY{}
			response, err := runJSONCommand(t, hey, append([]string{"--account", "5"}, write.args...)...)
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

func TestContactGroupRefusalsSendNothing(t *testing.T) {
	refusals := map[string][]string{
		"one linked mail account":    {"contact", "group", "list"},
		"invalid contact group ID":   {"--account", "5", "contact", "group", "delete", "family"},
		"provide a name, contacts":   {"--account", "5", "contact", "group", "update", "4"},
		"name cannot be empty":       {"--account", "5", "contact", "group", "update", "4", "--name", " "},
		"group name cannot be empty": {"--account", "5", "contact", "group", "create", " "},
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
