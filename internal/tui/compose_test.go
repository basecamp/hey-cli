package tui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/mail"
)

func typeText(v *mailView, s string) {
	for _, r := range s {
		v.HandleContentKey(tea.KeyPressMsg(tea.Key{Code: r, Text: string(r)}))
	}
}

func ctrlS() tea.KeyPressMsg {
	return tea.KeyPressMsg(tea.Key{Code: 's', Mod: tea.ModCtrl})
}

// runCmd executes a tea.Cmd synchronously and returns its message.
func runCmd(cmd tea.Cmd) tea.Msg {
	if cmd == nil {
		return nil
	}
	return cmd()
}

// composeTestServer serves /identity.json (for DefaultSenderID) and records
// the send request. It returns the mailView wired to it and the recorder.
func composeTestServer(t *testing.T) (*mailView, *struct {
	method, path string
	account      string
	body         map[string]any
}) {
	t.Helper()
	rec := &struct {
		method, path string
		account      string
		body         map[string]any
	}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":1,"accounts":[{"id":9,"status":"active"}],"senders":[{"id":42,"account_id":9,"default":true}]}`))
		case "/topics/100.json":
			_, _ = w.Write([]byte(`{"id":100,"account_id":9,"name":"Quarterly planning","entries":[{"id":500},{"id":501}]}`))
		case "/messages/501.json":
			_, _ = w.Write([]byte(`{"id":501,"subject":"Quarterly planning","sender":{"id":3,"name":"Rick Sanchez","email_address":"rick@example.com"},
				"addressed":{"directly":[{"id":1,"name":"Jane Doe","email_address":"jane@example.com"}]}}`))
		case "/entries/501/replies/new.json":
			_, _ = w.Write([]byte(`{"subject":"Re: Quarterly planning",
				"sender":{"id":215,"name":"Support","email_address":"support@example.com"},
				"addressed":{"directly":[{"id":3,"name":"Rick Sanchez","email_address":"rick@example.com"}]}}`))
		case "/entries/501/forwards/new.json":
			_, _ = w.Write([]byte(`{"subject":"Fwd: Quarterly planning","content":"<div>Quoted message</div>"}`))
		case "/snippets.json":
			rec.method, rec.path = r.Method, r.URL.Path
			rec.account = r.URL.Query().Get("filtered_account_id")
			_, _ = w.Write([]byte(`[{"id":1,"name":"Scheduling reply","content":"Tuesday works"}]`))
		default:
			rec.method, rec.path = r.Method, r.URL.Path
			rec.account = r.URL.Query().Get("filtered_account_id")
			if b, _ := io.ReadAll(r.Body); len(b) > 0 {
				_ = json.Unmarshal(b, &rec.body)
			}
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	sdk := hey.NewClient(&hey.Config{BaseURL: srv.URL}, &hey.StaticTokenProvider{Token: "t"}, hey.WithMaxRetries(0))
	vc := testVC()
	vc.rootSDK = sdk
	vc.sdk = sdk
	vc.ctx = context.Background()
	v := newMailView(vc)
	v.boxes = orderBoxes(testBoxes())
	v.Update(currentPostingsLoaded(v, testPostings()))
	return v, rec
}

func TestComposeOpensAndCancels(t *testing.T) {
	v := mailWithPostings()
	if v.CapturingInput() {
		t.Fatal("no form should be open initially")
	}
	v.HandleContentKey(keyPress("c"))
	if !v.CapturingInput() || composeModal(v) == nil || composeModal(v).mode != composeNew {
		t.Fatal("'c' should open a new-message form")
	}
	if !strings.Contains(v.View(), "New message") {
		t.Errorf("view should render the form, got %q", v.View())
	}
	if b := v.HelpBindings(); len(b) == 0 || b[0].key != "tab" {
		t.Errorf("help should describe the form, got %v", b)
	}
	v.HandleContentKey(keyPress("esc"))
	if v.CapturingInput() {
		t.Error("esc should close the form")
	}
}

func TestComposeTabCyclesFields(t *testing.T) {
	v := mailWithPostings()
	v.HandleContentKey(keyPress("c"))
	f := composeModal(v)
	if f.focus != int(fieldTo) {
		t.Fatalf("focus should start on To, got %d", f.focus)
	}
	for range 4 {
		v.HandleContentKey(keyPress("tab"))
	}
	if f.focus != f.bodyIndex() {
		t.Errorf("four tabs from To should land on the body, got %d", f.focus)
	}
	v.HandleContentKey(keyPress("tab"))
	if f.focus != int(fieldTo) {
		t.Errorf("tab from body should wrap to To, got %d", f.focus)
	}
	v.HandleContentKey(keyPress("shift+tab"))
	if f.focus != f.bodyIndex() {
		t.Errorf("shift+tab from To should wrap to body, got %d", f.focus)
	}
}

// A terminal speaking the kitty keyboard protocol reports Num Lock and Caps Lock
// as modifiers, so Shift+Tab with Num Lock on arrives as Shift and Num Lock. It is
// still Shift+Tab, and it must not fall through to plain Tab and move forward.
func TestComposeShiftTabGoesBackWithALockKeyOn(t *testing.T) {
	v := mailWithPostings()
	v.HandleContentKey(keyPress("c"))
	f := composeModal(v)
	for _, lock := range []tea.KeyMod{tea.ModNumLock, tea.ModCapsLock, tea.ModNumLock | tea.ModCapsLock} {
		f.focus = int(fieldSubject)
		_ = f.focusCurrent()
		v.HandleContentKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab, Mod: tea.ModShift | lock}))
		if f.focus != int(fieldBcc) {
			t.Errorf("shift+tab with lock %v should move back to Bcc, got %d", lock, f.focus)
		}
	}
}

func TestComposeValidatesBeforeSending(t *testing.T) {
	v := mailWithPostings()
	v.HandleContentKey(keyPress("c"))
	cmd := v.HandleContentKey(ctrlS())
	if cmd != nil {
		t.Fatal("ctrl+s on an empty form must not send")
	}
	if !composeModal(v).isError || !strings.Contains(composeModal(v).status, "recipient") {
		t.Errorf("expected a recipient error, got %q", composeModal(v).status)
	}
	typeText(v, "annie@example.com")
	v.HandleContentKey(keyPress("tab")) // cc
	v.HandleContentKey(keyPress("tab")) // bcc
	v.HandleContentKey(keyPress("tab")) // subject
	if cmd := v.HandleContentKey(ctrlS()); cmd != nil {
		t.Fatal("missing subject must not send")
	}
	if !strings.Contains(composeModal(v).status, "Subject") {
		t.Errorf("expected a subject error, got %q", composeModal(v).status)
	}
}

func TestComposeRefusesAnAddressHEYWouldDrop(t *testing.T) {
	for _, recipients := range []string{"a", "a, annie@example.com"} {
		v, rec := composeTestServer(t)
		v.Resize(80, 30)
		v.HandleContentKey(keyPress("c"))
		typeText(v, recipients)
		v.HandleContentKey(keyPress("tab")) // cc
		v.HandleContentKey(keyPress("tab")) // bcc
		v.HandleContentKey(keyPress("tab")) // subject
		typeText(v, "Quarterly planning notes")
		v.HandleContentKey(keyPress("tab")) // body
		typeText(v, "Here are the notes from Tuesday.")

		if cmd := v.HandleContentKey(ctrlS()); cmd != nil {
			runCmd(cmd)
			t.Fatalf("To %q: ctrl+s sent a message HEY would not deliver to everyone on it", recipients)
		}
		form := composeModal(v)
		if form == nil || form.sending {
			t.Fatalf("To %q: the form closed or is sending", recipients)
		}
		if !form.isError || form.status != "Not a valid email address: a" {
			t.Errorf("To %q: status = %q, want the bad address named", recipients, form.status)
		}
		if rec.method != "" {
			t.Errorf("To %q: sent %s %s", recipients, rec.method, rec.path)
		}
	}
}

func TestComposeSendsAQuotedNameWithACommaAsOneRecipient(t *testing.T) {
	v, rec := composeTestServer(t)
	v.Resize(80, 30)
	v.HandleContentKey(keyPress("c"))
	typeText(v, `"Bryan, Annie" <annie@example.com>`)
	v.HandleContentKey(keyPress("tab")) // cc
	v.HandleContentKey(keyPress("tab")) // bcc
	v.HandleContentKey(keyPress("tab")) // subject
	typeText(v, "Kitchen remodel timeline")
	v.HandleContentKey(keyPress("tab")) // body
	typeText(v, "Cabinets land the week of the 14th.")

	cmd := v.HandleContentKey(ctrlS())
	if cmd == nil {
		t.Fatalf("a quoted name with a comma was refused: %q", composeModal(v).status)
	}
	runCmd(cmd)
	directly := rec.body["entry"].(map[string]any)["addressed"].(map[string]any)["directly"].([]any)
	if len(directly) != 1 || directly[0] != `"Bryan, Annie" <annie@example.com>` {
		t.Errorf("directly = %v, want the one recipient as typed", directly)
	}
}

func TestComposeSendsMessage(t *testing.T) {
	v, rec := composeTestServer(t)
	v.Resize(80, 30)
	v.HandleContentKey(keyPress("c"))
	typeText(v, "a@b.com, c@d.com")
	v.HandleContentKey(keyPress("tab"))
	typeText(v, "cc@d.com")
	v.HandleContentKey(keyPress("tab")) // bcc
	v.HandleContentKey(keyPress("tab")) // subject
	typeText(v, "Hello")
	v.HandleContentKey(keyPress("tab")) // body
	typeText(v, "Body text")

	cmd := v.HandleContentKey(ctrlS())
	if cmd == nil {
		t.Fatal("expected a send command")
	}
	if !composeModal(v).sending {
		t.Error("form should be marked sending")
	}
	msg := runCmd(cmd)
	sent, ok := msg.(composeSentMsg)
	if !ok || sent.err != nil {
		t.Fatalf("expected successful composeSentMsg, got %#v", msg)
	}
	if rec.method != "POST" || rec.path != "/messages.json" {
		t.Errorf("sent %s %s, want POST /messages.json", rec.method, rec.path)
	}
	m := rec.body["message"].(map[string]any)
	if m["subject"] != "Hello" || m["content"] != "<p>Body text</p>" {
		t.Errorf("message payload = %v", m)
	}
	addressed := rec.body["entry"].(map[string]any)["addressed"].(map[string]any)
	if got := addressed["directly"].([]any); len(got) != 2 || got[0] != "a@b.com" {
		t.Errorf("directly = %v", got)
	}
	if got := addressed["copied"].([]any); len(got) != 1 || got[0] != "cc@d.com" {
		t.Errorf("copied = %v", got)
	}

	answer, _ := v.Update(sent)
	if composeModal(v) != nil {
		t.Error("form should close after a successful send")
	}
	if toast := deliverToView(v, answer); toast != "Message sent" {
		t.Errorf("expected a sent toast, got %q", toast)
	}
}

func TestComposeSendFailureKeepsForm(t *testing.T) {
	v := mailWithPostings()
	v.HandleContentKey(keyPress("c"))
	composeModal(v).sending = true
	v.Update(composeSentMsg{label: "Message sent", err: io.ErrUnexpectedEOF})
	if composeModal(v) == nil {
		t.Fatal("form should stay open so the user can retry")
	}
	if composeModal(v).sending || !composeModal(v).isError || !strings.Contains(composeModal(v).status, "Send failed") {
		t.Errorf("expected an inline error, got sending=%v status=%q", composeModal(v).sending, composeModal(v).status)
	}
}

// HEY kept the message as a draft instead of sending it: the composer closes, as a send
// would close it — sending again would only make another draft — and the TUI says it was
// not sent and which draft holds it.
func TestComposeRefusedByHEYClosesAndSaysWhichDraft(t *testing.T) {
	v := mailWithPostings()
	v.vc.width = 160
	v.HandleContentKey(keyPress("c"))
	composeModal(v).sending = true
	answer, _ := v.Update(composeSentMsg{label: "Message sent", err: &mail.NotDeliveredError{DraftID: 2201}})
	if composeModal(v) != nil {
		t.Error("the composer should close: HEY already has the message as a draft")
	}
	// The toast is half the screen wide, so it says that and the draft; the notice row,
	// which runs the width of the list, adds the likely reason.
	if toast := deliverToView(v, answer); toast != "Not sent — saved as draft 2201" {
		t.Errorf("toast = %q, want it to say it was not sent and which draft holds it", toast)
	}
	if !strings.HasPrefix(v.notice, "Not sent") || !strings.Contains(v.notice, "draft 2201") || !strings.Contains(v.notice, "sending limit") {
		t.Errorf("notice = %q, want it to name the draft and the likely reason", v.notice)
	}
	// On a narrower screen the reason is cut before the draft is.
	v.vc.width = 80
	v.noteFailure("Not sent", &mail.NotDeliveredError{DraftID: 2201})
	if !strings.Contains(v.notice, "draft 2201") {
		t.Errorf("notice at 80 columns = %q, want the draft still named", v.notice)
	}
}

func TestReplyPrefilledWithAnAddressHEYAcceptsStillSends(t *testing.T) {
	v, rec := composeTestServer(t)
	v.Resize(80, 30)
	// HEY keeps quoted local parts net/mail cannot parse, and prefills them in a reply.
	v.Update(replyContextLoadedMsg{
		boxID: 1, topicID: 7, topicName: "Kitchen", entryID: 99, subject: "Re: Kitchen",
		actingSenderID: 7,
		to:             []string{`annie."bryan"@example.com`},
	})
	typeText(v, "Cabinets land the week of the 14th.")
	cmd := v.HandleContentKey(ctrlS())
	if cmd == nil {
		t.Fatalf("a reply HEY prefilled was refused: %q", composeModal(v).status)
	}
	if sent, ok := runCmd(cmd).(composeSentMsg); !ok || sent.err != nil || rec.method != "POST" {
		t.Fatalf("expected the reply to be sent, got %#v via %s %s", sent, rec.method, rec.path)
	}
}

func TestReplyFormPrefillsAndSends(t *testing.T) {
	v, rec := composeTestServer(t)
	v.Resize(80, 30)
	v.Update(replyContextLoadedMsg{
		boxID: 1, topicID: 7, topicName: "Kitchen", entryID: 99, subject: "Re: Kitchen",
		actingSenderID: 7,
		to:             []string{"jane@x.com"}, cc: []string{"bob@x.com"},
	})
	f := composeModal(v)
	if f == nil || f.mode != composeReply {
		t.Fatal("reply context should open a reply form")
	}
	if f.inputs[fieldTo].Value() != "jane@x.com" || f.inputs[fieldCc].Value() != "bob@x.com" {
		t.Errorf("recipients not prefilled: to=%q cc=%q", f.inputs[fieldTo].Value(), f.inputs[fieldCc].Value())
	}
	if f.focus != f.bodyIndex() {
		t.Error("reply should start in the body")
	}
	if !strings.Contains(v.View(), "Reply: Kitchen") {
		t.Errorf("view should show the reply title, got %q", v.View())
	}
	typeText(v, "Thanks!")
	cmd := v.HandleContentKey(ctrlS())
	msg := runCmd(cmd)
	if sent, ok := msg.(composeSentMsg); !ok || sent.err != nil || sent.label != "Reply sent" {
		t.Fatalf("expected Reply sent, got %#v", msg)
	}
	if rec.method != "POST" || rec.path != "/entries/99/replies.json" {
		t.Errorf("sent %s %s, want POST /entries/99/replies.json", rec.method, rec.path)
	}
	if rec.body["message"].(map[string]any)["content"] != "<p>Thanks!</p>" {
		t.Errorf("body = %v", rec.body)
	}
	// HEY never derives a reply's subject, so the reply carries the prefilled one.
	if rec.body["message"].(map[string]any)["subject"] != "Re: Kitchen" {
		t.Errorf("subject = %v, want Re: Kitchen", rec.body["message"].(map[string]any)["subject"])
	}
	// The reply goes out as the sender the context resolved, not the account default.
	if got, _ := rec.body["acting_sender_id"].(float64); got != 7 {
		t.Errorf("acting_sender_id = %v, want the reply context's sender 7", rec.body["acting_sender_id"])
	}
	addressed := rec.body["entry"].(map[string]any)["addressed"].(map[string]any)
	if got := addressed["directly"].([]any); len(got) != 1 || got[0] != "jane@x.com" {
		t.Errorf("directly = %v", got)
	}
}

func TestReplyLoadsAndSendsThroughThreadAccount(t *testing.T) {
	v, rec := composeTestServer(t)
	v.Resize(80, 30)

	loaded := runCmd(v.loadReplyContext(100, "Quarterly planning"))
	ctxMsg, ok := loaded.(replyContextLoadedMsg)
	if !ok || ctxMsg.err != nil {
		t.Fatalf("reply command returned %#v", loaded)
	}
	if accountID, ok := ctxMsg.sdk.AccountID(); !ok || accountID != 9 {
		t.Fatalf("reply SDK account = %d, %v", accountID, ok)
	}
	// The recipients come from HEY's reply prefill, which excludes the acting
	// user's own addresses — jane is absent even though the entry addresses her.
	if want := []string{"rick@example.com"}; !slices.Equal(ctxMsg.to, want) {
		t.Errorf("to = %v, want %v", ctxMsg.to, want)
	}
	// So does the subject: HEY never derives a reply's server-side, so the
	// prefill's "Re: …" is what the reply must carry.
	if ctxMsg.subject != "Re: Quarterly planning" {
		t.Errorf("subject = %q, want %q", ctxMsg.subject, "Re: Quarterly planning")
	}
	// And the sender: on a thread sent to a shared or alternate address, the
	// prefill names the identity the reply goes out as.
	if ctxMsg.actingSenderID != 215 {
		t.Errorf("actingSenderID = %d, want the prefill's sender 215", ctxMsg.actingSenderID)
	}
	v.Update(ctxMsg)
	typeText(v, "Thanks!")
	msg := runCmd(v.HandleContentKey(ctrlS()))
	if sent, ok := msg.(composeSentMsg); !ok || sent.err != nil {
		t.Fatalf("reply send returned %#v", msg)
	}
	if rec.path != "/entries/501/replies.json" || rec.account != "9" {
		t.Fatalf("reply path/account = %s/%q, want /entries/501/replies.json/9", rec.path, rec.account)
	}
	if got, _ := rec.body["acting_sender_id"].(float64); got != 215 {
		t.Errorf("acting_sender_id = %v, want the prefill's sender 215, not the account default", rec.body["acting_sender_id"])
	}
}

func TestReplyContextFallsBackWhenPrefillIsEmpty(t *testing.T) {
	// On a thread with yourself, everyone HEY excludes from the prefill is
	// everyone there is; the local computation keeps that reply addressable. The
	// subject only falls back with it when the prefill answered none.
	for name, testCase := range map[string]struct {
		prefillJSON  string
		wantSubject  string
		wantSenderID int64
	}{
		"an empty prefill derives the subject locally": {
			prefillJSON: `{}`,
			wantSubject: "Re: Quarterly planning",
		},
		"a recipientless prefill keeps its subject and sender": {
			prefillJSON:  `{"subject":"Re: Quarterly planning per HEY","sender":{"id":215,"email_address":"support@example.com"}}`,
			wantSubject:  "Re: Quarterly planning per HEY",
			wantSenderID: 215,
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/identity.json":
					_, _ = w.Write([]byte(`{"id":1,"accounts":[{"id":9,"status":"active"}],"senders":[{"id":42,"account_id":9,"default":true}]}`))
				case "/topics/100.json":
					_, _ = w.Write([]byte(`{"id":100,"account_id":9,"name":"Quarterly planning","entries":[{"id":501}]}`))
				case "/messages/501.json":
					_, _ = w.Write([]byte(`{"id":501,"subject":"Quarterly planning","sender":{"id":3,"name":"Rick Sanchez","email_address":"rick@example.com"},
						"addressed":{"directly":[{"id":1,"name":"Jane Doe","email_address":"jane@example.com"}]}}`))
				case "/entries/501/replies/new.json":
					_, _ = w.Write([]byte(testCase.prefillJSON))
				default:
					_, _ = w.Write([]byte(`{}`))
				}
			}))
			t.Cleanup(srv.Close)
			sdk := hey.NewClient(&hey.Config{BaseURL: srv.URL}, &hey.StaticTokenProvider{Token: "t"}, hey.WithMaxRetries(0))
			vc := testVC()
			vc.rootSDK = sdk
			vc.sdk = sdk
			vc.ctx = context.Background()
			v := newMailView(vc)
			v.boxes = orderBoxes(testBoxes())
			v.Update(currentPostingsLoaded(v, testPostings()))

			loaded := runCmd(v.loadReplyContext(100, "Quarterly planning"))
			ctxMsg, ok := loaded.(replyContextLoadedMsg)
			if !ok || ctxMsg.err != nil {
				t.Fatalf("reply command returned %#v", loaded)
			}
			if want := []string{"jane@example.com", "rick@example.com"}; !slices.Equal(ctxMsg.to, want) {
				t.Errorf("to = %v, want %v", ctxMsg.to, want)
			}
			if ctxMsg.subject != testCase.wantSubject {
				t.Errorf("subject = %q, want %q", ctxMsg.subject, testCase.wantSubject)
			}
			if ctxMsg.actingSenderID != testCase.wantSenderID {
				t.Errorf("actingSenderID = %d, want %d", ctxMsg.actingSenderID, testCase.wantSenderID)
			}
		})
	}
}

func TestRecipientsForReplyTo(t *testing.T) {
	contact := func(address string) generated.Contact {
		return generated.Contact{EmailAddress: address}
	}

	for _, testCase := range []struct {
		name           string
		message        generated.Message
		wantTo, wantCC []string
		wantBCC        []string
	}{
		{
			name: "the sender joins the To line",
			message: generated.Message{
				Sender: contact("rick@example.com"),
				Addressed: generated.Addressed{
					Directly:    []generated.Contact{contact("jane@example.com")},
					Copied:      []generated.Contact{contact("cc@example.com")},
					Blindcopied: []generated.Contact{contact("bcc@example.com")},
				},
			},
			wantTo: []string{"jane@example.com", "rick@example.com"},
			wantCC: []string{"cc@example.com"},
		},
		{
			name: "a reply to our own message to ourselves keeps the list we blind copied",
			message: generated.Message{
				Sender: contact("me@example.com"),
				Addressed: generated.Addressed{
					Directly:    []generated.Contact{contact("me@example.com")},
					Blindcopied: []generated.Contact{contact("a@example.com"), contact("b@example.com")},
				},
			},
			wantTo:  []string{"me@example.com"},
			wantBCC: []string{"a@example.com", "b@example.com"},
		},
		{
			name: "a message only blind copied people received keeps them blind copied",
			message: generated.Message{
				Sender:    contact("me@example.com"),
				Addressed: generated.Addressed{Blindcopied: []generated.Contact{contact("a@example.com"), contact("b@example.com")}},
			},
			wantTo:  []string{"me@example.com"},
			wantBCC: []string{"a@example.com", "b@example.com"},
		},
		{
			name: "the creator stands in for a missing sender",
			message: generated.Message{
				Creator:   contact("rick@example.com"),
				Addressed: generated.Addressed{Directly: []generated.Contact{contact("jane@example.com")}},
			},
			wantTo: []string{"jane@example.com", "rick@example.com"},
		},
		{
			name: "the sender is never addressed twice",
			message: generated.Message{
				Sender: contact("Rick@example.com"),
				Addressed: generated.Addressed{
					Directly: []generated.Contact{contact("rick@example.com")},
					Copied:   []generated.Contact{contact("RICK@example.com")},
				},
			},
			wantTo: []string{"Rick@example.com"},
		},
		{
			name:    "an entry HEY tells us nothing about addresses nobody",
			message: generated.Message{},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			to, cc, bcc := recipientsForReplyTo(testCase.message)
			if !slices.Equal(to, testCase.wantTo) {
				t.Errorf("to = %v, want %v", to, testCase.wantTo)
			}
			if !slices.Equal(cc, testCase.wantCC) {
				t.Errorf("cc = %v, want %v", cc, testCase.wantCC)
			}
			if !slices.Equal(bcc, testCase.wantBCC) {
				t.Errorf("bcc = %v, want %v", bcc, testCase.wantBCC)
			}
		})
	}
}

func TestForwardFormLoadsLatestEntryAndSends(t *testing.T) {
	v, rec := composeTestServer(t)
	v.Resize(80, 30)

	loaded := runCmd(v.HandleContentKey(keyPress("f")))
	ctxMsg, ok := loaded.(forwardContextLoadedMsg)
	if !ok || ctxMsg.err != nil {
		t.Fatalf("forward command returned %#v", loaded)
	}
	if ctxMsg.subject != "Fwd: Quarterly planning" || ctxMsg.content != "<div>Quoted message</div>" {
		t.Errorf("forward draft = subject %q content %q", ctxMsg.subject, ctxMsg.content)
	}
	v.Update(ctxMsg)

	f := composeModal(v)
	if f == nil || f.mode != composeForward {
		t.Fatal("forward context should open a forward form")
	}
	if f.inputs[fieldSubject].Value() != "Fwd: Quarterly planning" {
		t.Errorf("subject = %q", f.inputs[fieldSubject].Value())
	}
	if !strings.Contains(v.View(), "Forward: Hello world") || !strings.Contains(v.View(), "original message will be included") {
		t.Errorf("forward form view = %q", v.View())
	}

	typeText(v, "alice@example.com")
	for range 4 {
		v.HandleContentKey(keyPress("tab"))
	}
	typeText(v, "For your review")

	msg := runCmd(v.HandleContentKey(ctrlS()))
	sent, ok := msg.(composeSentMsg)
	if !ok || sent.err != nil || sent.label != "Message forwarded" {
		t.Fatalf("expected Message forwarded, got %#v", msg)
	}
	if rec.method != http.MethodPost || rec.path != "/messages.json" {
		t.Errorf("sent %s %s, want POST /messages.json", rec.method, rec.path)
	}
	if rec.account != "9" {
		t.Errorf("forward account = %q, want 9", rec.account)
	}
	message := rec.body["message"].(map[string]any)
	if message["subject"] != "Fwd: Quarterly planning" {
		t.Errorf("message subject = %v", message["subject"])
	}
	wantContent := `<p>For your review</p><br><div>Quoted message</div>`
	if message["content"] != wantContent {
		t.Errorf("message content = %q, want %q", message["content"], wantContent)
	}
	addressed := rec.body["entry"].(map[string]any)["addressed"].(map[string]any)
	if got := addressed["directly"].([]any); len(got) != 1 || got[0] != "alice@example.com" {
		t.Errorf("directly = %v", got)
	}

	answer, _ := v.Update(sent)
	if toast := deliverToView(v, answer); composeModal(v) != nil || toast != "Message forwarded" {
		t.Errorf("forward completion = compose %v toast %q", composeModal(v), toast)
	}
}

// Sending from inside a thread used to leave its confirmation in the posting list's
// header, which a thread covers — so it was said to nobody. A toast belongs to the
// model and is drawn over whatever the section is showing. The send also finishes with
// the thread, so the reader is back on the list they opened it from.
func TestForwardFromAThreadReturnsToTheList(t *testing.T) {
	v := mailWithPostings()
	v.Resize(80, 30)
	v.inThread = true
	v.topicID = 123
	v.topicViewport.SetContent("Original thread")
	v.modal = newForwardForm(forwardContextLoadedMsg{
		topicID:   123,
		topicName: "Quarterly planning",
		subject:   "Fwd: Quarterly planning",
		content:   "<div>Quoted message</div>",
	}, v.vc.styles)

	answer, _ := v.Update(composeSentMsg{label: "Message forwarded"})

	if composeModal(v) != nil {
		t.Error("forward form should close after sending")
	}
	if toast := deliverToView(v, answer); toast != "Message forwarded" {
		t.Errorf("toast = %q", toast)
	}
	if v.inThread {
		t.Error("the thread should close once the forward is sent")
	}
	if view := v.View(); strings.Contains(view, "Original thread") {
		t.Errorf("the list should be back on screen, got %q", view)
	}
}

func TestReplyFromAThreadReturnsToTheList(t *testing.T) {
	v := mailWithPostings()
	v.Resize(80, 30)
	v.inThread = true
	v.topicID = 7
	v.modal = newReplyForm(replyContextLoadedMsg{
		boxID: 1, topicID: 7, topicName: "Kitchen renovation", entryID: 99, subject: "Re: Kitchen renovation",
		to: []string{"jane.cooper@example.com"},
	}, v.vc.styles)

	v.Update(composeSentMsg{label: "Reply sent"})

	if v.inThread {
		t.Error("the thread should close once the reply is sent")
	}
	if composeModal(v) != nil {
		t.Error("reply form should close after sending")
	}
}

// A failed send keeps the reader in the thread with the form open, so nothing is lost.
func TestFailedReplyStaysInTheThread(t *testing.T) {
	v := mailWithPostings()
	v.Resize(80, 30)
	v.inThread = true
	v.topicID = 7
	v.modal = newReplyForm(replyContextLoadedMsg{
		boxID: 1, topicID: 7, topicName: "Kitchen renovation", entryID: 99, subject: "Re: Kitchen renovation",
		to: []string{"jane.cooper@example.com"},
	}, v.vc.styles)

	v.Update(composeSentMsg{label: "Reply sent", err: io.ErrUnexpectedEOF})

	if !v.inThread || composeModal(v) == nil {
		t.Errorf("a failed send should keep the thread and the form: inThread=%v form=%v", v.inThread, composeModal(v))
	}
}

func TestForwardKeysInThreadLoadContext(t *testing.T) {
	for _, key := range []string{"f", "F"} {
		v := mailWithPostings()
		v.inThread = true
		v.topicID = 123
		cmd := v.HandleContentKey(keyPress(key))
		if cmd == nil || !v.requests.loading || v.requests.kind != mailRequestForward {
			t.Fatalf("%q in a thread should start loading the forward context", key)
		}
	}
}

func TestReplyKeysInThreadLoadContext(t *testing.T) {
	for _, key := range []string{"r", "R"} {
		v := mailWithPostings()
		v.inThread = true
		v.topicID = 123
		cmd := v.HandleContentKey(keyPress(key))
		if cmd == nil || !v.requests.loading || v.requests.kind != mailRequestReply {
			t.Fatalf("%q in a thread should start loading the reply context", key)
		}
	}
}

func TestModelRoutesAllKeysToOpenForm(t *testing.T) {
	m := modelWithBoxes()
	updated, _ := m.Update(keyPress("c"))
	m = updated.(model)
	if !m.mailView.CapturingInput() {
		t.Fatal("'c' should open the compose form through the model")
	}
	// 'q' normally does nothing/back; tab normally moves focus rows. Both must
	// reach the form instead.
	updated, _ = m.Update(keyPress("q"))
	m = updated.(model)
	if composeModal(m.mailView) == nil || composeModal(m.mailView).inputs[fieldTo].Value() != "q" {
		t.Errorf("'q' should be typed into the form, got %q", composeModal(m.mailView).inputs[fieldTo].Value())
	}
	focusBefore := m.focus
	updated, _ = m.Update(keyPress("tab"))
	m = updated.(model)
	if m.focus != focusBefore {
		t.Error("tab must not change the focus row while a form is open")
	}
	if composeModal(m.mailView).focus != int(fieldCc) {
		t.Errorf("tab should move to Cc, got %d", composeModal(m.mailView).focus)
	}
	// The form holds a "q" now, so esc asks before it lets go of it.
	updated, _ = m.Update(keyPress("esc"))
	m = updated.(model)
	if form := composeModal(m.mailView); form == nil || !form.confirmLeave {
		t.Fatal("esc on an edited form should ask through the model")
	}
	updated, _ = m.Update(keyPress("d"))
	m = updated.(model)
	if m.mailView.CapturingInput() {
		t.Error("d should discard the form through the model")
	}
}

func TestComposeMarkdownRendersLiveInTheEditor(t *testing.T) {
	v, _ := composeTestServer(t)
	v.Resize(80, 30)
	v.HandleContentKey(keyPress("c"))
	f := composeModal(v)
	f.focus = f.bodyIndex()
	f.focusCurrent()
	typeText(v, "A **bold** plan")

	// The editor styles the Markdown as it is typed: the word turns bold, the
	// markers stay visible, and no key needs pressing to see it.
	view := v.View()
	if !strings.Contains(view, "\x1b[1mbold") {
		t.Errorf("the editor should render **bold** bold, got %q", view)
	}
	if !strings.Contains(view, "**") {
		t.Errorf("the markers should stay on screen, got %q", view)
	}
	typeText(v, "!")
	if got := f.body.Value(); got != "A **bold** plan!" {
		t.Errorf("typing should keep reaching the body: %q", got)
	}
}

func TestComposeBodyIsMarkdown(t *testing.T) {
	f := newComposeForm(composeNew, styles{})
	f.body.SetValue("**Bold** move\nsee the list:\n\n- budget\n- hiring\n\nLet's discuss on Friday.")

	_, _, _, _, body := f.values()
	want := "<p><strong>Bold</strong> move<br>see the list:</p>\n<ul>\n<li>budget</li>\n<li>hiring</li>\n</ul>\n<p> </p>\n<p>Let's discuss on Friday.</p>"
	if body != want {
		t.Errorf("body = %q, want %q", body, want)
	}
}

func TestForwardNoteIsMarkdown(t *testing.T) {
	f := newComposeForm(composeForward, styles{})
	f.forwardedContent = "<div>Quoted message</div>"
	f.body.SetValue("For **your** review:\n\n- budget\n- hiring\n\nLet's discuss on Friday.")

	_, _, _, _, body := f.values()
	want := "<p>For <strong>your</strong> review:</p>\n<ul>\n<li>budget</li>\n<li>hiring</li>\n</ul>\n<p> </p>\n<p>Let's discuss on Friday.</p><br><div>Quoted message</div>"
	if body != want {
		t.Errorf("body = %q, want %q", body, want)
	}
}
