package cmd

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/terminal"
)

type accountsCommand struct {
	cmd *cobra.Command
}

type accountListItem struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Email   string `json:"email,omitempty"`
	Purpose string `json:"purpose,omitempty"`
	Status  string `json:"status,omitempty"`
	Active  bool   `json:"active"`
	// User is the identity's user in the account, as its contact there: who the account
	// presents you as.
	User *accountUser `json:"user,omitempty"`
}

func newAccountsCommand() *accountsCommand {
	accountsCommand := &accountsCommand{}
	accountsCommand.cmd = &cobra.Command{
		Use:   "account",
		Short: "List and select linked mail accounts",
		Long:  "List the mail accounts linked to the current HEY identity or choose the default mail filter.",
		Annotations: map[string]string{
			"agent_notes": "Linked accounts share the current login. Use list to discover IDs and use <id|all> to persist the default mail filter; --account overrides it for one invocation.",
		},
	}
	accountsCommand.cmd.AddCommand(newAccountsListCommand())
	accountsCommand.cmd.AddCommand(newAccountSendersCommand())
	accountsCommand.cmd.AddCommand(newAccountsUseCommand())
	accountsCommand.cmd.AddCommand(newAccountSettingsCommand())
	accountsCommand.cmd.AddCommand(newAccountTimeZoneCommand())
	accountsCommand.cmd.AddCommand(newAccountTimeFormatCommand())
	accountsCommand.cmd.AddCommand(newAccountWeekStartCommand())
	accountsCommand.cmd.AddCommand(newAccountUndoSendCommand())
	accountsCommand.cmd.AddCommand(newAccountProfileCommand())
	accountsCommand.cmd.AddCommand(newAccountNameCommand())
	accountsCommand.cmd.AddCommand(newAccountAvatarCommand())
	accountsCommand.cmd.AddCommand(newAccountNameTagCommand())
	accountsCommand.cmd.AddCommand(newAccountAutoresponderCommand())
	accountsCommand.cmd.AddCommand(newAccountAutorespondersCommand())
	return accountsCommand
}

func newAccountsListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List linked mail accounts",
		Args:  cobra.NoArgs,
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

			accounts := linkedAccountList(identity, cfg.AccountID)
			notice := unavailableAccountNotice(accounts, cfg.AccountID)
			if writer.IsStyled() {
				table := newTable(cmd.OutOrStdout())
				table.addRow([]string{"ID", "Email", "Name", "Purpose", "Status", "Active"})
				for _, account := range accounts {
					active := ""
					if account.Active {
						active = "yes"
					}
					table.addRow([]string{
						account.ID,
						terminal.SanitizeLine(account.Email),
						terminal.SanitizeLine(account.Name),
						terminal.SanitizeLine(account.Purpose),
						terminal.SanitizeLine(account.Status),
						active,
					})
				}
				table.print()
				if notice != "" {
					fmt.Fprintln(cmd.OutOrStdout(), notice)
				}
				return nil
			}
			return writeOK(accounts,
				output.WithSummary(fmt.Sprintf("%d mail account filters", len(accounts))),
				output.WithNotice(notice),
			)
		},
	}
}

func newAccountsUseCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "use <id|all>",
		Short:   "Set the default linked mail account",
		Example: "  hey account use 12345\n  hey account use all",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			overrideSource := cfg.SourceOf("account_id")
			if err := cfg.SetFromFlag("account_id", args[0]); err != nil {
				return err
			}
			if cfg.AccountID != config.AllAccounts {
				if err := requireAuth(); err != nil {
					return err
				}
				id, _ := strconv.ParseInt(cfg.AccountID, 10, 64)
				if _, err := rootSDK.ForAccount(cmd.Context(), id); err != nil {
					return apierr.FromSDK(err)
				}
			}
			if err := cfg.SaveAccountID(cfg.AccountID); err != nil {
				return err
			}

			label := cfg.AccountID
			if label == config.AllAccounts {
				label = "All Accounts"
			}
			notice := accountOverrideNotice(overrideSource)
			if writer.IsStyled() {
				fmt.Fprintf(cmd.OutOrStdout(), "Default mail account: %s\n", label)
				if notice != "" {
					fmt.Fprintln(cmd.OutOrStdout(), notice)
				}
				return nil
			}
			return writeOK(map[string]string{"account_id": cfg.AccountID},
				output.WithSummary(fmt.Sprintf("Default mail account: %s", label)),
				output.WithNotice(notice),
			)
		},
	}
}

func unavailableAccountNotice(accounts []accountListItem, selected string) string {
	if selected == config.AllAccounts {
		return ""
	}
	for _, account := range accounts {
		if account.Active {
			return ""
		}
	}
	return fmt.Sprintf("Configured account %s is unavailable; run `hey account use all` or select an available ID.", selected)
}

func accountOverrideNotice(source config.Source) string {
	if cfg != nil && cfg.ActiveProfile != "" {
		// Saved on the profile, which outranks a repository's account_id.
		saved := fmt.Sprintf("Saved profile %q's default", cfg.ActiveProfile)
		switch source {
		case config.SourceEnv:
			return saved + "; HEY_ACCOUNT_ID remains higher precedence."
		case config.SourceFlag:
			return saved + "; --account controls only this invocation."
		default:
			// A repository entry may still hold the account, below.
		}
		if local := cfg.LocalConfig(); local != nil && local.Trusted {
			// An entry refines the profile only on its own server, as the loader merges it.
			entry, _ := local.Profiles[cfg.ActiveProfile].(map[string]any)
			baseURL, _ := entry["base_url"].(string)
			entryOrigin, entryErr := config.Origin(baseURL)
			profileOrigin, profileErr := config.Origin(cfg.Profiles[cfg.ActiveProfile].BaseURL)
			sameServer := baseURL != "" && entryErr == nil && profileErr == nil && entryOrigin == profileOrigin
			if account, ok := entry["account_id"]; sameServer && ok && account != nil && account != "" {
				return saved + "; its entry in " + terminal.SanitizeLine(local.Path) + " remains higher precedence."
			}
		}
		return ""
	}
	switch source {
	case config.SourceLocal:
		return "Saved the global default; local .hey/config.json remains higher precedence."
	case config.SourceEnv:
		return "Saved the global default; HEY_ACCOUNT_ID remains higher precedence."
	case config.SourceFlag:
		return "Saved the global default; --account controls only this invocation."
	default:
		return ""
	}
}

func linkedAccountList(identity *generated.Identity, selected string) []accountListItem {
	accounts := []accountListItem{{
		ID:     config.AllAccounts,
		Name:   "All Accounts",
		Active: selected == config.AllAccounts,
	}}
	for _, account := range identity.Accounts {
		if !linkedAccountAccessible(account) {
			continue
		}
		id := strconv.FormatInt(account.Id, 10)
		accounts = append(accounts, accountListItem{
			ID:      id,
			Name:    account.Name,
			Email:   linkedAccountEmail(identity.AllUsers, account.Id),
			Purpose: string(account.Purpose),
			Status:  string(account.Status),
			Active:  selected == id,
			User:    linkedAccountUser(identity.AllUsers, account.Id),
		})
	}
	return accounts
}

type accountUser struct {
	ID        int64  `json:"id"`
	ContactID int64  `json:"contact_id"`
	Name      string `json:"name"`
	Email     string `json:"email_address"`
	AvatarURL string `json:"avatar_url,omitempty"`
}

func linkedAccountUser(users []generated.User, accountID int64) *accountUser {
	for _, user := range users {
		if user.AccountId == accountID {
			return &accountUser{
				ID:        user.Id,
				ContactID: user.Contact.Id,
				Name:      user.Contact.Name,
				Email:     user.Contact.EmailAddress,
				AvatarURL: user.Contact.AvatarUrl,
			}
		}
	}
	return nil
}

func linkedAccountAccessible(account generated.Account) bool {
	return account.Status == generated.AccountStatusActive ||
		(account.Status == generated.AccountStatusInactive &&
			(account.Purpose == generated.AccountPurposeWork || account.Purpose == generated.AccountPurposeDomains))
}

func linkedAccountEmail(users []generated.User, accountID int64) string {
	for _, user := range users {
		if user.AccountId == accountID {
			return user.Contact.EmailAddress
		}
	}
	return ""
}

// selectedAccountUser is the identity's user in the linked account a selection names
// (--account, HEY_ACCOUNT_ID or the saved default), or in the only linked account there
// is when the selection is All Accounts. Its contact is the user's own in that account.
func selectedAccountUser(ctx context.Context, client *hey.Client, selection string) (generated.User, error) {
	identity, err := client.Identity().GetIdentity(ctx)
	if err != nil {
		return generated.User{}, apierr.FromSDK(err)
	}
	if identity == nil {
		return generated.User{}, apierr.ErrAPI(0, "HEY returned no identity data")
	}
	accountID, err := selectedAccountID(identity, selection)
	if err != nil {
		return generated.User{}, err
	}
	for _, user := range identity.AllUsers {
		if user.AccountId == accountID {
			return user, nil
		}
	}
	return generated.User{}, apierr.ErrAPI(0, fmt.Sprintf("HEY returned no user for account %d", accountID))
}

func selectedAccountID(identity *generated.Identity, selection string) (int64, error) {
	var accessible []int64
	for _, account := range identity.Accounts {
		if linkedAccountAccessible(account) {
			accessible = append(accessible, account.Id)
		}
	}

	if selection == "" || selection == config.AllAccounts {
		switch len(accessible) {
		case 0:
			return 0, apierr.ErrAPI(0, "HEY returned no available linked mail account")
		case 1:
			return accessible[0], nil
		default:
			return 0, apierr.ErrUsageHint("this belongs to one linked mail account", "select one with --account <id> or `hey account use <id>`")
		}
	}

	id, err := strconv.ParseInt(selection, 10, 64)
	if err != nil || id <= 0 {
		return 0, apierr.ErrUsage(fmt.Sprintf("invalid account selection: %s", selection))
	}
	if !slices.Contains(accessible, id) {
		return 0, apierr.ErrNotFoundHint("linked mail account", selection, "hey account list")
	}
	return id, nil
}
