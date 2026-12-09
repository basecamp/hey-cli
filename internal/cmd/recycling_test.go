package cmd

import (
	"reflect"
	"strings"
	"testing"
)

func TestRecyclingListsTheFeedRecyclersAndSuggestions(t *testing.T) {
	hey := &settingsHEY{}
	response, err := runJSONCommand(t, hey, "--account", "5", "recycling", "--all")
	if err != nil {
		t.Fatalf("recycling --all: %v", err)
	}
	if pages := hey.pagesRead("/my/accounts/5/recyclables"); !reflect.DeepEqual(pages, []string{"", "2"}) {
		t.Errorf("pages read = %v", pages)
	}
	want := []any{
		map[string]any{"recyclable_sgid": "feed-sgid", "type": "Box", "name": "The Feed", "period": "90_days", "suggested": false},
		map[string]any{"recyclable_sgid": "news-sgid", "type": "Contact", "name": "News", "email_address": "news@example.com", "period": "30_days", "suggested": false},
		map[string]any{"recyclable_sgid": "deals-sgid", "type": "Contact", "name": "Deals", "email_address": "deals@example.com", "period": "", "suggested": true},
		map[string]any{"recyclable_sgid": "shop-sgid", "type": "Domain", "name": "shop.example.com", "period": "1_day", "suggested": false},
	}
	if response.Summary != "4 recyclables" || !reflect.DeepEqual(response.Data, want) {
		t.Errorf("answered %q %v", response.Summary, response.Data)
	}

	response, err = runJSONCommand(t, &settingsHEY{}, "--account", "5", "recycling", "list")
	if err != nil || len(response.Data.([]any)) != 3 || response.Meta["next_page"] != "2" {
		t.Errorf("one page answered %v %v, %v", response.Data, response.Meta, err)
	}
}

func TestRecyclingWrites(t *testing.T) {
	writes := []struct {
		args    []string
		summary string
		data    any
		request settingsRequest
	}{
		{[]string{"recycling", "set", "feed", "30_days"}, "Recycling after 30_days",
			map[string]any{"account_id": float64(5), "recyclable_sgid": "feed-sgid", "period": "30_days"},
			settingsRequest{Method: "PUT", Path: "/my/accounts/5/recyclables/feed-sgid", Body: map[string]any{"period": "30_days"}}},
		{[]string{"recycling", "set", "deals-sgid", "1_hour"}, "Recycling after 1_hour",
			map[string]any{"account_id": float64(5), "recyclable_sgid": "deals-sgid", "period": "1_hour"},
			settingsRequest{Method: "PUT", Path: "/my/accounts/5/recyclables/deals-sgid", Body: map[string]any{"period": "1_hour"}}},
		{[]string{"recycling", "stop", "news-sgid"}, "Recycling stopped",
			map[string]any{"account_id": float64(5), "recyclable_sgid": "news-sgid", "period": nil},
			settingsRequest{Method: "DELETE", Path: "/my/accounts/5/recyclables/news-sgid"}},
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

	hey := &settingsHEY{}
	if _, err := runJSONCommand(t, hey, "--account", "5", "recycling", "set", "feed", "weekly"); err == nil || !strings.Contains(err.Error(), "1_hour, 1_day") || len(hey.writes()) != 0 {
		t.Errorf("set weekly = %v, writes %+v", err, hey.writes())
	}
}
