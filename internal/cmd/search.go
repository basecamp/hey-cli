package cmd

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/store"
)

const maxSearchPages = 100

var searchYearPattern = regexp.MustCompile(`^20\d{2}$`)

// searchAttachmentKinds is what `hey search filters` lists under attachments.
var searchAttachmentKinds = []string{"any", "images", "pdfs", "calendar_invites", "documents", "spreadsheets", "presentations", "media", "zip_files"}

type searchCommand struct {
	cmd *cobra.Command

	required   string
	any        string
	none       string
	exact      string
	from       string
	to         string
	subject    string
	date       string
	in         string
	label      string
	attachment string
	page       int
	all        bool
}

type searchResult struct {
	ID        int64             `json:"id,omitempty"`
	TopicID   int64             `json:"topic_id"`
	Subject   string            `json:"subject"`
	UpdatedAt time.Time         `json:"updated_at,omitempty"`
	Messages  []generated.Entry `json:"messages"`
}

func newSearchCommand() *searchCommand {
	searchCommand := &searchCommand{}
	searchCommand.cmd = &cobra.Command{
		Use:   "search [query]",
		Short: "Search email threads and messages",
		Long:  "Search email threads and matching messages. Combine an optional free-text query with advanced refinements.",
		Annotations: map[string]string{
			"agent_notes": "Returns one result per thread. id is the box item ID for organization actions, omitted when you have no box item for the thread; topic_id opens the thread, and messages contains the matching message summaries. topic_id also works with hey reply and hey forward. Each result also carries subject and updated_at, and each message its message id, creator, created_at and summary. " +
				"Use `hey search filters` to discover box, date, label, and attachment values. It lists years from 2020 to this one, and the CLI refuses any year but 20xx. " +
				"An unrecognized --in, --date or --attachment is refused as a usage error naming the values it accepts, before any search is sent; for --in that includes Set Aside, Reply Later, Bubble Up and a name no box has, never not_found. An --in spelling other than a short name or a kind, such as a display name, costs one box list read. --label is not checked, so read hey search filters when unsure of a label. " +
				"--all stops after 100 pages, and the notice then names the --page value to continue from.",
		},
		Example: `  hey search "quarterly planning"
  hey search --from jane@example.com --date last_30_days
  hey search --subject invoice --attachment pdfs --all
  hey search filters --json`,
		RunE: searchCommand.run,
		Args: cobra.MaximumNArgs(1),
	}

	flags := searchCommand.cmd.Flags()
	flags.StringVar(&searchCommand.required, "required", "", "Words that must all appear")
	flags.StringVar(&searchCommand.any, "any", "", "Words where at least one must appear")
	flags.StringVar(&searchCommand.none, "none", "", "Words that must not appear")
	flags.StringVar(&searchCommand.exact, "exact", "", "Exact phrase that must appear")
	flags.StringVar(&searchCommand.from, "from", "", "Sender name or email address")
	flags.StringVar(&searchCommand.to, "to", "", "Recipient name or email address")
	flags.StringVar(&searchCommand.subject, "subject", "", "Words in the subject")
	flags.StringVar(&searchCommand.date, "date", "", "Date range: last_7_days, last_30_days, last_90_days, or year")
	flags.StringVar(&searchCommand.in, "in", "", "Box: imbox, feed, papertrail, or trash (or the kind or name of one of those three boxes)")
	flags.StringVar(&searchCommand.label, "label", "", "Label name")
	flags.StringVar(&searchCommand.attachment, "attachment", "", "Attachment kind: any, images, pdfs, calendar_invites, documents, spreadsheets, presentations, media, or zip_files")
	flags.IntVar(&searchCommand.page, "page", 1, "Results page")
	flags.BoolVar(&searchCommand.all, "all", false, "Fetch up to 100 results pages from --page onward")

	searchCommand.cmd.AddCommand(newSearchFiltersCommand().cmd)
	return searchCommand
}

func (c *searchCommand) run(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}

	params := c.params(args)
	if !hasSearchCriteria(params) {
		return apierr.ErrUsage("provide a query or at least one search refinement")
	}
	if err := validateSearchParams(&params); err != nil {
		return err
	}
	if params.In != "" {
		in, err := resolveSearchIn(cmd.Context(), params.In)
		if err != nil {
			return err
		}
		params.In = in
	}

	if results, pagesFetched, truncated, handled, err := c.tryLocalSearch(cmd, params); err != nil {
		return err
	} else if handled {
		return c.writeSearchResponse(cmd, params.Page, pagesFetched, truncated, results)
	}

	read := searchPageReader(params)
	first, err := read(cmd.Context(), strconv.Itoa(params.Page))
	if err != nil {
		return err
	}
	collected, err := collectPages(cmd.Context(), first, pageRequest{All: c.all, MaxPages: maxSearchPages}, read)
	if err != nil {
		return err
	}
	results := makeSearchResults(collected.Items)
	return c.writeSearchResponse(cmd, params.Page, collected.Read, collected.Truncated, results)
}

func (c *searchCommand) writeSearchResponse(cmd *cobra.Command, startPage, pagesFetched int, truncated bool, results []searchResult) error {
	notice := searchTruncationNotice(startPage, pagesFetched, truncated)
	if writer.IsStyled() {
		printSearchResults(cmd, results)
		if notice != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "\n%s\n", notice)
		}
		return nil
	}
	if stderrNotice := paginationNoticeForStderr(writer.EffectiveFormat(), notice); stderrNotice != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), stderrNotice)
	}
	return writeOK(results,
		output.WithSummary(searchSummary(len(results))),
		output.WithNotice(notice),
		output.WithMeta("page", startPage),
		output.WithMeta("pages_fetched", pagesFetched),
		output.WithBreadcrumbs(
			output.Breadcrumb{
				Action:      "read",
				Command:     "hey thread read <thread-id>",
				Description: "Read a matching email thread",
			},
		),
	)
}

func (c *searchCommand) tryLocalSearch(cmd *cobra.Command, params hey.SearchParams) ([]searchResult, int, bool, bool, error) {
	if params.In == searchTrash || params.Label != "" || params.Attachment != "" {
		return nil, 0, false, false, nil
	}
	s, accID, ok := canUseLocalStore(cmd)
	if !ok {
		return nil, 0, false, false, nil
	}
	defer func() { _ = s.Close() }()

	ctx := cmd.Context()
	if params.To != "" {
		missing, err := s.HasEntriesMissingRecipients(ctx, accID)
		if err != nil || missing {
			return nil, 0, false, false, nil
		}
	}
	st, err := s.Stats(ctx)
	if err != nil || st.FTSRows == 0 || st.TotalBoxes == 0 {
		return nil, 0, false, false, nil
	}
	if unsynced, err := s.AnyBoxUnsynced(ctx, accID); err != nil || unsynced {
		return nil, 0, false, false, nil
	}
	if unhydrated, err := s.HasUnhydratedTopics(ctx, accID); err != nil || unhydrated {
		return nil, 0, false, false, nil
	}

	q := store.SearchQuery{
		Query:       params.Query,
		Required:    params.Required,
		Any:         params.Any,
		None:        params.None,
		ExactPhrase: params.ExactPhrase,
		From:        params.From,
		To:          params.To,
		Subject:     params.Subject,
		Date:        params.Date,
		In:          params.In,
		AccountID:   accID,
		Page:        params.Page,
		Limit:       25,
	}

	posFTS, _ := store.BuildFTSMatchQuery(q)
	if posFTS == "" && (q.Query != "" || q.Required != "" || q.Any != "" || q.ExactPhrase != "" || q.Subject != "") {
		return []searchResult{}, 1, false, true, nil
	}

	var allMatches []store.SearchMatch
	pagesFetched := 0
	truncated := false
	for page := params.Page; ; page++ {
		q.Page = page
		matches, total, sErr := s.Search(ctx, q)
		if sErr != nil {
			return nil, 0, false, false, sErr
		}
		pagesFetched++
		allMatches = append(allMatches, matches...)
		if !c.all || len(matches) < q.Limit || page*q.Limit >= total || len(matches) == 0 {
			break
		}
		if pagesFetched >= maxSearchPages {
			truncated = true
			break
		}
	}

	results := make([]searchResult, 0, len(allMatches))
	for _, m := range allMatches {
		msgs := make([]generated.Entry, 0, len(m.Entries))
		for _, e := range m.Entries {
			msgs = append(msgs, generated.Entry{
				Id:                    e.ID,
				TopicId:               e.TopicID,
				Kind:                  e.Kind,
				Subject:               e.Subject,
				Summary:               e.Summary,
				AlternativeSenderName: e.AlternativeSenderName,
				AppUrl:                e.AppURL,
				CreatedAt:             parseRFC3339Time(e.CreatedAt),
				UpdatedAt:             parseRFC3339Time(e.UpdatedAt),
				Creator: generated.Contact{
					Id:           e.SenderContactID,
					Name:         e.SenderName,
					EmailAddress: e.SenderEmail,
				},
			})
		}
		results = append(results, searchResult{
			ID:        m.PostingID,
			TopicID:   m.TopicID,
			Subject:   m.Subject,
			UpdatedAt: parseRFC3339Time(m.UpdatedAt),
			Messages:  msgs,
		})
	}
	return results, pagesFetched, truncated, true, nil
}

func (c *searchCommand) params(args []string) hey.SearchParams {
	query := ""
	if len(args) == 1 {
		query = strings.TrimSpace(args[0])
	}
	return hey.SearchParams{
		Query:       query,
		Page:        c.page,
		Required:    strings.TrimSpace(c.required),
		Any:         strings.TrimSpace(c.any),
		None:        strings.TrimSpace(c.none),
		ExactPhrase: strings.TrimSpace(c.exact),
		From:        strings.TrimSpace(c.from),
		To:          strings.TrimSpace(c.to),
		Subject:     strings.TrimSpace(c.subject),
		Date:        strings.TrimSpace(c.date),
		In:          strings.TrimSpace(c.in),
		Label:       strings.TrimSpace(c.label),
		Attachment:  strings.TrimSpace(c.attachment),
	}
}

func hasSearchCriteria(params hey.SearchParams) bool {
	return params.Query != "" || params.Required != "" || params.Any != "" || params.None != "" ||
		params.ExactPhrase != "" || params.From != "" || params.To != "" || params.Subject != "" ||
		params.Date != "" || params.In != "" || params.Label != "" || params.Attachment != ""
}

// validateSearchParams refuses what HEY would misread before anything is sent. --in is
// resolved after it by resolveSearchIn, which may have to read the box list.
func validateSearchParams(params *hey.SearchParams) error {
	if params.Page < 1 {
		return apierr.ErrUsage("--page must be at least 1")
	}
	if params.Date != "" {
		switch params.Date {
		case "last_7_days", "last_30_days", "last_90_days":
		default:
			if !searchYearPattern.MatchString(params.Date) {
				return apierr.ErrUsage("--date must be last_7_days, last_30_days, last_90_days, or a four-digit year beginning with 20")
			}
		}
	}
	// HEY answers an unrecognized attachment kind with a 500, and the kinds are plural:
	// the search filters call them pdfs, images, zip_files.
	if params.Attachment != "" && !slices.Contains(searchAttachmentKinds, params.Attachment) {
		return apierr.ErrUsage("--attachment must be " + strings.Join(searchAttachmentKinds, ", "))
	}
	return nil
}

// searchPageReader reads one page of results. Search is the one list here that numbers
// its pages rather than handing out a cursor — `Search::Matches::Page` is a shim over
// geared_pagination — so the cursor it answers with is the next page's number.
func searchPageReader(params hey.SearchParams) pageReader[generated.SearchMatch] {
	return func(ctx context.Context, cursor string) (pageResult[generated.SearchMatch], error) {
		page, err := strconv.Atoi(cursor)
		if err != nil {
			return pageResult[generated.SearchMatch]{}, fmt.Errorf("unreadable search page %q: %w", cursor, err)
		}

		params.Page = page
		result, err := sdk.Search().Search(ctx, params)
		if err != nil {
			return pageResult[generated.SearchMatch]{}, apierr.FromSDK(err)
		}
		if result == nil {
			return pageResult[generated.SearchMatch]{}, nil
		}
		return pageResult[generated.SearchMatch]{Items: result.Matches, Cursor: strconv.Itoa(page + 1)}, nil
	}
}

func makeSearchResults(matches []generated.SearchMatch) []searchResult {
	results := make([]searchResult, 0, len(matches))
	for _, match := range matches {
		results = append(results, searchResult{
			ID:        match.PostingId,
			TopicID:   match.Topic.Id,
			Subject:   match.Topic.Name,
			UpdatedAt: match.Topic.UpdatedAt,
			Messages:  match.Entries,
		})
	}
	return results
}

func printSearchResults(cmd *cobra.Command, results []searchResult) {
	if len(results) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No matches found")
		return
	}

	table := newTable(cmd.OutOrStdout())
	table.addRow([]string{"ID", "Thread", "Message", "From", "Subject", "Match", "Date"})
	for _, result := range results {
		id := "—"
		if result.ID != 0 {
			id = fmt.Sprintf("%d", result.ID)
		}
		if len(result.Messages) == 0 {
			table.addRow([]string{id, fmt.Sprintf("%d", result.TopicID), "—", "", truncate(result.Subject, 36), "", formatDate(result.UpdatedAt)})
			continue
		}
		for _, message := range result.Messages {
			from := message.Creator.Name
			if from == "" {
				from = message.Creator.EmailAddress
			}
			if message.AlternativeSenderName != "" {
				from = message.AlternativeSenderName
			}
			table.addRow([]string{
				id,
				fmt.Sprintf("%d", result.TopicID),
				fmt.Sprintf("%d", message.Id),
				truncate(from, 24),
				truncate(result.Subject, 36),
				truncate(message.Summary, 50),
				formatDate(message.CreatedAt),
			})
		}
	}
	table.print()
}

func searchSummary(count int) string {
	return fmt.Sprintf("%d matching %s", count, threadNoun(count))
}

func searchTruncationNotice(startPage, pages int, truncated bool) string {
	if !truncated {
		return ""
	}
	return fmt.Sprintf("Search stopped after %d pages. Continue with --page %d.", pages, startPage+pages)
}

func paginationNoticeForStderr(format output.Format, notice string) string {
	if notice == "" || format == output.FormatJSON || format == output.FormatStyled {
		return ""
	}
	return "notice: " + notice
}
