package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var baseDDL = []string{
	`CREATE TABLE IF NOT EXISTS meta (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS boxes (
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
	`CREATE TABLE IF NOT EXISTS contacts (
		id INTEGER PRIMARY KEY,
		account_id INTEGER NOT NULL DEFAULT 0,
		name TEXT NOT NULL DEFAULT '',
		email_address TEXT NOT NULL DEFAULT '',
		avatar_url TEXT NOT NULL DEFAULT '',
		avatar_background_color TEXT NOT NULL DEFAULT '',
		initials TEXT NOT NULL DEFAULT '',
		avatar_path TEXT NOT NULL DEFAULT '',
		avatar_fetched_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE IF NOT EXISTS postings (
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
		alternative_sender_name TEXT NOT NULL DEFAULT '',
		app_bundle_url TEXT NOT NULL DEFAULT '',
		posting_json TEXT NOT NULL DEFAULT '',
		seen INTEGER NOT NULL DEFAULT 0,
		bubbled_up INTEGER NOT NULL DEFAULT 0,
		muted INTEGER NOT NULL DEFAULT 0,
		box_group_id INTEGER NOT NULL DEFAULT 0,
		active_at TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT '',
		entry_count INTEGER NOT NULL DEFAULT 1,
		has_attachments INTEGER NOT NULL DEFAULT 0,
		blocked_trackers INTEGER NOT NULL DEFAULT 0,
		app_url TEXT NOT NULL DEFAULT '',
		hydrated INTEGER NOT NULL DEFAULT 0,
		resync_gen INTEGER NOT NULL DEFAULT 0,
		mutated_at TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE IF NOT EXISTS entries (
		id INTEGER PRIMARY KEY,
		topic_id INTEGER NOT NULL,
		account_id INTEGER NOT NULL DEFAULT 0,
		kind TEXT NOT NULL DEFAULT 'message',
		sender_name TEXT NOT NULL DEFAULT '',
		sender_email TEXT NOT NULL DEFAULT '',
		sender_contact_id INTEGER NOT NULL DEFAULT 0,
		sender_avatar_url TEXT NOT NULL DEFAULT '',
		sender_avatar_color TEXT NOT NULL DEFAULT '',
		sender_avatar_path TEXT NOT NULL DEFAULT '',
		alternative_sender_name TEXT NOT NULL DEFAULT '',
		to_list TEXT NOT NULL DEFAULT '',
		cc_list TEXT NOT NULL DEFAULT '',
		bcc_list TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		summary TEXT NOT NULL DEFAULT '',
		app_url TEXT NOT NULL DEFAULT '',
		screened_in INTEGER,
		body_state TEXT NOT NULL DEFAULT '',
		creator_json TEXT NOT NULL DEFAULT '',
		sender_json TEXT NOT NULL DEFAULT '',
		recipients_json TEXT NOT NULL DEFAULT '',
		received_via_json TEXT NOT NULL DEFAULT '',
		body_html TEXT NOT NULL DEFAULT '',
		body_text TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT '',
		has_body INTEGER NOT NULL DEFAULT 0,
		has_full_meta INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE IF NOT EXISTS topic_sync (
		topic_id INTEGER PRIMARY KEY,
		account_id INTEGER NOT NULL DEFAULT 0,
		index_complete INTEGER NOT NULL DEFAULT 0,
		bodies_complete INTEGER NOT NULL DEFAULT 0,
		recipients_complete INTEGER NOT NULL DEFAULT 0,
		full_meta_complete INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE IF NOT EXISTS posting_tombstones (
		posting_id INTEGER PRIMARY KEY,
		deleted_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS clearances (
		id INTEGER PRIMARY KEY,
		account_id INTEGER NOT NULL DEFAULT 0,
		topic_id INTEGER NOT NULL DEFAULT 0,
		sender_name TEXT NOT NULL DEFAULT '',
		sender_email TEXT NOT NULL DEFAULT '',
		sender_contact_id INTEGER NOT NULL DEFAULT 0,
		sender_avatar_url TEXT NOT NULL DEFAULT '',
		sender_avatar_color TEXT NOT NULL DEFAULT '',
		sender_avatar_path TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		summary TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS mail_fts USING fts5(
		topic_id UNINDEXED,
		subject,
		sender,
		summary,
		body,
		tokenize='unicode61'
	)`,
}

var postMigrateIndexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_contacts_email ON contacts(lower(email_address))`,
	`CREATE INDEX IF NOT EXISTS idx_postings_box_id_imbox ON postings(box_id, bubbled_up DESC, seen ASC, active_at DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_postings_box_id_active ON postings(box_id, active_at DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_postings_box_active ON postings(box_kind, seen, active_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_postings_imbox_sort ON postings(box_kind, bubbled_up DESC, seen ASC, active_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_postings_box_active_desc ON postings(box_kind, active_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_postings_topic ON postings(topic_id)`,
	`CREATE INDEX IF NOT EXISTS idx_postings_hydrated ON postings(hydrated, active_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_postings_account_box ON postings(account_id, box_kind, active_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_entries_topic ON entries(topic_id, created_at ASC)`,
	`CREATE INDEX IF NOT EXISTS idx_entries_missing_body ON entries(has_body, topic_id)`,
}

type columnSpec struct {
	name string
	def  string
}

var additiveColumns = []struct {
	table   string
	columns []columnSpec
}{
	{
		table: "boxes",
		columns: []columnSpec{
			{name: "account_id", def: "INTEGER NOT NULL DEFAULT 0"},
			{name: "feed_since", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "feed_version", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "sync_gen", def: "INTEGER NOT NULL DEFAULT 0"},
		},
	},
	{
		table: "postings",
		columns: []columnSpec{
			{name: "account_id", def: "INTEGER NOT NULL DEFAULT 0"},
			{name: "sender_contact_id", def: "INTEGER NOT NULL DEFAULT 0"},
			{name: "sender_avatar_url", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "sender_avatar_color", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "sender_avatar_path", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "alternative_sender_name", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "app_bundle_url", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "posting_json", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "muted", def: "INTEGER NOT NULL DEFAULT 0"},
			{name: "box_group_id", def: "INTEGER NOT NULL DEFAULT 0"},
			{name: "updated_at", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "resync_gen", def: "INTEGER NOT NULL DEFAULT 0"},
			{name: "mutated_at", def: "TEXT NOT NULL DEFAULT ''"},
		},
	},
	{
		table: "entries",
		columns: []columnSpec{
			{name: "account_id", def: "INTEGER NOT NULL DEFAULT 0"},
			{name: "sender_contact_id", def: "INTEGER NOT NULL DEFAULT 0"},
			{name: "sender_avatar_url", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "sender_avatar_color", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "sender_avatar_path", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "alternative_sender_name", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "bcc_list", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "summary", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "app_url", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "screened_in", def: "INTEGER"},
			{name: "body_state", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "creator_json", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "sender_json", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "recipients_json", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "received_via_json", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "updated_at", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "has_full_meta", def: "INTEGER NOT NULL DEFAULT 0"},
		},
	},
	{
		table: "clearances",
		columns: []columnSpec{
			{name: "account_id", def: "INTEGER NOT NULL DEFAULT 0"},
			{name: "sender_contact_id", def: "INTEGER NOT NULL DEFAULT 0"},
			{name: "sender_avatar_url", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "sender_avatar_color", def: "TEXT NOT NULL DEFAULT ''"},
			{name: "sender_avatar_path", def: "TEXT NOT NULL DEFAULT ''"},
		},
	},
}

func (s *Store) initSchema(ctx context.Context) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		ver, hasVersion, err := readSchemaVersionTx(ctx, tx)
		if err != nil {
			return err
		}
		if hasVersion {
			if ver > CurrentSchemaVersion {
				return fmt.Errorf("%w: database is v%d, supported up to v%d", ErrSchemaVersionTooNew, ver, CurrentSchemaVersion)
			}
			if ver == CurrentSchemaVersion {
				return nil
			}
		}

		for _, stmt := range baseDDL {
			if _, execErr := tx.ExecContext(ctx, stmt); execErr != nil {
				return fmt.Errorf("init schema: %w", execErr)
			}
		}

		for _, spec := range additiveColumns {
			existing, colErr := tableColumnsTx(ctx, tx, spec.table)
			if colErr != nil {
				return colErr
			}
			for _, col := range spec.columns {
				if existing[strings.ToLower(col.name)] {
					continue
				}
				alter := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", spec.table, col.name, col.def)
				if _, alterErr := tx.ExecContext(ctx, alter); alterErr != nil {
					return fmt.Errorf("add column %s.%s: %w", spec.table, col.name, alterErr)
				}
			}
		}

		for _, stmt := range postMigrateIndexes {
			if _, idxErr := tx.ExecContext(ctx, stmt); idxErr != nil {
				return fmt.Errorf("create index: %w", idxErr)
			}
		}

		if _, verErr := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('schema_version', ?)`, SchemaVersion); verErr != nil {
			return fmt.Errorf("set schema_version: %w", verErr)
		}
		return nil
	})
}

func checkReadOnlySchemaVersion(ctx context.Context, db *sql.DB) error {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&raw)
	if err != nil {
		return fmt.Errorf("read schema_version: %w", err)
	}
	ver, parseErr := strconv.Atoi(strings.TrimSpace(raw))
	if parseErr != nil || ver <= 0 {
		return fmt.Errorf("invalid schema_version %q", raw)
	}
	if ver > CurrentSchemaVersion {
		return fmt.Errorf("%w: database is v%d, supported up to v%d", ErrSchemaVersionTooNew, ver, CurrentSchemaVersion)
	}
	if ver < CurrentSchemaVersion {
		return fmt.Errorf("mail database schema v%d needs upgrade to v%d", ver, CurrentSchemaVersion)
	}
	return nil
}

func readSchemaVersionTx(ctx context.Context, tx *sql.Tx) (int, bool, error) {
	var tableExists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='meta'`).Scan(&tableExists); err != nil {
		return 0, false, fmt.Errorf("inspect meta table: %w", err)
	}
	if tableExists == 0 {
		return 0, false, nil
	}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read schema_version: %w", err)
	}
	ver, parseErr := strconv.Atoi(strings.TrimSpace(raw))
	if parseErr != nil || ver <= 0 {
		return 0, false, fmt.Errorf("invalid schema_version %q", raw)
	}
	return ver, true, nil
}

func tableColumnsTx(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	defer func() { _ = rows.Close() }()

	cols := make(map[string]bool)
	for rows.Next() {
		var (
			cid     int
			name    string
			colType string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if scanErr := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); scanErr != nil {
			return nil, fmt.Errorf("scan %s columns: %w", table, scanErr)
		}
		cols[strings.ToLower(name)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s columns: %w", table, err)
	}
	return cols, nil
}
