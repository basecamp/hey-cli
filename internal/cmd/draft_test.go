package cmd

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/config"
)

// draftLifecycleServer serves the identity the SDK's sending operations resolve, a
// draft's edit state, and records every write so a test can say what actually went out.
type draftWrite struct {
	Method string
	Path   string
	Body   map[string]any
}

func draftLifecycleServer(t *testing.T, editJSON string, writes *[]draftWrite) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "identity"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"email_address":"user@hey.com","id":1,"time_zone_name":"America/New_York","senders":[{"id":42,"default":true}],"primary_contact":{"id":42}}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/edit.json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, editJSON)
		case r.Method == http.MethodPost && r.URL.Path == "/messages.json",
			r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/messages/"):
			var body map[string]any
			data, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(data, &body)
			*writes = append(*writes, draftWrite{Method: r.Method, Path: r.URL.Path, Body: body})
			entry, _ := body["entry"].(map[string]any)
			if entry != nil && entry["status"] == "drafted" {
				w.Header().Set("Location", "https://app.hey.com/messages/12345")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			// What HEY answers for a delivered message (entries/_sent.jbuilder): the
			// entry and the thread it went out on.
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":12345,"topic_id":880}`)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/entries/drafts/"):
			*writes = append(*writes, draftWrite{Method: r.Method, Path: r.URL.Path})
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
}

const draftEditJSON = `{"id":12345,"subject":"Quarterly planning","content":"<div>Agenda to follow.</div>",
	"updated_at":"2026-08-24T10:00:00Z",
	"addressed":{"directly":[{"id":7,"name":"Maria Delgado","email_address":"maria@example.com"}],
	             "copied":[{"id":8,"name":"Priya Natarajan","email_address":"priya@example.com"}]}}`

func TestComposeDraftSavesInsteadOfSending(t *testing.T) {
	var writes []draftWrite
	response, err := runJSONCommand(t, draftLifecycleServer(t, draftEditJSON, &writes),
		"compose", "--subject", "Board update", "-m", "Numbers to follow.", "--draft")
	if err != nil {
		t.Fatalf("compose --draft: %v", err)
	}

	if len(writes) != 1 || writes[0].Method != "POST" || writes[0].Path != "/messages.json" {
		t.Fatalf("writes = %+v", writes)
	}
	entry, _ := writes[0].Body["entry"].(map[string]any)
	if entry["status"] != "drafted" {
		t.Errorf("entry.status = %v, want drafted", entry["status"])
	}
	if response.Summary != "Draft saved" {
		t.Errorf("summary = %q", response.Summary)
	}
	data, _ := response.Data.(map[string]any)
	if data["id"] != float64(12345) {
		t.Errorf("data = %#v, want the Location's draft id", response.Data)
	}
}

func TestComposeDraftStartsEveryWrappedLineFlush(t *testing.T) {
	var writes []draftWrite
	_, err := runJSONCommand(t, draftLifecycleServer(t, draftEditJSON, &writes),
		"compose", "--subject", "A short note", "-m", "AAA.\nBBB.\n\nCCC.", "--draft")
	if err != nil {
		t.Fatalf("compose --draft: %v", err)
	}

	if len(writes) != 1 {
		t.Fatalf("writes = %+v", writes)
	}
	message, _ := writes[0].Body["message"].(map[string]any)
	if want := "<p>AAA.<br>BBB.</p>\n<p>CCC.</p>"; message["content"] != want {
		t.Errorf("content = %q, want %q", message["content"], want)
	}
}

// A draft needs nobody on it yet — only a send does.
func TestComposeDraftNeedsNoRecipients(t *testing.T) {
	var writes []draftWrite
	_, err := runJSONCommand(t, draftLifecycleServer(t, draftEditJSON, &writes),
		"compose", "--subject", "Board update", "-m", "Numbers.", "--draft")
	if err != nil {
		t.Fatalf("compose --draft without recipients: %v", err)
	}
	_, err = runJSONCommand(t, draftLifecycleServer(t, draftEditJSON, &writes),
		"compose", "--subject", "Board update", "-m", "Numbers.")
	if err == nil || !strings.Contains(err.Error(), "recipient") {
		t.Fatalf("a send without recipients must still be refused, got %v", err)
	}
}

func TestComposeThreadIDDraftSavesAReplyDraft(t *testing.T) {
	server, sent := threadReplyServer(t, messageAddressedToJane, 11, 12)

	if err := runCLI(t, server, "--account", "8", "compose", "--thread-id", "7", "-m", "reply draft body", "--draft"); err != nil {
		t.Fatalf("compose --thread-id --draft: %v", err)
	}
	if sent.Status != "drafted" {
		t.Errorf("entry.status = %q, want drafted", sent.Status)
	}
	if !strings.Contains(sent.Path, "/entries/12/replies") {
		t.Errorf("path = %q, want the latest entry's replies", sent.Path)
	}
	if len(sent.To) == 0 {
		t.Errorf("a reply draft carries the thread's recipients, got none")
	}
}

func TestDraftShowAnswersTheEditableState(t *testing.T) {
	var writes []draftWrite
	response, err := runJSONCommand(t, draftLifecycleServer(t, draftEditJSON, &writes),
		"draft", "show", "12345")
	if err != nil {
		t.Fatalf("draft show: %v", err)
	}
	data, _ := response.Data.(map[string]any)
	if data["id"] != float64(12345) || data["subject"] != "Quarterly planning" {
		t.Errorf("data = %#v", data)
	}
	if body, _ := data["body"].(string); !strings.Contains(body, "Agenda to follow") {
		t.Errorf("body = %q, want Markdown of the draft's content", data["body"])
	}
	to, _ := data["to"].([]any)
	if len(to) != 1 || to[0] != "maria@example.com" {
		t.Errorf("to = %v", data["to"])
	}
	if len(writes) != 0 {
		t.Errorf("show must not write, wrote %+v", writes)
	}
}

const attachedDraft = `<div>Signed contract:</div><action-text-attachment sgid="signed-file" filename="test.pdf"></action-text-attachment>`

func draftJSONWithContent(t *testing.T, content string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"id": 12345, "subject": "Quarterly planning", "content": content})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestDraftShowReportsBodyAndAttachments(t *testing.T) {
	for _, tt := range []struct {
		name        string
		content     string
		lossless    bool
		attachments []any
	}{
		{"plain", "<div>Agenda to follow.</div>", true, []any{}},
		{"action text attachment", attachedDraft, false, []any{"test.pdf"}},
		{"trix attachment", `<div>Agenda:</div><figure data-trix-attachment='{"sgid":"signed-file","filename":"test.pdf","contentType":"application/pdf"}'></figure>`, false, []any{"test.pdf"}},
		{"non-sgid attachment", `<div>Agenda:</div><figure data-trix-attachment='{"filename":"contract.pdf","contentType":"application/pdf","url":"/rails/blobs/contract.pdf"}'></figure>`, false, []any{}},
		{"embedded html body", `<action-text-attachment sgid="body" content-type="text/html" content="&lt;p&gt;Forwarded&lt;/p&gt;"></action-text-attachment>`, false, []any{}},
		{"colored markup", `<div style="color: red">Agenda</div>`, false, []any{}},
		{"literal attachment text", "<div>📄 test.pdf</div>", true, []any{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var writes []draftWrite
			response, err := runJSONCommand(t, draftLifecycleServer(t, draftJSONWithContent(t, tt.content), &writes), "draft", "show", "12345")
			if err != nil {
				t.Fatal(err)
			}
			data, _ := response.Data.(map[string]any)
			if data["body_html"] != tt.content || data["body_markdown_lossless"] != tt.lossless || !reflect.DeepEqual(data["attachments"], tt.attachments) {
				t.Errorf("data = %#v, want HTML %q, lossless %v, attachments %#v", data, tt.content, tt.lossless, tt.attachments)
			}
			if len(writes) != 0 {
				t.Errorf("writes = %+v, want none", writes)
			}
		})
	}
}

func TestDraftShowStyledListsAttachments(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
		line    string
	}{
		{"attachment", attachedDraft, "Attachments: test.pdf"},
		{"unnamed", `<action-text-attachment sgid="first" filename="test.pdf"></action-text-attachment><action-text-attachment sgid="second"></action-text-attachment>`, "Attachments: test.pdf, (unnamed)"},
		{"literal text", "<div>📄 test.pdf</div>", ""},
		{"sanitized name", "<action-text-attachment sgid=\"file\" filename=\"report&#10;final.pdf\"></action-text-attachment>", "Attachments: report final.pdf"},
		{"control only name", "<action-text-attachment sgid=\"file\" filename=\"\x1b[31m\"></action-text-attachment>", "Attachments: (unnamed)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var writes []draftWrite
			out, err := runStyledCommand(t, draftLifecycleServer(t, draftJSONWithContent(t, tt.content), &writes), "draft", "show", "12345")
			if err != nil {
				t.Fatal(err)
			}
			if tt.line == "" && strings.Contains(out, "Attachments:") || tt.line != "" && !strings.Contains(out, tt.line) {
				t.Errorf("output = %q, want attachment line %q", out, tt.line)
			}
			if strings.Contains(out, tt.content) || strings.Contains(out, "<action-text-attachment") {
				t.Errorf("output contains raw HTML: %q", out)
			}
		})
	}
}

func TestDraftBodyFromEditorRefusesLossyContent(t *testing.T) {
	for _, content := range []string{attachedDraft, `<div style="color: red">Agenda</div>`} {
		opened := false
		_, err := draftBodyFromEditor(12345, content, func(string) (string, error) {
			opened = true
			return "Changed", nil
		})
		var cliErr *apierr.Error
		if !errors.As(err, &cliErr) || cliErr.Code != apierr.CodeUsage || !strings.Contains(cliErr.Hint, "--message-html") || !strings.Contains(cliErr.Hint, "body_html") {
			t.Fatalf("error = %#v, want a usage error pointing to body_html and --message-html", err)
		}
		if opened {
			t.Error("editor opened on lossy content")
		}
	}
}

func TestDraftBodyFromEditorHandlesEditorResults(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		err  error
		code string
	}{
		{name: "editor error", err: errors.New("editor failed"), code: apierr.CodeAPI},
		{name: "empty body", code: apierr.CodeUsage},
		{name: "whitespace body", body: " \n\t ", code: apierr.CodeUsage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body, err := draftBodyFromEditor(12345, "<div>Agenda to follow.</div>", func(prefill string) (string, error) {
				if prefill != "Agenda to follow." {
					t.Errorf("prefill = %q", prefill)
				}
				return tt.body, tt.err
			})
			if tt.code == "" {
				if err != nil || body != tt.body {
					t.Errorf("body = %q, error = %v", body, err)
				}
				return
			}
			var cliErr *apierr.Error
			if !errors.As(err, &cliErr) || cliErr.Code != tt.code {
				t.Errorf("error = %#v, want code %s", err, tt.code)
			}
		})
	}
}

func TestDraftEditGuardsTheEditor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a shell script")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "opened")
	script := filepath.Join(dir, "editor")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n: > '"+marker+"'\nprintf '\\n\\nBudget is approved.\\n' >> \"$1\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EDITOR", script)
	var writes []draftWrite
	_, err := runJSONCommand(t, draftLifecycleServer(t, draftJSONWithContent(t, attachedDraft), &writes), "draft", "edit", "12345")
	var cliErr *apierr.Error
	if !errors.As(err, &cliErr) || cliErr.Code != apierr.CodeUsage {
		t.Fatalf("error = %#v, want a usage error", err)
	}
	if len(writes) != 0 {
		t.Errorf("writes = %+v, want none", writes)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("editor marker stat = %v, want not exist", err)
	}
	_, err = runJSONCommand(t, draftLifecycleServer(t, draftJSONWithContent(t, "<div>Agenda to follow.</div>"), &writes), "draft", "edit", "12345")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("editor marker: %v", err)
	}
	if len(writes) != 1 {
		t.Fatalf("writes = %+v, want one", writes)
	}
	message, _ := writes[0].Body["message"].(map[string]any)
	if content, _ := message["content"].(string); !strings.Contains(content, "Agenda to follow.") || !strings.Contains(content, "Budget is approved.") {
		t.Errorf("content = %q, want original and edited text", content)
	}
}

func TestDraftEditPreservesAttachments(t *testing.T) {
	var writes []draftWrite
	handler := draftLifecycleServer(t, draftJSONWithContent(t, attachedDraft), &writes)
	response, err := runJSONCommand(t, handler, "draft", "show", "12345")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := response.Data.(map[string]any)
	bodyHTML, _ := data["body_html"].(string)
	if bodyHTML != attachedDraft {
		t.Fatalf("body_html = %q, want %q", bodyHTML, attachedDraft)
	}
	changed := bodyHTML + "<div>Renewal due in March.</div>"
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--subject", "Signed agreement"}, attachedDraft},
		{[]string{"--message-html", changed}, changed},
	} {
		_, err := runJSONCommand(t, handler, append([]string{"draft", "edit", "12345"}, tt.args...)...)
		if err != nil {
			t.Fatal(err)
		}
		message, _ := writes[len(writes)-1].Body["message"].(map[string]any)
		if message["content"] != tt.want {
			t.Errorf("%v: content = %q, want %q", tt.args, message["content"], tt.want)
		}
	}
	if len(writes) != 2 {
		t.Errorf("writes = %+v, want two", writes)
	}
}

// Every verb that saves a draft answers with its page in HEY, in JSON and in the
// styled line, so it can be handed over without another call; show names it too.
func TestDraftSavesAnswerWithTheDraftsPage(t *testing.T) {
	isPage := func(link any) bool {
		s, _ := link.(string)
		return strings.HasPrefix(s, "http://127.0.0.1:") && strings.HasSuffix(s, "/messages/12345/edit")
	}
	for _, args := range [][]string{
		{"compose", "--subject", "Board update", "-m", "Numbers.", "--draft"},
		{"draft", "edit", "12345", "--subject", "New"},
		{"draft", "show", "12345"},
	} {
		var writes []draftWrite
		response, err := runJSONCommand(t, draftLifecycleServer(t, draftEditJSON, &writes), args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if data, _ := response.Data.(map[string]any); !isPage(data["app_url"]) {
			t.Errorf("%v: data = %#v, want app_url naming the draft's page", args, response.Data)
		}
	}
	for _, args := range [][]string{
		{"compose", "--subject", "Board update", "-m", "Numbers.", "--draft"},
		{"draft", "edit", "12345", "--subject", "New"},
		{"draft", "show", "12345"},
	} {
		var writes []draftWrite
		out, err := runStyledCommand(t, draftLifecycleServer(t, draftEditJSON, &writes), args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if !strings.Contains(out, "/messages/12345/edit") {
			t.Errorf("%v: output = %q, want the draft's page", args, out)
		}
	}
}

func TestDraftAppURLNamesOnlyAServer(t *testing.T) {
	previous := cfg
	t.Cleanup(func() { cfg = previous })
	for base, want := range map[string]string{
		"https://app.hey.com":      "https://app.hey.com/messages/7/edit",
		"https://app.hey.com/":     "https://app.hey.com/messages/7/edit",
		"http://localhost:3000":    "http://localhost:3000/messages/7/edit",
		"":                         "",
		"app.hey.com":              "",
		"https://u:p@app.hey.com":  "",
		"javascript://app.hey.com": "",
	} {
		cfg = &config.Config{BaseURL: base}
		if got := draftAppURL(7); got != want {
			t.Errorf("draftAppURL with %q = %q, want %q", base, got, want)
		}
	}
	cfg = nil
	if got := draftAppURL(7); got != "" {
		t.Errorf("draftAppURL with no config = %q", got)
	}
}

// An edit is a revision of the whole draft, so what is not flagged is read first and
// sent back unchanged.
func TestDraftEditReplacesOnlyTheFlaggedFields(t *testing.T) {
	var writes []draftWrite
	_, err := runJSONCommand(t, draftLifecycleServer(t, draftEditJSON, &writes),
		"draft", "edit", "12345", "--to", "sam@example.org")
	if err != nil {
		t.Fatalf("draft edit: %v", err)
	}

	if len(writes) != 1 || writes[0].Method != "PUT" || writes[0].Path != "/messages/12345.json" {
		t.Fatalf("writes = %+v", writes)
	}
	body := writes[0].Body
	message, _ := body["message"].(map[string]any)
	if message["subject"] != "Quarterly planning" {
		t.Errorf("subject = %v, want the existing subject resent", message["subject"])
	}
	if content, _ := message["content"].(string); !strings.Contains(content, "Agenda to follow") {
		t.Errorf("content = %q, want the existing body resent", message["content"])
	}
	entry, _ := body["entry"].(map[string]any)
	if entry["status"] != "drafted" {
		t.Errorf("entry.status = %v, want drafted", entry["status"])
	}
	addressed, _ := entry["addressed"].(map[string]any)
	directly, _ := addressed["directly"].([]any)
	if len(directly) != 1 || directly[0] != "sam@example.org" {
		t.Errorf("directly = %v, want the flag's replacement", addressed["directly"])
	}
	copied, _ := addressed["copied"].([]any)
	if len(copied) != 1 || copied[0] != "priya@example.com" {
		t.Errorf("copied = %v, want the existing CC kept", addressed["copied"])
	}
}

func TestDraftEditClearsARecipientKindWithAnEmptyValue(t *testing.T) {
	var writes []draftWrite
	_, err := runJSONCommand(t, draftLifecycleServer(t, draftEditJSON, &writes),
		"draft", "edit", "12345", "--cc", "")
	if err != nil {
		t.Fatalf("draft edit --cc '': %v", err)
	}
	entry, _ := writes[0].Body["entry"].(map[string]any)
	addressed, _ := entry["addressed"].(map[string]any)
	if _, present := addressed["copied"]; present {
		t.Errorf("copied = %v, want cleared", addressed["copied"])
	}
	directly, _ := addressed["directly"].([]any)
	if len(directly) != 1 {
		t.Errorf("directly = %v, want the To kind kept", addressed["directly"])
	}
}

func TestDraftSendDeliversWithTheDraftsOwnState(t *testing.T) {
	var writes []draftWrite
	response, err := runJSONCommand(t, draftLifecycleServer(t, draftEditJSON, &writes),
		"draft", "send", "12345")
	if err != nil {
		t.Fatalf("draft send: %v", err)
	}

	if len(writes) != 1 || writes[0].Method != "PUT" {
		t.Fatalf("writes = %+v", writes)
	}
	entry, _ := writes[0].Body["entry"].(map[string]any)
	if _, present := entry["status"]; present {
		t.Errorf("sending must omit entry.status, got %v", entry["status"])
	}
	addressed, _ := entry["addressed"].(map[string]any)
	directly, _ := addressed["directly"].([]any)
	if len(directly) != 1 || directly[0] != "maria@example.com" {
		t.Errorf("directly = %v, want the draft's own recipients", addressed["directly"])
	}
	if response.Summary != "Draft sent" {
		t.Errorf("summary = %q", response.Summary)
	}
}

func TestDraftLifecyclePreservesTheDraftsOwnSender(t *testing.T) {
	// A draft composed from a shared or alternate address carries that identity in
	// its edit state; every rewrite must say it back, or the first `draft update`
	// or the final `draft send` would hand the draft to the account default.
	altSenderEditJSON := `{"id":12345,"subject":"Quarterly planning","content":"<div>Agenda to follow.</div>",
		"updated_at":"2026-08-24T10:00:00Z",
		"sender":{"id":4242,"name":"Support","email_address":"support@example.com"},
		"addressed":{"directly":[{"id":7,"name":"Maria Delgado","email_address":"maria@example.com"}]}}`

	var writes []draftWrite
	if _, err := runJSONCommand(t, draftLifecycleServer(t, altSenderEditJSON, &writes),
		"draft", "send", "12345"); err != nil {
		t.Fatalf("draft send: %v", err)
	}
	if len(writes) != 1 {
		t.Fatalf("writes = %+v", writes)
	}
	if got, _ := writes[0].Body["acting_sender_id"].(float64); got != 4242 {
		t.Errorf("acting_sender_id = %v, want the draft's own sender 4242", writes[0].Body["acting_sender_id"])
	}

	// Without a sender in the edit state, the account default still applies.
	writes = nil
	if _, err := runJSONCommand(t, draftLifecycleServer(t, draftEditJSON, &writes),
		"draft", "send", "12345"); err != nil {
		t.Fatalf("draft send: %v", err)
	}
	if got, _ := writes[0].Body["acting_sender_id"].(float64); got != 42 {
		t.Errorf("acting_sender_id = %v, want the account default 42", writes[0].Body["acting_sender_id"])
	}
}

func TestDraftSendRefusesADraftWithNoRecipients(t *testing.T) {
	var writes []draftWrite
	bare := `{"id":12345,"subject":"Quarterly planning","content":"<div>Agenda.</div>","addressed":{}}`
	_, err := runJSONCommand(t, draftLifecycleServer(t, bare, &writes),
		"draft", "send", "12345")
	if err == nil || !strings.Contains(err.Error(), "no recipients") {
		t.Fatalf("err = %v, want a no-recipients refusal", err)
	}
	if len(writes) != 0 {
		t.Errorf("nothing should be written, wrote %+v", writes)
	}
}

func TestDraftDeleteTrashesEachDraft(t *testing.T) {
	var writes []draftWrite
	response, err := runJSONCommand(t, draftLifecycleServer(t, draftEditJSON, &writes),
		"draft", "delete", "12345", "67890")
	if err != nil {
		t.Fatalf("draft delete: %v", err)
	}
	if len(writes) != 2 || writes[0].Path != "/entries/drafts/12345.json" || writes[1].Path != "/entries/drafts/67890.json" {
		t.Errorf("writes = %+v", writes)
	}
	if response.Summary != "2 drafts deleted" {
		t.Errorf("summary = %q", response.Summary)
	}
}

func TestDraftCommandsRejectBadIDs(t *testing.T) {
	var writes []draftWrite
	for _, args := range [][]string{
		{"draft", "show", "abc"},
		{"draft", "edit", "0"},
		{"draft", "send", "999999999999999999999"},
		{"draft", "delete", "abc"},
	} {
		if _, err := runJSONCommand(t, draftLifecycleServer(t, draftEditJSON, &writes), args...); err == nil || !strings.Contains(err.Error(), "invalid draft ID") {
			t.Errorf("%v: err = %v, want invalid draft ID", args, err)
		}
	}
	if len(writes) != 0 {
		t.Errorf("nothing should be written, wrote %+v", writes)
	}
}

// HEY's API reads a schedule's date and hour in UTC, so preserving one through an edit
// says the served UTC moment back as its own UTC date and hour — the exact round-trip.
// Converting into any other zone here is the live bug this pins: a 09:00Z delivery
// became 04:00Z on the first edit from a US Eastern identity.
func TestDraftEditPreservesAScheduleExactly(t *testing.T) {
	scheduled := `{"id":12345,"subject":"Quarterly planning","content":"<div>Agenda.</div>",
		"scheduled_delivery_at":"2026-09-01T13:00:00Z",
		"addressed":{"directly":[{"id":7,"name":"Maria Delgado","email_address":"maria@example.com"}]}}`
	var writes []draftWrite
	_, err := runJSONCommand(t, draftLifecycleServer(t, scheduled, &writes),
		"draft", "edit", "12345", "--subject", "Quarterly planning (v2)")
	if err != nil {
		t.Fatalf("draft edit: %v", err)
	}

	entry, _ := writes[0].Body["entry"].(map[string]any)
	if entry["scheduled_delivery"] != "true" {
		t.Fatalf("schedule was not preserved: %v", entry)
	}
	if entry["scheduled_delivery_at_date"] != "2026-09-01" || entry["scheduled_delivery_at_hour"] != "13" {
		t.Errorf("schedule = %v/%v, want the served moment's own UTC 2026-09-01 hour 13",
			entry["scheduled_delivery_at_date"], entry["scheduled_delivery_at_hour"])
	}
}

// A schedule set from a HEY app on a fractional-offset clock sits between the whole
// UTC hours the API can express. An edit must refuse rather than move the delivery —
// and must refuse before writing anything.
func TestDraftEditRefusesAScheduleItCannotPreserve(t *testing.T) {
	fractional := `{"id":12345,"subject":"Quarterly planning","content":"<div>Agenda.</div>",
		"scheduled_delivery_at":"2026-09-01T03:30:00Z",
		"addressed":{"directly":[{"id":7,"name":"Maria Delgado","email_address":"maria@example.com"}]}}`
	var writes []draftWrite
	_, err := runJSONCommand(t, draftLifecycleServer(t, fractional, &writes),
		"draft", "edit", "12345", "--subject", "Quarterly planning (v2)")
	if err == nil || !strings.Contains(err.Error(), "adjust it in a HEY app") {
		t.Fatalf("err = %v, want a cannot-preserve refusal", err)
	}
	if len(writes) != 0 {
		t.Errorf("nothing should be written, wrote %+v", writes)
	}
}
