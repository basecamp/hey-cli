package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-cli/internal/output"
)

const maxListPages = 100

// pagedList is the --page and --all of a list HEY pages by geared_pagination's cursor.
type pagedList struct {
	page string
	all  bool
}

func (l *pagedList) addFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&l.page, "page", "", "Continue from a next_page cursor")
	cmd.Flags().BoolVar(&l.all, "all", false, fmt.Sprintf("Fetch all results (up to %d pages)", maxListPages))
}

// readPagedList reads the page --page names, and the pages after it with --all.
func readPagedList[T any](ctx context.Context, list pagedList, read pageReader[T]) (collectedPages[T], error) {
	first, err := read(ctx, list.page)
	if err != nil {
		return collectedPages[T]{}, err
	}
	return collectPages(ctx, first, pageRequest{All: list.all, MaxPages: maxListPages}, read)
}

// writePagedList answers what readPagedList read: styled draws it, and every other
// format answers the items with the cursor to continue from as meta.next_page.
func writePagedList[T any](cmd *cobra.Command, collected collectedPages[T], summary string, styled func(io.Writer, []T), opts ...output.ResponseOption) error {
	items := nonNil(collected.Items)
	return writePaged(cmd, collected, items, summary, func(out io.Writer) { styled(out, items) }, opts...)
}

// writePaged is writePagedList for data that holds the pages read along with more.
func writePaged[T any](cmd *cobra.Command, collected collectedPages[T], data any, summary string, styled func(io.Writer), opts ...output.ResponseOption) error {
	var notice string
	if collected.Truncated {
		notice = fmt.Sprintf("Listing stopped after %d pages. Continue with --page using next_page.", collected.Read)
	}

	if writer.IsStyled() {
		styled(cmd.OutOrStdout())
		if notice != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "\n%s\n", notice)
		}
		return nil
	}
	if stderrNotice := paginationNoticeForStderr(writer.EffectiveFormat(), notice); stderrNotice != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), stderrNotice)
	}
	opts = append(opts,
		output.WithSummary(summary),
		output.WithNotice(notice),
		output.WithMeta("pages_fetched", collected.Read),
	)
	if collected.Cursor != "" {
		opts = append(opts, output.WithMeta("next_page", collected.Cursor))
	}
	return writeOK(data, opts...)
}

// nonNil answers an empty list as [] rather than null.
func nonNil[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}
