package cmd

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/htmlutil"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/terminal"
)

// autoresponderChange is what one turned on or off: the fields the change set, and
// whose autoresponder it is.
type autoresponderChange struct {
	UserID    int64  `json:"user_id"`
	AccountID int64  `json:"account_id"`
	Active    bool   `json:"active"`
	Audience  string `json:"audience,omitempty"`
	Content   string `json:"content,omitempty"`
}

type accountAutoresponderCommand struct {
	cmd      *cobra.Command
	message  string
	audience string
}

func newAccountAutoresponderCommand() *cobra.Command {
	autoresponderCommand := &accountAutoresponderCommand{}
	autoresponderCommand.cmd = &cobra.Command{
		Use:   "autoresponder [show|on|off]",
		Short: "Show, turn on or turn off the selected account's autoresponder",
		Long:  "While the autoresponder is on, HEY answers incoming mail to the selected linked account with its message.",
		Args:  cobra.MaximumNArgs(1),
		Annotations: map[string]string{
			"agent_notes": "Acts on the account --account selects, or the only linked account. show (the default) answers HEY's autoresponder with its content as HTML. on and off take --message (Markdown) and --audience (screened_only or screened_and_new_contacts); a field not given stays as it is. hey account autoresponders lists every linked account's.",
		},
		Example: `  hey account autoresponder
  hey account autoresponder on --message "Away until Monday."
  hey account autoresponder on --audience screened_only
  hey account autoresponder off`,
		RunE: autoresponderCommand.run,
	}
	autoresponderCommand.cmd.Flags().StringVar(&autoresponderCommand.message, "message", "", "The reply, as Markdown")
	autoresponderCommand.cmd.Flags().StringVar(&autoresponderCommand.audience, "audience", "", "Who it answers: screened_only or screened_and_new_contacts")
	return autoresponderCommand.cmd
}

func (c *accountAutoresponderCommand) run(cmd *cobra.Command, args []string) error {
	action := "show"
	if len(args) == 1 {
		action = args[0]
	}
	if action != "show" && action != "on" && action != "off" {
		return apierr.ErrUsage(fmt.Sprintf("the autoresponder takes show, on or off, not %s", strconv.Quote(action)))
	}
	if action == "show" && (c.message != "" || c.audience != "") {
		return apierr.ErrUsage("--message and --audience go with on or off")
	}
	if cmd.Flags().Changed("message") && strings.TrimSpace(c.message) == "" {
		return apierr.ErrUsage("--message is empty; leave it out to keep the current one")
	}
	if err := requireAuth(); err != nil {
		return err
	}

	if action == "show" {
		responder, err := readAutoresponder(cmd.Context(), rootSDK, cfg.AccountID)
		if err != nil {
			return err
		}
		if writer.IsStyled() {
			writeAutoresponder(cmd.OutOrStdout(), responder)
			return nil
		}
		return writeOK(responder, output.WithSummary("Autoresponder "+switchWord(responder.Active)))
	}

	change, err := setAutoresponder(cmd.Context(), rootSDK, cfg.AccountID, action == "on", c.message, false, c.audience)
	if err != nil {
		return err
	}
	return writeMutation(cmd, "Autoresponder turned "+switchWord(change.Active), change)
}

func readAutoresponder(ctx context.Context, client *hey.Client, selection string) (*generated.AutoResponder, error) {
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return nil, err
	}
	responder, err := client.Identity().GetAutoResponder(ctx, user.Id)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	if responder == nil {
		return nil, apierr.ErrAPI(0, "HEY returned no autoresponder")
	}
	return responder, nil
}

func writeAutoresponder(out io.Writer, responder *generated.AutoResponder) {
	table := newTable(out)
	table.addRow([]string{"Autoresponder", switchWord(responder.Active)})
	table.addRow([]string{"Answers mail to", responder.EmailAddress})
	table.addRow([]string{"Audience", string(responder.Audience)})
	table.print()
	if message := strings.TrimSpace(htmlutil.ToText(responder.Content)); message != "" {
		fmt.Fprintf(out, "\n%s\n", terminal.Sanitize(message))
	}
}

// setAutoresponder turns the autoresponder on or off, with the message (Markdown) and
// audience when they are given.
// setAutoresponder turns the autoresponder on or off, with the message as Markdown, or as
// HTML when messageIsHTML.
func setAutoresponder(ctx context.Context, client *hey.Client, selection string, active bool, message string, messageIsHTML bool, audience string) (autoresponderChange, error) {
	if audience != "" && !generated.AutoResponderAudience(audience).Valid() {
		return autoresponderChange{}, apierr.ErrUsage(fmt.Sprintf("audience must be %s or %s", generated.AutoResponderAudienceScreenedOnly, generated.AutoResponderAudienceScreenedAndNewContacts))
	}
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return autoresponderChange{}, err
	}

	change := autoresponderChange{UserID: user.Id, AccountID: user.AccountId, Active: active, Audience: audience}
	params := generated.AutoResponderParams{Active: &change.Active, Audience: audience}
	if message = strings.TrimSpace(message); message != "" {
		change.Content = message
		if !messageIsHTML {
			change.Content = htmlutil.FromMarkdown(message)
		}
		params.Content = &change.Content
	}
	if err := client.Identity().UpdateAutoResponder(ctx, user.Id, params); err != nil {
		return autoresponderChange{}, apierr.FromSDK(err)
	}
	return change, nil
}

type accountAutorespondersCommand struct {
	cmd *cobra.Command
	pagedList
}

func newAccountAutorespondersCommand() *cobra.Command {
	autorespondersCommand := &accountAutorespondersCommand{}
	autorespondersCommand.cmd = &cobra.Command{
		Use:   "autoresponders",
		Short: "List the autoresponder of every linked account",
		Args:  cobra.NoArgs,
		Annotations: map[string]string{
			"agent_notes": "Every linked account's, whatever --account selects. Change one with hey account autoresponder on|off --account <account_id>. --page continues from the next_page cursor of an earlier listing.",
		},
		Example: "  hey account autoresponders\n  hey account autoresponders --all --json",
		RunE:    autorespondersCommand.run,
	}
	autorespondersCommand.addFlags(autorespondersCommand.cmd)
	return autorespondersCommand.cmd
}

func (c *accountAutorespondersCommand) run(cmd *cobra.Command, _ []string) error {
	if err := requireAuth(); err != nil {
		return err
	}
	collected, err := readPagedList(cmd.Context(), c.pagedList, autorespondersReader(rootSDK))
	if err != nil {
		return err
	}
	return writePagedList(cmd, collected, fmt.Sprintf("%d autoresponders", len(collected.Items)),
		func(out io.Writer, responders []generated.AutoResponder) {
			table := newTable(out)
			table.addRow([]string{"Account", "Email", "Active", "Audience"})
			for _, responder := range responders {
				table.addRow([]string{strconv.FormatInt(responder.AccountId, 10), responder.EmailAddress, switchWord(responder.Active), string(responder.Audience)})
			}
			table.print()
		}, output.WithIDField("account_id"))
}

func autorespondersReader(client *hey.Client) pageReader[generated.AutoResponder] {
	return func(ctx context.Context, cursor string) (pageResult[generated.AutoResponder], error) {
		page, err := client.Identity().ListAutoResponders(ctx, cursor)
		if err != nil {
			return pageResult[generated.AutoResponder]{}, apierr.FromSDK(err)
		}
		return pageResult[generated.AutoResponder]{Items: page.AutoResponders, Cursor: page.NextPage}, nil
	}
}
