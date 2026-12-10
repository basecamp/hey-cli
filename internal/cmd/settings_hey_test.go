package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// settingsIdentity has two linked accounts, so a command on one of them needs --account
// or account_id. Ada is user 3, contact 12, in account 5, and user 4, contact 13, in 6.
const settingsIdentity = `{"id":1,"name":"Ada","time_zone":"Europe/Zagreb","time_zone_name":"Zagreb","auto_time_zone":false,` +
	`"time_format":"twenty_four_hour","first_week_day":1,"undo_send":true,` +
	`"accounts":[{"id":5,"name":"Personal","status":"active"},{"id":6,"name":"Work","status":"active","purpose":"work"}],` +
	`"all_users":[{"id":3,"account_id":5,"contact":{"id":12,"name":"Ada","email_address":"ada@example.com"}},` +
	`{"id":4,"account_id":6,"contact":{"id":13,"name":"Ada","email_address":"ada@example.org"}}],` +
	`"senders":[{"id":12,"account_id":5,"email_address":"ada@example.com","default":true},{"id":13,"account_id":6,"email_address":"ada@example.org","contactable_type":"User"},` +
	`{"id":14,"account_id":6,"email_address":"press@example.org","contactable_type":"Extenzion"}]}`

// settingsHEY is HEY's Accounts & Settings as far as these tests need it. It records
// every request but the identity reads, with its JSON body, and every list answers a
// second page when asked for page 2.
type settingsHEY struct {
	mu       sync.Mutex
	requests []settingsRequest
	// scopes are the filtered_account_id each request carried, by request.
	scopes []string
}

type settingsRequest struct {
	Method string
	Path   string
	Page   string
	Body   any
}

func (h *settingsHEY) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, ".json")
	page := r.URL.Query().Get("page")
	if path != "/identity" {
		request := settingsRequest{Method: r.Method, Path: path, Page: page}
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
				form, _ := url.ParseQuery(string(raw))
				request.Body = form
			} else {
				_ = json.Unmarshal(raw, &request.Body)
			}
		}
		h.mu.Lock()
		h.requests = append(h.requests, request)
		h.scopes = append(h.scopes, r.URL.Query().Get("filtered_account_id"))
		h.mu.Unlock()
	}

	w.Header().Set("Content-Type", "application/json")
	paged := func(first, second string) {
		if page == "" {
			w.Header().Set("Link", `<http://`+r.Host+r.URL.Path+`?page=2>; rel="next"`)
			_, _ = io.WriteString(w, first)
		} else {
			_, _ = io.WriteString(w, second)
		}
	}

	switch r.Method + " " + path {
	case "GET /identity":
		_, _ = io.WriteString(w, settingsIdentity)
	case "PUT /identity/time_format":
		_, _ = io.WriteString(w, `{"time_format":"twelve_hour"}`)
	case "PUT /calendar/identity/first_week_day":
		_, _ = io.WriteString(w, `{"first_week_day":0}`)
	case "GET /clips":
		paged(`[{"id":41,"content":"The cabinets arrive on Tuesday","entry_id":5512,"creator":{"id":7,"name":"Grace Hopper","email_address":"grace@example.com"},"topic":{"id":331,"name":"Kitchen renovation"}}]`,
			`[{"id":40,"content":"Wire the deposit by Friday","entry_id":5480,"creator":{"id":8,"name":"Alan Turing","email_address":"alan@example.com"},"topic":{"id":330,"name":"Deposit"}}]`)
	case "GET /my/auto_responders":
		paged(`{"auto_responders":[{"user_id":3,"account_id":5,"email_address":"ada@example.com","active":false,"audience":"screened_only"}]}`,
			`{"auto_responders":[{"user_id":4,"account_id":6,"email_address":"ada@example.org","active":true,"audience":"screened_only"}]}`)
	case "GET /my/users/3/auto_responder":
		_, _ = io.WriteString(w, `{"user_id":3,"account_id":5,"email_address":"ada@example.com","active":true,"audience":"screened_and_new_contacts","content":"<div>Away until Monday.</div>"}`)
	case "GET /my/notification_bells":
		paged(`{"imbox":{"notifiable_sgid":"imbox-sgid","notifying":true},"notification_bells":[{"id":8,"account_id":5,"notifiable_type":"Contact","notifiable_id":13,"notifiable_sgid":"grace-sgid","kind":"contact","name":"Grace"}]}`,
			`{"imbox":{"notifiable_sgid":"imbox-sgid","notifying":true},"notification_bells":[{"id":9,"account_id":5,"notifiable_type":"Topic","notifiable_id":42,"notifiable_sgid":"kitchen-sgid","kind":"topic","name":"Kitchen renovation"}]}`)
	case "GET /my/inbound_redeliveries":
		paged(`{"inbound_redeliveries":[{"id":21,"created_at":"2026-11-02T10:00:00Z","sender":{"id":9,"name":"News","email_address":"news@example.com"},"recipient":{"id":6,"email_address":"ada@example.org"}}]}`,
			`{"inbound_redeliveries":[{"id":22,"sender":{"id":10,"name":"Deals","email_address":"deals@example.com"},"recipient":{"id":6,"email_address":"ada@example.org"}}]}`)
	case "GET /my/accounts/5/recyclables":
		paged(`{"feedbox":{"recyclable_sgid":"feed-sgid","recyclable_type":"Box","recyclable_id":2,"name":"The Feed","period":"90_days"},`+
			`"recyclers":[{"recyclable_sgid":"news-sgid","recyclable_type":"Contact","recyclable_id":9,"name":"News","email_address":"news@example.com","period":"30_days"}],`+
			`"suggested_contacts":[{"recyclable_sgid":"deals-sgid","recyclable_type":"Contact","recyclable_id":10,"name":"Deals","email_address":"deals@example.com","period":null}]}`,
			`{"feedbox":{"recyclable_sgid":"feed-sgid","recyclable_type":"Box","recyclable_id":2,"name":"The Feed","period":"90_days"},`+
				`"recyclers":[{"recyclable_sgid":"shop-sgid","recyclable_type":"Domain","recyclable_id":11,"name":"shop.example.com","period":"1_day"}]}`)
	case "GET /my/accounts/5/contact_groups":
		paged(`{"contact_groups":[{"id":4,"name":"Family","contacts_count":2}]}`, `{"contact_groups":[{"id":7,"name":"Book club","contacts_count":1}]}`)
	case "GET /my/accounts/5/contact_groups/4":
		_, _ = io.WriteString(w, `{"contact_group":{"id":4,"name":"Family","contacts_count":2}}`)
	case "GET /my/accounts/5/contact_groups/4/contacts":
		paged(`{"contacts":[{"id":42,"name":"Jason","email_address":"jason@example.com"}]}`, `{"contacts":[{"id":43,"name":"David","email_address":"david@example.com"}]}`)
	case "POST /my/accounts/5/contact_groups":
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"contact_group":{"id":7,"name":"Book club","contacts_count":1}}`)
	case "GET /my/accounts/5/publications":
		paged(`{"publications":[{"id":7,"topic_id":42,"subject":"Kitchen renovation","url":"https://hey.com/p/abc","created_at":"2026-11-02T10:00:00Z"}]}`,
			`{"publications":[{"id":8,"topic_id":43,"subject":"Garden plans","url":"https://hey.com/p/def"}]}`)
	case "GET /my/clearances":
		paged(`{"clearances":[{"id":91,"status":"approved","updated_at":"2026-08-19T10:00:00Z","petitioner":{"id":51,"name":"Glenn","email_address":"glenn@example.com"}}]}`,
			`{"clearances":[{"id":92,"status":"denied","updated_at":"2026-08-18T10:00:00Z","petitioner":{"id":52,"name":"Spammer","email_address":"spam@example.com"}}]}`)
	case "DELETE /topics/42/publication":
		w.Header().Set("Location", "/topics/42")
		w.WriteHeader(http.StatusSeeOther)
	case "POST /rails/active_storage/direct_uploads":
		_, _ = io.WriteString(w, `{"signed_id":"signed-avatar","attachable_sgid":"sgid-avatar","direct_upload":{"url":"http://`+r.Host+`/storage/avatar","headers":{"Content-Type":"image/png"}}}`)
	case "PUT /contacts/13/uploaded_avatar":
		_, _ = io.WriteString(w, `{"id":13,"name":"Ada","email_address":"ada@example.org","avatar_url":"https://example.org/avatars/13?v=2"}`)
	case "GET /contacts/13/user.json", "GET /contacts/13/user":
		_, _ = io.WriteString(w, `{"contact":{"id":13,"name":"Ada","email_address":"ada@example.org","avatar_url":"https://example.org/avatars/13"},`+
			`"name_tag":{"enabled":true,"content":"<div>Countess of <strong>Lovelace</strong></div>","limit":300}}`)
	case "PATCH /clearances/91":
		_, _ = io.WriteString(w, `{"id":91,"status":"denied","petitioner":{"id":51,"name":"Glenn","email_address":"glenn@example.com"}}`)
	case "PATCH /clearances/bulk":
		_, _ = io.WriteString(w, `{"clearances":[{"id":91,"status":"approved","petitioner":{"id":51,"name":"Glenn"}},{"id":92,"status":"approved","petitioner":{"id":52,"name":"Spammer"}}]}`)
	case "GET /snippets":
		_, _ = io.WriteString(w, snippetsJSON)
	case "POST /snippets", "PATCH /snippets/3", "DELETE /snippets/3":
		w.Header().Set("Location", "/snippets")
		w.WriteHeader(http.StatusFound)
	default:
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

// writes are the requests that were not reads.
func (h *settingsHEY) writes() []settingsRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	var writes []settingsRequest
	for _, request := range h.requests {
		if request.Method != http.MethodGet {
			writes = append(writes, request)
		}
	}
	return writes
}

// accountsRead are the accounts each read of path was filtered to, in order; "" is unfiltered.
func (h *settingsHEY) accountsRead(path string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var accounts []string
	for i, request := range h.requests {
		if request.Method == http.MethodGet && request.Path == path {
			accounts = append(accounts, h.scopes[i])
		}
	}
	return accounts
}

// pagesRead are the pages of path that were read, in order.
func (h *settingsHEY) pagesRead(path string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	pages := []string{}
	for _, request := range h.requests {
		if request.Method == http.MethodGet && request.Path == path {
			pages = append(pages, request.Page)
		}
	}
	return pages
}
