package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const boxSelectCols = `id, account_id, kind, name, next_history_url, next_incremental_url, feed_since, feed_version, sync_gen, fully_synced, synced_at`

const postingSelectCols = `
	id, account_id, box_id, box_kind, topic_id, kind, subject, summary,
	sender_name, sender_email, sender_contact_id, sender_avatar_url,
	sender_avatar_color, sender_avatar_path, alternative_sender_name,
	app_bundle_url, posting_json, seen, bubbled_up, muted, box_group_id,
	active_at, created_at, updated_at, entry_count, has_attachments,
	blocked_trackers, app_url, hydrated`

// Boxes returns all boxes for accountID (or all accounts when accountID == 0).
func (s *Store) Boxes(ctx context.Context, accountID int64) ([]BoxRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+boxSelectCols+` FROM boxes WHERE (? = 0 OR account_id = ?) ORDER BY id ASC`,
		accountID, accountID,
	)
	if err != nil {
		return nil, fmt.Errorf("query boxes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []BoxRecord
	for rows.Next() {
		b, scanErr := scanBox(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate boxes: %w", err)
	}
	return out, nil
}

// BoxByID returns a single box by numeric ID.
func (s *Store) BoxByID(ctx context.Context, boxID int64) (BoxRecord, bool, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+boxSelectCols+` FROM boxes WHERE id = ? LIMIT 1`, boxID)
	b, err := scanBox(row)
	if errors.Is(err, sql.ErrNoRows) {
		return BoxRecord{}, false, nil
	}
	if err != nil {
		return BoxRecord{}, false, fmt.Errorf("query box %d: %w", boxID, err)
	}
	return b, true, nil
}

// BoxByKind returns the first box matching kind and optional accountID (0 = any).
func (s *Store) BoxByKind(ctx context.Context, accountID int64, kind string) (BoxRecord, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+boxSelectCols+` FROM boxes WHERE kind = ? AND (? = 0 OR account_id = ?) ORDER BY id ASC LIMIT 1`,
		kind, accountID, accountID,
	)
	b, err := scanBox(row)
	if errors.Is(err, sql.ErrNoRows) {
		return BoxRecord{}, false, nil
	}
	if err != nil {
		return BoxRecord{}, false, fmt.Errorf("query box kind %q: %w", kind, err)
	}
	return b, true, nil
}

// CountBoxesForAccount returns how many boxes exist for accountID.
func (s *Store) CountBoxesForAccount(ctx context.Context, accountID int64) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM boxes WHERE account_id = ?`, accountID).Scan(&count)
	return count, err
}

// AnyBoxUnsynced reports whether any box for accountID (or any box if 0) has fully_synced = 0.
func (s *Store) AnyBoxUnsynced(ctx context.Context, accountID int64) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM boxes WHERE fully_synced = 0 AND (? = 0 OR account_id = ?)`,
		accountID, accountID,
	).Scan(&count)
	return count > 0, err
}

// PostingsForBoxID returns postings in a specific box_id ordered identically to
// HEY and hey-qt (imbox: bubbled_up DESC, seen ASC, active_at DESC; others:
// active_at DESC). When limit > 0, it fetches limit+1 rows so hasMore is known
// without running a separate COUNT(*) query.
func (s *Store) PostingsForBoxID(ctx context.Context, boxID int64, boxKind string, limit, offset int) ([]PostingRecord, bool, error) {
	sqlLimit := -1
	if limit > 0 {
		sqlLimit = limit + 1
	}
	sqlOffset := max(offset, 0)

	var query string
	if boxKind == "imbox" {
		query = `SELECT ` + postingSelectCols + `
			FROM postings
			WHERE box_id = ?
			ORDER BY bubbled_up DESC, seen ASC, active_at DESC, id DESC
			LIMIT ? OFFSET ?`
	} else {
		query = `SELECT ` + postingSelectCols + `
			FROM postings
			WHERE box_id = ?
			ORDER BY active_at DESC, id DESC
			LIMIT ? OFFSET ?`
	}

	rows, err := s.db.QueryContext(ctx, query, boxID, sqlLimit, sqlOffset)
	if err != nil {
		return nil, false, fmt.Errorf("query postings in box %d: %w", boxID, err)
	}
	defer func() { _ = rows.Close() }()

	postings, err := scanPostings(rows)
	if err != nil {
		return nil, false, err
	}
	hasMore := false
	if limit > 0 && len(postings) > limit {
		hasMore = true
		postings = postings[:limit]
	}
	return postings, hasMore, nil
}

// BubbledPostings returns bubbled-up postings in imbox and scheduled postings in bubblebox.
func (s *Store) BubbledPostings(ctx context.Context, accountID int64, limit int) (bubbledUp, scheduled []PostingRecord, err error) {
	sqlLimit := -1
	if limit > 0 {
		sqlLimit = limit
	}

	bRows, err := s.db.QueryContext(ctx, `SELECT `+postingSelectCols+`
		FROM postings
		WHERE box_kind = 'imbox' AND bubbled_up = 1 AND (? = 0 OR account_id = ?)
		ORDER BY seen ASC, active_at DESC, id DESC
		LIMIT ?`, accountID, accountID, sqlLimit)
	if err != nil {
		return nil, nil, fmt.Errorf("query bubbled_up postings: %w", err)
	}
	bubbledUp, err = scanPostings(bRows)
	_ = bRows.Close()
	if err != nil {
		return nil, nil, err
	}

	sRows, err := s.db.QueryContext(ctx, `SELECT `+postingSelectCols+`
		FROM postings
		WHERE box_kind = 'bubblebox' AND (? = 0 OR account_id = ?)
		ORDER BY active_at DESC, id DESC
		LIMIT ?`, accountID, accountID, sqlLimit)
	if err != nil {
		return nil, nil, fmt.Errorf("query scheduled bubblebox postings: %w", err)
	}
	scheduled, err = scanPostings(sRows)
	_ = sRows.Close()
	if err != nil {
		return nil, nil, err
	}
	return bubbledUp, scheduled, nil
}

// PostingByID returns a posting by its ID.
func (s *Store) PostingByID(ctx context.Context, postingID int64) (PostingRecord, bool, error) {
	if postingID <= 0 {
		return PostingRecord{}, false, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE id = ? LIMIT 1`, postingID)
	if err != nil {
		return PostingRecord{}, false, fmt.Errorf("query posting %d: %w", postingID, err)
	}
	defer func() { _ = rows.Close() }()

	items, err := scanPostings(rows)
	if err != nil || len(items) == 0 {
		return PostingRecord{}, false, err
	}
	return items[0], true, nil
}

// PostingByTopicID returns the first posting associated with topicID.
func (s *Store) PostingByTopicID(ctx context.Context, topicID int64) (PostingRecord, bool, error) {
	if topicID <= 0 {
		return PostingRecord{}, false, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE topic_id = ? LIMIT 1`, topicID)
	if err != nil {
		return PostingRecord{}, false, fmt.Errorf("query posting for topic %d: %w", topicID, err)
	}
	defer func() { _ = rows.Close() }()

	items, err := scanPostings(rows)
	if err != nil || len(items) == 0 {
		return PostingRecord{}, false, err
	}
	return items[0], true, nil
}

// TopicSyncState returns authoritative sync completion flags for topicID.
func (s *Store) TopicSyncState(ctx context.Context, topicID int64) (TopicSyncRecord, bool, error) {
	if topicID <= 0 {
		return TopicSyncRecord{}, false, nil
	}
	var rec TopicSyncRecord
	var idx, bodies, recips, fullMeta int
	err := s.db.QueryRowContext(ctx, `
		SELECT topic_id, account_id, index_complete, bodies_complete, recipients_complete, full_meta_complete, updated_at
		FROM topic_sync
		WHERE topic_id = ?
	`, topicID).Scan(&rec.TopicID, &rec.AccountID, &idx, &bodies, &recips, &fullMeta, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return TopicSyncRecord{}, false, nil
	}
	if err != nil {
		return TopicSyncRecord{}, false, fmt.Errorf("query topic_sync %d: %w", topicID, err)
	}
	rec.IndexComplete = idx != 0
	rec.BodiesComplete = bodies != 0
	rec.RecipientsComplete = recips != 0
	rec.FullMetaComplete = fullMeta != 0
	return rec, true, nil
}

// EntriesForTopic returns all entries for a topic ordered oldest-first.
func (s *Store) EntriesForTopic(ctx context.Context, topicID int64) ([]EntryRecord, error) {
	if topicID <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, topic_id, account_id, kind, sender_name, sender_email,
			sender_contact_id, sender_avatar_url, sender_avatar_color, sender_avatar_path,
			alternative_sender_name, to_list, cc_list, bcc_list, subject, summary,
			app_url, screened_in, body_state, creator_json, sender_json,
			recipients_json, received_via_json, body_html, body_text,
			created_at, updated_at, has_body, has_full_meta
		FROM entries
		WHERE topic_id = ?
		ORDER BY created_at ASC, id ASC
	`, topicID)
	if err != nil {
		return nil, fmt.Errorf("query entries for topic %d: %w", topicID, err)
	}
	defer func() { _ = rows.Close() }()

	var out []EntryRecord
	for rows.Next() {
		e, scanErr := scanEntry(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate entries: %w", err)
	}
	return out, nil
}

// EntrySummariesForTopic returns only summary columns (no HTML/text bodies or
// metadata JSON blobs) for search result rendering.
func (s *Store) EntrySummariesForTopic(ctx context.Context, topicID int64) ([]EntryRecord, error) {
	if topicID <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, topic_id, account_id, kind, sender_contact_id, sender_name, sender_email,
			alternative_sender_name, subject, summary, app_url, created_at, updated_at
		FROM entries
		WHERE topic_id = ?
		ORDER BY created_at ASC, id ASC
	`, topicID)
	if err != nil {
		return nil, fmt.Errorf("query entry summaries for topic %d: %w", topicID, err)
	}
	defer func() { _ = rows.Close() }()

	var out []EntryRecord
	for rows.Next() {
		var e EntryRecord
		if scanErr := rows.Scan(
			&e.ID, &e.TopicID, &e.AccountID, &e.Kind, &e.SenderContactID,
			&e.SenderName, &e.SenderEmail, &e.AlternativeSenderName,
			&e.Subject, &e.Summary, &e.AppURL, &e.CreatedAt, &e.UpdatedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("scan entry summary: %w", scanErr)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate entry summaries: %w", err)
	}
	return out, nil
}

// Clearances returns pending clearances ordered newest-first, plus total count.
func (s *Store) Clearances(ctx context.Context, accountID int64, limit, offset int) ([]ClearanceRecord, int, error) {
	var total int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM clearances WHERE (? = 0 OR account_id = ?)`,
		accountID, accountID,
	).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count clearances: %w", err)
	}

	sqlLimit := -1
	if limit > 0 {
		sqlLimit = limit
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, account_id, topic_id, sender_name, sender_email,
			sender_contact_id, sender_avatar_url, sender_avatar_color, sender_avatar_path,
			subject, summary, created_at
		FROM clearances
		WHERE (? = 0 OR account_id = ?)
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?
	`, accountID, accountID, sqlLimit, max(offset, 0))
	if err != nil {
		return nil, 0, fmt.Errorf("query clearances: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []ClearanceRecord
	for rows.Next() {
		var c ClearanceRecord
		if scanErr := rows.Scan(
			&c.ID, &c.AccountID, &c.TopicID, &c.SenderName, &c.SenderEmail,
			&c.SenderContactID, &c.SenderAvatarURL, &c.SenderAvatarColor, &c.SenderAvatarPath,
			&c.Subject, &c.Summary, &c.CreatedAt,
		); scanErr != nil {
			return nil, 0, fmt.Errorf("scan clearance: %w", scanErr)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate clearances: %w", err)
	}
	return out, total, nil
}

// TopicAccountID returns the account_id associated with topicID from postings
// or clearances, or 0 if unknown.
func (s *Store) TopicAccountID(ctx context.Context, topicID int64) (int64, error) {
	if topicID <= 0 {
		return 0, nil
	}
	var accID int64
	err := s.db.QueryRowContext(ctx, `
		SELECT account_id FROM (
			SELECT account_id, 0 AS prio FROM postings WHERE topic_id = ? AND account_id > 0
			UNION ALL
			SELECT account_id, 1 AS prio FROM clearances WHERE topic_id = ? AND account_id > 0
		)
		ORDER BY prio ASC
		LIMIT 1
	`, topicID, topicID).Scan(&accID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return accID, err
}

// NextUnhydratedTopics returns up to limit topic IDs needing hydration,
// prioritizing imbox newest-first, then pending Screener clearances, then other
// boxes newest-first.
func (s *Store) NextUnhydratedTopics(ctx context.Context, accountID int64, limit int) ([]int64, error) {
	sqlLimit := -1
	if limit > 0 {
		sqlLimit = limit
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT topic_id
		FROM (
			SELECT p.topic_id AS topic_id,
				CASE WHEN p.box_kind = 'imbox' THEN 0 ELSE 2 END AS prio,
				p.active_at AS sort_at
			FROM postings p
			LEFT JOIN topic_sync ts ON ts.topic_id = p.topic_id
			WHERE p.topic_id > 0 AND p.kind <> 'bundle'
				AND (p.hydrated = 0 OR COALESCE(ts.index_complete, 0) = 0 OR COALESCE(ts.bodies_complete, 0) = 0)
				AND (? = 0 OR p.account_id = ?)
			UNION ALL
			SELECT c.topic_id AS topic_id,
				1 AS prio,
				c.created_at AS sort_at
			FROM clearances c
			LEFT JOIN topic_sync ts ON ts.topic_id = c.topic_id
			WHERE c.topic_id > 0
				AND (COALESCE(ts.index_complete, 0) = 0 OR COALESCE(ts.bodies_complete, 0) = 0)
				AND NOT EXISTS (SELECT 1 FROM entries e WHERE e.topic_id = c.topic_id AND e.has_body = 1)
				AND (? = 0 OR c.account_id = ?)
		)
		GROUP BY topic_id
		ORDER BY MIN(prio) ASC, MAX(sort_at) DESC
		LIMIT ?
	`, accountID, accountID, accountID, accountID, sqlLimit)
	if err != nil {
		return nil, fmt.Errorf("query unhydrated topics: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []int64
	for rows.Next() {
		var tid int64
		if scanErr := rows.Scan(&tid); scanErr != nil {
			return nil, fmt.Errorf("scan topic_id: %w", scanErr)
		}
		out = append(out, tid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unhydrated topics: %w", err)
	}
	return out, nil
}

// HasUnhydratedTopics reports whether any non-bundle posting in scope is unhydrated
// or lacks complete topic sync state.
func (s *Store) HasUnhydratedTopics(ctx context.Context, accountID int64) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM postings p
		LEFT JOIN topic_sync ts ON ts.topic_id = p.topic_id
		WHERE p.topic_id > 0 AND p.kind <> 'bundle'
			AND (p.hydrated = 0 OR COALESCE(ts.index_complete, 0) = 0 OR COALESCE(ts.bodies_complete, 0) = 0)
			AND (? = 0 OR p.account_id = ?)
	`, accountID, accountID).Scan(&count)
	return count > 0, err
}

// HasEntriesMissingRecipients reports whether any local entry lacks recipient indexing.
func (s *Store) HasEntriesMissingRecipients(ctx context.Context, accountID int64) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM entries WHERE has_body = 1 AND to_list = '' AND cc_list = '' AND bcc_list = '' AND (? = 0 OR account_id = ?)`,
		accountID, accountID,
	).Scan(&count)
	return count > 0, err
}

// Stats returns aggregate counts for the local database.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	queries := []struct {
		sql string
		dst *int
	}{
		{`SELECT COUNT(*) FROM postings`, &st.TotalPostings},
		{`SELECT COUNT(DISTINCT topic_id) FROM postings WHERE topic_id > 0 AND kind <> 'bundle'`, &st.TotalTopics},
		{`SELECT COUNT(DISTINCT topic_id) FROM postings WHERE topic_id > 0 AND hydrated = 1`, &st.HydratedTopics},
		{`SELECT COUNT(*) FROM entries WHERE has_body = 1`, &st.TotalEntries},
		{`SELECT COUNT(*) FROM postings WHERE box_kind = 'imbox' AND seen = 0`, &st.UnreadImbox},
		{`SELECT COUNT(*) FROM clearances`, &st.ScreenerCount},
		{`SELECT COUNT(*) FROM boxes`, &st.TotalBoxes},
		{`SELECT COUNT(*) FROM boxes WHERE fully_synced = 1`, &st.BoxesFullySynced},
		{`SELECT COUNT(*) FROM mail_fts`, &st.FTSRows},
	}
	for _, q := range queries {
		if err := s.db.QueryRowContext(ctx, q.sql).Scan(q.dst); err != nil {
			return Stats{}, fmt.Errorf("stats query %q: %w", q.sql, err)
		}
	}
	return st, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanBox(row rowScanner) (BoxRecord, error) {
	var b BoxRecord
	var fully int
	if err := row.Scan(
		&b.ID, &b.AccountID, &b.Kind, &b.Name,
		&b.NextHistoryURL, &b.NextIncrementalURL,
		&b.FeedSince, &b.FeedVersion, &b.SyncGen,
		&fully, &b.SyncedAt,
	); err != nil {
		return BoxRecord{}, err
	}
	b.FullySynced = fully != 0
	return b, nil
}

func scanPostings(rows *sql.Rows) ([]PostingRecord, error) {
	var out []PostingRecord
	for rows.Next() {
		var p PostingRecord
		var seen, bubbled, muted, hasAtt, blocked, hydrated int
		if err := rows.Scan(
			&p.ID, &p.AccountID, &p.BoxID, &p.BoxKind, &p.TopicID, &p.Kind, &p.Subject, &p.Summary,
			&p.SenderName, &p.SenderEmail, &p.SenderContactID, &p.SenderAvatarURL,
			&p.SenderAvatarColor, &p.SenderAvatarPath, &p.AlternativeSenderName,
			&p.AppBundleURL, &p.PostingJSON, &seen, &bubbled, &muted, &p.BoxGroupID,
			&p.ActiveAt, &p.CreatedAt, &p.UpdatedAt, &p.EntryCount, &hasAtt,
			&blocked, &p.AppURL, &hydrated,
		); err != nil {
			return nil, fmt.Errorf("scan posting: %w", err)
		}
		p.Seen = seen != 0
		p.BubbledUp = bubbled != 0
		p.Muted = muted != 0
		p.HasAttachments = hasAtt != 0
		p.BlockedTrackers = blocked != 0
		p.Hydrated = hydrated != 0
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate postings: %w", err)
	}
	return out, nil
}

func scanEntry(rows *sql.Rows) (EntryRecord, error) {
	var e EntryRecord
	var screened sql.NullInt64
	var hasBody, hasFullMeta int
	if err := rows.Scan(
		&e.ID, &e.TopicID, &e.AccountID, &e.Kind, &e.SenderName, &e.SenderEmail,
		&e.SenderContactID, &e.SenderAvatarURL, &e.SenderAvatarColor, &e.SenderAvatarPath,
		&e.AlternativeSenderName, &e.ToList, &e.CCList, &e.BCCList, &e.Subject, &e.Summary,
		&e.AppURL, &screened, &e.BodyState, &e.CreatorJSON, &e.SenderJSON,
		&e.RecipientsJSON, &e.ReceivedViaJSON, &e.BodyHTML, &e.BodyText,
		&e.CreatedAt, &e.UpdatedAt, &hasBody, &hasFullMeta,
	); err != nil {
		return EntryRecord{}, fmt.Errorf("scan entry: %w", err)
	}
	if screened.Valid {
		v := screened.Int64 != 0
		e.ScreenedIn = &v
	}
	e.HasBody = hasBody != 0
	e.HasFullMeta = hasFullMeta != 0
	return e, nil
}

// EscapeSQLLike escapes %, _, and \ for SQL LIKE ... ESCAPE '\'.
func EscapeSQLLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
