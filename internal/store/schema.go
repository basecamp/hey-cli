package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
)

var dropOldDDL = []string{
	`DROP TABLE IF EXISTS mail_fts`,
	`DROP TABLE IF EXISTS posting_folders`,
	`DROP TABLE IF EXISTS folders`,
	`DROP TABLE IF EXISTS postings`,
	`DROP TABLE IF EXISTS entries`,
	`DROP TABLE IF EXISTS clearances`,
	`DROP TABLE IF EXISTS boxes`,
	`DROP TABLE IF EXISTS contacts`,
	`DROP TABLE IF EXISTS topic_sync`,
	`DROP TABLE IF EXISTS posting_tombstones`,
	`DROP TABLE IF EXISTS meta`,
}

var schemaDDL = []string{
	`CREATE TABLE meta (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	`CREATE TABLE boxes (
		id INTEGER PRIMARY KEY,
		account_id INTEGER NOT NULL DEFAULT 0,
		kind TEXT NOT NULL,
		name TEXT NOT NULL,
		next_history_url TEXT NOT NULL DEFAULT '',
		next_incremental_url TEXT NOT NULL DEFAULT '',
		feed_since TEXT NOT NULL DEFAULT '',
		feed_version TEXT NOT NULL DEFAULT '',
		sync_gen INTEGER NOT NULL DEFAULT 0,
		fully_synced INTEGER NOT NULL DEFAULT 0,
		synced_at TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE postings (
		id INTEGER PRIMARY KEY,
		account_id INTEGER NOT NULL DEFAULT 0,
		box_id INTEGER NOT NULL DEFAULT 0,
		box_kind TEXT NOT NULL,
		topic_id INTEGER NOT NULL DEFAULT 0,
		kind TEXT NOT NULL DEFAULT 'topic',
		subject TEXT NOT NULL DEFAULT '',
		summary TEXT NOT NULL DEFAULT '',
		sender_name TEXT NOT NULL DEFAULT '',
		sender_email TEXT NOT NULL DEFAULT '',
		sender_contact_id INTEGER NOT NULL DEFAULT 0,
		sender_avatar_url TEXT NOT NULL DEFAULT '',
		sender_avatar_color TEXT NOT NULL DEFAULT '',
		sender_avatar_path TEXT NOT NULL DEFAULT '',
		seen INTEGER NOT NULL DEFAULT 0,
		bubbled_up INTEGER NOT NULL DEFAULT 0,
		active_at TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT '',
		entry_count INTEGER NOT NULL DEFAULT 1,
		has_attachments INTEGER NOT NULL DEFAULT 0,
		blocked_trackers INTEGER NOT NULL DEFAULT 0,
		app_url TEXT NOT NULL DEFAULT '',
		hydrated INTEGER NOT NULL DEFAULT 0,
		resync_gen INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE entries (
		id INTEGER PRIMARY KEY,
		topic_id INTEGER NOT NULL,
		account_id INTEGER NOT NULL DEFAULT 0,
		kind TEXT NOT NULL DEFAULT 'message',
		sender_name TEXT NOT NULL DEFAULT '',
		sender_email TEXT NOT NULL DEFAULT '',
		sender_avatar_url TEXT NOT NULL DEFAULT '',
		sender_avatar_color TEXT NOT NULL DEFAULT '',
		sender_avatar_path TEXT NOT NULL DEFAULT '',
		to_list TEXT NOT NULL DEFAULT '',
		cc_list TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		body_html TEXT NOT NULL DEFAULT '',
		body_text TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT '',
		has_body INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE clearances (
		id INTEGER PRIMARY KEY,
		account_id INTEGER NOT NULL DEFAULT 0,
		topic_id INTEGER NOT NULL DEFAULT 0,
		sender_name TEXT NOT NULL DEFAULT '',
		sender_email TEXT NOT NULL DEFAULT '',
		sender_avatar_url TEXT NOT NULL DEFAULT '',
		sender_avatar_color TEXT NOT NULL DEFAULT '',
		sender_avatar_path TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		summary TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE folders (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		created_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE posting_folders (
		posting_id INTEGER NOT NULL,
		folder_id INTEGER NOT NULL,
		PRIMARY KEY (posting_id, folder_id)
	)`,
	`CREATE VIRTUAL TABLE mail_fts USING fts5(
		topic_id UNINDEXED,
		subject,
		sender,
		summary,
		body,
		tokenize='unicode61'
	)`,
	`CREATE INDEX idx_postings_box_active ON postings(box_kind, active_at DESC)`,
	`CREATE INDEX idx_postings_box_id_active ON postings(box_id, active_at DESC)`,
	`CREATE INDEX idx_postings_imbox_sort ON postings(box_kind, bubbled_up DESC, seen ASC, active_at DESC)`,
	`CREATE INDEX idx_postings_topic ON postings(topic_id)`,
	`CREATE INDEX idx_postings_hydrated ON postings(hydrated, active_at DESC)`,
	`CREATE INDEX idx_entries_topic ON entries(topic_id, created_at ASC)`,
	`CREATE INDEX idx_posting_folders_folder_posting ON posting_folders(folder_id, posting_id)`,
}

// v5AdditiveDDL creates the schema v5 label tables and index idempotently so
// existing v4 databases upgrade in-place without wiping synced mail.
var v5AdditiveDDL = []string{
	`CREATE TABLE IF NOT EXISTS folders (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		created_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE IF NOT EXISTS posting_folders (
		posting_id INTEGER NOT NULL,
		folder_id INTEGER NOT NULL,
		PRIMARY KEY (posting_id, folder_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_posting_folders_folder_posting ON posting_folders(folder_id, posting_id)`,
}

// incrementalIndexDDL holds additive indexes safe to create in-place on
// existing v4/v5 databases without wiping mail.db.
var incrementalIndexDDL = []struct {
	name string
	ddl  string
}{
	{"idx_entries_has_body", `CREATE INDEX IF NOT EXISTS idx_entries_has_body ON entries(has_body, topic_id)`},
	{"idx_postings_avatar_url", `CREATE INDEX IF NOT EXISTS idx_postings_avatar_url ON postings(sender_avatar_url, sender_avatar_path) WHERE sender_avatar_url <> ''`},
	{"idx_entries_avatar_url", `CREATE INDEX IF NOT EXISTS idx_entries_avatar_url ON entries(sender_avatar_url, sender_avatar_path) WHERE sender_avatar_url <> ''`},
	{"idx_clearances_avatar_url", `CREATE INDEX IF NOT EXISTS idx_clearances_avatar_url ON clearances(sender_avatar_url, sender_avatar_path) WHERE sender_avatar_url <> ''`},
	{"idx_posting_folders_folder_posting", `CREATE INDEX IF NOT EXISTS idx_posting_folders_folder_posting ON posting_folders(folder_id, posting_id)`},
}

func (s *Store) hasAllIncrementalIndexes(ctx context.Context) bool {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE (type = 'index' AND name IN ('idx_entries_has_body', 'idx_postings_avatar_url', 'idx_entries_avatar_url', 'idx_clearances_avatar_url', 'idx_posting_folders_folder_posting'))
		   OR (type = 'table' AND name IN ('folders', 'posting_folders'))
	`).Scan(&count)
	return err == nil && count == len(incrementalIndexDDL)+2
}

func (s *Store) initSchema(ctx context.Context) error {
	// Fast lock-free check when the DB is already initialized at CurrentSchemaVersion.
	var ver int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if ver > CurrentSchemaVersion {
		return fmt.Errorf("%w: database is v%d, supported up to v%d", ErrSchemaVersionTooNew, ver, CurrentSchemaVersion)
	}
	if ver == CurrentSchemaVersion && s.hasAllIncrementalIndexes(ctx) {
		return nil
	}

	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		var txVer int
		if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&txVer); err != nil {
			return fmt.Errorf("read user_version: %w", err)
		}
		if txVer > CurrentSchemaVersion {
			return fmt.Errorf("%w: database is v%d, supported up to v%d", ErrSchemaVersionTooNew, txVer, CurrentSchemaVersion)
		}
		switch {
		case txVer == 4:
			for _, stmt := range v5AdditiveDDL {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("migrate v4 to v5: %w", err)
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('schema_version', ?)`, strconv.Itoa(CurrentSchemaVersion)); err != nil {
				return fmt.Errorf("set schema_version: %w", err)
			}
			if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", CurrentSchemaVersion)); err != nil {
				return fmt.Errorf("set user_version: %w", err)
			}
		case txVer != CurrentSchemaVersion:
			for _, stmt := range dropOldDDL {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("reset old schema: %w", err)
				}
			}
			for _, stmt := range schemaDDL {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("init schema: %w", err)
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES('schema_version', ?)`, strconv.Itoa(CurrentSchemaVersion)); err != nil {
				return fmt.Errorf("set schema_version: %w", err)
			}
			if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", CurrentSchemaVersion)); err != nil {
				return fmt.Errorf("set user_version: %w", err)
			}
		default:
			for _, stmt := range v5AdditiveDDL {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("ensure v5 tables: %w", err)
				}
			}
		}
		for _, idx := range incrementalIndexDDL {
			if _, err := tx.ExecContext(ctx, idx.ddl); err != nil {
				return fmt.Errorf("create index %s: %w", idx.name, err)
			}
		}
		return nil
	})
}
