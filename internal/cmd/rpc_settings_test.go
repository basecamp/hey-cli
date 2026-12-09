package cmd

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/basecamp/hey-cli/internal/heybrain"
)

func newSettingsHEY(t *testing.T) (*settingsHEY, *httptest.Server) {
	t.Helper()
	hey := &settingsHEY{}
	server := httptest.NewServer(hey)
	t.Cleanup(server.Close)
	return hey, server
}
func newSettingsRPC(t *testing.T, baseURL string) *rpcServer {
	t.Helper()
	t.Setenv("HEY_TOKEN", "")
	t.Setenv("HEY_NO_KEYRING", "1")
	eng, err := heybrain.Open(t.Context(), heybrain.Config{BaseURL: baseURL, FilesDir: t.TempDir(), CacheDir: t.TempDir()}, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	if err := eng.LoginWithToken("tok"); err != nil {
		t.Fatalf("LoginWithToken: %v", err)
	}
	return &rpcServer{eng: eng}
}

// call dispatches method with params and answers the result as hey-qt reads it: JSON.
func call(t *testing.T, s *rpcServer, method, params string) map[string]any {
	t.Helper()
	result, err := s.dispatch(t.Context(), method, json.RawMessage(params))
	if err != nil {
		t.Fatalf("%s(%s): %v", method, params, err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("%s: marshal: %v", method, err)
	}
	var answer map[string]any
	if err := json.Unmarshal(raw, &answer); err != nil {
		t.Fatalf("%s answered %s, not an object", method, raw)
	}
	return answer
}

func TestRPCAccountSettings(t *testing.T) {
	hey, server := newSettingsHEY(t)
	s := newSettingsRPC(t, server.URL)

	settings := call(t, s, "account.settings", `{}`)
	want := map[string]any{
		"time_zone": "Europe/Zagreb", "time_zone_name": "Zagreb", "auto_time_zone": false, "time_format": "24h",
		"week_start": "monday", "undo_send": true, "default_sender": map[string]any{"id": float64(12), "email": "ada@example.com"},
	}
	if !reflect.DeepEqual(settings, want) {
		t.Errorf("account.settings = %v", settings)
	}

	answers := []struct {
		method, params string
		answer         map[string]any
		request        settingsRequest
	}{
		{"account.time_zone", `{"time_zone":"auto"}`, map[string]any{"auto_time_zone": true},
			settingsRequest{Method: "PUT", Path: "/identity/auto_time_zone", Body: map[string]any{"auto_time_zone_enabled": true}}},
		{"account.time_zone", `{"time_zone":"America/Chicago"}`, map[string]any{"auto_time_zone": false, "time_zone": "America/Chicago"},
			settingsRequest{Method: "PUT", Path: "/identity/auto_time_zone", Body: map[string]any{"auto_time_zone_enabled": false, "time_zone": "America/Chicago"}}},
		{"account.time_format", `{"time_format":"12h"}`, map[string]any{"time_format": "12h"},
			settingsRequest{Method: "PUT", Path: "/identity/time_format", Body: map[string]any{"twenty_four_hour_time_format": false}}},
		{"account.week_start", `{"week_start":"Sunday"}`, map[string]any{"week_start": "sunday"},
			settingsRequest{Method: "PUT", Path: "/calendar/identity/first_week_day", Body: map[string]any{"identity_preference": map[string]any{"first_week_day": "sunday"}}}},
		{"account.undo_send", `{"on":false}`, map[string]any{"undo_send": false},
			settingsRequest{Method: "PUT", Path: "/identity/undo_send", Body: map[string]any{"undo_send_enabled": false}}},
		{"account.senders.default", `{"sender":"ADA@example.org"}`, map[string]any{"default_sender": map[string]any{"id": float64(13), "email": "ada@example.org"}},
			settingsRequest{Method: "PUT", Path: "/identity/default_sender", Body: map[string]any{"identity_default_sender": map[string]any{"contact_id": float64(13)}}}},
		{"account.senders.default", `{"last_used":true}`, map[string]any{"default_sender": nil},
			settingsRequest{Method: "PUT", Path: "/identity/default_sender", Body: map[string]any{"identity_default_sender": map[string]any{"contact_id": nil}}}},
	}
	for _, a := range answers {
		if answer := call(t, s, a.method, a.params); !reflect.DeepEqual(answer, a.answer) {
			t.Errorf("%s(%s) = %v, want %v", a.method, a.params, answer, a.answer)
		}
		writes := hey.writes()
		if got := writes[len(writes)-1]; !reflect.DeepEqual(got, a.request) {
			t.Errorf("%s(%s) sent %+v, want %+v", a.method, a.params, got, a.request)
		}
	}

	for method, params := range map[string]string{
		"account.time_format":     `{"time_format":"military"}`,
		"account.undo_send":       `{}`,
		"account.senders.default": `{"sender":"ada@example.com","last_used":true}`,
	} {
		if _, err := s.dispatch(t.Context(), method, json.RawMessage(params)); err == nil {
			t.Errorf("%s(%s) was accepted", method, params)
		}
	}
}

func TestRPCAccountProfileAndAutoresponderActOnOneAccount(t *testing.T) {
	hey, server := newSettingsHEY(t)
	s := newSettingsRPC(t, server.URL)

	if _, err := s.dispatch(t.Context(), "account.name", json.RawMessage(`{"name":"Ada L."}`)); err == nil || !strings.Contains(err.Error(), "one linked mail account") {
		t.Fatalf("account.name without an account = %v; want a usage error naming the choice", err)
	}

	if answer := call(t, s, "account.name", `{"account_id":5,"name":" Ada L. "}`); !reflect.DeepEqual(answer, map[string]any{"account_id": float64(5), "contact_id": float64(12), "name": "Ada L."}) {
		t.Errorf("account.name = %v", answer)
	}
	call(t, s, "account.name_tag", `{"account_id":5,"text":"Founder"}`)
	call(t, s, "account.name_tag", `{"account_id":5,"off":true}`)
	call(t, s, "account.name_tag", `{"account_id":5,"text":"Founder <em>and</em> CEO","text_is_html":true}`)
	if blank := call(t, s, "account.name_tag", `{"account_id":5,"text":"<div><br></div>","text_is_html":true}`); blank["enabled"] != false {
		t.Errorf("account.name_tag with an emptied editor's HTML = %v, want it off", blank)
	}
	s.account = "5"
	responder := call(t, s, "account.autoresponder", `{}`)
	if responder["active"] != true || responder["content"] != "<div>Away until Monday.</div>" {
		t.Errorf("account.autoresponder = %v", responder)
	}
	change := call(t, s, "account.autoresponder", `{"on":true,"message":"Back **Monday**","audience":"screened_only"}`)
	if change["user_id"] != float64(3) || change["active"] != true {
		t.Errorf("account.autoresponder on = %v", change)
	}
	html := call(t, s, "account.autoresponder", `{"on":true,"message":"Back <em>Monday</em>","message_is_html":true}`)
	if html["content"] != "Back <em>Monday</em>" {
		t.Errorf("account.autoresponder with HTML = %v", html)
	}

	want := []settingsRequest{
		{Method: "PUT", Path: "/contacts/12/user", Body: map[string]any{"user": map[string]any{"contact_attributes": map[string]any{"name": "Ada L."}}}},
		{Method: "PUT", Path: "/contacts/12/user", Body: map[string]any{"user": map[string]any{"name_tag_attributes": map[string]any{"content": "<p>Founder</p>", "enabled": true}}}},
		{Method: "PUT", Path: "/contacts/12/user", Body: map[string]any{"user": map[string]any{"name_tag_attributes": map[string]any{"enabled": false}}}},
		{Method: "PUT", Path: "/contacts/12/user", Body: map[string]any{"user": map[string]any{"name_tag_attributes": map[string]any{"content": "Founder <em>and</em> CEO", "enabled": true}}}},
		{Method: "PUT", Path: "/contacts/12/user", Body: map[string]any{"user": map[string]any{"name_tag_attributes": map[string]any{"enabled": false}}}},
		{Method: "PUT", Path: "/my/users/3/auto_responder", Body: map[string]any{"auto_responder": map[string]any{"active": true, "audience": "screened_only", "content": "<p>Back <strong>Monday</strong></p>"}}},
		{Method: "PUT", Path: "/my/users/3/auto_responder", Body: map[string]any{"auto_responder": map[string]any{"active": true, "content": "Back <em>Monday</em>"}}},
	}
	if got := hey.writes(); !reflect.DeepEqual(got, want) {
		t.Errorf("writes = %+v\nwant %+v", got, want)
	}
}

func TestRPCListsPage(t *testing.T) {
	_, server := newSettingsHEY(t)
	s := newSettingsRPC(t, server.URL)
	s.account = "5"

	lists := []struct {
		method string
		first  int
		key    string
		value  any
	}{
		{"account.autoresponders", 1, "user_id", float64(4)},
		{"contact.groups", 1, "id", float64(7)},
		{"notifications.list", 2, "notifiable_sgid", "kitchen-sgid"},
		{"recycling.list", 3, "recyclable_sgid", "shop-sgid"},
		{"redelivery.list", 1, "id", float64(22)},
		{"share.list", 1, "topic_id", float64(43)},
		{"screener.history", 1, "id", float64(92)},
	}
	for _, list := range lists {
		first := call(t, s, list.method, `{}`)
		items, _ := first["items"].([]any)
		if len(items) != list.first || first["next_page"] != "2" {
			t.Errorf("%s first page = %v", list.method, first)
			continue
		}
		second := call(t, s, list.method, `{"page":"2"}`)
		items, _ = second["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)[list.key] != list.value {
			t.Errorf("%s page 2 = %v", list.method, second)
		}
		if _, more := second["next_page"]; more {
			t.Errorf("%s page 2 has a next_page: %v", list.method, second)
		}
	}

	group := call(t, s, "contact.group.show", `{"id":4}`)
	if group["contact_group"].(map[string]any)["name"] != "Family" || len(group["contacts"].([]any)) != 1 || group["next_page"] != "2" {
		t.Errorf("contact.group.show = %v", group)
	}
	if group = call(t, s, "contact.group.show", `{"id":4,"page":"2"}`); group["contacts"].([]any)[0].(map[string]any)["id"] != float64(43) {
		t.Errorf("contact.group.show page 2 = %v", group)
	}
}

func TestRPCWritesAnswerWhatHEYAnswers(t *testing.T) {
	hey, server := newSettingsHEY(t)
	s := newSettingsRPC(t, server.URL)
	s.account = "5"

	answers := []struct {
		method, params string
		answer         map[string]any
		request        settingsRequest
	}{
		{"contact.group.create", `{"name":"Book club","contacts":[" jason@example.com ",""]}`,
			map[string]any{"id": float64(7), "name": "Book club", "contacts_count": float64(1)},
			settingsRequest{Method: "POST", Path: "/my/accounts/5/contact_groups", Body: map[string]any{"contact_group": map[string]any{"name": "Book club", "contacts": []any{"jason@example.com"}}}}},
		{"contact.group.update", `{"id":4,"contacts":[]}`,
			map[string]any{"id": float64(4), "contacts": []any{}},
			settingsRequest{Method: "PUT", Path: "/my/accounts/5/contact_groups/4", Body: map[string]any{"contact_group": map[string]any{"contacts": []any{}}}}},
		{"contact.group.delete", `{"id":4}`, map[string]any{"id": float64(4)},
			settingsRequest{Method: "DELETE", Path: "/my/accounts/5/contact_groups/4"}},
		{"notifications.on", `{"notifiable_sgid":"grace-sgid"}`, map[string]any{"notifiable_sgid": "grace-sgid", "notifying": true},
			settingsRequest{Method: "PUT", Path: "/my/notification_bells/grace-sgid"}},
		{"notifications.off", `{"notifiable_sgid":"grace-sgid"}`, map[string]any{"notifiable_sgid": "grace-sgid", "notifying": false},
			settingsRequest{Method: "DELETE", Path: "/my/notification_bells/grace-sgid"}},
		{"notifications.imbox", `{"on":true}`, map[string]any{"notifiable_sgid": "imbox-sgid", "notifying": true},
			settingsRequest{Method: "PUT", Path: "/my/notification_bells/imbox-sgid"}},
		{"recycling.set", `{"recyclable":"feed","period":"30_days"}`, map[string]any{"account_id": float64(5), "recyclable_sgid": "feed-sgid", "period": "30_days"},
			settingsRequest{Method: "PUT", Path: "/my/accounts/5/recyclables/feed-sgid", Body: map[string]any{"period": "30_days"}}},
		{"recycling.stop", `{"account_id":5,"recyclable":"news-sgid"}`, map[string]any{"account_id": float64(5), "recyclable_sgid": "news-sgid", "period": nil},
			settingsRequest{Method: "DELETE", Path: "/my/accounts/5/recyclables/news-sgid"}},
		{"redelivery.stop", `{"id":21}`, map[string]any{"id": float64(21)},
			settingsRequest{Method: "DELETE", Path: "/my/inbound_redeliveries/21"}},
		{"unshare", `{"thread_id":42}`, map[string]any{"thread_id": float64(42)},
			settingsRequest{Method: "DELETE", Path: "/topics/42/publication"}},
		{"screener.deny", `{"clearance_ids":[91],"spam":true}`,
			map[string]any{"items": []any{map[string]any{"id": float64(91), "status": "denied", "name": "Glenn", "email_address": "glenn@example.com"}}},
			settingsRequest{Method: "PATCH", Path: "/clearances/91", Body: map[string]any{"status": "denied", "spam": true}}},
	}
	for _, a := range answers {
		if answer := call(t, s, a.method, a.params); !reflect.DeepEqual(answer, a.answer) {
			t.Errorf("%s(%s) = %v, want %v", a.method, a.params, answer, a.answer)
		}
		writes := hey.writes()
		if got := writes[len(writes)-1]; !reflect.DeepEqual(got, a.request) {
			t.Errorf("%s(%s) sent %+v, want %+v", a.method, a.params, got, a.request)
		}
	}

	approved := call(t, s, "screener.approve", `{"clearance_ids":[91,92]}`)
	if items := approved["items"].([]any); len(items) != 2 || items[1].(map[string]any)["status"] != "approved" {
		t.Errorf("screener.approve = %v", approved)
	}
	for method, params := range map[string]string{
		"screener.approve":     `{"clearance_ids":[91,92],"seen":true}`,
		"screener.deny":        `{"clearance_ids":[]}`,
		"recycling.set":        `{"recyclable":"feed","period":"weekly"}`,
		"contact.group.update": `{"id":4}`,
		"unshare":              `{}`,
	} {
		if _, err := s.dispatch(t.Context(), method, json.RawMessage(params)); err == nil {
			t.Errorf("%s(%s) was accepted", method, params)
		}
	}

	for _, gone := range []string{"settings.get", "screener.rescreen", "notification_bells.list", "shared_links.list", "profile.get"} {
		if _, err := s.dispatch(t.Context(), gone, nil); err == nil || !strings.Contains(err.Error(), "unknown RPC method") {
			t.Errorf("%s still answers: %v", gone, err)
		}
	}
}

func TestRPCWeekStartKeepsTheStoresCopyForBubbleUps(t *testing.T) {
	_, server := newSettingsHEY(t)
	s := newSettingsRPC(t, server.URL)
	if err := s.eng.Store().SetMeta(t.Context(), "user_first_week_day", "1"); err != nil {
		t.Fatal(err)
	}

	call(t, s, "account.week_start", `{"week_start":"Sunday"}`)

	if day, _ := s.eng.Store().GetMeta(t.Context(), "user_first_week_day"); day != "0" {
		t.Errorf("stored week start = %q; want Sunday, 0, so a bubble-up for next week counts from it", day)
	}
}

func TestRPCAccountListNamesEachAccountsUserAndSendersFollowTheAccount(t *testing.T) {
	_, server := newSettingsHEY(t)
	s := newSettingsRPC(t, server.URL)

	listed, err := s.dispatch(t.Context(), "account.list", nil)
	if err != nil {
		t.Fatal(err)
	}
	accounts := listed.([]accountListItem)
	if len(accounts) != 3 || accounts[0].ID != "all" || accounts[1].ID != "5" || accounts[2].ID != "6" {
		t.Fatalf("account.list = %+v; want All Accounts, 5 and 6", accounts)
	}
	if want := (&accountUser{ID: 4, ContactID: 13, Name: "Ada", Email: "ada@example.org"}); !reflect.DeepEqual(accounts[2].User, want) {
		t.Errorf("account 6's user = %+v, want %+v", accounts[2].User, want)
	}

	all, err := s.dispatch(t.Context(), "account.senders", nil)
	wantAll := []accountSenderItem{
		{ID: 12, AccountID: 5, Email: "ada@example.com", Default: true},
		{ID: 13, AccountID: 6, Email: "ada@example.org"},
		{ID: 14, AccountID: 6, Email: "press@example.org", Extension: true},
	}
	if err != nil || !reflect.DeepEqual(all, wantAll) {
		t.Fatalf("account.senders = %+v, %v; want %+v", all, err, wantAll)
	}
	one, err := s.dispatch(t.Context(), "account.senders", json.RawMessage(`{"account_id":6}`))
	if err != nil || !reflect.DeepEqual(one, wantAll[1:]) {
		t.Errorf("account.senders for 6 = %+v, %v; want its own address and its extension", one, err)
	}
}

func TestRPCAccountSendersRefuseAnAccountTheIdentityDoesNotHave(t *testing.T) {
	_, server := newSettingsHEY(t)
	s := newSettingsRPC(t, server.URL)

	if _, err := s.dispatch(t.Context(), "account.senders", json.RawMessage(`{"account_id":99}`)); err == nil {
		t.Error("account.senders answered for an account the identity does not have")
	}
}

func TestRPCAccountProfileShowsTheNameTagAsTextAndAvatarRemoves(t *testing.T) {
	hey, server := newSettingsHEY(t)
	s := newSettingsRPC(t, server.URL)

	profile := call(t, s, "account.profile", `{"account_id":6}`)
	want := map[string]any{
		"account_id": float64(6), "contact_id": float64(13), "name": "Ada", "email_address": "ada@example.org",
		"avatar_url": "https://example.org/avatars/13",
		"name_tag":   map[string]any{"enabled": true, "text": "Countess of Lovelace", "content": "<div>Countess of <strong>Lovelace</strong></div>", "limit": float64(300)},
	}
	if !reflect.DeepEqual(profile, want) {
		t.Errorf("account.profile = %v, want %v", profile, want)
	}

	if removed := call(t, s, "account.avatar", `{"account_id":6,"remove":true}`); removed["contact_id"] != float64(13) {
		t.Errorf("account.avatar remove = %v", removed)
	}
	if writes := hey.writes(); len(writes) != 1 || writes[0].Method != "DELETE" || writes[0].Path != "/contacts/13/uploaded_avatar" {
		t.Errorf("account.avatar remove sent %+v", writes)
	}

	photo := filepath.Join(t.TempDir(), "me.png")
	if err := os.WriteFile(photo, pngPhoto(t), 0o600); err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(map[string]any{"account_id": 6, "path": photo})
	uploaded := call(t, s, "account.avatar", string(params))
	if uploaded["avatar_url"] != "https://example.org/avatars/13?v=2" {
		t.Errorf("account.avatar upload = %v", uploaded)
	}
	if last := hey.writes()[len(hey.writes())-1]; last.Method != "PUT" || last.Path != "/contacts/13/uploaded_avatar" ||
		!reflect.DeepEqual(last.Body, map[string]any{"contact": map[string]any{"uploaded_avatar": "signed-avatar"}}) {
		t.Errorf("account.avatar upload sent %+v, want the upload's signed id as the contact's avatar", last)
	}

	notImage := filepath.Join(t.TempDir(), "notes.png")
	if err := os.WriteFile(notImage, []byte("not a picture"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := len(hey.writes())
	notImageParams, _ := json.Marshal(map[string]any{"account_id": 6, "path": notImage})
	if _, err := s.dispatch(t.Context(), "account.avatar", notImageParams); err == nil || !strings.Contains(err.Error(), "not a PNG or JPEG") {
		t.Errorf("account.avatar took a text file named .png: %v", err)
	}
	if len(hey.writes()) != before {
		t.Error("account.avatar sent something for a file that is not an image")
	}

	for _, params := range []string{`{"account_id":6}`, `{"account_id":6,"remove":true,"path":"me.jpg"}`} {
		if _, err := s.dispatch(t.Context(), "account.avatar", json.RawMessage(params)); err == nil {
			t.Errorf("account.avatar(%s) succeeded, want a usage error", params)
		}
	}
}
