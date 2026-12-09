package cmd

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"
	"github.com/spf13/cobra"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/terminal"
)

// configuredSenders is shared by discovery and selection: the same address
// list is offered to the caller and accepted by --from.
func configuredSenders(identity *generated.Identity, accountID int64) []generated.Sender {
	senders := []generated.Sender{}
	for _, sender := range identity.Senders {
		if sender.Id <= 0 || sender.AccountId <= 0 || strings.TrimSpace(sender.EmailAddress) == "" {
			continue
		}
		if accountID != 0 && sender.AccountId != accountID {
			continue
		}
		for _, account := range identity.Accounts {
			if account.Id == sender.AccountId && linkedAccountAccessible(account) {
				senders = append(senders, sender)
				break
			}
		}
	}
	return senders
}

func resolveSender(senders []generated.Sender, from string) (generated.Sender, error) {
	from = strings.TrimSpace(from)
	id, _ := strconv.ParseInt(from, 10, 64)
	var matches []generated.Sender
	for _, sender := range senders {
		if from != "" && ((id > 0 && sender.Id == id) || strings.EqualFold(sender.EmailAddress, from)) {
			matches = append(matches, sender)
		}
	}
	if len(matches) != 1 {
		return generated.Sender{}, apierr.ErrUsageHint("--from must identify exactly one configured sender in this account selection", "hey account senders --json")
	}
	return matches[0], nil
}

func selectedSender(ctx context.Context, from string, accountID int64) (*hey.Client, generated.Sender, error) {
	if selected, scoped := sdk.AccountID(); scoped {
		if accountID != 0 && selected != accountID {
			return nil, generated.Sender{}, apierr.ErrUsage("the message belongs to a different account than --account")
		}
		accountID = selected
	}
	sender, err := senderInAccount(ctx, from, accountID)
	if err != nil {
		return nil, generated.Sender{}, err
	}
	client, err := rootSDK.ForAccount(ctx, sender.AccountId)
	if err != nil {
		return nil, generated.Sender{}, apierr.FromSDK(err)
	}
	return client, sender, nil
}

// senderInAccount resolves only within the resource's account, independent of the
// startup account filter. Callers decide whether that filter constrains the resource.
func senderInAccount(ctx context.Context, from string, accountID int64) (generated.Sender, error) {
	identity, err := rootSDK.Identity().GetIdentity(ctx)
	if err != nil {
		return generated.Sender{}, apierr.FromSDK(err)
	}
	if identity == nil {
		return generated.Sender{}, apierr.ErrAPI(0, "HEY returned no identity data")
	}
	return resolveSender(configuredSenders(identity, accountID), from)
}

type accountSenderItem struct {
	ID        int64  `json:"id"`
	AccountID int64  `json:"account_id"`
	Email     string `json:"email"`
	Default   bool   `json:"default"`
	// Extension is a HEY for Domains extension address rather than one of the account's own.
	Extension bool `json:"extension"`
}

// accountSenderItems are the identity's sender addresses, limited to one linked account
// when accountID names one.
func accountSenderItems(identity *generated.Identity, accountID int64) []accountSenderItem {
	senders := configuredSenders(identity, accountID)
	items := make([]accountSenderItem, 0, len(senders))
	for _, sender := range senders {
		items = append(items, accountSenderItem{
			ID:        sender.Id,
			AccountID: sender.AccountId,
			Email:     sender.EmailAddress,
			Default:   sender.Default,
			Extension: sender.ContactableType == "Extenzion",
		})
	}
	return items
}

func newAccountSendersCommand() *cobra.Command {
	sendersCommand := &cobra.Command{
		Use:         "senders",
		Short:       "List configured sender addresses",
		Args:        cobra.NoArgs,
		Annotations: map[string]string{"agent_notes": "Lists sender IDs, account IDs, email addresses, account-default flags, and extension: true for a HEY for Domains extension address, false for one of the account's own. --account limits the list; use an email or sender ID with compose --from, reply --from or draft edit --from. Does not change the default."},
		Example:     "  hey account senders\n  hey account senders --account 12345 --json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			identity, err := rootSDK.Identity().GetIdentity(cmd.Context())
			if err != nil {
				return apierr.FromSDK(err)
			}
			if identity == nil {
				return apierr.ErrAPI(0, "HEY returned no identity data")
			}
			client, err := clientForAccountSelection(cmd.Context(), rootSDK, cfg.AccountID)
			if err != nil {
				return err
			}
			accountID, _ := client.AccountID()
			items := accountSenderItems(identity, accountID)
			if writer.IsStyled() {
				table := newTable(cmd.OutOrStdout())
				table.addRow([]string{"ID", "Account", "Email", "Default"})
				for _, item := range items {
					table.addRow([]string{strconv.FormatInt(item.ID, 10), strconv.FormatInt(item.AccountID, 10), terminal.SanitizeLine(item.Email), strconv.FormatBool(item.Default)})
				}
				table.print()
				return nil
			}
			return writeOK(items, output.WithSummary(fmt.Sprintf("%d sender addresses", len(items))))
		},
	}
	sendersCommand.AddCommand(newAccountSendersDefaultCommand())
	return sendersCommand
}

func newAccountSendersDefaultCommand() *cobra.Command {
	var lastUsed bool
	command := &cobra.Command{
		Use:   "default <address-or-id | --last-used>",
		Short: "Choose the address new mail goes out from",
		Annotations: map[string]string{
			"agent_notes": "Identity-wide: one default for every linked account. Takes a sender ID or address from hey account senders; --last-used sends from the address last used instead. Answers default_sender, null for --last-used.",
		},
		Example: "  hey account senders default billing@example.com\n  hey account senders default --last-used",
		RunE: func(cmd *cobra.Command, args []string) error {
			var from string
			switch {
			case lastUsed && len(args) == 0:
			case !lastUsed && len(args) == 1 && strings.TrimSpace(args[0]) != "":
				from = args[0]
			default:
				return apierr.ErrUsage("give one sender address or ID, or --last-used")
			}
			if err := requireAuth(); err != nil {
				return err
			}
			sender, err := setDefaultSender(cmd.Context(), rootSDK, from)
			if err != nil {
				return err
			}
			summary := "New mail goes out from the address last used"
			if sender != nil {
				summary = "New mail goes out from " + sender.Email
			}
			return writeMutation(cmd, summary, map[string]*defaultSender{"default_sender": sender},
				output.WithBreadcrumbs(settingsBreadcrumb))
		},
	}
	command.Flags().BoolVar(&lastUsed, "last-used", false, "Send from the address last used")
	return command
}

// setDefaultSender makes the sender from names the default, or the address last used
// when from is empty, and answers the default it set.
func setDefaultSender(ctx context.Context, client *hey.Client, from string) (*defaultSender, error) {
	if from == "" {
		if err := client.Identity().UpdateDefaultSender(ctx, nil); err != nil {
			return nil, apierr.FromSDK(err)
		}
		return nil, nil
	}
	identity, err := client.Identity().GetIdentity(ctx)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	if identity == nil {
		return nil, apierr.ErrAPI(0, "HEY returned no identity data")
	}
	sender, err := resolveSender(configuredSenders(identity, 0), from)
	if err != nil {
		return nil, apierr.ErrUsageHint(fmt.Sprintf("no single sender address or ID matches %s", from), "hey account senders --account all --json")
	}
	if err := client.Identity().UpdateDefaultSender(ctx, &sender.Id); err != nil {
		return nil, apierr.FromSDK(err)
	}
	return &defaultSender{ID: sender.Id, Email: sender.EmailAddress}, nil
}

func (c *composeCommand) composeFrom(cmd *cobra.Command, client *hey.Client, sender generated.Sender, message string, to, cc, bcc []string) error {
	ctx := cmd.Context()
	message, err := attachFilesWithClient(ctx, client, message, c.attachments)
	if err != nil {
		return err
	}
	if !c.noNameTag && sender.NameTag != "" {
		message += "<br>" + sender.NameTag
	}
	if c.draft {
		id, err := client.Messages().CreateDraft(ctx, hey.DraftContent{
			Subject: c.subject, Content: message, To: to, CC: cc, BCC: bcc, ActingSenderID: sender.Id,
		})
		if err != nil {
			return apierr.FromSDK(err)
		}
		return writeDraftSaved(cmd, id, len(c.attachments))
	}
	sent, sendErr := client.Messages().Send(ctx, hey.MessageContent{
		Subject: c.subject, Content: message, To: to, CC: cc, BCC: bcc, ActingSenderID: sender.Id,
	})
	if sendErr != nil {
		return sendFailed(sendErr)
	}
	summary := sentWithAttachmentsSummary("Message sent", len(c.attachments))
	return writeMessageSent(cmd, messageSent{line: summary, summary: summary}, sent)
}

// The account comes from the existing draft, never from the requested sender.
// Changing From changes that field only; existing signatures are authored body.
func draftSenderAccount(edit *generated.MessageEditState) (int64, error) {
	accountID := edit.Creator.AccountId
	if accountID <= 0 {
		accountID = edit.Sender.AccountId
	}
	if accountID <= 0 || (edit.Sender.AccountId > 0 && edit.Sender.AccountId != accountID) {
		return 0, apierr.ErrUsage("draft does not identify one account; sender unchanged")
	}
	return accountID, nil
}
