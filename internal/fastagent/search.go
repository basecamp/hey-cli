package fastagent

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
)

type parsedSearchFilter struct {
	RawQuery       string
	FTSQuery       string
	Tokens         []string
	SenderHint     string
	BoxKind        string
	LabelName      string
	UnreadOnly     bool
	ReadOnly       bool
	HasAttachments bool
	FileExtHint    string
	Conceptual     bool
}

var (
	reStructuredFrom  = regexp.MustCompile(`(?i)\bfrom:([^\s]+)`)
	reStructuredIn    = regexp.MustCompile(`(?i)\bin:([^\s]+)`)
	reStructuredLabel = regexp.MustCompile(`(?i)\blabel:("[^"]+"|[^\s]+)`)
	reHasAttach       = regexp.MustCompile(`(?i)\bhas:attachments?\b`)
	reIsUnread        = regexp.MustCompile(`(?i)\bis:unread\b`)
	reIsRead          = regexp.MustCompile(`(?i)\bis:read\b`)
)

func parseSearchQuery(raw string) parsedSearchFilter {
	f := parsedSearchFilter{RawQuery: strings.TrimSpace(raw)}
	work := f.RawQuery

	if m := reStructuredFrom.FindStringSubmatch(work); len(m) == 2 {
		f.SenderHint = strings.Trim(m[1], `"'`)
		work = reStructuredFrom.ReplaceAllString(work, " ")
	}
	if m := reStructuredIn.FindStringSubmatch(work); len(m) == 2 {
		if bk := NormalizeBoxTarget(m[1]); bk != "" {
			f.BoxKind = bk
		}
		work = reStructuredIn.ReplaceAllString(work, " ")
	}
	if m := reStructuredLabel.FindStringSubmatch(work); len(m) == 2 {
		f.LabelName = strings.Trim(m[1], `"'`)
		work = reStructuredLabel.ReplaceAllString(work, " ")
	}
	if reHasAttach.MatchString(work) {
		f.HasAttachments = true
		work = reHasAttach.ReplaceAllString(work, " ")
	}
	if reIsUnread.MatchString(work) {
		f.UnreadOnly = true
		work = reIsUnread.ReplaceAllString(work, " ")
	}
	if reIsRead.MatchString(work) {
		f.ReadOnly = true
		work = reIsRead.ReplaceAllString(work, " ")
	}

	// Natural-language filter extraction.
	lower := strings.ToLower(strings.TrimSpace(work))
	lower = stripLeadingQueryVerb(lower)

	// Extract trailing/embedded "in <box>" if present.
	for _, boxPhrase := range []struct {
		phrase string
		kind   string
	}{
		{"in the feed", "feedbox"},
		{"in feedbox", "feedbox"},
		{"in feed", "feedbox"},
		{"in paper trail", "trailbox"},
		{"in trailbox", "trailbox"},
		{"in trail", "trailbox"},
		{"in reply later", "laterbox"},
		{"in laterbox", "laterbox"},
		{"in set aside", "asidebox"},
		{"in asidebox", "asidebox"},
		{"in imbox", "imbox"},
		{"in inbox", "imbox"},
		{"in bubble up", "bubblebox"},
		{"in bubblebox", "bubblebox"},
	} {
		if strings.Contains(lower, boxPhrase.phrase) {
			if f.BoxKind == "" {
				f.BoxKind = boxPhrase.kind
			}
			lower = strings.ReplaceAll(lower, boxPhrase.phrase, " ")
		}
	}

	// Extract "from <sender/domain>" when not already captured via from:
	if f.SenderHint == "" {
		if idx := strings.Index(lower, " from "); idx >= 0 || strings.HasPrefix(lower, "from ") {
			start := idx + 6
			if strings.HasPrefix(lower, "from ") {
				start = 5
			}
			rest := strings.TrimSpace(lower[start:])
			// Stop at common trailing prepositions/clauses.
			for _, stop := range []string{" to ", " into ", " as ", " about ", " regarding ", " with ", " in ", " labeled ", " that "} {
				if si := strings.Index(rest, stop); si > 0 {
					rest = rest[:si]
				}
			}
			rest = strings.TrimSpace(strings.Trim(rest, `"'?.!`))
			if rest != "" {
				f.SenderHint = rest
				if strings.HasPrefix(lower, "from ") {
					lower = strings.TrimSpace(lower[5+len(rest):])
				} else {
					lower = strings.TrimSpace(lower[:idx] + " " + lower[start+len(rest):])
				}
			}
		}
	}

	// Extract "labeled <name>" / "with label <name>".
	if f.LabelName == "" {
		for _, pfx := range []string{"with label ", "labeled ", "label "} {
			if idx := strings.Index(lower, pfx); idx >= 0 {
				rest := strings.TrimSpace(lower[idx+len(pfx):])
				rest = strings.Trim(rest, `"'?.!`)
				if rest != "" {
					f.LabelName = rest
					lower = strings.TrimSpace(lower[:idx])
					break
				}
			}
		}
	}

	// Detect unread/attachment/filetype hints while keeping file extension as search hint when helpful.
	tokens := extractSearchTokens(lower)
	var remaining []string
	for _, tok := range tokens {
		switch tok {
		case "unread", "unseen":
			f.UnreadOnly = true
		case "attachment", "attachments", "file", "files":
			f.HasAttachments = true
		case "pdf", "pdfs":
			f.HasAttachments = true
			f.FileExtHint = "pdf"
			remaining = append(remaining, "pdf")
		case "xlsx", "spreadsheet", "spreadsheets":
			f.HasAttachments = true
			if tok == "xlsx" {
				f.FileExtHint = "xlsx"
				remaining = append(remaining, "xlsx")
			}
		case "docx", "doc":
			f.HasAttachments = true
			f.FileExtHint = "docx"
			remaining = append(remaining, tok)
		case "csv":
			f.HasAttachments = true
			f.FileExtHint = "csv"
			remaining = append(remaining, "csv")
		case "email", "emails", "mail", "mails", "message", "messages", "thread", "threads", "me", "my", "all", "the", "any", "recent", "latest":
			// drop pure filler words for cleaner FTS queries
		case "about", "regarding", "concerning", "related", "to", "for", "of", "on", "with", "or", "and", "is", "are", "was", "in", "at", "by", "an", "a":
			f.Conceptual = true
		default:
			remaining = append(remaining, tok)
		}
	}

	f.Tokens = remaining
	f.FTSQuery = buildFTSANDQuery(remaining)
	if len(remaining) >= 3 || strings.ContainsAny(raw, "?") {
		f.Conceptual = true
	}
	return f
}

func stripLeadingQueryVerb(s string) string {
	for _, pfx := range []string{
		"can you find ", "please find ", "could you find ",
		"find me ", "show me ", "search for ", "look for ",
		"find ", "search ", "show ", "list ", "get ",
	} {
		if strings.HasPrefix(s, pfx) {
			return strings.TrimSpace(s[len(pfx):])
		}
	}
	return s
}

func extractSearchTokens(raw string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '@' || r == '.' || r == '-' || r == '_' {
			cur.WriteRune(unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func buildFTSANDQuery(tokens []string) string {
	if len(tokens) == 0 {
		return ""
	}
	parts := make([]string, 0, len(tokens))
	for _, t := range tokens {
		cleaned := cleanFTSToken(t)
		if cleaned != "" {
			parts = append(parts, cleaned)
		}
	}
	return strings.Join(parts, " ")
}

func buildFTSORQuery(tokens []string) string {
	if len(tokens) == 0 {
		return ""
	}
	parts := make([]string, 0, len(tokens))
	for _, t := range tokens {
		cleaned := cleanFTSToken(t)
		if cleaned != "" {
			parts = append(parts, cleaned)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " OR ")
}

func cleanFTSToken(t string) string {
	t = strings.TrimSpace(t)
	if t == "" {
		return ""
	}
	var sub []string
	var cur strings.Builder
	for _, r := range t {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else if cur.Len() > 0 {
			sub = append(sub, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		sub = append(sub, cur.String())
	}
	if len(sub) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(sub))
	for _, s := range sub {
		quoted = append(quoted, `"`+strings.ReplaceAll(s, `"`, `""`)+`"*`)
	}
	return strings.Join(quoted, " ")
}

func sanitizeFTSPlanQuery(raw string) string {
	// Preserve explicit uppercase OR between terms while quoting every individual token safely.
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	var out []string
	for _, f := range fields {
		if f == "OR" && len(out) > 0 && out[len(out)-1] != "OR" {
			out = append(out, "OR")
			continue
		}
		if tok := cleanFTSToken(f); tok != "" {
			out = append(out, tok)
		}
	}
	if len(out) > 0 && out[len(out)-1] == "OR" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, " ")
}

func (a *Agent) runFilteredSearch(ctx context.Context, f parsedSearchFilter, limit int) ([]PostingSummary, error) {
	if a.readDB == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 30
	}

	var folderID int64
	if f.LabelName != "" {
		if err := a.readDB.QueryRowContext(ctx, `SELECT id FROM folders WHERE lower(name) = lower(?) LIMIT 1`, f.LabelName).Scan(&folderID); err != nil || folderID == 0 {
			// Unknown label -> no matches.
			return []PostingSummary{}, nil //nolint:nilerr // unknown label yields empty matches rather than an error
		}
	}

	buildWhere := func(alias string) (string, []any) {
		var clauses []string
		var args []any
		if f.BoxKind == "bubblebox" {
			clauses = append(clauses, fmt.Sprintf("(%s.box_kind = 'bubblebox' OR %s.bubbled_up = 1)", alias, alias))
		} else if f.BoxKind != "" {
			clauses = append(clauses, fmt.Sprintf("%s.box_kind = ?", alias))
			args = append(args, f.BoxKind)
		}
		if f.UnreadOnly {
			clauses = append(clauses, fmt.Sprintf("%s.seen = 0", alias))
		} else if f.ReadOnly {
			clauses = append(clauses, fmt.Sprintf("%s.seen = 1", alias))
		}
		if f.HasAttachments {
			clauses = append(clauses, fmt.Sprintf("%s.has_attachments = 1", alias))
		}
		if f.SenderHint != "" {
			like := "%" + escapeSQLiteLike(strings.ToLower(f.SenderHint)) + "%"
			clauses = append(clauses, fmt.Sprintf("(lower(%s.sender_name) LIKE ? ESCAPE '\\' OR lower(%s.alternative_sender_name) LIKE ? ESCAPE '\\' OR lower(%s.sender_email) LIKE ? ESCAPE '\\')", alias, alias, alias))
			args = append(args, like, like, like)
		}
		if folderID != 0 {
			clauses = append(clauses, fmt.Sprintf("EXISTS (SELECT 1 FROM posting_folders pf WHERE pf.posting_id = %s.id AND pf.folder_id = ?)", alias))
			args = append(args, folderID)
		}
		if len(clauses) == 0 {
			return "", nil
		}
		return " AND " + strings.Join(clauses, " AND "), args
	}

	runFTS := func(ftsExpr string) ([]PostingSummary, error) {
		extraWhere, extraArgs := buildWhere("p")
		hasSelectiveFilter := f.SenderHint != "" || f.UnreadOnly || f.ReadOnly || folderID != 0 || (f.BoxKind != "" && f.BoxKind != "imbox")
		if hasSelectiveFilter {
			// Selective metadata filters (sender, unread, label, non-imbox box) narrow postings
			// to a small candidate set quickly; intersect with FTS5 only on those candidate topics.
			return a.runPostingsFirstFTS(ctx, ftsExpr, extraWhere, extraArgs, limit)
		}
		return a.runBoundedFTS(ctx, ftsExpr, extraWhere, extraArgs, limit)
	}

	if f.FTSQuery != "" {
		rows, err := runFTS(f.FTSQuery)
		if err == nil && len(rows) > 0 {
			return rows, nil
		}
		if len(f.Tokens) >= 2 {
			if orExpr := buildFTSORQuery(f.Tokens); orExpr != "" {
				rows, err = runFTS(orExpr)
				if err == nil && len(rows) > 0 {
					return rows, nil
				}
			}
		}
		// If file extension hint + sender yielded no FTS match, try metadata-only attachment filter if SenderHint is set.
		if f.FileExtHint != "" && f.SenderHint == "" && f.BoxKind == "" {
			return []PostingSummary{}, nil
		}
		if f.FileExtHint == "" {
			return []PostingSummary{}, nil
		}
	}

	// Structured-only query (e.g. unread, from <sender>, in <box>, attachments from <sender>, label:<name>).
	extraWhere, extraArgs := buildWhere("p")
	if extraWhere == "" {
		return []PostingSummary{}, nil
	}
	query := `
		SELECT p.id, p.topic_id, p.box_kind, p.subject, p.summary,
			COALESCE(NULLIF(trim(p.alternative_sender_name), ''), p.sender_name), p.sender_email, p.seen, p.bubbled_up, p.active_at, p.has_attachments
		FROM postings p
		WHERE 1=1` + extraWhere + `
		ORDER BY p.active_at DESC, p.id DESC
		LIMIT ?`
	extraArgs = append(extraArgs, limit)
	return queryPostingSummaries(ctx, a.readDB, query, extraArgs...)
}

func (a *Agent) executeQueryPlan(ctx context.Context, plan ConceptualPlan, limit int) []PostingSummary {
	if a.readDB == nil {
		return nil
	}
	if limit <= 0 {
		limit = 40
	}
	seenID := make(map[int64]bool)
	var out []PostingSummary

	var baseClauses []string
	var baseArgs []any
	if bk := NormalizeBoxTarget(plan.BoxKind); bk != "" {
		if bk == "bubblebox" {
			baseClauses = append(baseClauses, "(p.box_kind = 'bubblebox' OR p.bubbled_up = 1)")
		} else {
			baseClauses = append(baseClauses, "p.box_kind = ?")
			baseArgs = append(baseArgs, bk)
		}
	}
	if plan.DateFrom != "" {
		baseClauses = append(baseClauses, "substr(p.active_at, 1, 10) >= ?")
		baseArgs = append(baseArgs, plan.DateFrom)
	}
	if plan.DateTo != "" {
		baseClauses = append(baseClauses, "substr(p.active_at, 1, 10) <= ?")
		baseArgs = append(baseArgs, plan.DateTo)
	}
	if plan.HasAttachments {
		baseClauses = append(baseClauses, "p.has_attachments = 1")
	}
	if len(plan.SenderHints) > 0 {
		var sOr []string
		for _, sh := range plan.SenderHints {
			sh = strings.ToLower(strings.TrimSpace(sh))
			if sh == "" {
				continue
			}
			like := "%" + escapeSQLiteLike(sh) + "%"
			sOr = append(sOr, "(lower(p.sender_name) LIKE ? ESCAPE '\\' OR lower(p.alternative_sender_name) LIKE ? ESCAPE '\\' OR lower(p.sender_email) LIKE ? ESCAPE '\\')")
			baseArgs = append(baseArgs, like, like, like)
		}
		if len(sOr) > 0 {
			baseClauses = append(baseClauses, "("+strings.Join(sOr, " OR ")+")")
		}
	}
	extraSQL := ""
	if len(baseClauses) > 0 {
		extraSQL = " AND " + strings.Join(baseClauses, " AND ")
	}

	if len(plan.Queries) > 0 {
		hasSelectiveFilter := len(plan.SenderHints) > 0 || plan.DateFrom != "" || plan.DateTo != "" || (plan.BoxKind != "" && NormalizeBoxTarget(plan.BoxKind) != "imbox")
		for _, rawQ := range plan.Queries {
			if len(out) >= limit {
				break
			}
			fts := sanitizeFTSPlanQuery(rawQ)
			if fts == "" {
				continue
			}
			var rows []PostingSummary
			var err error
			if hasSelectiveFilter {
				rows, err = a.runPostingsFirstFTS(ctx, fts, extraSQL, baseArgs, limit-len(out))
			} else {
				rows, err = a.runBoundedFTS(ctx, fts, extraSQL, baseArgs, limit-len(out))
			}
			if err != nil {
				continue
			}
			for _, r := range rows {
				if !seenID[r.ID] {
					seenID[r.ID] = true
					out = append(out, r)
				}
			}
		}
	} else if extraSQL != "" {
		query := `
			SELECT p.id, p.topic_id, p.box_kind, p.subject, p.summary,
				COALESCE(NULLIF(trim(p.alternative_sender_name), ''), p.sender_name), p.sender_email, p.seen, p.bubbled_up, p.active_at, p.has_attachments
			FROM postings p
			WHERE 1=1` + extraSQL + `
			ORDER BY p.active_at DESC, p.id DESC
			LIMIT ?`
		args := append(append([]any(nil), baseArgs...), limit)
		rows, err := queryPostingSummaries(ctx, a.readDB, query, args...)
		if err == nil {
			out = append(out, rows...)
		}
	}
	return out
}

// Search executes Tier 0 FTS5 + filter search, falling back to Tier 1 query plan if configured/active,
// and returning an escalation signal + pre-injected context if conceptual search yields no hits.
func (a *Agent) Search(ctx context.Context, req SearchRequest) SearchResponse {
	start := time.Now()
	limit := req.Limit
	if limit <= 0 {
		limit = 30
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return SearchResponse{
			OK:         true,
			Tier:       0,
			Query:      query,
			Summary:    "Empty search query.",
			PostingIDs: []int64{},
			Items:      []PostingSummary{},
			LatencyMs:  elapsedMs(start),
		}
	}

	parsed := parseSearchQuery(query)
	rows, err := a.runFilteredSearch(ctx, parsed, limit)
	if err != nil {
		return SearchResponse{
			OK:        false,
			Tier:      0,
			Query:     query,
			Error:     err.Error(),
			LatencyMs: elapsedMs(start),
		}
	}

	plan := &ConceptualPlan{
		BoxKind:        parsed.BoxKind,
		HasAttachments: parsed.HasAttachments,
	}
	if parsed.FTSQuery != "" {
		plan.Queries = []string{parsed.FTSQuery}
	}
	if parsed.SenderHint != "" {
		plan.SenderHints = []string{parsed.SenderHint}
	}

	if len(rows) > 0 {
		ids := make([]int64, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		return SearchResponse{
			OK:         true,
			Tier:       0,
			Escalate:   false,
			Query:      query,
			Summary:    buildSearchSummary(parsed, len(rows)),
			PostingIDs: ids,
			Items:      rows,
			Plan:       plan,
			LatencyMs:  elapsedMs(start),
		}
	}

	// Tier 1 query-plan expansion when Tier 0 returned 0 hits and local LLM is active.
	if req.UseTier1 || parsed.Conceptual || len(parsed.Tokens) >= 2 {
		if tier1Plan, ok, _ := a.tier1SearchPlan(ctx, req, query); ok && tier1Plan != nil {
			planRows := a.executeQueryPlan(ctx, tier1Plan.ConceptualPlan, limit)
			if len(planRows) > 0 {
				ids := make([]int64, len(planRows))
				for i, r := range planRows {
					ids[i] = r.ID
				}
				return SearchResponse{
					OK:         true,
					Tier:       1,
					Escalate:   false,
					Query:      query,
					Summary:    tier1Plan.Summary,
					PostingIDs: ids,
					Items:      planRows,
					Plan:       &tier1Plan.ConceptualPlan,
					LatencyMs:  elapsedMs(start),
				}
			}
		}
	}

	// If conceptual / multi-word query still had 0 hits, signal Tier 2 escalation with pre-injected context.
	if parsed.Conceptual {
		pre := a.BuildEscalationContext(ctx, query, TurnContext{})
		return SearchResponse{
			OK:         true,
			Tier:       2,
			Escalate:   true,
			Query:      query,
			Summary:    "No direct local keyword matches; escalating to deep search.",
			PostingIDs: []int64{},
			Items:      []PostingSummary{},
			Plan:       plan,
			Context:    pre,
			LatencyMs:  elapsedMs(start),
		}
	}

	return SearchResponse{
		OK:         true,
		Tier:       0,
		Escalate:   false,
		Query:      query,
		Summary:    fmt.Sprintf("No matching emails found for %q.", query),
		PostingIDs: []int64{},
		Items:      []PostingSummary{},
		Plan:       plan,
		LatencyMs:  elapsedMs(start),
	}
}

func buildSearchSummary(f parsedSearchFilter, count int) string {
	var parts []string
	if f.UnreadOnly {
		parts = append(parts, "unread")
	}
	if f.HasAttachments {
		if f.FileExtHint != "" {
			parts = append(parts, strings.ToUpper(f.FileExtHint)+" attachments")
		} else {
			parts = append(parts, "attachments")
		}
	}
	if len(f.Tokens) > 0 {
		parts = append(parts, fmt.Sprintf("%q", strings.Join(f.Tokens, " ")))
	}
	if f.SenderHint != "" {
		parts = append(parts, "from "+f.SenderHint)
	}
	if f.BoxKind != "" {
		parts = append(parts, "in "+HumanBoxName(f.BoxKind))
	}
	if f.LabelName != "" {
		parts = append(parts, "labeled "+f.LabelName)
	}
	desc := strings.Join(parts, " ")
	if desc == "" {
		desc = f.RawQuery
	}
	if count == 1 {
		return fmt.Sprintf("Found 1 match for %s.", desc)
	}
	return fmt.Sprintf("Found %d matches for %s.", count, desc)
}

func (a *Agent) runBoundedFTS(ctx context.Context, ftsExpr, extraWhere string, extraArgs []any, limit int) ([]PostingSummary, error) {
	candLimit := limit * 8
	if candLimit < 200 {
		candLimit = 200
	}
	if candLimit > 500 {
		candLimit = 500
	}
	query := `
		WITH fts_cands AS MATERIALIZED (
			SELECT rowid AS topic_id, bm25(mail_fts) AS score
			FROM mail_fts
			WHERE mail_fts MATCH ?
			ORDER BY rowid DESC
			LIMIT ?
		)
		SELECT p.id, p.topic_id, p.box_kind, p.subject, p.summary,
			COALESCE(NULLIF(trim(p.alternative_sender_name), ''), p.sender_name), p.sender_email, p.seen, p.bubbled_up, p.active_at, p.has_attachments
		FROM fts_cands c
		JOIN postings p ON p.topic_id = c.topic_id
		WHERE 1=1` + extraWhere + `
		ORDER BY c.score, p.active_at DESC, p.id DESC
		LIMIT ?`
	args := make([]any, 0, 3+len(extraArgs))
	args = append(args, ftsExpr, candLimit)
	args = append(args, extraArgs...)
	args = append(args, limit)
	rows, err := queryPostingSummaries(ctx, a.readDB, query, args...)
	if err != nil || len(rows) > 0 || extraWhere == "" {
		return rows, err
	}
	// If top recent FTS hits were all filtered out by extraWhere (e.g. box_kind='imbox'),
	// stream mail_fts in rowid DESC order without computing bm25 across thousands of rows
	// and stop as soon as `limit` matching postings are collected.
	streamQuery := `
		SELECT p.id, p.topic_id, p.box_kind, p.subject, p.summary,
			COALESCE(NULLIF(trim(p.alternative_sender_name), ''), p.sender_name), p.sender_email, p.seen, p.bubbled_up, p.active_at, p.has_attachments
		FROM mail_fts
		JOIN postings p ON p.topic_id = mail_fts.rowid
		WHERE mail_fts MATCH ?` + extraWhere + `
		ORDER BY mail_fts.rowid DESC
		LIMIT ?`
	streamArgs := make([]any, 0, 2+len(extraArgs))
	streamArgs = append(streamArgs, ftsExpr)
	streamArgs = append(streamArgs, extraArgs...)
	streamArgs = append(streamArgs, limit)
	return queryPostingSummaries(ctx, a.readDB, streamQuery, streamArgs...)
}

// ftsExprBranches parses a sanitized FTS5 query (e.g. `"a"* "b"*` or `"a"* OR "b"*`)
// into OR-branches of AND lowercase tokens.
func ftsExprBranches(ftsExpr string) [][]string {
	parts := strings.Split(ftsExpr, " OR ")
	var branches [][]string
	for _, part := range parts {
		var toks []string
		for _, field := range strings.Fields(part) {
			tok := strings.TrimSpace(field)
			tok = strings.TrimSuffix(tok, "*")
			tok = strings.Trim(tok, `"`)
			tok = strings.ReplaceAll(tok, `""`, `"`)
			tok = strings.ToLower(tok)
			if tok != "" {
				toks = append(toks, tok)
			}
		}
		if len(toks) > 0 {
			branches = append(branches, toks)
		}
	}
	return branches
}

func textMatchesFTSBranches(text string, branches [][]string) bool {
	if len(branches) == 0 {
		return true
	}
	low := strings.ToLower(text)
	for _, andToks := range branches {
		allMatch := true
		for _, tok := range andToks {
			if !strings.Contains(low, tok) {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true
		}
	}
	return false
}

func (a *Agent) runPostingsFirstFTS(ctx context.Context, ftsExpr, extraWhere string, extraArgs []any, limit int) ([]PostingSummary, error) {
	candLimit := limit * 12
	if candLimit < 250 {
		candLimit = 250
	}
	if candLimit > 500 {
		candLimit = 500
	}
	pQuery := `
		SELECT p.id, p.topic_id, p.box_kind, p.subject, p.summary,
			COALESCE(NULLIF(trim(p.alternative_sender_name), ''), p.sender_name), p.sender_name, p.sender_email, p.seen, p.bubbled_up, p.active_at, p.has_attachments
		FROM postings p
		WHERE p.topic_id > 0` + extraWhere + `
		ORDER BY p.active_at DESC, p.id DESC
		LIMIT ?`
	pArgs := make([]any, 0, len(extraArgs)+1)
	pArgs = append(pArgs, extraArgs...)
	pArgs = append(pArgs, candLimit)
	type postingCandidate struct {
		summary         PostingSummary
		canonicalSender string
	}
	pRows, err := a.readDB.QueryContext(ctx, pQuery, pArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = pRows.Close() }()
	cands := make([]postingCandidate, 0)
	for pRows.Next() {
		var c postingCandidate
		var seen, bubbled, hasAtt int
		if scanErr := pRows.Scan(
			&c.summary.ID, &c.summary.TopicID, &c.summary.BoxKind, &c.summary.Subject, &c.summary.Summary,
			&c.summary.SenderName, &c.canonicalSender, &c.summary.SenderEmail, &seen, &bubbled, &c.summary.ActiveAt, &hasAtt,
		); scanErr != nil {
			return nil, scanErr
		}
		c.summary.Seen = seen != 0
		c.summary.BubbledUp = bubbled != 0
		c.summary.HasAttachments = hasAtt != 0
		cands = append(cands, c)
	}
	if err := pRows.Err(); err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		return []PostingSummary{}, nil
	}

	branches := ftsExprBranches(ftsExpr)
	if len(branches) == 0 {
		n := min(len(cands), limit)
		out := make([]PostingSummary, n)
		for i := range n {
			out[i] = cands[i].summary
		}
		return out, nil
	}

	matchedTopic := make(map[int64]bool, len(cands))
	var needEntryCheck []int64
	seenNeed := make(map[int64]bool, len(cands))
	for _, c := range cands {
		p := c.summary
		meta := p.Subject + " " + p.Summary + " " + p.SenderName + " " + c.canonicalSender + " " + p.SenderEmail
		if textMatchesFTSBranches(meta, branches) {
			matchedTopic[p.TopicID] = true
		} else if !seenNeed[p.TopicID] {
			seenNeed[p.TopicID] = true
			needEntryCheck = append(needEntryCheck, p.TopicID)
		}
	}

	if len(needEntryCheck) > 0 && len(matchedTopic) < limit {
		placeholders := make([]string, len(needEntryCheck))
		args := make([]any, 0, len(needEntryCheck)+8)
		for i, tid := range needEntryCheck {
			placeholders[i] = "?"
			args = append(args, tid)
		}
		var orSQL []string
		for _, andToks := range branches {
			var andSQL []string
			for _, tok := range andToks {
				like := "%" + escapeSQLiteLike(tok) + "%"
				andSQL = append(andSQL, "(lower(e.subject) LIKE ? ESCAPE '\\' OR lower(e.sender_name) LIKE ? ESCAPE '\\' OR lower(e.alternative_sender_name) LIKE ? ESCAPE '\\' OR lower(e.sender_email) LIKE ? ESCAPE '\\' OR lower(e.body_text) LIKE ? ESCAPE '\\')")
				args = append(args, like, like, like, like, like)
			}
			if len(andSQL) > 0 {
				orSQL = append(orSQL, "("+strings.Join(andSQL, " AND ")+")")
			}
		}
		//nolint:gosec // placeholders and orSQL contain only literal "?" markers and static column predicates
		eQuery := `
			SELECT DISTINCT e.topic_id
			FROM entries e
			WHERE e.topic_id IN (` + strings.Join(placeholders, ",") + `)
			  AND (` + strings.Join(orSQL, " OR ") + `)`
		rows, eErr := a.readDB.QueryContext(ctx, eQuery, args...)
		if eErr != nil {
			return nil, eErr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var tid int64
			if scanErr := rows.Scan(&tid); scanErr != nil {
				return nil, scanErr
			}
			matchedTopic[tid] = true
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	out := make([]PostingSummary, 0, limit)
	for _, c := range cands {
		if matchedTopic[c.summary.TopicID] {
			out = append(out, c.summary)
			if len(out) >= limit {
				break
			}
		}
	}
	if len(out) == 0 && len(cands) == candLimit {
		return a.runBoundedFTS(ctx, ftsExpr, extraWhere, extraArgs, limit)
	}
	return out, nil
}

func queryPostingSummaries(ctx context.Context, db *sql.DB, query string, args ...any) ([]PostingSummary, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]PostingSummary, 0)
	for rows.Next() {
		var p PostingSummary
		var seen, bubbled, hasAtt int
		if scanErr := rows.Scan(
			&p.ID, &p.TopicID, &p.BoxKind, &p.Subject, &p.Summary,
			&p.SenderName, &p.SenderEmail, &seen, &bubbled, &p.ActiveAt, &hasAtt,
		); scanErr != nil {
			return nil, scanErr
		}
		p.Seen = seen != 0
		p.BubbledUp = bubbled != 0
		p.HasAttachments = hasAtt != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

func escapeSQLiteLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func elapsedMs(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000.0
}
