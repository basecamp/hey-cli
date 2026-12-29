package cmd

import (
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/htmlutil"
)

type forwardCommand struct {
	cmd           *cobra.Command
	to            string
	cc            string
	bcc           string
	message       string
	messageHTML   string
	draft         bool
	noAttachments bool
}

func newForwardCommand() *forwardCommand {
	forwardCommand := &forwardCommand{}
	forwardCommand.cmd = &cobra.Command{
		Use:   "forward <thread-id>",
		Short: "Forward the latest message in a thread",
		Long: `Forward the latest emailed message in a thread, with HEY's quoted content.

A note or share notice posted after it is internal — visible to everyone with access to
the thread, never emailed — so it is skipped, as HEY's web app skips it. A thread holding
nothing but notes and share notices is refused.

The original's files go with it, as they do from HEY's web app, and the answer's
attachments lists their filenames. --no-attachments leaves them out, as deleting them
in HEY's composer does; the forwarded text stays, an HTML email's included.

--draft saves the forward instead of sending it — recipients become optional — and
answers the draft's id for hey draft show/edit/send/delete, with app_url, the draft's
page in HEY.

A --to, --cc or --bcc address HEY would drop without saying so — one with no domain,
or a top-level domain HEY does not know — is refused before anything is sent.

The answer's thread_id and entry_id name the thread and entry that were forwarded. Beside
them, id and topic_id name the new message and the thread it started, with delayed (true
while Undo Send holds it back). Whatever HEY's answer leaves out is left out here too;
nothing is guessed in its place.

While Undo Send holds a message back (delayed), HEY leaves it out of its thread:
hey thread read shows the thread without it, and a thread it started answers not_found,
until the message goes out. Read the thread again then.

If HEY refuses the send — usually because the account has reached its sending limit —
it keeps the message as a draft; the command then fails with not_delivered (exit 7),
naming the draft, which hey draft send sends later.`,
		Annotations: map[string]string{
			"agent_notes": "Forwards the latest emailed message in a thread with HEY's quoted content — never an internal note or share notice posted after it. Accepts comma-separated recipients and an optional note via -m. The original's files go with it, as from HEY's web app; the answer's attachments lists their filenames ([] when none went), and --no-attachments leaves them out while keeping the forwarded text. --draft saves the forward instead of sending it — recipients become optional — and answers the draft ID for hey draft show/edit/send/delete, with app_url, the draft's page in HEY, beside thread_id, entry_id, subject and attachments. The answer's thread_id and entry_id name what was forwarded; id and topic_id name the new message and the thread it started, as HEY's answer names them. While delayed is true, HEY leaves the message out of its thread, so hey thread read shows the thread without it (a thread it started reads as not found) until Undo Send releases it. A send HEY refuses — usually the account's sending limit — is kept as a draft and fails with not_delivered (exit 7), naming the draft in meta.draft_id; send it later with hey draft send <draft_id>, not by sending again, which only makes another draft.",
		},
		Example: `  hey forward 12345 --to alice@example.com
  hey forward 12345 --to alice@example.com --cc bob@example.org -m "For your review"
  hey forward 12345 --to alice@example.com --no-attachments -m "The thread, without the photos"
  hey forward 12345 -m "Adding recipients later" --draft`,
		RunE: forwardCommand.run,
		Args: recipientsChecked(usageExactOneArg()),
	}

	forwardCommand.cmd.Flags().StringVar(&forwardCommand.to, "to", "", "Recipient email address(es)")
	forwardCommand.cmd.Flags().StringVar(&forwardCommand.cc, "cc", "", "CC recipient email address(es)")
	forwardCommand.cmd.Flags().StringVar(&forwardCommand.bcc, "bcc", "", "BCC recipient email address(es)")
	forwardCommand.cmd.Flags().StringVarP(&forwardCommand.message, "message", "m", "", "Optional Markdown note above the forwarded message")
	forwardCommand.cmd.Flags().StringVar(&forwardCommand.messageHTML, "message-html", "", "The note as raw HTML instead of Markdown")
	forwardCommand.cmd.Flags().BoolVar(&forwardCommand.draft, "draft", false, "Save as a draft instead of sending")
	forwardCommand.cmd.Flags().BoolVar(&forwardCommand.noAttachments, "no-attachments", false, "Leave the forwarded message's files out")
	forwardCommand.cmd.MarkFlagsMutuallyExclusive("message", "message-html")

	return forwardCommand
}

func (c *forwardCommand) run(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}

	threadID, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		return apierr.ErrUsage(fmt.Sprintf("invalid thread ID: %s", args[0]))
	}

	to := parseAddresses(c.to)
	cc := parseAddresses(c.cc)
	bcc := parseAddresses(c.bcc)
	// A draft needs nobody on it yet; only a send does.
	if len(to)+len(cc)+len(bcc) == 0 && !c.draft {
		return apierr.ErrUsageHint("at least one recipient is required", "hey forward <thread-id> --to <email>")
	}

	ctx := cmd.Context()
	topic, err := rootSDK.Topics().Get(ctx, threadID)
	if err != nil {
		return apierr.FromSDK(err)
	}
	if topic == nil || len(topic.Entries) == 0 {
		return apierr.ErrNotFound("entries for thread", args[0])
	}
	forwardSDK, err := clientForResourceAccount(ctx, topic.AccountId)
	if err != nil {
		return err
	}
	entry, err := threadReplyEntry(ctx, forwardSDK, topic)
	if err != nil {
		return err
	}
	entryID := entry.Id

	prefill, err := forwardSDK.Entries().NewForward(ctx, entryID)
	if err != nil {
		return apierr.FromSDK(err)
	}
	if prefill == nil {
		return apierr.ErrNotFound("forward draft for thread", args[0])
	}

	// HEY's prefill carries the original's files after its quoted body, as attachments
	// HEY attaches again when the message is saved. Leaving them out is the edit that
	// deleting them in HEY's composer makes.
	forwarded := prefill.Content
	if c.noAttachments {
		forwarded, _ = htmlutil.WithoutFileAttachments(forwarded)
	}
	note := c.messageHTML
	if note == "" {
		note = htmlutil.MessageFromMarkdown(c.message)
	}
	content := htmlutil.PrependHTML(forwarded, note)
	attachments := htmlutil.FileAttachmentNames(content)
	if attachments == nil {
		attachments = []string{}
	}

	// thread_id and entry_id name what was forwarded; attachments, the files that went with
	// it. An empty list is [] rather than null, as it is in hey reply --dry-run.
	reported := map[string]any{
		"thread_id":   threadID,
		"entry_id":    entryID,
		"subject":     prefill.Subject,
		"to":          nonNilAddresses(to),
		"cc":          nonNilAddresses(cc),
		"bcc":         nonNilAddresses(bcc),
		"attachments": attachments,
	}

	if c.draft {
		draftID, draftErr := forwardSDK.Messages().CreateDraft(ctx, hey.DraftContent{
			Subject: prefill.Subject, Content: content, To: to, CC: cc, BCC: bcc,
		})
		if draftErr != nil {
			return apierr.FromSDK(draftErr)
		}
		return writeDraftSaved(cmd, draftID, len(attachments), reported)
	}

	sent, err := forwardSDK.Messages().Create(ctx, prefill.Subject, content, to, cc, bcc)
	if err != nil {
		return sendFailed(err)
	}

	// id and topic_id, from HEY's answer, name the message that went out and the thread
	// it started.
	summary := sentWithAttachmentsSummary("Message forwarded", len(attachments))
	return writeMessageSent(cmd, messageSent{line: summary, summary: summary, reported: reported}, sent)
}
