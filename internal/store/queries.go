package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const boxSelectCols = `id, account_id, kind, name, next_history_url, next_incremental_url, feed_since, feed_version, sync_gen, fully_synced, synced_at`

const postingSelectCols = `id, account_id, box_id, box_kind, topic_id, kind, subject, summary,
	sender_name, alternative_sender_name, sender_email, sender_contact_id, sender_avatar_url,
	sender_avatar_color, sender_avatar_path, seen, bubbled_up, bubble_up_at, bubble_up_surprise, active_at,
	created_at, entry_count, has_attachments, blocked_trackers, app_url, hydrated`

func (s *Store) Boxes(ctx context.Context, accountID int64) ([]BoxRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+boxSelectCols+` FROM boxes WHERE (? = 0 OR account_id = ?) ORDER BY id ASC`, accountID, accountID)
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
	return out, rows.Err()
}

func (s *Store) BoxByID(ctx context.Context, boxID int64) (BoxRecord, bool, error) {
	b, err := scanBox(s.db.QueryRowContext(ctx, `SELECT `+boxSelectCols+` FROM boxes WHERE id = ? LIMIT 1`, boxID))
	if errors.Is(err, sql.ErrNoRows) {
		return BoxRecord{}, false, nil
	}
	return b, err == nil, err
}

func (s *Store) PostingByID(ctx context.Context, postingID int64) (PostingRecord, bool, error) {
	if postingID == 0 {
		return PostingRecord{}, false, nil
	}
	p, err := scanPosting(s.db.QueryRowContext(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE id = ? LIMIT 1`, postingID))
	if errors.Is(err, sql.ErrNoRows) {
		return PostingRecord{}, false, nil
	}
	if err != nil {
		return PostingRecord{}, false, err
	}
	return p, true, nil
}

func (s *Store) PostingByTopicID(ctx context.Context, topicID int64) (PostingRecord, bool, error) {
	if topicID == 0 {
		return PostingRecord{}, false, nil
	}
	p, err := scanPosting(s.db.QueryRowContext(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE topic_id = ? ORDER BY CASE WHEN box_kind = 'sentbox' THEN 1 ELSE 0 END ASC, id DESC LIMIT 1`, topicID))
	if errors.Is(err, sql.ErrNoRows) {
		return PostingRecord{}, false, nil
	}
	if err != nil {
		return PostingRecord{}, false, err
	}
	return p, true, nil
}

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
		) ORDER BY prio ASC LIMIT 1
	`, topicID, topicID).Scan(&accID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return accID, err
}

// NextUnhydratedTopics returns up to limit topic IDs needing hydration:
// unread/bubbled-up imbox newest-first, then other imbox, then pending Screener clearances,
// then feedbox, then other boxes.
func (s *Store) NextUnhydratedTopics(ctx context.Context, accountID int64, limit int) ([]int64, error) {
	sqlLimit := -1
	if limit > 0 {
		sqlLimit = limit
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT topic_id FROM (
			SELECT topic_id,
				CASE
					WHEN box_kind = 'imbox' AND (bubbled_up = 1 OR seen = 0) THEN 0
					WHEN box_kind = 'imbox' THEN 1
					WHEN box_kind = 'feedbox' THEN 3
					ELSE 4
				END AS prio,
				active_at AS sort_at
			FROM postings WHERE topic_id > 0 AND kind <> 'bundle' AND hydrated = 0 AND (? = 0 OR account_id = ?)
			UNION ALL
			SELECT c.topic_id, 2 AS prio, c.created_at AS sort_at
			FROM clearances c
			WHERE c.topic_id > 0 AND NOT EXISTS (SELECT 1 FROM entries e WHERE e.topic_id = c.topic_id AND e.has_body = 1)
				AND (? = 0 OR c.account_id = ?)
		) GROUP BY topic_id ORDER BY MIN(prio) ASC, MAX(sort_at) DESC LIMIT ?
	`, accountID, accountID, accountID, accountID, sqlLimit)
	if err != nil {
		return nil, fmt.Errorf("query unhydrated topics: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []int64
	for rows.Next() {
		var tid int64
		if scanErr := rows.Scan(&tid); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, tid)
	}
	return out, rows.Err()
}

// NextPriorityUnhydratedImboxTopics returns unhydrated Imbox topics that the user is
// most likely to open immediately: all unread/bubbled-up ("New For You" & "Bubbled Up")
// threads plus any unhydrated threads in the 50 most recent Imbox postings.
func (s *Store) NextPriorityUnhydratedImboxTopics(ctx context.Context, accountID int64, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT topic_id FROM (
			SELECT topic_id, 0 AS prio, active_at AS sort_at
			FROM postings
			WHERE box_kind = 'imbox' AND topic_id > 0 AND kind <> 'bundle'
				AND hydrated = 0 AND (bubbled_up = 1 OR seen = 0)
				AND (? = 0 OR account_id = ?)
			UNION ALL
			SELECT topic_id, 1 AS prio, active_at AS sort_at
			FROM (
				SELECT topic_id, active_at, hydrated
				FROM postings
				WHERE box_kind = 'imbox' AND topic_id > 0 AND kind <> 'bundle'
					AND (? = 0 OR account_id = ?)
				ORDER BY active_at DESC
				LIMIT 50
			)
			WHERE hydrated = 0
		)
		GROUP BY topic_id
		ORDER BY MIN(prio) ASC, MAX(sort_at) DESC
		LIMIT ?
	`, accountID, accountID, accountID, accountID, limit)
	if err != nil {
		return nil, fmt.Errorf("query priority unhydrated imbox topics: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []int64
	for rows.Next() {
		var tid int64
		if scanErr := rows.Scan(&tid); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, tid)
	}
	return out, rows.Err()
}

// UnhydratedFeedTopics queries unhydrated feedbox topics directly (most recent first)
// so large imbox/clearances backlogs never starve Feed hydration.
func (s *Store) UnhydratedFeedTopics(ctx context.Context, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT topic_id
		FROM postings
		WHERE box_kind = 'feedbox' AND topic_id > 0 AND kind <> 'bundle' AND hydrated = 0
		GROUP BY topic_id
		ORDER BY MAX(active_at) DESC, MAX(id) DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("query unhydrated feed topics: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []int64
	for rows.Next() {
		var tid int64
		if scanErr := rows.Scan(&tid); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, tid)
	}
	return out, rows.Err()
}

// Folders returns all locally stored labels ordered by ID.
func (s *Store) Folders(ctx context.Context) ([]FolderRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, created_at, updated_at FROM folders ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("query folders: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []FolderRecord
	for rows.Next() {
		var f FolderRecord
		if scanErr := rows.Scan(&f.ID, &f.Name, &f.CreatedAt, &f.UpdatedAt); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// PostingFolderIDs returns the folder IDs associated with a posting, ordered by folder_id.
func (s *Store) PostingFolderIDs(ctx context.Context, postingID int64) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT folder_id FROM posting_folders WHERE posting_id = ? ORDER BY folder_id ASC`, postingID)
	if err != nil {
		return nil, fmt.Errorf("query posting folders: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []int64
	for rows.Next() {
		var fid int64
		if scanErr := rows.Scan(&fid); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, fid)
	}
	return out, rows.Err()
}

// UnhydratedFromList filters candidate topic IDs to those needing body hydration.
func (s *Store) UnhydratedFromList(ctx context.Context, topicIDs []int64) ([]int64, error) {
	if len(topicIDs) == 0 {
		return nil, nil
	}
	stmt, err := s.db.PrepareContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM postings WHERE topic_id = ? AND kind <> 'bundle' AND hydrated = 0)
		    OR NOT EXISTS(SELECT 1 FROM entries WHERE topic_id = ? AND has_body = 1)
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()

	out := make([]int64, 0, len(topicIDs))
	seen := make(map[int64]bool, len(topicIDs))
	for _, tid := range topicIDs {
		if tid <= 0 || seen[tid] {
			continue
		}
		seen[tid] = true
		var needs int
		if qErr := stmt.QueryRowContext(ctx, tid, tid).Scan(&needs); qErr != nil {
			return nil, qErr
		}
		if needs != 0 {
			out = append(out, tid)
		}
	}
	return out, nil
}

// Contacts queries locally cached contacts matching optional filter.
func (s *Store) Contacts(ctx context.Context, filter string, limit int) ([]ContactRecord, error) {
	if limit <= 0 {
		limit = 200
	}
	trimmed := strings.ToLower(strings.TrimSpace(filter))
	var rows *sql.Rows
	var err error
	if trimmed == "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, account_id, name, email_address, avatar_url, avatar_background_color, initials, avatar_path, avatar_fetched_at, updated_at
			FROM contacts
			ORDER BY name ASC, id ASC
			LIMIT ?
		`, limit)
	} else {
		like := "%" + escapeSQLiteLike(trimmed) + "%"
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, account_id, name, email_address, avatar_url, avatar_background_color, initials, avatar_path, avatar_fetched_at, updated_at
			FROM contacts
			WHERE lower(name) LIKE ? ESCAPE '\' OR lower(email_address) LIKE ? ESCAPE '\'
			ORDER BY name ASC, id ASC
			LIMIT ?
		`, like, like, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("query contacts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []ContactRecord
	for rows.Next() {
		var c ContactRecord
		if scanErr := rows.Scan(
			&c.ID, &c.AccountID, &c.Name, &c.EmailAddress,
			&c.AvatarURL, &c.AvatarBackgroundColor, &c.Initials,
			&c.AvatarPath, &c.AvatarFetchedAt, &c.UpdatedAt,
		); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ContactByID returns a single contact from the contacts table if present.
func (s *Store) ContactByID(ctx context.Context, id int64) (ContactRecord, bool, error) {
	if id <= 0 {
		return ContactRecord{}, false, nil
	}
	var c ContactRecord
	err := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, name, email_address, avatar_url, avatar_background_color, initials, avatar_path, avatar_fetched_at, updated_at
		FROM contacts WHERE id = ? LIMIT 1
	`, id).Scan(
		&c.ID, &c.AccountID, &c.Name, &c.EmailAddress,
		&c.AvatarURL, &c.AvatarBackgroundColor, &c.Initials,
		&c.AvatarPath, &c.AvatarFetchedAt, &c.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ContactRecord{}, false, nil
	}
	if err != nil {
		return ContactRecord{}, false, err
	}
	return c, true, nil
}

// PendingMutations lists outbox rows ordered FIFO (id ASC). If statuses is empty, all rows are returned.
func (s *Store) PendingMutations(ctx context.Context, statuses ...string) ([]PendingMutationRecord, error) {
	var rows *sql.Rows
	var err error
	if len(statuses) == 0 {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, client_op_id, kind, posting_id, topic_id, clearance_id, folder_id, contact_id,
				payload_json, created_at, attempts, next_retry_at, last_error, status
			FROM pending_mutations
			ORDER BY id ASC
		`)
	} else {
		placeholders := make([]string, len(statuses))
		args := make([]any, len(statuses))
		for i, st := range statuses {
			placeholders[i] = "?"
			args[i] = st
		}
		//nolint:gosec // placeholders contains only literal "?" markers
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, client_op_id, kind, posting_id, topic_id, clearance_id, folder_id, contact_id,
				payload_json, created_at, attempts, next_retry_at, last_error, status
			FROM pending_mutations
			WHERE status IN (`+strings.Join(placeholders, ",")+`)
			ORDER BY id ASC
		`, args...)
	}
	if err != nil {
		return nil, fmt.Errorf("query pending_mutations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []PendingMutationRecord
	for rows.Next() {
		var m PendingMutationRecord
		if scanErr := rows.Scan(
			&m.ID, &m.ClientOpID, &m.Kind, &m.PostingID, &m.TopicID, &m.ClearanceID,
			&m.FolderID, &m.ContactID, &m.PayloadJSON, &m.CreatedAt,
			&m.Attempts, &m.NextRetryAt, &m.LastError, &m.Status,
		); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// OutboxStatus returns counts and items in pending_mutations.
func (s *Store) OutboxStatus(ctx context.Context) (OutboxStatusSummary, error) {
	items, err := s.PendingMutations(ctx)
	if err != nil {
		return OutboxStatusSummary{}, err
	}
	if items == nil {
		items = []PendingMutationRecord{}
	}
	summary := OutboxStatusSummary{Items: items}
	for _, m := range items {
		switch m.Status {
		case "pending":
			summary.Pending++
			summary.TotalActive++
		case "in_flight":
			summary.InFlight++
			summary.TotalActive++
		case "failed_permanent":
			summary.FailedPermanent++
		}
	}
	return summary, nil
}

// ActiveOutboxCount returns the number of pending + in_flight mutations.
func (s *Store) ActiveOutboxCount(ctx context.Context) (int, error) {
	var cnt int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_mutations WHERE status IN ('pending', 'in_flight')`).Scan(&cnt)
	return cnt, err
}

func scanBox(row interface{ Scan(...any) error }) (BoxRecord, error) {
	var b BoxRecord
	var fully int
	err := row.Scan(
		&b.ID, &b.AccountID, &b.Kind, &b.Name,
		&b.NextHistoryURL, &b.NextIncrementalURL,
		&b.FeedSince, &b.FeedVersion, &b.SyncGen, &fully, &b.SyncedAt,
	)
	b.FullySynced = fully != 0
	return b, err
}

func scanPosting(row interface{ Scan(...any) error }) (PostingRecord, error) {
	var p PostingRecord
	var seen, bubbled, bubbleSurprise, hasAtt, blocked, hydrated int
	err := row.Scan(
		&p.ID, &p.AccountID, &p.BoxID, &p.BoxKind, &p.TopicID, &p.Kind, &p.Subject, &p.Summary,
		&p.SenderName, &p.AlternativeSenderName, &p.SenderEmail, &p.SenderContactID, &p.SenderAvatarURL,
		&p.SenderAvatarColor, &p.SenderAvatarPath, &seen, &bubbled, &p.BubbleUpAt, &bubbleSurprise, &p.ActiveAt,
		&p.CreatedAt, &p.EntryCount, &hasAtt, &blocked, &p.AppURL, &hydrated,
	)
	if err != nil {
		return PostingRecord{}, err
	}
	p.Seen = seen != 0
	p.BubbledUp = bubbled != 0
	p.BubbleUpSurprise = bubbleSurprise != 0
	p.HasAttachments = hasAtt != 0
	p.BlockedTrackers = blocked != 0
	p.Hydrated = hydrated != 0
	return p, nil
}

func escapeSQLiteLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
