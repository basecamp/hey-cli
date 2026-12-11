package cmd

import "github.com/spf13/cobra"

type messageCommand struct {
	cmd *cobra.Command
}

func newMessageCommand() *messageCommand {
	command := &messageCommand{cmd: &cobra.Command{
		Use:   "message",
		Short: "Delete individual email messages",
		Annotations: map[string]string{
			"agent_notes": "Use message delete with entry IDs from hey thread read, or --thread and --from for one sender in one thread. Use hey trash for whole threads and hey draft delete for drafts.",
		},
	}}
	command.cmd.AddCommand(newMessageDeleteCommand().cmd)
	return command
}
