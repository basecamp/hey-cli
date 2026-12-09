package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/output"
)

// notification is something that notifies the identity: the Imbox, first and only on
// the first page, then each thread, contact, domain and collection with its bell on.
type notification struct {
	NotifiableSGID string `json:"notifiable_sgid"`
	Kind           string `json:"kind"`
	Name           string `json:"name"`
	AccountID      int64  `json:"account_id,omitempty"`
	Notifying      bool   `json:"notifying"`
}

type notificationChange struct {
	NotifiableSGID string `json:"notifiable_sgid"`
	Notifying      bool   `json:"notifying"`
}

const notificationsAgentNotes = "Lists what sends you push notifications: the Imbox, on or off, on the first page, then every thread, contact, domain and collection with its bell on. " +
	"Turn one off or back on with hey notifications off|on <notifiable_sgid>, and the Imbox with hey notifications imbox on|off. " +
	"Only a bell this list gave the notifiable_sgid of can be turned back on: no thread or contact read carries it, so a bell never turned on is turned on in HEY. " +
	"--page continues from the next_page cursor of an earlier listing."

func newNotificationsCommand() *cobra.Command {
	notificationsCommand := newNotificationsListCommand("notifications", "Manage push notifications")
	notificationsCommand.AddCommand(newNotificationsListCommand("list", "List what sends you push notifications"))
	notificationsCommand.AddCommand(newNotificationsOnCommand())
	notificationsCommand.AddCommand(newNotificationsOffCommand())
	notificationsCommand.AddCommand(newNotificationsImboxCommand())
	return notificationsCommand
}

func newNotificationsListCommand(use, short string) *cobra.Command {
	var list pagedList
	command := &cobra.Command{
		Use:         use,
		Short:       short,
		Args:        cobra.NoArgs,
		Annotations: map[string]string{"agent_notes": notificationsAgentNotes},
		Example:     "  hey notifications\n  hey notifications list --all --json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			collected, err := readPagedList(cmd.Context(), list, notificationsReader(rootSDK))
			if err != nil {
				return err
			}
			return writePagedList(cmd, collected, fmt.Sprintf("%d notifications", len(collected.Items)),
				func(out io.Writer, notifications []notification) {
					table := newTable(out)
					table.addRow([]string{"Kind", "Name", "Notifying", "Notifiable SGID"})
					for _, n := range notifications {
						table.addRow([]string{n.Kind, n.Name, switchWord(n.Notifying), n.NotifiableSGID})
					}
					table.print()
				},
				output.WithIDField("notifiable_sgid"),
				output.WithBreadcrumbs(output.Breadcrumb{Action: "off", Command: "hey notifications off <notifiable_sgid>", Description: "Stop notifications from one"}))
		},
	}
	list.addFlags(command)
	return command
}

func notificationsReader(client *hey.Client) pageReader[notification] {
	return func(ctx context.Context, cursor string) (pageResult[notification], error) {
		page, err := client.Identity().ListNotificationBells(ctx, cursor)
		if err != nil {
			return pageResult[notification]{}, apierr.FromSDK(err)
		}
		var notifications []notification
		if cursor == "" {
			notifications = append(notifications, notification{
				NotifiableSGID: page.Imbox.NotifiableSgid, Kind: "imbox", Name: "Imbox", Notifying: page.Imbox.Notifying,
			})
		}
		for _, bell := range page.NotificationBells {
			notifications = append(notifications, notification{
				NotifiableSGID: bell.NotifiableSgid, Kind: bell.Kind, Name: bell.Name, AccountID: bell.AccountId, Notifying: true,
			})
		}
		return pageResult[notification]{Items: notifications, Cursor: page.NextPage}, nil
	}
}

func newNotificationsOnCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "on <notifiable_sgid>",
		Short: "Turn push notifications from a thread, contact, domain or collection back on",
		Args:  usageExactOneArg(),
		Annotations: map[string]string{
			"agent_notes": "Takes a notifiable_sgid from hey notifications, for example to undo hey notifications off.",
		},
		Example: "  hey notifications on BAh7CEkiCGdpZAY6BkVU...",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			change, err := switchNotifications(cmd.Context(), rootSDK, args[0], true)
			if err != nil {
				return err
			}
			return writeMutation(cmd, "Notifications turned on", change)
		},
	}
}

func newNotificationsOffCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "off <notifiable_sgid>",
		Short: "Stop push notifications from a thread, contact, domain or collection",
		Args:  usageExactOneArg(),
		Annotations: map[string]string{
			"agent_notes": "Takes a notifiable_sgid from hey notifications. hey notifications on turns it back on.",
		},
		Example: "  hey notifications off BAh7CEkiCGdpZAY6BkVU...",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			change, err := switchNotifications(cmd.Context(), rootSDK, args[0], false)
			if err != nil {
				return err
			}
			return writeMutation(cmd, "Notifications turned off", change)
		},
	}
}

func switchNotifications(ctx context.Context, client *hey.Client, sgid string, on bool) (notificationChange, error) {
	sgid = strings.TrimSpace(sgid)
	if sgid == "" {
		return notificationChange{}, apierr.ErrUsageHint("a notifiable_sgid is required", "hey notifications")
	}
	var err error
	if on {
		err = client.Identity().EnableNotificationBell(ctx, sgid)
	} else {
		err = client.Identity().DisableNotificationBell(ctx, sgid)
	}
	if err != nil {
		return notificationChange{}, apierr.FromSDK(err)
	}
	return notificationChange{NotifiableSGID: sgid, Notifying: on}, nil
}

func newNotificationsImboxCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "imbox <on|off>",
		Short:   "Turn push notifications for new mail in the Imbox on or off",
		Args:    usageExactOneArg(),
		Example: "  hey notifications imbox off",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			on, err := parseSwitch(args[0], "Imbox notifications")
			if err != nil {
				return err
			}
			change, err := setImboxNotifications(cmd.Context(), rootSDK, on)
			if err != nil {
				return err
			}
			return writeMutation(cmd, "Imbox notifications turned "+switchWord(change.Notifying), change)
		},
	}
}

func setImboxNotifications(ctx context.Context, client *hey.Client, on bool) (notificationChange, error) {
	page, err := client.Identity().ListNotificationBells(ctx, "")
	if err != nil {
		return notificationChange{}, apierr.FromSDK(err)
	}
	change := notificationChange{NotifiableSGID: page.Imbox.NotifiableSgid, Notifying: on}
	if on {
		err = client.Identity().EnableNotificationBell(ctx, change.NotifiableSGID)
	} else {
		err = client.Identity().DisableNotificationBell(ctx, change.NotifiableSGID)
	}
	if err != nil {
		return notificationChange{}, apierr.FromSDK(err)
	}
	return change, nil
}
