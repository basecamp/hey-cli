package cmd

import (
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/store"
)

type seenCommand struct {
	cmd *cobra.Command
}

func newSeenCommand() *seenCommand {
	seenCommand := &seenCommand{}
	seenCommand.cmd = &cobra.Command{
		Use:   "seen <box-item-id>...",
		Short: "Mark email threads as seen",
		Example: `  hey seen 12345
  hey seen 12345 67890`,
		Annotations: map[string]string{
			"agent_notes": "Accepts one or more box item IDs from hey box view output. Marks each email thread as seen/read.",
		},
		RunE: seenCommand.run,
		Args: usageMinOneArg(),
	}

	return seenCommand
}

func (c *seenCommand) run(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}

	ids, err := parseIntArgs(args)
	if err != nil {
		return err
	}

	if err := sdk.Postings().MarkSeen(cmd.Context(), ids); err != nil {
		return apierr.FromSDK(err)
	}
	writeThroughStore(cmd.Context(), func(s *store.Store) {
		_ = s.MarkSeen(cmd.Context(), ids)
	})

	return writeMutation(cmd, fmt.Sprintf("%d %s marked as seen", len(ids), threadNoun(len(ids))), nil)
}

// unseen

type unseenCommand struct {
	cmd *cobra.Command
}

func newUnseenCommand() *unseenCommand {
	unseenCommand := &unseenCommand{}
	unseenCommand.cmd = &cobra.Command{
		Use:   "unseen <box-item-id>...",
		Short: "Mark email threads as unseen",
		Example: `  hey unseen 12345
  hey unseen 12345 67890`,
		Annotations: map[string]string{
			"agent_notes": "Accepts one or more box item IDs from hey box view output. Marks each email thread as unseen/unread.",
		},
		RunE: unseenCommand.run,
		Args: usageMinOneArg(),
	}

	return unseenCommand
}

func (c *unseenCommand) run(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}

	ids, err := parseIntArgs(args)
	if err != nil {
		return err
	}

	if err := sdk.Postings().MarkUnseen(cmd.Context(), ids); err != nil {
		return apierr.FromSDK(err)
	}
	writeThroughStore(cmd.Context(), func(s *store.Store) {
		_ = s.MarkUnseen(cmd.Context(), ids)
	})

	return writeMutation(cmd, fmt.Sprintf("%d %s marked as unseen", len(ids), threadNoun(len(ids))), nil)
}

func parseIntArgs(args []string) ([]int64, error) {
	ids := make([]int64, 0, len(args))
	seen := make(map[int64]struct{}, len(args))
	for _, arg := range args {
		id, err := strconv.ParseInt(arg, 10, 64)
		if err != nil || id <= 0 {
			return nil, apierr.ErrUsage(fmt.Sprintf("invalid ID: %s", arg))
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids, nil
}
