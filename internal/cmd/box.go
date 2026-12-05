package cmd

import (
	"context"
	"fmt"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/mail"
	"github.com/basecamp/hey-cli/internal/output"
)

type boxCommand struct {
	cmd   *cobra.Command
	limit int
	all   bool
	page  string
}

// boxOutput is HEY's box payload with the listing's postings over the top of it, so the
// thread ID arrives next to the box item ID without anything the box already answered
// going missing.
type boxOutput struct {
	generated.BoxShowResponse
	Postings []sourcePostingOutput `json:"postings"`
	NextPage string                `json:"next_page,omitempty"`
}

var boxListing = postingsListing{
	heading: "Box",
	summary: boxSummary,
	cursorNotice: func(shown, total int) string {
		return fmt.Sprintf("Showing %d remaining results from this cursor (%d threads read).", shown, total)
	},
	breadcrumbs: []output.Breadcrumb{
		{Action: "read", Command: "hey thread read <thread-id>", Description: "Read an email thread"},
		{Action: "bundle", Command: "hey bundle view <box-item-id>", Description: "List the unseen threads a bundle row groups"},
		{Action: "move", Command: "hey move <box-item-id> --to <box>", Description: "Move an email thread to another box"},
		{Action: "compose", Command: "hey compose --to <email> --subject <subject>", Description: "Compose a new message"},
	},
}

func newBoxCommand() *boxCommand {
	command := newBoxReaderCommand(
		"box",
		"List HEY boxes and their email threads",
		"List HEY boxes or list email threads in one box.",
		`  hey box list
  hey box view imbox
  hey box view papertrail
  hey box view imbox --limit 10
  hey box view 123 --json`,
	)
	command.cmd.Annotations[compatibilityUsageAnnotation] = "box <name|id>"
	command.cmd.AddCommand(newBoxListCommand().cmd)
	command.cmd.AddCommand(newBoxViewCommand().cmd)
	return command
}

func newBoxViewCommand() *boxCommand {
	return newBoxReaderCommand(
		"view <name|id>",
		"List email threads in a box",
		"List email threads in a HEY box. Accepts a box's short name (imbox, feed, papertrail, setaside, replylater, bubbleup), its kind (feedbox, trailbox, asidebox, laterbox, bubblebox), its display name (The Feed, Paper Trail) or its numeric ID.",
		`  hey box view imbox
  hey box view papertrail
  hey box view imbox --limit 10
  hey box view imbox --page next-cursor
  hey box view 123 --json`,
	)
}

func newBoxReaderCommand(use, short, long, example string) *boxCommand {
	command := &boxCommand{}
	command.cmd = &cobra.Command{
		Use:   use,
		Short: short,
		Long:  long,
		Annotations: map[string]string{
			"agent_notes": "Accepts a box's short name (imbox, feed, papertrail, setaside, replylater, bubbleup), kind (feedbox, trailbox, asidebox, laterbox, bubblebox) or display name (including one the user gave the box) in any case, or a numeric ID. hey search --in and hey move --to take the same spellings, but not every box: search narrows only to imbox, feed and papertrail (plus trash) and refuses anything else as a usage error, and move takes a box ID or any box but bubbleup (use hey bubble up). An unknown name is not_found here and in move. Trash is not a box: search it with hey search --in trash and move threads there with hey trash. --json returns the box itself (id, kind, name, app_url, next_history_url, next_page) with a `postings` array of its email threads. Use topic_id with hey thread read, reply, and forward; use id with seen, unseen, and move. A row with kind \"bundle\" groups one sender's unseen threads, and its name joins their subjects with \" • \". It carries a topic_id only while it holds exactly one unseen thread, which hey thread read reads as usual; otherwise it has none: list them with hey bundle view <id>, and every thread with that sender via hey contact threads <contact-id>. --page continues from the next_page cursor of an earlier listing of the same box. next_page is the page parameter inside next_history_url, and --page accepts either. --all reads up to 101 pages; if next_page is still set, continue with --page. --ids-only prints one box item ID (id) per line and --count the number of threads read.",
		},
		Example: example,
		RunE:    command.run,
		Args:    validateBoxArgs,
	}

	command.cmd.Flags().IntVar(&command.limit, "limit", 0, "Maximum number of threads to show")
	command.cmd.Flags().BoolVar(&command.all, "all", false, "Fetch all results (override --limit)")
	command.cmd.Flags().StringVar(&command.page, "page", "", "Continue from a next_page cursor")

	return command
}

func validateBoxArgs(_ *cobra.Command, args []string) error {
	switch len(args) {
	case 0, 1:
		return nil
	default:
		return fmt.Errorf("expected 1 mailbox argument, got %d", len(args))
	}
}

func (c *boxCommand) run(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return cmd.Help()
	}
	if appEndpoint() {
		return c.runApp(cmd, args[0])
	}
	if err := requireAuth(); err != nil {
		return err
	}

	if handled, err := c.tryLocal(cmd, args[0]); err != nil {
		return err
	} else if handled {
		return nil
	}

	resp, err := resolveBox(cmd.Context(), args[0], boxPageArgument(c.page))
	if err != nil {
		return err
	}

	seed := pageResult[generated.Posting]{Items: resp.Postings, Cursor: resp.NextHistoryUrl}
	request := pageRequest{Limit: c.limit, All: c.all, MaxPages: maxPostingPages}

	listing := boxListing
	listing.payload = boxPayload(resp)
	return listing.write(cmd, mail.BoxSource(resp), seed, request, c.page != "")
}

func (c *boxCommand) tryLocal(cmd *cobra.Command, nameOrID string) (bool, error) {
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
	box, found, err := resolveLocalBox(ctx, s, accID, nameOrID)
	if err != nil || !found {
		return false, nil
	}

	scopeAcc := accID
	if scopeAcc == 0 && box.AccountID > 0 {
		scopeAcc = box.AccountID
	}

	rows, total, err := s.PostingsForBox(ctx, scopeAcc, box.Kind, localBoxPageSize, offset)
	if err != nil {
		return false, nil
	}

	if !box.FullySynced && (c.all || (c.limit > 0 && c.limit > total) || len(rows) == 0 || (offset > 0 && offset+len(rows) >= total)) {
		return false, nil
	}

	postings := make([]generated.Posting, len(rows))
	for i, r := range rows {
		postings[i] = storeRecordToPosting(r)
	}
	nextURL := ""
	if offset+len(rows) < total {
		nextURL = localNextHistoryURL(offset + len(rows))
	}

	resp := &generated.BoxShowResponse{
		Id:             box.ID,
		Kind:           box.Kind,
		Name:           box.Name,
		NextHistoryUrl: nextURL,
		Postings:       postings,
	}

	seed := pageResult[generated.Posting]{Items: postings, Cursor: nextURL}
	request := pageRequest{Limit: c.limit, All: c.all, MaxPages: maxPostingPages}

	localReader := func(rCtx context.Context, cursor string) (pageResult[generated.Posting], error) {
		nextOff, ok := parseLocalBoxOffset(cursor)
		if !ok {
			return pageResult[generated.Posting]{}, fmt.Errorf("invalid local page cursor %q", cursor)
		}
		more, curTotal, qErr := s.PostingsForBox(rCtx, scopeAcc, box.Kind, localBoxPageSize, nextOff)
		if qErr != nil {
			return pageResult[generated.Posting]{}, qErr
		}
		items := make([]generated.Posting, len(more))
		for i, r := range more {
			items[i] = storeRecordToPosting(r)
		}
		nURL := ""
		if nextOff+len(more) < curTotal {
			nURL = localNextHistoryURL(nextOff + len(more))
		}
		return pageResult[generated.Posting]{Items: items, Cursor: nURL}, nil
	}

	listing := boxListing
	listing.payload = boxPayload(resp)
	return true, listing.writePages(cmd, mail.BoxSource(resp), seed, request, c.page != "", localReader)
}

func boxSummary(count int, name string) string {
	return fmt.Sprintf("%d %s in %s", count, threadNoun(count), name)
}

// boxPayload answers with the box HEY served, its postings replaced by the ones the
// listing read and its cursor by the one the next read carries on from. next_page is that
// cursor on its own, which is what --page takes; next_history_url keeps the whole URL.
func boxPayload(box *generated.BoxShowResponse) func(mail.Source, []sourcePostingOutput, string, int) any {
	return func(_ mail.Source, postings []sourcePostingOutput, nextPage string, _ int) any {
		served := *box
		served.NextHistoryUrl = nextPage
		return boxOutput{BoxShowResponse: served, Postings: postings, NextPage: boxPageCursor(nextPage)}
	}
}

// boxPageArgument reads what --page was given. A box's cursor is served inside
// next_history_url, so the URL is accepted as readily as the cursor itself — and only the
// cursor is ever sent anywhere.
func boxPageArgument(page string) string {
	if cursor := boxPageCursor(page); cursor != "" {
		return cursor
	}
	return page
}

func boxPageCursor(nextHistoryURL string) string {
	parsed, err := url.Parse(nextHistoryURL)
	if err != nil {
		return ""
	}
	return parsed.Query().Get("page")
}

// resolveBox fetches a box by name or ID at the page cursor. A name is any spelling
// boxKindFor knows — short name, kind or display name — and the same ones hey search --in
// and hey move --to take, or the name HEY lists a box under, a renamed one included.
func resolveBox(ctx context.Context, nameOrID, page string) (*generated.BoxShowResponse, error) {
	if id, err := strconv.ParseInt(nameOrID, 10, 64); err == nil {
		return resolveBoxByID(ctx, id, page)
	}

	kind := boxKindFor(nameOrID)
	if resp, named, err := readNamedBox(ctx, kind, page); named {
		return resp, err
	}

	// Any other box is found in the list, by the kind or the name HEY serves for it.
	result, err := sdk.Boxes().List(ctx)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}

	if result != nil {
		for _, b := range *result {
			if boxKindFor(b.Kind) == kind || boxKindFor(b.Name) == kind {
				return readListedBox(ctx, b, page)
			}
		}
	}

	return nil, errBoxNotFound(nameOrID)
}

// resolveBoxByID reads a box found in the box list on the route its kind names, like a
// box given by name, and falls back to /boxes/{id} for an ID the list does not contain,
// such as one of another linked account's boxes.
func resolveBoxByID(ctx context.Context, id int64, page string) (*generated.BoxShowResponse, error) {
	result, err := sdk.Boxes().List(ctx)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}

	if result != nil {
		for _, b := range *result {
			if b.Id == id {
				return readListedBox(ctx, b, page)
			}
		}
	}

	return readBoxByID(ctx, id, page)
}

// readListedBox reads a box found in the box list on the route its kind names, whether it
// was found by its ID or by a name of the user's own. The pages after the first are read
// there whatever the first came from (mail.ReadPage dispatches on the kind), and
// /boxes/{id} orders the Feed, the Paper Trail and Bubble Up differently, so a first page
// read there would repeat or skip threads on the second. Only a kind with no route of its
// own is read from /boxes/{id}.
func readListedBox(ctx context.Context, box generated.Box, page string) (*generated.BoxShowResponse, error) {
	if resp, named, err := readNamedBox(ctx, box.Kind, page); named {
		return resp, err
	}
	return readBoxByID(ctx, box.Id, page)
}

func readBoxByID(ctx context.Context, id int64, page string) (*generated.BoxShowResponse, error) {
	var cursor *string
	if page != "" {
		cursor = &page
	}
	resp, err := sdk.Boxes().Get(ctx, id, &generated.GetBoxParams{Page: cursor})
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	return resp, nil
}

// readNamedBox reads a box HEY has a route of its own for, through the same table
// mail.ReadPage reads its later pages from. named is false for any other kind, which only
// /boxes/{id} serves.
func readNamedBox(ctx context.Context, kind, page string) (*generated.BoxShowResponse, bool, error) {
	resp, named, err := mail.ReadNamedBox(ctx, sdk, kind, page)
	if err != nil {
		return nil, named, apierr.FromSDK(err)
	}
	return resp, named, nil
}
