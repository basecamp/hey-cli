package tui

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/terminal"
)

type mailAccountChoice struct {
	id    int64
	label string
}

type mailAccountsLoadedMsg struct {
	accounts            []mailAccountChoice
	selected            int
	loaded              bool
	selectedUnavailable bool
	err                 error
}

type mailAccountSwitchedMsg struct {
	requestID uint64
	account   mailAccountChoice
	client    *hey.Client
	err       error
}

type viewGenerationMsg struct {
	generation uint64
	msg        tea.Msg
}

func loadMailAccounts(ctx context.Context, client *hey.Client, selected string) tea.Cmd {
	return func() tea.Msg {
		accounts := []mailAccountChoice{{label: "All Accounts"}}
		if client == nil {
			return mailAccountsLoadedMsg{accounts: accounts}
		}
		identity, err := client.Identity().GetIdentity(ctx)
		if err != nil {
			return mailAccountsLoadedMsg{err: err}
		}
		if identity == nil {
			return mailAccountsLoadedMsg{err: fmt.Errorf("HEY returned no identity data")}
		}
		for _, account := range identity.Accounts {
			if !tuiAccountAccessible(account) {
				continue
			}
			label := tuiAccountEmail(identity.AllUsers, account.Id)
			if label == "" {
				label = account.Name
			}
			if label == "" {
				label = fmt.Sprintf("Account %d", account.Id)
			}
			accounts = append(accounts, mailAccountChoice{id: account.Id, label: terminal.SanitizeLine(label)})
		}

		selectedIndex := 0
		selectedUnavailable := false
		if id, err := strconv.ParseInt(selected, 10, 64); err == nil && id > 0 {
			selectedUnavailable = true
			for index, account := range accounts {
				if account.id == id {
					selectedIndex = index
					selectedUnavailable = false
					break
				}
			}
		}
		return mailAccountsLoadedMsg{
			accounts:            accounts,
			selected:            selectedIndex,
			loaded:              true,
			selectedUnavailable: selectedUnavailable,
		}
	}
}

func switchMailAccount(ctx context.Context, root *hey.Client, account mailAccountChoice, requestID uint64) tea.Cmd {
	return func() tea.Msg {
		if root == nil {
			return mailAccountSwitchedMsg{requestID: requestID, account: account, err: fmt.Errorf("mail account switching is unavailable")}
		}
		if account.id == 0 {
			return mailAccountSwitchedMsg{requestID: requestID, account: account, client: root}
		}
		client, err := root.ForAccount(ctx, account.id)
		return mailAccountSwitchedMsg{requestID: requestID, account: account, client: client, err: err}
	}
}

func tuiAccountAccessible(account generated.Account) bool {
	return account.Status == generated.AccountStatusActive ||
		(account.Status == generated.AccountStatusInactive &&
			(account.Purpose == generated.AccountPurposeWork || account.Purpose == generated.AccountPurposeDomains))
}

func tuiAccountEmail(users []generated.User, accountID int64) string {
	for _, user := range users {
		if user.AccountId == accountID {
			return user.Contact.EmailAddress
		}
	}
	return ""
}

// renderMailAccountPicker draws the picker over the section the reader opened it from,
// so choosing an account never blanks the screen they came from.
func renderMailAccountPicker(m *model, base string) string {
	labels := make([]string, len(m.mailAccounts))
	for index, account := range m.mailAccounts {
		labels[index] = account.label
	}

	var status []string
	if m.mailAccountSwitching {
		status = append(status, styleMuted.Render("Switching account…"))
	}
	if m.mailAccountErr != "" {
		status = append(status, lipgloss.NewStyle().
			Foreground(colorError).
			Render("Error: "+terminal.SanitizeLine(m.mailAccountErr)))
	}

	height := m.contentHeight()
	visible := modalContentRows(height)
	if len(status) > 0 {
		visible = max(visible-len(status)-1, 1)
	}
	body := strings.Join(modalListRows(labels, m.mailAccountCursor, modalContentWidth(m.width), visible), "\n")
	if len(status) > 0 {
		body += "\n\n" + strings.Join(status, "\n")
	}
	return overlayModal(base, modalFrame("Select mail account", body, m.width), m.width, height)
}
