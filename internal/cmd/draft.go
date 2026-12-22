package cmd

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/editor"
	"github.com/basecamp/hey-cli/internal/htmlutil"
	"github.com/basecamp/hey-cli/internal/markdown"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/terminal"
)

// draftOutput is what hey draft show answers with: the draft's editable state, its body
// as Markdown the way every email body leaves this CLI.
type draftOutput struct {
	From                 string            `json:"from,omitempty"`
	ID                   int64             `json:"id"`
	Subject              string            `json:"subject,omitempty"`
	Body                 htmlutil.Markdown `json:"body"`
	BodyHTML             string            `json:"body_html"`
	BodyMarkdownLossless bool              `json:"body_markdown_lossless"`
	Attachments          []string          `json:"attachments"`
	To                   []string          `json:"to,omitempty"`
	CC                   []string          `json:"cc,omitempty"`
	BCC                  []string          `json:"bcc,omitempty"`
	IsReply              bool              `json:"is_reply,omitempty"`
	ScheduledDeliveryAt  *time.Time        `json:"scheduled_delivery_at,omitempty"`
	UpdatedAt            *time.Time        `json:"updated_at,omitempty"`
	AppURL               string            `json:"app_url,omitempty"`
}

func draftOutputFor(id int64, edit *generated.MessageEditState) draftOutput {
	out := draftOutput{
		From:                 hey.DraftSentAs(edit).EmailAddress,
		ID:                   id,
		Subject:              edit.Subject,
		Body:                 htmlutil.ToMarkdown(edit.Content),
		BodyHTML:             edit.Content,
		BodyMarkdownLossless: htmlutil.MarkdownIsLossless(edit.Content),
		Attachments:          htmlutil.FileAttachmentNames(edit.Content),
		To:                   addressEmails(edit.Addressed.Directly),
		CC:                   addressEmails(edit.Addressed.Copied),
		BCC:                  addressEmails(edit.Addressed.Blindcopied),
		IsReply:              edit.IsReply,
		AppURL:               draftAppURL(id),
	}
	if out.Attachments == nil {
		out.Attachments = []string{}
	}
	if !edit.ScheduledDeliveryAt.IsZero() {
		at := edit.ScheduledDeliveryAt
		out.ScheduledDeliveryAt = &at
	}
	if !edit.UpdatedAt.IsZero() {
		at := edit.UpdatedAt
		out.UpdatedAt = &at
	}
	return out
}

func addressEmails(contacts []generated.Contact) []string {
	var emails []string
	for _, contact := range contacts {
		if contact.EmailAddress != "" {
			emails = append(emails, contact.EmailAddress)
		}
	}
	return emails
}

func parseDraftID(arg string) (int64, error) {
	id, err := strconv.ParseInt(arg, 10, 64)
	if err != nil || id <= 0 {
		return 0, apierr.ErrUsage(fmt.Sprintf("invalid draft ID: %s", arg))
	}
	return id, nil
}

// preservableSchedule refuses an edit that could not keep the draft's scheduled
// delivery where it is. HEY's API expresses a schedule as a whole UTC hour, so an
// instant between hours — set from a HEY app on a fractional-offset clock like
// India's or Adelaide's — would be silently moved by the resend. Refusing is the
// honest answer until the API can name an exact instant.
func preservableSchedule(edit *generated.MessageEditState) error {
	at := edit.ScheduledDeliveryAt.UTC()
	if at.IsZero() || (at.Minute() == 0 && at.Second() == 0) {
		return nil
	}
	return apierr.ErrUsage(fmt.Sprintf(
		"this draft is scheduled for %s, between the whole hours HEY's API can express — editing here would move its delivery; adjust it in a HEY app first",
		at.Format(time.RFC3339)))
}

// --- show ---

type draftShowCommand struct {
	cmd *cobra.Command
}

func newDraftShowCommand() *draftShowCommand {
	showCommand := &draftShowCommand{}
	showCommand.cmd = &cobra.Command{
		Use:   "show <draft-id>",
		Short: "Read a draft back",
		Long:  "Read a draft back. JSON output includes body_html, body_markdown_lossless, and attachments.",
		Annotations: map[string]string{
			"agent_notes": "Draft IDs come from `hey draft list` or from saving with `hey compose --draft`. The body is Markdown; body_html is the original HTML, body_markdown_lossless says whether Markdown can carry it, and attachments lists file names. The answer includes from, the sender the draft goes out as, app_url, the draft's page in HEY, and, for a draft scheduled in a HEY app, scheduled_delivery_at in UTC like every HEY timestamp (the styled view shows it in local time).",
		},
		Example: `  hey draft show 12345
  hey draft show 12345 --json`,
		RunE: showCommand.run,
		Args: usageExactOneArg(),
	}
	return showCommand
}

func (c *draftShowCommand) run(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}
	draftID, err := parseDraftID(args[0])
	if err != nil {
		return err
	}

	edit, err := sdk.Messages().GetEdit(cmd.Context(), draftID)
	if err != nil {
		return apierr.FromSDK(err)
	}
	if edit == nil {
		return apierr.ErrNotFound("draft", args[0])
	}
	out := draftOutputFor(draftID, edit)

	if writer.IsStyled() {
		w := cmd.OutOrStdout()
		fmt.Fprintf(w, "Draft %d: %s\n", out.ID, terminal.SanitizeLine(out.Subject))
		if out.From != "" {
			fmt.Fprintf(w, "From: %s\n", terminal.SanitizeLine(out.From))
		}
		for _, kind := range []struct {
			label  string
			emails []string
		}{{"To", out.To}, {"CC", out.CC}, {"BCC", out.BCC}} {
			if len(kind.emails) > 0 {
				fmt.Fprintf(w, "%s: %s\n", kind.label, terminal.SanitizeLine(strings.Join(kind.emails, ", ")))
			}
		}
		if out.ScheduledDeliveryAt != nil {
			fmt.Fprintf(w, "Scheduled: %s\n", out.ScheduledDeliveryAt.Local().Format("2006-01-02 15:04"))
		}
		if len(out.Attachments) > 0 {
			names := make([]string, len(out.Attachments))
			for i, name := range out.Attachments {
				name = terminal.SanitizeLine(name)
				if name == "" {
					name = "(unnamed)"
				}
				names[i] = name
			}
			fmt.Fprintf(w, "Attachments: %s\n", strings.Join(names, ", "))
		}
		if out.AppURL != "" {
			fmt.Fprintf(w, "In HEY: %s\n", terminal.SanitizeLine(out.AppURL))
		}
		fmt.Fprintln(w)
		fmt.Fprintln(w, markdown.Render(out.Body, stdoutWidth()))
		return nil
	}
	return writeOK(out,
		output.WithSummary(fmt.Sprintf("Draft %d", out.ID)),
		output.WithBreadcrumbs(
			output.Breadcrumb{Action: "edit", Command: fmt.Sprintf("hey draft edit %d", out.ID), Description: "Change the draft"},
			output.Breadcrumb{Action: "send", Command: fmt.Sprintf("hey draft send %d", out.ID), Description: "Deliver it"},
		),
	)
}

// --- edit ---

type draftEditCommand struct {
	cmd         *cobra.Command
	from        string
	subject     string
	to          string
	cc          string
	bcc         string
	message     string
	messageHTML string
}

func newDraftEditCommand() *draftEditCommand {
	editCommand := &draftEditCommand{}
	editCommand.cmd = &cobra.Command{
		Use:   "edit <draft-id>",
		Short: "Change a draft",
		Long: `Change a draft.

With no field flags, edit the body in $EDITOR as Markdown. If Markdown would lose
part of the body, read body_html with draft show and change it with --message-html.

A --to, --cc or --bcc address HEY would drop without saying so — one with no domain,
or a top-level domain HEY does not know — is refused before anything is sent.`,
		Annotations: map[string]string{
			"agent_notes": "--from chooses a configured sender email or ID within this draft account. It preserves the body verbatim, including existing signatures; use a body flag to replace those. Each flag replaces its field and an omitted flag keeps what the draft has — --to/--cc/--bcc replace that whole recipient kind (an explicit empty value clears it). With no field flags the body opens in $EDITOR as Markdown, unless Markdown would lose part of it; read body_html with draft show and change it with --message-html instead. A scheduled delivery is preserved. A draft scheduled between whole UTC hours, which HEY's API cannot express, is refused as a usage error (exit 1) rather than moved — adjust it in a HEY app first. --from saves no default sender. It answers the draft's id and app_url, its page in HEY.",
		},
		Example: `  hey draft edit 12345 --subject "Quarterly planning (v2)"
  hey draft edit 12345 --to maria@example.com --cc finance@example.com
  hey draft edit 12345 -m "Rewritten agenda: budget first, hiring second."
  hey draft edit 12345    # open the body in $EDITOR`,
		RunE: editCommand.run,
		Args: recipientsChecked(usageExactOneArg()),
	}
	editCommand.cmd.Flags().StringVar(&editCommand.from, "from", "", "Replace the sender with a configured email or ID in this draft account")
	editCommand.cmd.Flags().StringVar(&editCommand.subject, "subject", "", "Replace the subject")
	editCommand.cmd.Flags().StringVar(&editCommand.to, "to", "", "Replace the To recipients (comma separated; empty clears)")
	editCommand.cmd.Flags().StringVar(&editCommand.cc, "cc", "", "Replace the CC recipients (comma separated; empty clears)")
	editCommand.cmd.Flags().StringVar(&editCommand.bcc, "bcc", "", "Replace the BCC recipients (comma separated; empty clears)")
	editCommand.cmd.Flags().StringVarP(&editCommand.message, "message", "m", "", "Replace the body with this Markdown")
	editCommand.cmd.Flags().StringVar(&editCommand.messageHTML, "message-html", "", "Replace the body with raw HTML instead of Markdown")
	editCommand.cmd.MarkFlagsMutuallyExclusive("message", "message-html")
	return editCommand
}

func (c *draftEditCommand) run(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}
	draftID, err := parseDraftID(args[0])
	if err != nil {
		return err
	}
	ctx := cmd.Context()

	edit, err := sdk.Messages().GetEdit(ctx, draftID)
	if err != nil {
		return apierr.FromSDK(err)
	}
	if edit == nil {
		return apierr.ErrNotFound("draft", args[0])
	}
	if scheduleErr := preservableSchedule(edit); scheduleErr != nil {
		return scheduleErr
	}
	content := hey.DraftContentFromEdit(edit)

	flags := cmd.Flags()
	fieldFlagged := flags.Changed("from")
	editClient := sdk
	if flags.Changed("from") {
		if edit.Id != draftID {
			return apierr.ErrNotFound("draft", args[0])
		}
		accountID, accountErr := draftSenderAccount(edit)
		if accountErr != nil {
			return accountErr
		}
		client, sender, senderErr := selectedSender(ctx, c.from, accountID)
		if senderErr != nil {
			return senderErr
		}
		editClient = client
		content.ActingSenderID = sender.Id
	}
	if flags.Changed("subject") {
		content.Subject = c.subject
		fieldFlagged = true
	}
	if flags.Changed("to") {
		content.To = parseAddresses(c.to)
		fieldFlagged = true
	}
	if flags.Changed("cc") {
		content.CC = parseAddresses(c.cc)
		fieldFlagged = true
	}
	if flags.Changed("bcc") {
		content.BCC = parseAddresses(c.bcc)
		fieldFlagged = true
	}
	switch {
	case flags.Changed("message-html"):
		content.Content = c.messageHTML
	case flags.Changed("message"):
		content.Content = htmlutil.FromMarkdown(c.message)
	case !fieldFlagged:
		body, editorErr := draftBodyFromEditor(draftID, edit.Content, editor.Open)
		if editorErr != nil {
			return editorErr
		}
		content.Content = htmlutil.FromMarkdown(body)
	}

	if err := editClient.Messages().UpdateDraft(ctx, draftID, content); err != nil {
		return apierr.FromSDK(err)
	}
	data := map[string]any{"id": draftID}
	line := fmt.Sprintf("Draft %d updated.", draftID)
	if link := draftAppURL(draftID); link != "" {
		data["app_url"] = link
		line = fmt.Sprintf("Draft %d updated: %s", draftID, link)
	}
	return writeMutationLine(cmd, line, "Draft updated", data)
}

func draftBodyFromEditor(draftID int64, existing string, open func(string) (string, error)) (string, error) {
	if !htmlutil.MarkdownIsLossless(existing) {
		return "", apierr.ErrUsageHint(
			fmt.Sprintf("draft %d holds an attachment or other markup Markdown cannot carry, so editing it as Markdown would drop it", draftID),
			fmt.Sprintf("Change its HTML instead: read it with `hey draft show %d --jq '.data.body_html'` and write it back with `hey draft edit %d --message-html '<the changed HTML>'`", draftID, draftID),
		)
	}
	body, err := open(htmlutil.ToMarkdown(existing).String())
	if err != nil {
		return "", apierr.ErrAPI(0, fmt.Sprintf("could not open editor: %v", err))
	}
	if strings.TrimSpace(body) == "" {
		return "", apierr.ErrUsage("empty body, aborting — delete the draft with `hey draft delete` instead")
	}
	return body, nil
}

// draftAppURL is where a person opens draft id in HEY, or "" when there is no
// server to name. HEY's answer to a draft save names the draft's resource
// (Location: <origin>/messages/<id>), which in a browser opens its thread, and
// the SDK keeps only the id from it. The page that opens the draft is
// /messages/<id>/edit, haystack's edit_message_url, which HEY's Drafts listing
// serves as edit_url. It's named on the server the CLI talks to, the origin
// HEY's Location carries.
func draftAppURL(id int64) string {
	if cfg == nil || id <= 0 {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return ""
	}
	return fmt.Sprintf("%s://%s/messages/%d/edit", u.Scheme, u.Host, id)
}

// --- send ---

type draftSendCommand struct {
	cmd *cobra.Command
}

func newDraftSendCommand() *draftSendCommand {
	sendCommand := &draftSendCommand{}
	sendCommand.cmd = &cobra.Command{
		Use:   "send <draft-id>",
		Short: "Deliver a draft",
		Long: `Deliver a draft through HEY's undo window.

The answer carries the delivered message's id and the topic_id of its thread, with its
subject and delayed (true while Undo Send holds it back). The id is the draft's own unless
HEY breaks the draft out into a thread of its own, and the styled line then names the new
message too. An answer from HEY that names no entry leaves the draft's id as the id, beside
whatever HEY did serve, such as delayed.

While Undo Send holds a message back (delayed), HEY leaves it out of its thread:
hey thread read shows the thread without it, and a thread it started answers not_found,
until the message goes out. Read the thread again then.

If HEY refuses the send — usually because the account has reached its sending limit —
the draft stays a draft and the command fails with not_delivered (exit 7). The retry is
hey draft send on that same draft once the limit allows; composing the message again
would make a second draft.`,
		Annotations: map[string]string{
			"agent_notes": "Sends the draft as it stands — recipients are required, added with `hey draft edit --to`. Delivery goes through HEY's undo window. The answer carries the delivered message's id and its thread's topic_id, with subject and delayed; when HEY's answer names no entry, the id stays the draft's and only the fields HEY served are added. While delayed is true, HEY leaves the message out of its thread, so hey thread read shows the thread without it (a thread it started reads as not found) until Undo Send releases it. Scheduling a delivery is done in a HEY app for now; the CLI has no flag for it, and HEY's API schedules only to a whole hour. A send HEY refuses — usually the account's sending limit — is kept as a draft and fails with not_delivered (exit 7), naming the draft in meta.draft_id; send it later with hey draft send <draft_id> on that same draft once the limit allows — that is the retry, and composing the message again makes a second draft.",
		},
		Example: `  hey draft send 12345`,
		RunE:    sendCommand.run,
		Args:    usageExactOneArg(),
	}
	return sendCommand
}

func (c *draftSendCommand) run(cmd *cobra.Command, args []string) error {
	if appEndpoint() {
		return c.runApp(cmd, args)
	}
	if err := requireAuth(); err != nil {
		return err
	}
	draftID, err := parseDraftID(args[0])
	if err != nil {
		return err
	}
	ctx := cmd.Context()

	edit, err := sdk.Messages().GetEdit(ctx, draftID)
	if err != nil {
		return apierr.FromSDK(err)
	}
	if edit == nil {
		return apierr.ErrNotFound("draft", args[0])
	}
	content := hey.DraftContentFromEdit(edit)
	if len(content.To)+len(content.CC)+len(content.BCC) == 0 {
		return apierr.ErrUsageHint("the draft has no recipients", fmt.Sprintf("hey draft edit %d --to <email>", draftID))
	}

	content.Schedule = nil
	sent, err := sdk.Messages().SendDraft(ctx, draftID, content)
	if err != nil {
		return sendFailed(err)
	}
	return writeMessageSent(cmd, messageSent{
		line:     fmt.Sprintf("Draft %d sent", draftID),
		summary:  "Draft sent",
		lineID:   draftID,
		reported: map[string]any{"id": draftID},
	}, sent)
}

// --- delete ---

type draftDeleteCommand struct {
	cmd *cobra.Command
}

func newDraftDeleteCommand() *draftDeleteCommand {
	deleteCommand := &draftDeleteCommand{}
	deleteCommand.cmd = &cobra.Command{
		Use:   "delete <draft-id>...",
		Short: "Trash drafts",
		Annotations: map[string]string{
			"agent_notes": "Takes draft IDs from `hey draft list`. Trashes the draft; there is no undo here. Trashing a draft scheduled in a HEY app stops its delivery for as long as it stays in Trash.",
		},
		Example: `  hey draft delete 12345
  hey draft delete 12345 67890`,
		RunE: deleteCommand.run,
		Args: usageMinOneArg(),
	}
	return deleteCommand
}

func (c *draftDeleteCommand) run(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}
	ids := make([]int64, 0, len(args))
	for _, arg := range args {
		id, err := parseDraftID(arg)
		if err != nil {
			return err
		}
		ids = append(ids, id)
	}

	for _, id := range ids {
		if err := sdk.Entries().DeleteDraft(cmd.Context(), id); err != nil {
			return apierr.FromSDK(err)
		}
	}
	return writeMutation(cmd, fmt.Sprintf("%d %s deleted", len(ids), draftNoun(len(ids))), nil)
}

func draftNoun(count int) string {
	if count == 1 {
		return "draft"
	}
	return "drafts"
}
