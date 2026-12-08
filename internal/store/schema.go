package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
)

var dropOldDDL = []string{
	`DROP TABLE IF EXISTS agent_chats`,
	`DROP TABLE IF EXISTS world_posts`,
	`DROP TABLE IF EXISTS mail_fts`,
	`DROP TABLE IF EXISTS pending_mutations`,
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
		bundled INTEGER NOT NULL DEFAULT 0,
		bubbled_up INTEGER NOT NULL DEFAULT 0,
		bubble_up_at TEXT NOT NULL DEFAULT '',
		bubble_up_surprise INTEGER NOT NULL DEFAULT 0,
		active_at TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT '',
		entry_count INTEGER NOT NULL DEFAULT 1,
		has_attachments INTEGER NOT NULL DEFAULT 0,
		blocked_trackers INTEGER NOT NULL DEFAULT 0,
		app_url TEXT NOT NULL DEFAULT '',
		hydrated INTEGER NOT NULL DEFAULT 0,
		resync_gen INTEGER NOT NULL DEFAULT 0,
		alternative_sender_name TEXT NOT NULL DEFAULT '',
		app_bundle_url TEXT NOT NULL DEFAULT '',
		posting_json TEXT NOT NULL DEFAULT '',
		muted INTEGER NOT NULL DEFAULT 0,
		box_group_id INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL DEFAULT ''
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
		has_body INTEGER NOT NULL DEFAULT 0,
		sender_contact_id INTEGER NOT NULL DEFAULT 0,
		alternative_sender_name TEXT NOT NULL DEFAULT '',
		bcc_list TEXT NOT NULL DEFAULT '',
		summary TEXT NOT NULL DEFAULT '',
		app_url TEXT NOT NULL DEFAULT '',
		screened_in INTEGER,
		body_state TEXT NOT NULL DEFAULT '',
		creator_json TEXT NOT NULL DEFAULT '',
		sender_json TEXT NOT NULL DEFAULT '',
		recipients_json TEXT NOT NULL DEFAULT '',
		received_via_json TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT '',
		has_full_meta INTEGER NOT NULL DEFAULT 0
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
		created_at TEXT NOT NULL DEFAULT '',
		sender_contact_id INTEGER NOT NULL DEFAULT 0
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
	`CREATE TABLE contacts (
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
	`CREATE TABLE pending_mutations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		client_op_id TEXT NOT NULL UNIQUE,
		kind TEXT NOT NULL,
		posting_id INTEGER NOT NULL DEFAULT 0,
		topic_id INTEGER NOT NULL DEFAULT 0,
		clearance_id INTEGER NOT NULL DEFAULT 0,
		folder_id INTEGER NOT NULL DEFAULT 0,
		contact_id INTEGER NOT NULL DEFAULT 0,
		payload_json TEXT NOT NULL,
		created_at TEXT NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		next_retry_at TEXT NOT NULL DEFAULT '',
		last_error TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'pending'
	)`,
	`CREATE TABLE world_posts (
		token TEXT PRIMARY KEY,
		world_post_id INTEGER NOT NULL DEFAULT 0,
		posting_id INTEGER NOT NULL DEFAULT 0,
		account_id INTEGER NOT NULL DEFAULT 0,
		list_email TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		summary TEXT NOT NULL DEFAULT '',
		body_html TEXT NOT NULL DEFAULT '',
		body_text TEXT NOT NULL DEFAULT '',
		public_url TEXT NOT NULL DEFAULT '',
		app_url TEXT NOT NULL DEFAULT '',
		delivered INTEGER NOT NULL DEFAULT 0,
		deliverable INTEGER NOT NULL DEFAULT 0,
		pinned_at TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT '',
		hydrated INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE agent_chats (
		key TEXT PRIMARY KEY,
		payload_json TEXT NOT NULL DEFAULT '{}',
		updated_at TEXT NOT NULL DEFAULT '',
		deleted_at TEXT NOT NULL DEFAULT '',
		dirty INTEGER NOT NULL DEFAULT 0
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
	`CREATE INDEX idx_contacts_email ON contacts(lower(email_address))`,
	`CREATE INDEX idx_pending_mutations_status ON pending_mutations(status, id ASC)`,
}

// v6AdditiveTableDDL creates schema v5/v6 tables idempotently so existing v4/v5
// and MailStore-compatible databases upgrade in-place without wiping synced mail.
var v6AdditiveTableDDL = []string{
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
	`CREATE TABLE IF NOT EXISTS pending_mutations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		client_op_id TEXT NOT NULL UNIQUE,
		kind TEXT NOT NULL,
		posting_id INTEGER NOT NULL DEFAULT 0,
		topic_id INTEGER NOT NULL DEFAULT 0,
		clearance_id INTEGER NOT NULL DEFAULT 0,
		folder_id INTEGER NOT NULL DEFAULT 0,
		contact_id INTEGER NOT NULL DEFAULT 0,
		payload_json TEXT NOT NULL,
		created_at TEXT NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		next_retry_at TEXT NOT NULL DEFAULT '',
		last_error TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'pending'
	)`,
	`CREATE TABLE IF NOT EXISTS world_posts (
		token TEXT PRIMARY KEY,
		world_post_id INTEGER NOT NULL DEFAULT 0,
		posting_id INTEGER NOT NULL DEFAULT 0,
		account_id INTEGER NOT NULL DEFAULT 0,
		list_email TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		summary TEXT NOT NULL DEFAULT '',
		body_html TEXT NOT NULL DEFAULT '',
		body_text TEXT NOT NULL DEFAULT '',
		public_url TEXT NOT NULL DEFAULT '',
		app_url TEXT NOT NULL DEFAULT '',
		delivered INTEGER NOT NULL DEFAULT 0,
		deliverable INTEGER NOT NULL DEFAULT 0,
		pinned_at TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT '',
		hydrated INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE IF NOT EXISTS agent_chats (
		key TEXT PRIMARY KEY,
		payload_json TEXT NOT NULL DEFAULT '{}',
		updated_at TEXT NOT NULL DEFAULT '',
		deleted_at TEXT NOT NULL DEFAULT '',
		dirty INTEGER NOT NULL DEFAULT 0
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

type columnSpec struct {
	table string
	col   string
	def   string
}

var additiveColumns = []columnSpec{
	{"boxes", "feed_since", "TEXT NOT NULL DEFAULT ''"},
	{"boxes", "feed_version", "TEXT NOT NULL DEFAULT ''"},
	{"boxes", "sync_gen", "INTEGER NOT NULL DEFAULT 0"},
	{"postings", "sender_contact_id", "INTEGER NOT NULL DEFAULT 0"},
	{"postings", "sender_avatar_color", "TEXT NOT NULL DEFAULT ''"},
	{"postings", "sender_avatar_path", "TEXT NOT NULL DEFAULT ''"},
	{"postings", "resync_gen", "INTEGER NOT NULL DEFAULT 0"},
	{"postings", "alternative_sender_name", "TEXT NOT NULL DEFAULT ''"},
	{"postings", "app_bundle_url", "TEXT NOT NULL DEFAULT ''"},
	{"postings", "posting_json", "TEXT NOT NULL DEFAULT ''"},
	{"postings", "muted", "INTEGER NOT NULL DEFAULT 0"},
	{"postings", "box_group_id", "INTEGER NOT NULL DEFAULT 0"},
	{"postings", "updated_at", "TEXT NOT NULL DEFAULT ''"},
	{"postings", "bubble_up_at", "TEXT NOT NULL DEFAULT ''"},
	{"postings", "bubble_up_surprise", "INTEGER NOT NULL DEFAULT 0"},
	{"postings", "bundled", "INTEGER NOT NULL DEFAULT 0"},
	{"entries", "sender_avatar_color", "TEXT NOT NULL DEFAULT ''"},
	{"entries", "sender_avatar_path", "TEXT NOT NULL DEFAULT ''"},
	{"entries", "sender_contact_id", "INTEGER NOT NULL DEFAULT 0"},
	{"entries", "alternative_sender_name", "TEXT NOT NULL DEFAULT ''"},
	{"entries", "bcc_list", "TEXT NOT NULL DEFAULT ''"},
	{"entries", "summary", "TEXT NOT NULL DEFAULT ''"},
	{"entries", "app_url", "TEXT NOT NULL DEFAULT ''"},
	{"entries", "screened_in", "INTEGER"},
	{"entries", "body_state", "TEXT NOT NULL DEFAULT ''"},
	{"entries", "creator_json", "TEXT NOT NULL DEFAULT ''"},
	{"entries", "sender_json", "TEXT NOT NULL DEFAULT ''"},
	{"entries", "recipients_json", "TEXT NOT NULL DEFAULT ''"},
	{"entries", "received_via_json", "TEXT NOT NULL DEFAULT ''"},
	{"entries", "updated_at", "TEXT NOT NULL DEFAULT ''"},
	{"entries", "has_full_meta", "INTEGER NOT NULL DEFAULT 0"},
	{"clearances", "sender_avatar_color", "TEXT NOT NULL DEFAULT ''"},
	{"clearances", "sender_avatar_path", "TEXT NOT NULL DEFAULT ''"},
	{"clearances", "sender_contact_id", "INTEGER NOT NULL DEFAULT 0"},
}

// incrementalIndexDDL holds additive indexes safe to create in-place on
// existing v4/v5/v6 databases without wiping mail.db.
var incrementalIndexDDL = []struct {
	name string
	ddl  string
}{
	{"idx_postings_box_active", `CREATE INDEX IF NOT EXISTS idx_postings_box_active ON postings(box_kind, active_at DESC)`},
	{"idx_postings_box_id_active", `CREATE INDEX IF NOT EXISTS idx_postings_box_id_active ON postings(box_id, active_at DESC)`},
	{"idx_postings_imbox_sort", `CREATE INDEX IF NOT EXISTS idx_postings_imbox_sort ON postings(box_kind, bubbled_up DESC, seen ASC, active_at DESC)`},
	{"idx_postings_topic", `CREATE INDEX IF NOT EXISTS idx_postings_topic ON postings(topic_id)`},
	{"idx_postings_hydrated", `CREATE INDEX IF NOT EXISTS idx_postings_hydrated ON postings(hydrated, active_at DESC)`},
	{"idx_entries_topic", `CREATE INDEX IF NOT EXISTS idx_entries_topic ON entries(topic_id, created_at ASC)`},
	{"idx_entries_has_body", `CREATE INDEX IF NOT EXISTS idx_entries_has_body ON entries(has_body, topic_id)`},
	{"idx_postings_avatar_url", `CREATE INDEX IF NOT EXISTS idx_postings_avatar_url ON postings(sender_avatar_url, sender_avatar_path) WHERE sender_avatar_url <> ''`},
	{"idx_entries_avatar_url", `CREATE INDEX IF NOT EXISTS idx_entries_avatar_url ON entries(sender_avatar_url, sender_avatar_path) WHERE sender_avatar_url <> ''`},
	{"idx_clearances_avatar_url", `CREATE INDEX IF NOT EXISTS idx_clearances_avatar_url ON clearances(sender_avatar_url, sender_avatar_path) WHERE sender_avatar_url <> ''`},
	{"idx_posting_folders_folder_posting", `CREATE INDEX IF NOT EXISTS idx_posting_folders_folder_posting ON posting_folders(folder_id, posting_id)`},
	{"idx_contacts_email", `CREATE INDEX IF NOT EXISTS idx_contacts_email ON contacts(lower(email_address))`},
	{"idx_pending_mutations_status", `CREATE INDEX IF NOT EXISTS idx_pending_mutations_status ON pending_mutations(status, id ASC)`},
	{"idx_world_posts_posting", `CREATE INDEX IF NOT EXISTS idx_world_posts_posting ON world_posts(posting_id)`},
	{"idx_world_posts_created", `CREATE INDEX IF NOT EXISTS idx_world_posts_created ON world_posts(created_at DESC)`},
	{"idx_agent_chats_dirty", `CREATE INDEX IF NOT EXISTS idx_agent_chats_dirty ON agent_chats(dirty, updated_at ASC)`},
}

func (s *Store) hasAllIncrementalIndexes(ctx context.Context) bool {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE (type = 'index' AND name IN (
			'idx_postings_box_active', 'idx_postings_box_id_active', 'idx_postings_imbox_sort',
			'idx_postings_topic', 'idx_postings_hydrated', 'idx_entries_topic',
			'idx_entries_has_body', 'idx_postings_avatar_url', 'idx_entries_avatar_url',
			'idx_clearances_avatar_url', 'idx_posting_folders_folder_posting',
			'idx_contacts_email', 'idx_pending_mutations_status',
			'idx_world_posts_posting', 'idx_world_posts_created',
			'idx_agent_chats_dirty'
		))
		   OR (type = 'table' AND name IN ('folders', 'posting_folders', 'contacts', 'pending_mutations', 'world_posts', 'agent_chats'))
	`).Scan(&count)
	return err == nil && count == len(incrementalIndexDDL)+6
}

func (s *Store) hasAllAdditiveColumns(ctx context.Context) bool {
	checked := make(map[string]map[string]bool)
	for _, spec := range additiveColumns {
		cols, ok := checked[spec.table]
		if !ok {
			rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, spec.table))
			if err != nil {
				return false
			}
			cols = make(map[string]bool)
			for rows.Next() {
				var cid, notNull, pk int
				var name, ctype string
				var dflt sql.NullString
				if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
					_ = rows.Close()
					return false
				}
				cols[name] = true
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return false
			}
			checked[spec.table] = cols
		}
		if !cols[spec.col] {
			return false
		}
	}
	return true
}

func hasTableTx(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	var exists int
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)`, table).Scan(&exists)
	return exists != 0, err
}

func tableColumnsTx(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull int
		var dflt sql.NullString
		var pk int
		if scanErr := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); scanErr != nil {
			return nil, scanErr
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func ensureAdditiveSchemaTx(ctx context.Context, tx *sql.Tx) error {
	for _, stmt := range v6AdditiveTableDDL {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("ensure v6 tables: %w", err)
		}
	}
	colCache := make(map[string]map[string]bool)
	for _, spec := range additiveColumns {
		cols, ok := colCache[spec.table]
		if !ok {
			var err error
			cols, err = tableColumnsTx(ctx, tx, spec.table)
			if err != nil {
				return fmt.Errorf("inspect %s columns: %w", spec.table, err)
			}
			colCache[spec.table] = cols
		}
		if !cols[spec.col] {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, spec.table, spec.col, spec.def)); err != nil {
				return fmt.Errorf("add column %s.%s: %w", spec.table, spec.col, err)
			}
			cols[spec.col] = true
			if spec.table == "postings" && spec.col == "bundled" {
				// Backfill bundled=1 for non-bundle postings belonging to a sender
				// that already has a bundle row in the same box/account (or whose
				// cached posting_json carries bundled=true) so Imbox/Paper Trail
				// immediately collapse bundled senders without waiting for a full resync.
				if _, bErr := tx.ExecContext(ctx, `
					UPDATE postings
					SET bundled = 1
					WHERE kind <> 'bundle'
					  AND bundled = 0
					  AND box_kind IN ('imbox', 'trailbox')
					  AND (
					    (posting_json <> '' AND json_valid(posting_json) AND json_extract(posting_json, '$.bundled') = 1)
					    OR EXISTS (
					      SELECT 1 FROM postings b
					      WHERE b.kind = 'bundle'
					        AND b.box_kind = postings.box_kind
					        AND b.account_id = postings.account_id
					        AND (
					          (b.sender_contact_id > 0 AND b.sender_contact_id = postings.sender_contact_id)
					          OR (b.sender_email <> '' AND lower(b.sender_email) = lower(postings.sender_email))
					        )
					    )
					  )
				`); bErr != nil {
					return fmt.Errorf("backfill postings.bundled: %w", bErr)
				}
			}
		}
	}
	return nil
}

func isMailStoreCompatibleTx(ctx context.Context, tx *sql.Tx) bool {
	for _, req := range []string{"meta", "boxes", "postings", "entries", "clearances"} {
		ok, err := hasTableTx(ctx, tx, req)
		if err != nil || !ok {
			return false
		}
	}
	return true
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
	if ver == CurrentSchemaVersion && s.hasAllIncrementalIndexes(ctx) && s.hasAllAdditiveColumns(ctx) {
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
		case txVer == 4 || txVer == 5 || (txVer == 0 && isMailStoreCompatibleTx(ctx, tx)):
			// Non-destructive transactional upgrade for v4, v5, and MailStore-compatible DBs.
			if err := ensureAdditiveSchemaTx(ctx, tx); err != nil {
				return fmt.Errorf("migrate v%d to v%d: %w", txVer, CurrentSchemaVersion, err)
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
			if err := ensureAdditiveSchemaTx(ctx, tx); err != nil {
				return err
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
