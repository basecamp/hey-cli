package cmd

import (
	"context"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/output"
)

// redelivery is a sender whose mail HEY redelivers automatically to another address.
type redelivery struct {
	ID          int64  `json:"id"`
	SenderName  string `json:"sender_name,omitempty"`
	SenderEmail string `json:"sender_email_address,omitempty"`
	Recipient   string `json:"recipient_email_address,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
}

func newRedeliveryCommand() *cobra.Command {
	redeliveryCommand := &cobra.Command{
		Use:   "redelivery",
		Short: "Manage automatic redelivery",
		Annotations: map[string]string{
			"agent_notes": "Automatic redelivery forwards a sender's mail on to another address as it arrives. It is set up in HEY; list shows where mail goes and stop ends it, by the id from list.",
		},
	}
	redeliveryCommand.AddCommand(newRedeliveryListCommand())
	redeliveryCommand.AddCommand(newRedeliveryStopCommand())
	return redeliveryCommand
}

func newRedeliveryListCommand() *cobra.Command {
	var list pagedList
	command := &cobra.Command{
		Use:   "list",
		Short: "List the senders whose mail HEY redelivers",
		Args:  cobra.NoArgs,
		Annotations: map[string]string{
			"agent_notes": "Newest first, across every linked account. --page continues from the next_page cursor of an earlier listing.",
		},
		Example: "  hey redelivery list\n  hey redelivery list --all --json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			collected, err := readPagedList(cmd.Context(), list, redeliveriesReader(rootSDK))
			if err != nil {
				return err
			}
			return writePagedList(cmd, collected, fmt.Sprintf("%d redeliveries", len(collected.Items)),
				func(out io.Writer, redeliveries []redelivery) {
					if len(redeliveries) == 0 {
						fmt.Fprintln(out, "No mail is redelivered")
						return
					}
					table := newTable(out)
					table.addRow([]string{"ID", "Sender", "Email", "Redelivered to", "Since"})
					for _, r := range redeliveries {
						table.addRow([]string{strconv.FormatInt(r.ID, 10), r.SenderName, r.SenderEmail, r.Recipient, r.CreatedAt})
					}
					table.print()
				},
				output.WithBreadcrumbs(output.Breadcrumb{Action: "stop", Command: "hey redelivery stop <id>", Description: "Stop redelivering a sender's mail"}))
		},
	}
	list.addFlags(command)
	return command
}

func redeliveriesReader(client *hey.Client) pageReader[redelivery] {
	return func(ctx context.Context, cursor string) (pageResult[redelivery], error) {
		page, err := client.Identity().ListInboundRedeliveries(ctx, cursor)
		if err != nil {
			return pageResult[redelivery]{}, apierr.FromSDK(err)
		}
		var redeliveries []redelivery
		for _, r := range page.InboundRedeliveries {
			redeliveries = append(redeliveries, redelivery{
				ID:          r.Id,
				SenderName:  r.Sender.Name,
				SenderEmail: r.Sender.EmailAddress,
				Recipient:   r.Recipient.EmailAddress,
				CreatedAt:   formatDate(r.CreatedAt),
			})
		}
		return pageResult[redelivery]{Items: redeliveries, Cursor: page.NextPage}, nil
	}
}

func newRedeliveryStopCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "stop <id>",
		Short:   "Stop redelivering a sender's mail",
		Args:    usageExactOneArg(),
		Example: "  hey redelivery stop 21",
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parsePositiveID(args[0], "redelivery")
			if err != nil {
				return err
			}
			if err := requireAuth(); err != nil {
				return err
			}
			if err := stopRedelivery(cmd.Context(), rootSDK, id); err != nil {
				return err
			}
			return writeMutation(cmd, "Redelivery stopped", map[string]int64{"id": id})
		},
	}
}

func stopRedelivery(ctx context.Context, client *hey.Client, id int64) error {
	return apierr.FromSDK(client.Identity().DeleteInboundRedelivery(ctx, id))
}
