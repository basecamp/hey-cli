package store

import (
	"context"
	"database/sql"
	"fmt"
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
	`CREATE INDEX IF NOT EXISTS idx_contacts_email ON contacts(lower(email_address))`,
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
		hydrated INTEGER NOT NULL DEFAULT 0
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

func initSchema(ctx context.Context, db *sql.DB) error {
	for _, stmt := range baseDDL {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("init schema: %w", err)
		}
	}

	for _, spec := range additiveColumns {
		existing, err := tableColumns(ctx, db, spec.table)
		if err != nil {
			return err
		}
		for _, col := range spec.columns {
			if existing[strings.ToLower(col.name)] {
				continue
			}
			alter := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", spec.table, col.name, col.def)
			if _, err := db.ExecContext(ctx, alter); err != nil {
				return fmt.Errorf("add column %s.%s: %w", spec.table, col.name, err)
			}
		}
	}

	for _, stmt := range postMigrateIndexes {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("create index: %w", err)
		}
	}

	if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO meta(key, value) VALUES('schema_version', ?)`, SchemaVersion); err != nil {
		return fmt.Errorf("set schema_version: %w", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE meta SET value = ? WHERE key = 'schema_version' AND value <> ?`, SchemaVersion, SchemaVersion); err != nil {
		return fmt.Errorf("update schema_version: %w", err)
	}
	return nil
}

func tableColumns(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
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
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("scan %s columns: %w", table, err)
		}
		cols[strings.ToLower(name)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s columns: %w", table, err)
	}
	return cols, nil
}
