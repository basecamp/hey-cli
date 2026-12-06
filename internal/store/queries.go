package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const boxSelectCols = `id, account_id, kind, name, next_history_url, next_incremental_url, feed_since, feed_version, sync_gen, fully_synced, synced_at`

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

func (s *Store) PostingByTopicID(ctx context.Context, topicID int64) (PostingRecord, bool, error) {
	if topicID <= 0 {
		return PostingRecord{}, false, nil
	}
	var p PostingRecord
	var seen, bubbled, hasAtt, blocked, hydrated int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, box_id, box_kind, topic_id, kind, subject, summary,
			sender_name, sender_email, sender_contact_id, sender_avatar_url,
			sender_avatar_color, sender_avatar_path, seen, bubbled_up, active_at,
			created_at, entry_count, has_attachments, blocked_trackers, app_url, hydrated
		FROM postings WHERE topic_id = ? LIMIT 1
	`, topicID).Scan(
		&p.ID, &p.AccountID, &p.BoxID, &p.BoxKind, &p.TopicID, &p.Kind, &p.Subject, &p.Summary,
		&p.SenderName, &p.SenderEmail, &p.SenderContactID, &p.SenderAvatarURL,
		&p.SenderAvatarColor, &p.SenderAvatarPath, &seen, &bubbled, &p.ActiveAt,
		&p.CreatedAt, &p.EntryCount, &hasAtt, &blocked, &p.AppURL, &hydrated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return PostingRecord{}, false, nil
	}
	if err != nil {
		return PostingRecord{}, false, err
	}
	p.Seen, p.BubbledUp, p.HasAttachments, p.BlockedTrackers, p.Hydrated = seen != 0, bubbled != 0, hasAtt != 0, blocked != 0, hydrated != 0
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
// imbox newest-first, then pending Screener clearances, then other boxes.
func (s *Store) NextUnhydratedTopics(ctx context.Context, accountID int64, limit int) ([]int64, error) {
	sqlLimit := -1
	if limit > 0 {
		sqlLimit = limit
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT topic_id FROM (
			SELECT topic_id, CASE WHEN box_kind = 'imbox' THEN 0 ELSE 2 END AS prio, active_at AS sort_at
			FROM postings WHERE topic_id > 0 AND kind <> 'bundle' AND hydrated = 0 AND (? = 0 OR account_id = ?)
			UNION ALL
			SELECT c.topic_id, 1 AS prio, c.created_at AS sort_at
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
