package cmd

import (
	"context"
	"strings"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/htmlutil"
)

type accountNameChange struct {
	AccountID int64  `json:"account_id"`
	ContactID int64  `json:"contact_id"`
	Name      string `json:"name"`
}

type accountNameTagChange struct {
	AccountID int64  `json:"account_id"`
	ContactID int64  `json:"contact_id"`
	Enabled   bool   `json:"enabled"`
	Content   string `json:"content,omitempty"`
}

func newAccountNameCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "name <name>",
		Short: "Change your name in the selected linked account",
		Args:  usageExactOneArg(),
		Annotations: map[string]string{
			"agent_notes": "Changes the name people see on mail from the account --account selects, or the only linked account. With All Accounts selected and several linked accounts it is a usage error. HEY refuses a name change it blocks, and then changes nothing.",
		},
		Example: `  hey account name "Ada Lovelace"
  hey account name "Ada" --account 12345`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			change, err := setAccountName(cmd.Context(), rootSDK, cfg.AccountID, args[0])
			if err != nil {
				return err
			}
			return writeMutation(cmd, "Name changed to "+change.Name, change)
		},
	}
}

func setAccountName(ctx context.Context, client *hey.Client, selection, name string) (accountNameChange, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return accountNameChange{}, apierr.ErrUsage("name cannot be empty")
	}
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return accountNameChange{}, err
	}
	params := generated.ContactUserParams{ContactAttributes: &generated.ContactUserNameParams{Name: name}}
	if err := client.Contacts().UpdateUser(ctx, user.Contact.Id, params); err != nil {
		return accountNameChange{}, apierr.FromSDK(err)
	}
	return accountNameChange{AccountID: user.AccountId, ContactID: user.Contact.Id, Name: name}, nil
}

func newAccountNameTagCommand() *cobra.Command {
	var off bool
	command := &cobra.Command{
		Use:   "name-tag <text | --off>",
		Short: "Set or turn off your name tag in the selected linked account",
		Annotations: map[string]string{
			"agent_notes": "The name tag is the line HEY adds under your name on mail you send from the account --account selects, or the only linked account. The text is Markdown. --off hides the name tag and keeps its text.",
		},
		Example: `  hey account name-tag "Founder, Example Co."
  hey account name-tag --off`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var content string
			switch {
			case off && len(args) == 0:
			case !off && len(args) == 1:
				content = args[0]
			default:
				return apierr.ErrUsage("give the name tag text, or --off")
			}
			if err := requireAuth(); err != nil {
				return err
			}
			change, err := setAccountNameTag(cmd.Context(), rootSDK, cfg.AccountID, content)
			if err != nil {
				return err
			}
			summary := "Name tag turned off"
			if change.Enabled {
				summary = "Name tag set"
			}
			return writeMutation(cmd, summary, change)
		},
	}
	command.Flags().BoolVar(&off, "off", false, "Hide the name tag")
	return command
}

// setAccountNameTag shows text, as Markdown, as the name tag, or hides the name tag
// when text is empty.
func setAccountNameTag(ctx context.Context, client *hey.Client, selection, text string) (accountNameTagChange, error) {
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return accountNameTagChange{}, err
	}
	change := accountNameTagChange{AccountID: user.AccountId, ContactID: user.Contact.Id}
	if text = strings.TrimSpace(text); text != "" {
		change.Enabled = true
		change.Content = htmlutil.FromMarkdown(text)
	}
	params := generated.ContactUserParams{NameTagAttributes: &generated.NameTagParams{Enabled: &change.Enabled}}
	if change.Enabled {
		params.NameTagAttributes.Content = &change.Content
	}
	if err := client.Contacts().UpdateUser(ctx, user.Contact.Id, params); err != nil {
		return accountNameTagChange{}, apierr.FromSDK(err)
	}
	return change, nil
}
