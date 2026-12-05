package store

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var ftsWordPattern = regexp.MustCompile(`[\p{L}\p{N}_]+`)

// SanitizeFTSTokens extracts safe unicode61 word tokens from raw search text.
func SanitizeFTSTokens(raw string) []string {
	matches := ftsWordPattern.FindAllString(raw, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if m != "" {
			out = append(out, m)
		}
	}
	return out
}

// BuildFTSMatchQuery builds a sanitized positive FTS5 MATCH expression and an
// optional negative FTS5 MATCH expression (for --none) from q.
func BuildFTSMatchQuery(q SearchQuery) (positive string, negative string) {
	var posParts []string

	for _, tok := range SanitizeFTSTokens(q.Query) {
		posParts = append(posParts, quoteFTSTokenPrefix(tok))
	}
	for _, tok := range SanitizeFTSTokens(q.Required) {
		posParts = append(posParts, quoteFTSTokenPrefix(tok))
	}
	if anyTokens := SanitizeFTSTokens(q.Any); len(anyTokens) > 0 {
		orParts := make([]string, 0, len(anyTokens))
		for _, tok := range anyTokens {
			orParts = append(orParts, quoteFTSTokenPrefix(tok))
		}
		if len(orParts) == 1 {
			posParts = append(posParts, orParts[0])
		} else {
			posParts = append(posParts, "("+strings.Join(orParts, " OR ")+")")
		}
	}
	if phraseTokens := SanitizeFTSTokens(q.ExactPhrase); len(phraseTokens) > 0 {
		posParts = append(posParts, `"`+strings.Join(phraseTokens, " ")+`"`)
	}
	if subjTokens := SanitizeFTSTokens(q.Subject); len(subjTokens) > 0 {
		subjParts := make([]string, 0, len(subjTokens))
		for _, tok := range subjTokens {
			subjParts = append(subjParts, quoteFTSTokenPrefix(tok))
		}
		posParts = append(posParts, "subject : ("+strings.Join(subjParts, " AND ")+")")
	}

	if noneTokens := SanitizeFTSTokens(q.None); len(noneTokens) > 0 {
		negParts := make([]string, 0, len(noneTokens))
		for _, tok := range noneTokens {
			negParts = append(negParts, quoteFTSTokenPrefix(tok))
		}
		negative = strings.Join(negParts, " OR ")
	}

	return strings.Join(posParts, " AND "), negative
}

func quoteFTSTokenPrefix(tok string) string {
	return `"` + strings.ReplaceAll(tok, `"`, `""`) + `"*`
}

// Search executes an FTS5 + SQL search across postings and entries and returns
// one SearchMatch per matching thread plus the total count of matching threads.
func (s *Store) Search(ctx context.Context, q SearchQuery) ([]SearchMatch, int, error) {
	return s.searchWithNow(ctx, q, time.Now().UTC())
}

func (s *Store) searchWithNow(ctx context.Context, q SearchQuery, now time.Time) ([]SearchMatch, int, error) {
	page := q.Page
	if page < 1 {
		page = 1
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 25
	}
	offset := (page - 1) * limit

	posFTS, negFTS := BuildFTSMatchQuery(q)

	var cteClause string
	var fromClause string
	var orderClause string
	var args []any

	if posFTS != "" {
		cteClause = `
			WITH fts_hits AS MATERIALIZED (
				SELECT topic_id, bm25(mail_fts) AS rank
				FROM mail_fts
				WHERE mail_fts MATCH ?
			)
		`
		fromClause = `
			FROM fts_hits m
			JOIN postings p ON p.topic_id = m.topic_id
		`
		args = append(args, posFTS)
		orderClause = `ORDER BY MIN(m.rank) ASC, MAX(p.active_at) DESC, p.topic_id DESC`
	} else {
		fromClause = `FROM postings p`
		orderClause = `ORDER BY MAX(p.active_at) DESC, p.topic_id DESC`
	}

	where := []string{`p.topic_id > 0`, `p.kind <> 'bundle'`}
	if q.AccountID > 0 {
		where = append(where, `p.account_id = ?`)
		args = append(args, q.AccountID)
	}
	if negFTS != "" {
		where = append(where, `p.topic_id NOT IN (SELECT topic_id FROM mail_fts WHERE mail_fts MATCH ?)`)
		args = append(args, negFTS)
	}
	if boxKind := normalizeSearchBoxKind(q.In); boxKind != "" {
		where = append(where, `p.box_kind = ?`)
		args = append(args, boxKind)
	}
	if q.Subject != "" {
		like := "%" + EscapeSQLLike(q.Subject) + "%"
		where = append(where, `LOWER(p.subject) LIKE LOWER(?) ESCAPE '\'`)
		args = append(args, like)
	}
	if q.From != "" {
		like := "%" + EscapeSQLLike(q.From) + "%"
		where = append(where, `(
			LOWER(p.sender_name) LIKE LOWER(?) ESCAPE '\'
			OR LOWER(p.sender_email) LIKE LOWER(?) ESCAPE '\'
			OR LOWER(p.alternative_sender_name) LIKE LOWER(?) ESCAPE '\'
			OR EXISTS (
				SELECT 1 FROM entries ef
				WHERE ef.topic_id = p.topic_id AND (
					LOWER(ef.sender_name) LIKE LOWER(?) ESCAPE '\'
					OR LOWER(ef.sender_email) LIKE LOWER(?) ESCAPE '\'
					OR LOWER(ef.alternative_sender_name) LIKE LOWER(?) ESCAPE '\'
				)
			)
		)`)
		args = append(args, like, like, like, like, like, like)
	}
	if q.To != "" {
		like := "%" + EscapeSQLLike(q.To) + "%"
		where = append(where, `EXISTS (
			SELECT 1 FROM entries et
			WHERE et.topic_id = p.topic_id AND (
				LOWER(et.to_list) LIKE LOWER(?) ESCAPE '\'
				OR LOWER(et.cc_list) LIKE LOWER(?) ESCAPE '\'
				OR LOWER(et.bcc_list) LIKE LOWER(?) ESCAPE '\'
			)
		)`)
		args = append(args, like, like, like)
	}
	if q.Date != "" {
		dateCond, dateArg := searchDateCondition(q.Date, now)
		if dateCond != "" {
			where = append(where, dateCond)
			args = append(args, dateArg)
		}
	}

	whereSQL := "WHERE " + strings.Join(where, " AND ")

	countSQL := cteClause + ` SELECT COUNT(DISTINCT p.topic_id) ` + fromClause + ` ` + whereSQL
	var total int
	if err := s.db.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count search matches: %w", err)
	}
	if total == 0 || offset >= total {
		return nil, total, nil
	}

	selectSQL := cteClause + `
		SELECT
			MIN(p.id),
			p.topic_id,
			MAX(p.subject),
			MAX(CASE WHEN p.updated_at <> '' THEN p.updated_at ELSE p.active_at END),
			MAX(p.box_kind),
			MAX(p.account_id)
	` + fromClause + ` ` + whereSQL + `
		GROUP BY p.topic_id
	` + orderClause + `
		LIMIT ? OFFSET ?`

	queryArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := s.db.QueryContext(ctx, selectSQL, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query search matches: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var matches []SearchMatch
	for rows.Next() {
		var m SearchMatch
		if err := rows.Scan(&m.PostingID, &m.TopicID, &m.Subject, &m.UpdatedAt, &m.BoxKind, &m.AccountID); err != nil {
			return nil, 0, fmt.Errorf("scan search match: %w", err)
		}
		matches = append(matches, m)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate search matches: %w", err)
	}
	_ = rows.Close()

	for i := range matches {
		entries, err := s.EntriesForTopic(ctx, matches[i].TopicID)
		if err != nil {
			return nil, 0, err
		}
		matches[i].Entries = entries
	}
	return matches, total, nil
}

func normalizeSearchBoxKind(in string) string {
	switch strings.ToLower(strings.TrimSpace(in)) {
	case "imbox":
		return "imbox"
	case "feed", "feedbox":
		return "feedbox"
	case "papertrail", "trailbox":
		return "trailbox"
	case "later", "laterbox":
		return "laterbox"
	case "aside", "asidebox":
		return "asidebox"
	case "bubble", "bubblebox":
		return "bubblebox"
	default:
		return ""
	}
}

func searchDateCondition(dateFilter string, now time.Time) (string, string) {
	switch dateFilter {
	case "last_7_days":
		return `p.active_at >= ?`, now.AddDate(0, 0, -7).Format(time.RFC3339)
	case "last_30_days":
		return `p.active_at >= ?`, now.AddDate(0, 0, -30).Format(time.RFC3339)
	case "last_90_days":
		return `p.active_at >= ?`, now.AddDate(0, 0, -90).Format(time.RFC3339)
	default:
		if len(dateFilter) == 4 {
			if _, err := strconv.Atoi(dateFilter); err == nil {
				return `substr(p.active_at, 1, 4) = ?`, dateFilter
			}
		}
		return "", ""
	}
}
