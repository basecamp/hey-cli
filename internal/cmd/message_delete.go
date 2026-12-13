package cmd

import (
	"context"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"
	"github.com/spf13/cobra"

	"github.com/basecamp/hey-cli/internal/apierr"
	mailmodel "github.com/basecamp/hey-cli/internal/mail"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/terminal"
	"github.com/basecamp/hey-cli/internal/threadload"
)

const messageDeleteNotice = "On shared threads, deletion affects everyone with access. This does not recall delivered mail. HEY can trash a thread when its last active message is deleted; the preflight check is not an atomic keep-thread guarantee."

type messageDeleteCommand struct {
	cmd    *cobra.Command
	thread string
	from   string
	dryRun bool
}

type messageDeleteItem struct {
	ID        int64     `json:"id"`
	ThreadID  int64     `json:"thread_id"`
	From      string    `json:"from"`
	Subject   string    `json:"subject"`
	CreatedAt time.Time `json:"created_at,omitempty,omitzero"`
}

type messageDeleteResult struct {
	DryRun     bool                `json:"dry_run"`
	Messages   []messageDeleteItem `json:"messages"`
	DeletedIDs []int64             `json:"deleted_ids"`
}

type messageDeleteThread struct {
	client  *hey.Client
	entries []threadload.Entry
}

func newMessageDeleteCommand() *messageDeleteCommand {
	command := &messageDeleteCommand{}
	command.cmd = &cobra.Command{
		Use: "delete [entry-id]...", Short: "Delete individual messages, not whole threads",
		Long: "Delete messages by entry ID from hey thread read, or select one sender's messages " +
			"with --thread <thread-id> --from <email>. --dry-run reads and previews the same selection " +
			"without deleting anything. Sender selection uses the From email address, not a display name, " +
			"and never searches other threads. Notes and share notices are not email and are never selected. " +
			"Explicit IDs require HEY to identify their parent thread. " +
			"A message Undo Send is still holding is not in its thread's index, so it is never " +
			"selected and its ID is refused: this command does not cancel a send. " +
			"Every affected thread must be read completely within the thread-read limits (101 pages, " +
			"2000 entries, 64 MiB); the invocation is limited to two minutes and 2000 explicit IDs. " +
			"A selection containing every indexed entry in a thread is refused; use hey trash with its " +
			"box item ID to trash a whole thread. This is only a preflight check: the index includes " +
			"active and spam entries without their statuses, and other clients can change the thread. " +
			messageDeleteNotice + " Deleted messages do not appear as separate rows in Trash, and " +
			"hey restore restores threads, not individual messages. Batch deletions are sequential, " +
			"stop on the first error and are not rolled back; read the affected threads before retrying. " +
			"Each invocation reads a fresh selection; use explicit IDs for exactly the messages in a preview. " +
			"--count and --ids-only are not supported; use --dry-run --json for a structured preview. " +
			"Use hey draft delete for drafts.",
		Annotations: map[string]string{
			"agent_notes": "Takes entry IDs from hey thread read, never topic_id or box item IDs. " +
				"Alternatively --thread and --from select an exact From email address in one thread; " +
				"both flags are required and cannot be combined with IDs. Sent mail uses the non-default " +
				"sender address when present, otherwise the creator's address. Display names, recipients " +
				"and received_via addresses are not matched. --dry-run returns messages with their IDs, " +
				"thread IDs, From addresses, subjects and dates, without any DELETE request. Each invocation " +
				"reads a new selection; use explicit IDs to act on exactly the messages in a preview. " +
				"An incomplete read or an obvious whole-thread selection is refused, but thread preservation " +
				"is not guaranteed. Shared-thread deletion removes messages for everyone with access. " +
				"Writes are sequential, not transactional: on error meta.deleted_ids names acknowledged " +
				"deletions, meta.unconfirmed_id the request whose outcome is uncertain, and " +
				"meta.not_attempted_ids the remainder. Read the thread before retrying. " +
				"Saved drafts have hey draft delete; this command selects indexed email entries only.",
		},
		Example: `  hey message delete 67890 --dry-run
  hey message delete 67890 67891
  hey message delete --thread 12345 --from jane@example.com --dry-run
  hey message delete --thread 12345 --from jane@example.com`,
		Args: cobra.ArbitraryArgs, RunE: command.run,
	}
	command.cmd.Flags().StringVar(&command.thread, "thread", "", "Thread ID to select messages from (requires --from)")
	command.cmd.Flags().StringVar(&command.from, "from", "", "Exact From email address in that thread (requires --thread)")
	command.cmd.Flags().BoolVar(&command.dryRun, "dry-run", false, "Preview the selected messages without deleting anything")
	return command
}

func (c *messageDeleteCommand) run(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}
	// The receipt is an object, not a list. Reject list-only formats before
	// a completed deletion could be turned into a rendering error.
	switch writer.EffectiveFormat() {
	case output.FormatCount:
		return apierr.ErrUsage("--count is not supported by message delete; preview with --dry-run --json")
	case output.FormatIDs:
		return apierr.ErrUsage("--ids-only is not supported by message delete; preview with --dry-run --json")
	default:
	}
	ids, threadID, from, err := c.selection(args)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), threadLimits.Deadline)
	defer cancel()

	clients := make(map[int64]*hey.Client)
	entryCounts := make(map[int64]int)
	items := make([]messageDeleteItem, 0)
	if threadID != 0 {
		thread, err := loadMessageDeleteThread(ctx, threadID, true)
		if err != nil {
			return err
		}
		clients[threadID] = thread.client
		entryCounts[threadID] = len(thread.entries)
		for _, entry := range thread.entries {
			if !deletableEmail(entry.Entry.Kind) {
				continue
			}
			if err := checkDeleteMessage(entry.Message, entry.Entry.Id, threadID); err != nil {
				return err
			}
			item := describeMessageDelete(entry.Entry, entry.Message, threadID)
			address, err := mail.ParseAddress(item.From)
			if err != nil {
				return apierr.ErrAPI(0, fmt.Sprintf("message %d did not identify a valid From address; nothing was deleted", item.ID))
			}
			if strings.EqualFold(address.Address, from) {
				items = append(items, item)
			}
		}
	} else {
		groups := make(map[int64][]int)
		var threadIDs []int64
		var metadataBytes int64
		for _, id := range ids {
			message, err := sdk.Messages().Get(ctx, id)
			if err != nil {
				return apierr.FromSDK(err)
			}
			if message == nil || message.TopicId <= 0 || message.Id != id {
				return apierr.ErrAPI(0, fmt.Sprintf("message %d did not identify itself and its thread; nothing was deleted", id))
			}
			item := describeMessageDelete(generated.Entry{Id: id}, message, message.TopicId)
			metadataBytes += int64(len(item.From)+len(item.Subject)) + 256
			if metadataBytes > threadLimits.MaxRetainedBytes {
				return apierr.ErrAPI(0, "selection metadata exceeds the thread-read byte limit; nothing was deleted")
			}
			if groups[message.TopicId] == nil {
				threadIDs = append(threadIDs, message.TopicId)
			}
			groups[message.TopicId] = append(groups[message.TopicId], len(items))
			items = append(items, item)
		}
		// Retain only selected metadata and clients, not every affected thread's
		// entire index. Even a batch spanning large threads stays bounded.
		for _, id := range threadIDs {
			thread, err := loadMessageDeleteThread(ctx, id, false)
			if err != nil {
				return err
			}
			clients[id] = thread.client
			entryCounts[id] = len(thread.entries)
			for _, i := range groups[id] {
				var found bool
				for _, entry := range thread.entries {
					if entry.Entry.Id != items[i].ID {
						continue
					}
					if !deletableEmail(entry.Entry.Kind) {
						return apierr.ErrUsage(fmt.Sprintf("entry %d is not an email message; nothing was deleted", items[i].ID))
					}
					if items[i].CreatedAt.IsZero() {
						items[i].CreatedAt = entry.Entry.CreatedAt
					}
					found = true
					break
				}
				if !found {
					return apierr.ErrNotFoundHint("indexed message", fmt.Sprint(items[i].ID), "Read its thread again; use hey draft delete for a saved draft. Nothing was deleted.")
				}
			}
		}
	}

	selected := make(map[int64]int)
	for _, item := range items {
		selected[item.ThreadID]++
	}
	for id, count := range entryCounts {
		if selected[id] > 0 && selected[id] == count {
			return apierr.ErrUsageHint(fmt.Sprintf("selection contains every indexed entry in thread %d; nothing was deleted", id),
				"Use hey trash with the thread's box item ID if you intend to trash the whole thread.")
		}
	}
	result := messageDeleteResult{DryRun: c.dryRun, Messages: items, DeletedIDs: make([]int64, 0, len(items))}
	countLabel := fmt.Sprintf("%d message", len(items))
	if len(items) != 1 {
		countLabel += "s"
	}
	if c.dryRun {
		if writer.IsStyled() {
			table := newTable(cmd.OutOrStdout())
			table.addRow([]string{"Entry ID", "Thread ID", "From", "Date", "Subject"})
			for _, item := range items {
				table.addRow([]string{fmt.Sprint(item.ID), fmt.Sprint(item.ThreadID), terminal.SanitizeLine(item.From),
					formatTimestamp(item.CreatedAt), terminal.SanitizeLine(item.Subject)})
			}
			table.print()
			fmt.Fprintln(cmd.OutOrStdout(), messageDeleteNotice)
		}
		return writeMutation(cmd, "Dry run: "+countLabel+" selected for deletion", result,
			output.WithNotice(messageDeleteNotice))
	}
	for i, item := range items {
		if err := clients[item.ThreadID].Messages().Delete(ctx, item.ID); err != nil {
			failure := *apierr.AsError(apierr.FromSDK(err))
			failure.Message = fmt.Sprintf("Deletion of message %d was not confirmed (%d already acknowledged): %s", item.ID, len(result.DeletedIDs), failure.Message)
			remaining := make([]int64, 0, len(items)-i-1)
			for _, next := range items[i+1:] {
				remaining = append(remaining, next.ID)
			}
			failure.Meta = map[string]any{"deleted_ids": result.DeletedIDs, "unconfirmed_id": item.ID, "not_attempted_ids": remaining}
			failure.Hint = strings.TrimSpace(failure.Hint + " Read the affected threads before retrying: acknowledged deletions remain deleted, and the unconfirmed request may also have taken effect.")
			return &failure
		}
		result.DeletedIDs = append(result.DeletedIDs, item.ID)
	}
	return writeMutation(cmd, countLabel+" deleted", result, output.WithNotice(messageDeleteNotice))
}

func (c *messageDeleteCommand) selection(args []string) (ids []int64, threadID int64, from string, err error) {
	bySender := c.cmd.Flags().Changed("thread") || c.cmd.Flags().Changed("from")
	if bySender {
		if len(args) != 0 || strings.TrimSpace(c.thread) == "" || strings.TrimSpace(c.from) == "" {
			return nil, 0, "", apierr.ErrUsage("use entry IDs, or both --thread <thread-id> and --from <email>, never both forms")
		}
		threadID, err = parsePositiveID(c.thread, "thread")
		if err != nil {
			return nil, 0, "", err
		}
		address, parseErr := mail.ParseAddress(c.from)
		if parseErr != nil {
			return nil, 0, "", apierr.ErrUsage("--from requires one valid email address")
		}
		return nil, threadID, address.Address, nil
	}
	if len(args) == 0 || len(args) > threadLimits.MaxEntries {
		return nil, 0, "", apierr.ErrUsage(fmt.Sprintf("provide 1 to %d entry IDs, or --thread <thread-id> --from <email>", threadLimits.MaxEntries))
	}
	seen := make(map[int64]bool)
	for _, value := range args {
		id, parseErr := parsePositiveID(value, "entry")
		if parseErr != nil {
			return nil, 0, "", parseErr
		}
		if seen[id] {
			return nil, 0, "", apierr.ErrUsage(fmt.Sprintf("entry ID %d is repeated", id))
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, 0, "", nil
}

func loadMessageDeleteThread(ctx context.Context, id int64, hydrate bool) (*messageDeleteThread, error) {
	topic, err := rootSDK.Topics().Get(ctx, id)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	if topic == nil || topic.Id != id {
		return nil, apierr.ErrAPI(0, fmt.Sprintf("thread %d did not identify itself; nothing was deleted", id))
	}
	if selected, ok := sdk.AccountID(); ok && topic.AccountId != selected {
		return nil, apierr.ErrUsage(fmt.Sprintf("thread %d belongs to account %d, not selected account %d; nothing was deleted", id, topic.AccountId, selected))
	}
	client, err := clientForResourceAccount(ctx, topic.AccountId)
	if err != nil {
		return nil, err
	}
	loaded, err := threadload.Load(ctx, threadload.NewSDKSource(client), threadload.Request{TopicID: id, Hydrate: hydrate, Limits: threadLimits})
	if err != nil {
		return nil, err
	}
	if !loaded.Complete() {
		return nil, apierr.ErrAPI(0, fmt.Sprintf("thread %d could not be read completely; nothing was deleted: %s", id, threadNotice(loaded)))
	}
	seen := make(map[int64]bool)
	for _, entry := range loaded.Entries {
		if entry.Entry.Id <= 0 || seen[entry.Entry.Id] || entry.Entry.Kind == "" {
			return nil, apierr.ErrAPI(0, fmt.Sprintf("thread %d returned an invalid, repeated or unclassified entry; nothing was deleted", id))
		}
		seen[entry.Entry.Id] = true
	}
	return &messageDeleteThread{client: client, entries: loaded.Entries}, nil
}

func checkDeleteMessage(message *generated.Message, id, threadID int64) error {
	if message == nil || message.Id != id || message.TopicId != 0 && message.TopicId != threadID {
		return apierr.ErrAPI(0, fmt.Sprintf("message %d did not identify itself in thread %d; nothing was deleted", id, threadID))
	}
	return nil
}

func deletableEmail(kind string) bool {
	return kind != "" && mailmodel.ReplyableEntry(kind)
}

func describeMessageDelete(entry generated.Entry, message *generated.Message, threadID int64) messageDeleteItem {
	from := message.Creator.EmailAddress
	if message.Sender.Id != 0 || message.Sender.Name != "" || message.Sender.EmailAddress != "" {
		from = message.Sender.EmailAddress
	}
	createdAt := message.CreatedAt
	if createdAt.IsZero() {
		createdAt = entry.CreatedAt
	}
	return messageDeleteItem{ID: entry.Id, ThreadID: threadID, From: from, Subject: message.Subject, CreatedAt: createdAt}
}
