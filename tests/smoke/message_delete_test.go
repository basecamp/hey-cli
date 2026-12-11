package smoke_test

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type messageDeleteData struct {
	DryRun   bool `json:"dry_run"`
	Messages []struct {
		ID        int64  `json:"id"`
		ThreadID  int64  `json:"thread_id"`
		From      string `json:"from"`
		CreatedAt string `json:"created_at"`
	} `json:"messages"`
	DeletedIDs []int64 `json:"deleted_ids"`
}

func TestMessageDeleteSender(t *testing.T)   { verifyMessageDeletion(t, true) }
func TestMessageDeleteExplicit(t *testing.T) { verifyMessageDeletion(t, false) }

// Both entry points use an owned, mixed-sender thread. A non-default sender is
// required rather than letting a same-sender fixture stand in for the reported case.
// As with TestSenderSelection, arrange local-only SMTP/capture before selecting it.
func verifyMessageDeletion(t *testing.T, bySender bool) {
	t.Helper()
	from := os.Getenv("HEY_SMOKE_FROM")
	if from == "" {
		skipf(t, "set HEY_SMOKE_FROM to a locally routed non-default sender")
	}
	account := os.Getenv("HEY_SMOKE_SENDER_ACCOUNT")
	senders := dataAs[[]smokeSender](t, heyJSON(t, "account", "senders"))
	var selected, primary smokeSender
	for _, sender := range senders {
		if strings.EqualFold(sender.Email, from) && (account == "" || strconv.FormatInt(sender.AccountID, 10) == account) {
			if selected.ID != 0 {
				t.Fatal("HEY_SMOKE_FROM is ambiguous; set HEY_SMOKE_SENDER_ACCOUNT")
			}
			selected = sender
		}
	}
	if selected.ID <= 0 {
		t.Fatalf("configured sender %q was not found", from)
	}
	for _, sender := range senders {
		if sender.AccountID == selected.AccountID && sender.Default {
			primary = sender
		}
	}
	if primary.ID <= 0 || primary.ID == selected.ID || strings.EqualFold(primary.Email, selected.Email) {
		skipf(t, "deletion proof requires distinct default and non-default senders in one account")
	}
	account = strconv.FormatInt(selected.AccountID, 10)
	uid := uniqueID()
	subject := "Kitchen renovation estimates " + uid
	keepBody := "Keep the cabinet measurements. " + uid
	deleteBody := "Remove the outdated cabinet estimate. " + uid
	noteBody := "Internal reminder to review the measurements. " + uid
	origin := dataAs[senderSent](t, heyJSON(t, "compose", "--account", account,
		"--from", strconv.FormatInt(primary.ID, 10), "--to", primary.Email, "--subject", subject, "-m", keepBody))
	if origin.ID <= 0 || origin.TopicID <= 0 {
		t.Fatalf("origin lacks IDs: %+v; inspect subject %q for cleanup", origin, subject)
	}
	waitForOwnedTopic(t, origin.TopicID, subject)
	waitForSenderMessage(t, origin, primary.Email)
	topic := strconv.FormatInt(origin.TopicID, 10)
	selectedMessage := dataAs[senderSent](t, heyJSON(t, "reply", topic, "--account", account,
		"--from", strconv.FormatInt(selected.ID, 10), "--replace-recipients", "--to", primary.Email, "-m", deleteBody))
	if selectedMessage.ID <= 0 || selectedMessage.TopicID <= 0 {
		t.Fatalf("reply lacks IDs: %+v; inspect subject %q for cleanup", selectedMessage, subject)
	}
	if selectedMessage.TopicID != origin.TopicID {
		waitForOwnedTopic(t, selectedMessage.TopicID, subject)
		t.Fatal("fixture reply branched into another thread; mixed-sender deletion was not exercised")
	}
	waitForSenderMessage(t, selectedMessage, selected.Email)
	note := dataAs[struct {
		ID int64 `json:"id"`
	}](t, heyJSON(t, "thread", "comment", topic, "--account", account, "-m", noteBody))
	if note.ID <= 0 {
		t.Fatal("note was not identified")
	}
	before := dataAs[[]threadEntry](t, heyJSON(t, "thread", "read", topic, "--account", account))
	wantBefore := []int64{origin.ID, selectedMessage.ID, note.ID}
	slices.Sort(wantBefore)
	if !slices.Equal(messageDeleteEntryIDs(before), wantBefore) {
		t.Fatalf("fixture entries = %v, want %v", messageDeleteEntryIDs(before), wantBefore)
	}
	page := baseURL + "/topics/" + topic
	assertMessageDeletePage(t, page, []string{keepBody, deleteBody, noteBody}, nil)

	args := []string{"message", "delete", "--account", account}
	if bySender {
		args = append(args, "--thread", topic, "--from", selected.Email)
	} else {
		args = append(args, strconv.FormatInt(selectedMessage.ID, 10))
	}
	preview := dataAs[messageDeleteData](t, heyJSON(t, append(slices.Clone(args), "--dry-run")...))
	if !preview.DryRun || len(preview.DeletedIDs) != 0 || len(preview.Messages) != 1 {
		t.Fatalf("preview = %+v", preview)
	}
	item := preview.Messages[0]
	if item.ID != selectedMessage.ID || item.ThreadID != origin.TopicID || !strings.EqualFold(item.From, selected.Email) || item.CreatedAt == "" {
		t.Fatalf("preview selected the wrong message: %+v", item)
	}
	unchanged := dataAs[[]threadEntry](t, heyJSON(t, "thread", "read", topic, "--account", account))
	if !slices.Equal(messageDeleteEntryIDs(unchanged), wantBefore) {
		t.Fatal("dry run changed the thread")
	}
	assertMessageDeletePage(t, page, []string{keepBody, deleteBody, noteBody}, nil)

	deleted := dataAs[messageDeleteData](t, heyJSON(t, args...))
	if deleted.DryRun || !slices.Equal(deleted.DeletedIDs, []int64{selectedMessage.ID}) {
		t.Fatalf("deletion receipt = %+v", deleted)
	}
	after := dataAs[[]threadEntry](t, heyJSON(t, "thread", "read", topic, "--account", account))
	wantAfter := []int64{origin.ID, note.ID}
	slices.Sort(wantAfter)
	if !slices.Equal(messageDeleteEntryIDs(after), wantAfter) {
		t.Fatalf("remaining entries = %v, want %v", messageDeleteEntryIDs(after), wantAfter)
	}
	assertMessageDeletePage(t, page, []string{keepBody, noteBody}, []string{deleteBody})
}

func messageDeleteEntryIDs(entries []threadEntry) []int64 {
	ids := make([]int64, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	slices.Sort(ids)
	return ids
}

func assertMessageDeletePage(t *testing.T, page string, present, absent []string) {
	t.Helper()
	text := browserPageText(t, page)
	for _, body := range present {
		if !strings.Contains(text, body) {
			t.Fatalf("browser did not retain owned fixture body %q", body)
		}
	}
	for _, body := range absent {
		if strings.Contains(text, body) {
			t.Fatalf("browser still shows deleted fixture body %q", body)
		}
	}
}

func TestMessageDeleteRefusesWholeThread(t *testing.T) {
	topic, _ := longThread(t, 0)
	before := dataAs[[]threadEntry](t, heyJSON(t, "thread", "read", topic))
	if len(before) != 1 {
		t.Fatalf("fixture has %d entries, want one", len(before))
	}
	id := fmt.Sprint(before[0].ID)
	_, _, code := hey(t, "message", "delete", id, "--json")
	if code != 2 {
		t.Fatalf("whole-thread deletion exit = %d, want usage refusal 2", code)
	}
	after := dataAs[[]threadEntry](t, heyJSON(t, "thread", "read", topic))
	if !slices.Equal(messageDeleteEntryIDs(after), messageDeleteEntryIDs(before)) {
		t.Fatal("whole-thread refusal changed the thread")
	}
	if !strings.Contains(browserPageText(t, baseURL+"/topics/"+topic), "quarterly") {
		t.Fatal("browser lost the refused fixture's body")
	}
}
