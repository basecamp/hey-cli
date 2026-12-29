package cmd

import (
	"encoding/json"
	"strings"
	"testing"
)

// Every command that writes a mail body from Markdown keeps the blank line after a list.
// TestComposeDraftKeepsTheBlankLineAfterAList covers hey compose.
const (
	listThenParagraph     = "- Book the room\n- Send invitations\n\nSee you Friday."
	listThenParagraphHTML = "</ul>\n<p> </p>\n<p>See you Friday.</p>"
)

func TestReplyKeepsTheBlankLineAfterAList(t *testing.T) {
	server, sent := threadReplyServer(t, messageAddressedToJane, 11, 12)
	if err := runCLI(t, server, "--account", "8", "reply", "7", "-m", listThenParagraph); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if !strings.Contains(sent.Content, listThenParagraphHTML) {
		t.Errorf("content = %q, want it to hold %q", sent.Content, listThenParagraphHTML)
	}
}

func TestForwardKeepsTheBlankLineAfterAList(t *testing.T) {
	server, sent := forwardServer(t, `[{"id":12}]`)
	sent.Prefill = forwardedPrefill
	if err := runCLI(t, server, "forward", "7", "--to", "alice@example.com", "-m", listThenParagraph); err != nil {
		t.Fatalf("forward: %v", err)
	}
	if !strings.Contains(sent.Content, listThenParagraphHTML) {
		t.Errorf("content = %q, want it to hold %q", sent.Content, listThenParagraphHTML)
	}
}

func TestBulkReplyKeepsTheBlankLineAfterAList(t *testing.T) {
	server, state := bulkReplyServer(t)
	if _, err := runBulkReply(t, server, []string{"--json"}, []string{"send", "101", "202", "-m", listThenParagraph}); err != nil {
		t.Fatalf("bulk-reply send: %v", err)
	}
	requests := state.snapshot()
	var request struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(requests[len(requests)-1].Body, &request); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(request.Message.Content, listThenParagraphHTML) {
		t.Errorf("content = %q, want it to hold %q", request.Message.Content, listThenParagraphHTML)
	}
}

func TestDraftEditKeepsTheBlankLineAfterAList(t *testing.T) {
	// HEY serves the draft the way its editor stores one.
	const listDraftJSON = `{"id":12345,"subject":"Friday planning",
		"content":"<ul><li>Book the room</li><li>Send invitations</li></ul><div><br></div><div>See you Friday.</div>",
		"addressed":{"directly":[{"id":7,"name":"Maria Delgado","email_address":"maria@example.com"}]}}`

	for name, args := range map[string][]string{
		"--message":            {"draft", "edit", "12345", "-m", listThenParagraph},
		"$EDITOR, saved as is": {"draft", "edit", "12345"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("EDITOR", "true")
			var writes []draftWrite
			if _, err := runJSONCommand(t, draftLifecycleServer(t, listDraftJSON, &writes), args...); err != nil {
				t.Fatalf("draft edit: %v", err)
			}
			if len(writes) != 1 {
				t.Fatalf("writes = %+v, want one", writes)
			}
			message, _ := writes[0].Body["message"].(map[string]any)
			content, _ := message["content"].(string)
			if !strings.Contains(content, listThenParagraphHTML) {
				t.Errorf("content = %q, want it to hold %q", content, listThenParagraphHTML)
			}
		})
	}
}
