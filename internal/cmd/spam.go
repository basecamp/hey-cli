package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/store"
)

type spamCommand struct {
	cmd *cobra.Command
}

func newSpamCommand() *spamCommand {
	spamCommand := &spamCommand{}
	spamCommand.cmd = &cobra.Command{
		Use:   "spam <box-item-id>...",
		Short: "Mark email threads as spam",
		Long:  "Mark one or more email threads as spam. HEY moves the threads to Spam and trains its filters.",
		Example: `  hey spam 12345
  hey spam 12345 67890`,
		Annotations: map[string]string{
			"agent_notes": "Accepts one or more box item IDs from hey box view output. Marks each thread as spam and removes it from the current box. A hey box view row with kind \"bundle\" is not a thread: marking one as spam answers success and changes nothing; act on the threads from hey bundle view <id> or hey contact threads <contact-id> instead.",
		},
		RunE: spamCommand.run,
		Args: usageMinOneArg(),
	}

	return spamCommand
}

func (c *spamCommand) run(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}

	ids, err := parseIntArgs(args)
	if err != nil {
		return err
	}

	if err := sdk.Postings().MarkSpam(cmd.Context(), ids...); err != nil {
		return apierr.FromSDK(err)
	}
	writeThroughStore(cmd.Context(), func(s *store.Store) {
		_ = s.DeletePostings(cmd.Context(), ids)
	})

	return writeMutation(cmd, fmt.Sprintf("%d %s marked as spam", len(ids), threadNoun(len(ids))), nil)
}
