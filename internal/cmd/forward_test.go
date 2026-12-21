package cmd

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/basecamp/hey-cli/internal/apierr"
)

// A forward prefill as HEY serves it: the quoted original, then its stored files as Trix
// figures carrying their sgid, which HEY attaches again when the message is saved.
const (
	forwardedQuote   = `<div>---------- Forwarded message ---------</div><blockquote><div>Plans attached.</div></blockquote>`
	forwardedPlan    = `<figure data-trix-attachment="{&quot;contentType&quot;:&quot;application/pdf&quot;,&quot;filename&quot;:&quot;Floor plan.pdf&quot;,&quot;filesize&quot;:48213,&quot;sgid&quot;:&quot;BAh7CEkiCGdpZAY6BkVU--plan&quot;}"><figcaption>Floor plan.pdf</figcaption></figure>`
	forwardedPhoto   = `<figure data-trix-attachment="{&quot;contentType&quot;:&quot;image/jpeg&quot;,&quot;filename&quot;:&quot;site.jpg&quot;,&quot;sgid&quot;:&quot;BAh7CEkiCGdpZAY6BkVU--site&quot;}"><img src="https://app.hey.com/site.jpg"></figure>`
	forwardedFiles   = forwardedPlan + forwardedPhoto
	forwardedPrefill = forwardedQuote + forwardedFiles
)

type forwardAnswer struct {
	Data struct {
		ID          int64    `json:"id"`
		AppURL      string   `json:"app_url"`
		ThreadID    int64    `json:"thread_id"`
		EntryID     int64    `json:"entry_id"`
		Subject     string   `json:"subject"`
		Attachments []string `json:"attachments"`
	} `json:"data"`
	Summary string `json:"summary"`
}

func decodeForwardAnswer(t *testing.T, out string) forwardAnswer {
	t.Helper()
	var answer forwardAnswer
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatalf("decode answer: %v\n%s", err, out)
	}
	return answer
}

type sentForward struct {
	// SendAnswer, when set before the command runs, is what the delivered forward
	// answers. Empty is {}, the answer of a HEY that predates the delivered entry's ids.
	SendAnswer string
	// Prefill, when set before the command runs, is the content of HEY's forward prefill.
	Prefill string

	Requests       []string
	Status         string
	ActingSenderID int64
	Subject        string
	Content        string
	To             []string
	CC             []string
	BCC            []string
}

func forwardServer(t *testing.T, entriesJSON string) (*httptest.Server, *sentForward) {
	t.Helper()
	sent := &sentForward{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Requests = append(sent.Requests, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/topics/7.json":
			if got := r.URL.Query().Get("filtered_account_id"); got != "" {
				t.Errorf("topic account = %q, want unscoped discovery", got)
			}
			fmt.Fprintf(w, `{"id":7,"account_id":9,"name":"Quarterly planning","entries":%s}`, entriesJSON)
		case "/entries/12/forwards/new.json":
			if got := r.URL.Query().Get("filtered_account_id"); got != "9" {
				t.Errorf("forward draft account = %q, want 9", got)
			}
			prefill, _ := json.Marshal(cmp.Or(sent.Prefill, "<div>Quoted message</div>"))
			fmt.Fprintf(w, `{"subject":"Fwd: Quarterly planning","content":%s}`, prefill)
		case "/identity.json":
			if got := r.URL.Query().Get("filtered_account_id"); got != "" {
				t.Errorf("identity account = %q, want unscoped", got)
			}
			fmt.Fprint(w, `{"id":1,"accounts":[{"id":8,"status":"active"},{"id":9,"status":"active"}],"senders":[{"id":42,"account_id":9,"default":true}]}`)
		case "/messages.json":
			if got := r.URL.Query().Get("filtered_account_id"); got != "9" {
				t.Errorf("forward message account = %q, want 9", got)
			}
			var body struct {
				ActingSenderID int64 `json:"acting_sender_id"`
				Message        struct {
					Subject string `json:"subject"`
					Content string `json:"content"`
				} `json:"message"`
				Entry struct {
					Status    string `json:"status"`
					Addressed struct {
						Directly    []string `json:"directly"`
						Copied      []string `json:"copied"`
						Blindcopied []string `json:"blindcopied"`
					} `json:"addressed"`
				} `json:"entry"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			sent.ActingSenderID = body.ActingSenderID
			sent.Subject = body.Message.Subject
			sent.Content = body.Message.Content
			sent.To = body.Entry.Addressed.Directly
			sent.CC = body.Entry.Addressed.Copied
			sent.BCC = body.Entry.Addressed.Blindcopied
			sent.Status = body.Entry.Status
			if sent.Status == "drafted" {
				w.Header().Set("Location", "https://app.hey.com/messages/12345")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, cmp.Or(sent.SendAnswer, `{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, sent
}

func TestForwardSendsLatestEntryDraft(t *testing.T) {
	server, sent := forwardServer(t, `[{"id":11},{"id":12}]`)

	err := runCLI(t, server, "--account", "8", "forward", "7",
		"--to", "alice@example.com",
		"--cc", "bob@example.org",
		"--bcc", "carol@example.com",
		"-m", "For your review\nThanks & take care",
	)
	if err != nil {
		t.Fatalf("forward failed: %v", err)
	}

	wantRequests := []string{
		"GET /identity.json",
		"GET /topics/7.json",
		"GET /identity.json",
		"GET /entries/12/forwards/new.json",
		"POST /messages.json",
	}
	if strings.Join(sent.Requests, ",") != strings.Join(wantRequests, ",") {
		t.Errorf("requests = %v, want %v", sent.Requests, wantRequests)
	}
	if sent.ActingSenderID != 42 {
		t.Errorf("acting sender = %d, want thread account sender 42", sent.ActingSenderID)
	}
	if sent.Subject != "Fwd: Quarterly planning" {
		t.Errorf("subject = %q", sent.Subject)
	}
	wantContent := "<p>For your review<br>Thanks &amp; take care</p><br><div>Quoted message</div>"
	if sent.Content != wantContent {
		t.Errorf("content = %q, want %q", sent.Content, wantContent)
	}
	if len(sent.To) != 1 || sent.To[0] != "alice@example.com" {
		t.Errorf("to = %v", sent.To)
	}
	if len(sent.CC) != 1 || sent.CC[0] != "bob@example.org" {
		t.Errorf("cc = %v", sent.CC)
	}
	if len(sent.BCC) != 1 || sent.BCC[0] != "carol@example.com" {
		t.Errorf("bcc = %v", sent.BCC)
	}
}

func TestForwardSendsTheNoteAsMarkdown(t *testing.T) {
	server, sent := forwardServer(t, `[{"id":12}]`)

	err := runCLI(t, server, "--account", "8", "forward", "7",
		"--to", "alice@example.com",
		"-m", "For **your** review",
	)
	if err != nil {
		t.Fatalf("forward failed: %v", err)
	}

	wantContent := `<p>For <strong>your</strong> review</p><br><div>Quoted message</div>`
	if sent.Content != wantContent {
		t.Errorf("content = %q, want %q", sent.Content, wantContent)
	}
}

func TestForwardSendsARawHTMLNoteVerbatim(t *testing.T) {
	server, sent := forwardServer(t, `[{"id":12}]`)

	err := runCLI(t, server, "--account", "8", "forward", "7",
		"--to", "alice@example.com",
		"--message-html", "<div>For <strong>your</strong> review</div>",
	)
	if err != nil {
		t.Fatalf("forward failed: %v", err)
	}

	wantContent := `<div>For <strong>your</strong> review</div><br><div>Quoted message</div>`
	if sent.Content != wantContent {
		t.Errorf("content = %q, want %q", sent.Content, wantContent)
	}
}

func TestForwardRequiresRecipient(t *testing.T) {
	server, sent := forwardServer(t, `[{"id":12}]`)

	err := runCLI(t, server, "forward", "7")
	var cliErr *apierr.Error
	if !errors.As(err, &cliErr) || cliErr.Code != "usage" {
		t.Fatalf("forward without a recipient should be a usage error, got %v", err)
	}
	if len(sent.Requests) != 0 {
		t.Errorf("forward made requests before validating recipients: %v", sent.Requests)
	}
}

func TestForwardRequiresThreadEntry(t *testing.T) {
	server, sent := forwardServer(t, `[]`)

	err := runCLI(t, server, "forward", "7", "--to", "alice@example.com")
	var cliErr *apierr.Error
	if !errors.As(err, &cliErr) || cliErr.Code != "not_found" {
		t.Fatalf("forward without an entry should be a not-found error, got %v", err)
	}
	if len(sent.Requests) != 1 || sent.Requests[0] != "GET /topics/7.json" {
		t.Errorf("requests = %v, want only the topic read", sent.Requests)
	}
}

// The original's files reach the send exactly as HEY's prefill carries them: forwarding
// sends them, as the web app does.
func TestForwardSendsTheOriginalsFiles(t *testing.T) {
	server, sent := forwardServer(t, `[{"id":12}]`)
	sent.Prefill = forwardedPrefill

	out, err := runCLIOutput(t, server, "forward", "7", "--to", "alice@example.com", "-m", "For your review")
	if err != nil {
		t.Fatalf("forward failed: %v", err)
	}

	if want := "<p>For your review</p><br>" + forwardedPrefill; sent.Content != want {
		t.Errorf("content = %q, want %q", sent.Content, want)
	}
	answer := decodeForwardAnswer(t, out)
	if want := []string{"Floor plan.pdf", "site.jpg"}; !slices.Equal(answer.Data.Attachments, want) {
		t.Errorf("attachments = %q, want %q", answer.Data.Attachments, want)
	}
	if want := "Message forwarded with 2 attachments"; answer.Summary != want {
		t.Errorf("summary = %q, want %q", answer.Summary, want)
	}
}

func TestForwardNoAttachmentsLeavesTheFilesOut(t *testing.T) {
	server, sent := forwardServer(t, `[{"id":12}]`)
	sent.Prefill = forwardedPrefill

	out, err := runCLIOutput(t, server, "forward", "7", "--to", "alice@example.com", "-m", "For your review", "--no-attachments")
	if err != nil {
		t.Fatalf("forward failed: %v", err)
	}

	if want := "<p>For your review</p><br>" + forwardedQuote; sent.Content != want {
		t.Errorf("content = %q, want %q", sent.Content, want)
	}
	answer := decodeForwardAnswer(t, out)
	if answer.Data.Attachments == nil || len(answer.Data.Attachments) != 0 {
		t.Errorf("attachments = %#v, want []", answer.Data.Attachments)
	}
	if want := "Message forwarded"; answer.Summary != want {
		t.Errorf("summary = %q, want %q", answer.Summary, want)
	}
}

func TestForwardDraftSavesInsteadOfSending(t *testing.T) {
	server, sent := forwardServer(t, `[{"id":12}]`)
	sent.Prefill = forwardedPrefill

	out, err := runCLIOutput(t, server, "forward", "7", "-m", "For your review", "--draft")
	if err != nil {
		t.Fatalf("forward --draft failed: %v", err)
	}

	if sent.Status != "drafted" {
		t.Errorf("entry status = %q, want the forward saved as a draft", sent.Status)
	}
	if want := "<p>For your review</p><br>" + forwardedPrefill; sent.Content != want {
		t.Errorf("content = %q, want %q", sent.Content, want)
	}
	if sent.Subject != "Fwd: Quarterly planning" {
		t.Errorf("subject = %q", sent.Subject)
	}
	if len(sent.To)+len(sent.CC)+len(sent.BCC) != 0 {
		t.Errorf("recipients = %v %v %v, want none", sent.To, sent.CC, sent.BCC)
	}
	answer := decodeForwardAnswer(t, out)
	if answer.Data.ID != 12345 || answer.Data.ThreadID != 7 || answer.Data.EntryID != 12 {
		t.Errorf("answer = %+v, want draft 12345 forwarding entry 12 of thread 7", answer.Data)
	}
	if want := []string{"Floor plan.pdf", "site.jpg"}; !slices.Equal(answer.Data.Attachments, want) {
		t.Errorf("attachments = %q, want %q", answer.Data.Attachments, want)
	}
	if want := "Draft saved with 2 attachments"; answer.Summary != want {
		t.Errorf("summary = %q, want %q", answer.Summary, want)
	}
}

func TestForwardDraftWithoutAttachments(t *testing.T) {
	server, sent := forwardServer(t, `[{"id":12}]`)
	sent.Prefill = forwardedPrefill

	if err := runCLI(t, server, "forward", "7", "--to", "alice@example.com", "--draft", "--no-attachments"); err != nil {
		t.Fatalf("forward --draft --no-attachments failed: %v", err)
	}

	if sent.Status != "drafted" {
		t.Errorf("entry status = %q, want the forward saved as a draft", sent.Status)
	}
	if sent.Content != forwardedQuote {
		t.Errorf("content = %q, want %q", sent.Content, forwardedQuote)
	}
	if len(sent.To) != 1 || sent.To[0] != "alice@example.com" {
		t.Errorf("to = %v", sent.To)
	}
}
