package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const postingSelectCols = `
	id, account_id, box_id, box_kind, topic_id, kind, subject, summary,
	sender_name, sender_email, sender_contact_id, sender_avatar_url,
	sender_avatar_color, sender_avatar_path, alternative_sender_name,
	app_bundle_url, posting_json, seen, bubbled_up, muted, box_group_id,
	active_at, created_at, updated_at, entry_count, has_attachments,
	blocked_trackers, app_url, hydrated`

// Boxes returns all boxes for accountID (or all accounts when accountID == 0).
func (s *Store) Boxes(ctx context.Context, accountID int64) ([]BoxRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, account_id, kind, name, next_history_url, next_incremental_url, fully_synced, synced_at
		FROM boxes
		WHERE (? = 0 OR account_id = ?)
		ORDER BY id ASC
	`, accountID, accountID)
	if err != nil {
		return nil, fmt.Errorf("query boxes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []BoxRecord
	for rows.Next() {
		var b BoxRecord
		var fully int
		if err := rows.Scan(&b.ID, &b.AccountID, &b.Kind, &b.Name, &b.NextHistoryURL, &b.NextIncrementalURL, &fully, &b.SyncedAt); err != nil {
			return nil, fmt.Errorf("scan box: %w", err)
		}
		b.FullySynced = fully != 0
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate boxes: %w", err)
	}
	return out, nil
}

// BoxByID returns a single box by numeric ID.
func (s *Store) BoxByID(ctx context.Context, boxID int64) (BoxRecord, bool, error) {
	var b BoxRecord
	var fully int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, kind, name, next_history_url, next_incremental_url, fully_synced, synced_at
		FROM boxes WHERE id = ? LIMIT 1
	`, boxID).Scan(&b.ID, &b.AccountID, &b.Kind, &b.Name, &b.NextHistoryURL, &b.NextIncrementalURL, &fully, &b.SyncedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return BoxRecord{}, false, nil
	}
	if err != nil {
		return BoxRecord{}, false, fmt.Errorf("query box %d: %w", boxID, err)
	}
	b.FullySynced = fully != 0
	return b, true, nil
}

// BoxByKind returns the first box matching kind and optional accountID (0 = any).
func (s *Store) BoxByKind(ctx context.Context, accountID int64, kind string) (BoxRecord, bool, error) {
	var b BoxRecord
	var fully int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, kind, name, next_history_url, next_incremental_url, fully_synced, synced_at
		FROM boxes
		WHERE kind = ? AND (? = 0 OR account_id = ?)
		ORDER BY id ASC
		LIMIT 1
	`, kind, accountID, accountID).Scan(&b.ID, &b.AccountID, &b.Kind, &b.Name, &b.NextHistoryURL, &b.NextIncrementalURL, &fully, &b.SyncedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return BoxRecord{}, false, nil
	}
	if err != nil {
		return BoxRecord{}, false, fmt.Errorf("query box kind %q: %w", kind, err)
	}
	b.FullySynced = fully != 0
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

// PostingsForBox returns postings in boxKind ordered identically to HEY and hey-qt
// (imbox: bubbled_up DESC, seen ASC, active_at DESC; others: active_at DESC),
// along with the total count of postings in that box/account scope.
func (s *Store) PostingsForBox(ctx context.Context, accountID int64, boxKind string, limit, offset int) ([]PostingRecord, int, error) {
	var total int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM postings WHERE box_kind = ? AND (? = 0 OR account_id = ?)`,
		boxKind, accountID, accountID,
	).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count postings in %s: %w", boxKind, err)
	}

	orderBy := "ORDER BY active_at DESC, id DESC"
	if boxKind == "imbox" {
		orderBy = "ORDER BY bubbled_up DESC, seen ASC, active_at DESC, id DESC"
	}

	query := `SELECT ` + postingSelectCols + `
		FROM postings
		WHERE box_kind = ? AND (? = 0 OR account_id = ?)
		` + orderBy
	args := []any{boxKind, accountID, accountID}
	if limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		args = append(args, limit, max(offset, 0))
	} else if offset > 0 {
		query += ` LIMIT -1 OFFSET ?`
		args = append(args, offset)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("query postings in %s: %w", boxKind, err)
	}
	defer func() { _ = rows.Close() }()

	postings, err := scanPostings(rows)
	if err != nil {
		return nil, 0, err
	}
	return postings, total, nil
}

// BubbledPostings returns bubbled-up postings in imbox and scheduled postings in bubblebox.
func (s *Store) BubbledPostings(ctx context.Context, accountID int64, limit int) (bubbledUp []PostingRecord, scheduled []PostingRecord, err error) {
	qBubbled := `SELECT ` + postingSelectCols + `
		FROM postings
		WHERE box_kind = 'imbox' AND bubbled_up = 1 AND (? = 0 OR account_id = ?)
		ORDER BY seen ASC, active_at DESC, id DESC`
	bArgs := []any{accountID, accountID}
	if limit > 0 {
		qBubbled += ` LIMIT ?`
		bArgs = append(bArgs, limit)
	}
	bRows, err := s.db.QueryContext(ctx, qBubbled, bArgs...)
	if err != nil {
		return nil, nil, fmt.Errorf("query bubbled_up postings: %w", err)
	}
	bubbledUp, err = scanPostings(bRows)
	_ = bRows.Close()
	if err != nil {
		return nil, nil, err
	}

	qScheduled := `SELECT ` + postingSelectCols + `
		FROM postings
		WHERE box_kind = 'bubblebox' AND (? = 0 OR account_id = ?)
		ORDER BY active_at DESC, id DESC`
	sArgs := []any{accountID, accountID}
	if limit > 0 {
		qScheduled += ` LIMIT ?`
		sArgs = append(sArgs, limit)
	}
	sRows, err := s.db.QueryContext(ctx, qScheduled, sArgs...)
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
	if err != nil {
		return PostingRecord{}, false, err
	}
	if len(items) == 0 {
		return PostingRecord{}, false, nil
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
	if err != nil {
		return PostingRecord{}, false, err
	}
	if len(items) == 0 {
		return PostingRecord{}, false, nil
	}
	return items[0], true, nil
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
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate entries: %w", err)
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

	query := `
		SELECT id, account_id, topic_id, sender_name, sender_email,
			sender_contact_id, sender_avatar_url, sender_avatar_color, sender_avatar_path,
			subject, summary, created_at
		FROM clearances
		WHERE (? = 0 OR account_id = ?)
		ORDER BY created_at DESC, id DESC`
	args := []any{accountID, accountID}
	if limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		args = append(args, limit, max(offset, 0))
	} else if offset > 0 {
		query += ` LIMIT -1 OFFSET ?`
		args = append(args, offset)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("query clearances: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []ClearanceRecord
	for rows.Next() {
		var c ClearanceRecord
		if err := rows.Scan(
			&c.ID, &c.AccountID, &c.TopicID, &c.SenderName, &c.SenderEmail,
			&c.SenderContactID, &c.SenderAvatarURL, &c.SenderAvatarColor, &c.SenderAvatarPath,
			&c.Subject, &c.Summary, &c.CreatedAt,
		); err != nil {
			return nil, 0, fmt.Errorf("scan clearance: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate clearances: %w", err)
	}
	return out, total, nil
}

// NextUnhydratedTopics returns up to limit topic IDs needing hydration,
// prioritizing imbox newest-first and then other boxes newest-first.
func (s *Store) NextUnhydratedTopics(ctx context.Context, accountID int64, limit int) ([]int64, error) {
	query := `
		SELECT topic_id
		FROM postings
		WHERE topic_id > 0 AND kind <> 'bundle' AND hydrated = 0 AND (? = 0 OR account_id = ?)
		GROUP BY topic_id
		ORDER BY MIN(CASE WHEN box_kind = 'imbox' THEN 0 ELSE 1 END), MAX(active_at) DESC
	`
	args := []any{accountID, accountID}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query unhydrated topics: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []int64
	for rows.Next() {
		var tid int64
		if err := rows.Scan(&tid); err != nil {
			return nil, fmt.Errorf("scan topic_id: %w", err)
		}
		out = append(out, tid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unhydrated topics: %w", err)
	}
	return out, nil
}

// HasUnhydratedTopics reports whether any non-bundle posting in scope is unhydrated.
func (s *Store) HasUnhydratedTopics(ctx context.Context, accountID int64) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM postings WHERE topic_id > 0 AND kind <> 'bundle' AND hydrated = 0 AND (? = 0 OR account_id = ?)`,
		accountID, accountID,
	).Scan(&count)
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
