package cmd

import (
	"context"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/terminal"
)

type shareCommand struct {
	cmd *cobra.Command
}

func newShareCommand() *shareCommand {
	shareCommand := &shareCommand{}
	shareCommand.cmd = &cobra.Command{
		Use:   "share <thread-id>",
		Short: "Get a sharing link for an email thread",
		Long:  "Get a sharing link for an email thread. Anyone with the link can see the entire thread and future emails or replies sent to it.",
		Example: `  hey share 12345
  hey share 12345 --json`,
		Annotations: map[string]string{
			"agent_notes": "Accepts the topic_id from hey box view, hey label view, or hey search output. Returns the sharing link in the url field.",
		},
		RunE: shareCommand.run,
		Args: usageExactOneArg(),
	}
	shareCommand.cmd.AddCommand(newShareListCommand())

	return shareCommand
}

func (c *shareCommand) run(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}

	threadID, err := parsePositiveID(args[0], "thread")
	if err != nil {
		return err
	}

	publication, err := sdk.Publications().Create(cmd.Context(), threadID)
	if err != nil {
		return apierr.FromSDK(err)
	}
	if publication == nil || !publication.Published || publication.Url == "" {
		return apierr.ErrAPI(0, "HEY did not return a sharing link")
	}

	return writeMutationLine(cmd,
		fmt.Sprintf("Sharing link: %s", terminal.SanitizeLine(publication.Url)),
		"Sharing link turned on",
		publication)
}

func newShareListCommand() *cobra.Command {
	var list pagedList
	command := &cobra.Command{
		Use:   "list",
		Short: "List the threads shared by link",
		Args:  cobra.NoArgs,
		Annotations: map[string]string{
			"agent_notes": "Newest first, in the linked account --account selects, or the only linked account. Turn a link off with hey unshare <topic_id>. --page continues from the next_page cursor of an earlier listing.",
		},
		Example: "  hey share list\n  hey share list --all --json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			read, err := publicationsReader(cmd.Context(), sdk, cfg.AccountID)
			if err != nil {
				return err
			}
			collected, err := readPagedList(cmd.Context(), list, read)
			if err != nil {
				return err
			}
			return writePagedList(cmd, collected, fmt.Sprintf("%d sharing links", len(collected.Items)),
				func(out io.Writer, publications []generated.Publication) {
					if len(publications) == 0 {
						fmt.Fprintln(out, "No threads are shared")
						return
					}
					table := newTable(out)
					table.addRow([]string{"Thread", "Subject", "Link", "Shared"})
					for _, publication := range publications {
						table.addRow([]string{strconv.FormatInt(publication.TopicId, 10), truncate(publication.Subject, 40), publication.Url, formatDate(publication.CreatedAt)})
					}
					table.print()
				},
				output.WithBreadcrumbs(output.Breadcrumb{Action: "unshare", Command: "hey unshare <topic_id>", Description: "Turn a sharing link off"}))
		},
	}
	list.addFlags(command)
	return command
}

func publicationsReader(ctx context.Context, client *hey.Client, selection string) (pageReader[generated.Publication], error) {
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, cursor string) (pageResult[generated.Publication], error) {
		page, err := client.Publications().List(ctx, user.AccountId, cursor)
		if err != nil {
			return pageResult[generated.Publication]{}, apierr.FromSDK(err)
		}
		return pageResult[generated.Publication]{Items: page.Publications, Cursor: page.NextPage}, nil
	}, nil
}

type unshareCommand struct {
	cmd *cobra.Command
}

func newUnshareCommand() *unshareCommand {
	unshareCommand := &unshareCommand{}
	unshareCommand.cmd = &cobra.Command{
		Use:     "unshare <thread-id>",
		Short:   "Turn off an email thread's sharing link",
		Long:    "Turn off the sharing link for an email thread.",
		Example: `  hey unshare 12345`,
		Annotations: map[string]string{
			"agent_notes": "Accepts the topic_id from hey box view, hey label view, or hey search output. The thread remains in HEY.",
		},
		RunE: unshareCommand.run,
		Args: usageExactOneArg(),
	}

	return unshareCommand
}

func (c *unshareCommand) run(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}

	threadID, err := parsePositiveID(args[0], "thread")
	if err != nil {
		return err
	}

	if err := sdk.Publications().Delete(cmd.Context(), threadID); err != nil {
		return apierr.FromSDK(err)
	}

	return writeMutation(cmd, "Sharing link turned off", nil)
}
