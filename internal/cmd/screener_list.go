package cmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/output"
)

const maxScreenerPages = 100

type screenerListCommand struct {
	cmd  *cobra.Command
	page string
	all  bool
}

type pendingClearance struct {
	ID      int64  `json:"id"`
	Name    string `json:"name,omitempty"`
	Email   string `json:"email_address,omitempty"`
	Subject string `json:"subject,omitempty"`
	Summary string `json:"summary,omitempty"`
	TopicID int64  `json:"topic_id,omitempty"`
}

func newScreenerListCommand() *screenerListCommand {
	listCommand := &screenerListCommand{}
	listCommand.cmd = &cobra.Command{
		Use:   "list",
		Short: "List the senders waiting to be screened",
		Long:  "List the senders still waiting in The Screener. Senders already approved or denied are listed by `hey screener history`.",
		Annotations: map[string]string{
			"agent_notes": "Only senders still waiting — those already decided on, including any just approved or denied, are listed by `hey screener history`, the place to verify a decision. Returns clearance IDs with the sender and the subject of what they sent. Feed the ID to `hey screener approve` or `hey screener deny`, and topic_id to `hey thread read` to read the thread first. Use --count for the number alone, which is a much cheaper request. --page continues from the next_page cursor of an earlier listing.",
		},
		Example: `  hey screener list
  hey screener list --json
  hey screener list --count
  hey screener list --all --json`,
		RunE: listCommand.run,
		Args: cobra.NoArgs,
	}
	listCommand.cmd.Flags().StringVar(&listCommand.page, "page", "", "Continue from a next_page cursor")
	listCommand.cmd.Flags().BoolVar(&listCommand.all, "all", false, "Fetch all results (up to 100 pages)")
	return listCommand
}

func (c *screenerListCommand) run(cmd *cobra.Command, _ []string) error {
	if appEndpoint() {
		return c.runApp(cmd)
	}
	if err := requireAuth(); err != nil {
		return err
	}
	if writer.EffectiveFormat() == output.FormatCount {
		return c.runCount(cmd)
	}

	if handled, err := c.tryLocal(cmd); err != nil {
		return err
	} else if handled {
		return nil
	}

	first, err := readPendingClearances(cmd.Context(), c.page)
	if err != nil {
		return err
	}
	collected, err := collectPages(cmd.Context(), first, pageRequest{All: c.all, MaxPages: maxScreenerPages}, readPendingClearances)
	if err != nil {
		return err
	}
	pending := collected.Items
	return c.writePending(cmd, pending, collected.Read, collected.Total, collected.Cursor, collected.Truncated)
}

func (c *screenerListCommand) writePending(cmd *cobra.Command, pending []pendingClearance, pagesFetched, total int, cursor string, truncated bool) error {
	notice := screenerTruncationNotice(pagesFetched, truncated)

	if writer.IsStyled() {
		if len(pending) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "Nobody is waiting to be screened")
			return nil
		}
		table := newTable(cmd.OutOrStdout())
		table.addRow([]string{"ID", "Sender", "Email", "Subject"})
		for _, clearance := range pending {
			table.addRow([]string{
				fmt.Sprintf("%d", clearance.ID),
				truncate(clearance.Name, 24),
				truncate(clearance.Email, 32),
				truncate(clearance.Subject, 40),
			})
		}
		table.print()
		if notice != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "\n%s\n", notice)
		}
		return nil
	}
	if stderrNotice := paginationNoticeForStderr(writer.EffectiveFormat(), notice); stderrNotice != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), stderrNotice)
	}
	opts := []output.ResponseOption{
		output.WithSummary(fmt.Sprintf("%d %s waiting", len(pending), senderNoun(len(pending)))),
		output.WithNotice(notice),
		output.WithMeta("pages_fetched", pagesFetched),
		output.WithMeta("total_count", total),
		output.WithBreadcrumbs(
			output.Breadcrumb{Action: "approve", Command: "hey screener approve <id>", Description: "Let a sender through"},
			output.Breadcrumb{Action: "deny", Command: "hey screener deny <id>", Description: "Turn a sender away"},
		),
	}
	if cursor != "" {
		opts = append(opts, output.WithMeta("next_page", cursor))
	}
	return writeOK(pending, opts...)
}

func (c *screenerListCommand) tryLocal(cmd *cobra.Command) (bool, error) {
	s, accID, ok := canUseLocalStore(cmd)
	if !ok {
		return false, nil
	}
	defer func() { _ = s.Close() }()

	offset, ok := parseLocalBoxOffset(c.page)
	if !ok {
		return false, nil
	}

	ctx := cmd.Context()
	st, err := s.Stats(ctx)
	if err != nil || st.TotalBoxes == 0 {
		return false, nil
	}
	if unsynced, err := s.AnyBoxUnsynced(ctx, accID); err != nil || unsynced {
		return false, nil
	}

	limit := localBoxPageSize
	if c.all {
		limit = 0
	}
	records, total, err := s.Clearances(ctx, accID, limit, offset)
	if err != nil {
		return false, nil
	}

	pending := make([]pendingClearance, len(records))
	for i, r := range records {
		pending[i] = pendingClearance{
			ID:      r.ID,
			Name:    r.SenderName,
			Email:   r.SenderEmail,
			Subject: r.Subject,
			Summary: r.Summary,
			TopicID: r.TopicID,
		}
	}
	nextCursor := ""
	if !c.all && offset+len(pending) < total {
		nextCursor = fmt.Sprintf("%s%d", localPageCursorPrefx, offset+len(pending))
	}
	pagesFetched := 1
	if c.all && len(pending) > localBoxPageSize {
		pagesFetched = (len(pending) + localBoxPageSize - 1) / localBoxPageSize
	}
	return true, c.writePending(cmd, pending, pagesFetched, total, nextCursor, false)
}

// runCount answers the global --count with the number alone, which is a much cheaper
// request than the queue. It writes the number itself: --count is a bare count on every
// other command, and `n=$(hey screener list --count)` has to be that number.
func (c *screenerListCommand) runCount(cmd *cobra.Command) error {
	if s, accID, ok := canUseLocalStore(cmd); ok {
		defer func() { _ = s.Close() }()
		ctx := cmd.Context()
		st, err := s.Stats(ctx)
		if err == nil && st.TotalBoxes > 0 {
			if unsynced, uErr := s.AnyBoxUnsynced(ctx, accID); uErr == nil && !unsynced {
				if _, total, cErr := s.Clearances(ctx, accID, 1, 0); cErr == nil {
					fmt.Fprintln(cmd.OutOrStdout(), total)
					return nil
				}
			}
		}
	}
	count, err := sdk.Clearances().PendingCount(cmd.Context())
	if err != nil {
		return apierr.FromSDK(err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), count)
	return nil
}

// readPendingClearances reads one page of the queue. The endpoint pages by an opaque
// geared_pagination cursor out of the Link header — a page *number* is answered with the
// first page forever — which is what PendingPage exists for; an empty cursor is the first
// page, and an empty NextPage ends the list.
func readPendingClearances(ctx context.Context, cursor string) (pageResult[pendingClearance], error) {
	page, err := sdk.Clearances().PendingPage(ctx, cursor)
	if err != nil {
		return pageResult[pendingClearance]{}, apierr.FromSDK(err)
	}
	if page == nil {
		return pageResult[pendingClearance]{}, nil
	}

	var pending []pendingClearance
	for _, clearance := range page.Clearances {
		pending = append(pending, pendingClearanceFor(clearance))
	}
	return pageResult[pendingClearance]{Items: pending, Cursor: page.NextPage, Total: page.PendingCount}, nil
}

func pendingClearanceFor(clearance generated.Clearance) pendingClearance {
	return pendingClearance{
		ID:      clearance.Id,
		Name:    clearance.Petitioner.Name,
		Email:   clearance.Petitioner.EmailAddress,
		Subject: clearance.MostRecentEntry.Subject,
		Summary: clearance.MostRecentEntry.Summary,
		TopicID: clearance.MostRecentEntry.TopicId,
	}
}

func screenerTruncationNotice(pages int, truncated bool) string {
	if !truncated {
		return ""
	}
	return fmt.Sprintf("Screener listing stopped after %d pages. Continue with --page using next_page.", pages)
}
