package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

const worldPostSelectCols = `token, world_post_id, posting_id, account_id, list_email, subject, summary, body_html, body_text, public_url, app_url, delivered, deliverable, pinned_at, created_at, updated_at, hydrated`

func scanWorldPostRow(scan func(dest ...any) error) (WorldPostRecord, error) {
	var rec WorldPostRecord
	var delivered, deliverable, hydrated int
	if err := scan(
		&rec.Token, &rec.WorldPostID, &rec.PostingID, &rec.AccountID, &rec.ListEmail,
		&rec.Subject, &rec.Summary, &rec.BodyHTML, &rec.BodyText, &rec.PublicURL,
		&rec.AppURL, &delivered, &deliverable, &rec.PinnedAt, &rec.CreatedAt,
		&rec.UpdatedAt, &hydrated,
	); err != nil {
		return WorldPostRecord{}, err
	}
	rec.Delivered = delivered != 0
	rec.Deliverable = deliverable != 0
	rec.Hydrated = hydrated != 0
	return rec, nil
}

// SaveWorldPost upserts a HEY World post and marks matching world/post postings hydrated.
func (s *Store) SaveWorldPost(ctx context.Context, rec WorldPostRecord) error {
	rec.Token = strings.TrimSpace(rec.Token)
	if rec.Token == "" {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		postingID := rec.PostingID
		if postingID <= 0 {
			_ = tx.QueryRowContext(ctx,
				`SELECT id FROM postings WHERE kind = 'world/post' AND app_url LIKE ? ORDER BY active_at DESC LIMIT 1`,
				"%/world/posts/"+rec.Token,
			).Scan(&postingID)
			rec.PostingID = postingID
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO world_posts (
				token, world_post_id, posting_id, account_id, list_email,
				subject, summary, body_html, body_text, public_url, app_url,
				delivered, deliverable, pinned_at, created_at, updated_at, hydrated
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(token) DO UPDATE SET
				world_post_id = CASE WHEN excluded.world_post_id > 0 THEN excluded.world_post_id ELSE world_posts.world_post_id END,
				posting_id = CASE WHEN excluded.posting_id > 0 THEN excluded.posting_id ELSE world_posts.posting_id END,
				account_id = CASE WHEN excluded.account_id > 0 THEN excluded.account_id ELSE world_posts.account_id END,
				list_email = CASE WHEN excluded.list_email <> '' THEN excluded.list_email ELSE world_posts.list_email END,
				subject = CASE WHEN excluded.subject <> '' THEN excluded.subject ELSE world_posts.subject END,
				summary = CASE WHEN excluded.summary <> '' THEN excluded.summary ELSE world_posts.summary END,
				body_html = CASE WHEN excluded.hydrated = 1 THEN excluded.body_html ELSE world_posts.body_html END,
				body_text = CASE WHEN excluded.hydrated = 1 THEN excluded.body_text ELSE world_posts.body_text END,
				public_url = CASE WHEN excluded.public_url <> '' THEN excluded.public_url ELSE world_posts.public_url END,
				app_url = CASE WHEN excluded.app_url <> '' THEN excluded.app_url ELSE world_posts.app_url END,
				delivered = CASE WHEN excluded.hydrated = 1 THEN excluded.delivered ELSE world_posts.delivered END,
				deliverable = CASE WHEN excluded.hydrated = 1 THEN excluded.deliverable ELSE world_posts.deliverable END,
				pinned_at = CASE WHEN excluded.hydrated = 1 THEN excluded.pinned_at ELSE world_posts.pinned_at END,
				created_at = CASE WHEN excluded.created_at <> '' THEN excluded.created_at ELSE world_posts.created_at END,
				updated_at = CASE WHEN excluded.updated_at <> '' THEN excluded.updated_at ELSE world_posts.updated_at END,
				hydrated = MAX(world_posts.hydrated, excluded.hydrated)
		`,
			rec.Token, rec.WorldPostID, rec.PostingID, rec.AccountID, rec.ListEmail,
			rec.Subject, rec.Summary, rec.BodyHTML, rec.BodyText, rec.PublicURL, rec.AppURL,
			boolToInt(rec.Delivered), boolToInt(rec.Deliverable), rec.PinnedAt,
			rec.CreatedAt, rec.UpdatedAt, boolToInt(rec.Hydrated),
		); err != nil {
			return fmt.Errorf("upsert world_post %s: %w", rec.Token, err)
		}

		if rec.Hydrated {
			if rec.PostingID > 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE postings SET hydrated = 1 WHERE id = ?`, rec.PostingID); err != nil {
					return fmt.Errorf("mark world posting hydrated: %w", err)
				}
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE postings SET hydrated = 1 WHERE kind = 'world/post' AND app_url LIKE ?`,
				"%/world/posts/"+rec.Token,
			); err != nil {
				return fmt.Errorf("mark world posting by token hydrated: %w", err)
			}
		}
		return nil
	})
}

// WorldPostByToken returns a cached HEY World post by its token.
func (s *Store) WorldPostByToken(ctx context.Context, token string) (WorldPostRecord, bool, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return WorldPostRecord{}, false, nil
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+worldPostSelectCols+` FROM world_posts WHERE token = ? LIMIT 1`, token)
	rec, err := scanWorldPostRow(row.Scan)
	if err == sql.ErrNoRows {
		return WorldPostRecord{}, false, nil
	}
	if err != nil {
		return WorldPostRecord{}, false, err
	}
	return rec, true, nil
}

// WorldPostByPostingID returns a cached HEY World post by its Imbox posting ID.
func (s *Store) WorldPostByPostingID(ctx context.Context, postingID int64) (WorldPostRecord, bool, error) {
	if postingID <= 0 {
		return WorldPostRecord{}, false, nil
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+worldPostSelectCols+` FROM world_posts WHERE posting_id = ? LIMIT 1`, postingID)
	rec, err := scanWorldPostRow(row.Scan)
	if err == sql.ErrNoRows {
		return WorldPostRecord{}, false, nil
	}
	if err != nil {
		return WorldPostRecord{}, false, err
	}
	return rec, true, nil
}

// NextUnhydratedWorldPosts returns unhydrated world/post postings newest-first.
func (s *Store) NextUnhydratedWorldPosts(ctx context.Context, accountID int64, limit int) ([]UnhydratedWorldPostCandidate, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, account_id, app_url, subject, summary, created_at, active_at
		FROM postings
		WHERE kind = 'world/post' AND hydrated = 0 AND app_url <> ''
			AND (? = 0 OR account_id = ?)
		ORDER BY active_at DESC, id DESC
		LIMIT ?
	`, accountID, accountID, limit)
	if err != nil {
		return nil, fmt.Errorf("query unhydrated world posts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []UnhydratedWorldPostCandidate
	for rows.Next() {
		var c UnhydratedWorldPostCandidate
		if scanErr := rows.Scan(&c.PostingID, &c.AccountID, &c.AppURL, &c.Subject, &c.Summary, &c.CreatedAt, &c.ActiveAt); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListWorldPosts returns cached HEY World posts filtered by optional accountID and listEmail.
func (s *Store) ListWorldPosts(ctx context.Context, accountID int64, listEmail string, limit int) ([]WorldPostRecord, error) {
	if limit <= 0 {
		limit = 1000
	}
	listEmail = strings.ToLower(strings.TrimSpace(listEmail))
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+worldPostSelectCols+`
		FROM world_posts
		WHERE (? = 0 OR account_id = ?)
			AND (? = '' OR lower(list_email) = ?)
		ORDER BY created_at DESC, world_post_id DESC
		LIMIT ?
	`, accountID, accountID, listEmail, listEmail, limit)
	if err != nil {
		return nil, fmt.Errorf("list world posts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []WorldPostRecord
	for rows.Next() {
		rec, scanErr := scanWorldPostRow(rows.Scan)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}
