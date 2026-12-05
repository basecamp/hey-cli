package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func createLegacyHeyQtDBWithUncheckpointedWAL(t *testing.T, legacyDir string) {
	t.Helper()
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyDB := filepath.Join(legacyDir, "mail.db")
	db, err := sql.Open("sqlite", sqliteDSN(legacyDB, []string{
		"_pragma=journal_mode(WAL)",
		"_pragma=synchronous(NORMAL)",
		"_pragma=wal_autocheckpoint(0)",
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	stmts := []string{
		`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE TABLE boxes (
			id INTEGER PRIMARY KEY,
			kind TEXT NOT NULL,
			name TEXT NOT NULL,
			next_history_url TEXT NOT NULL DEFAULT '',
			next_incremental_url TEXT NOT NULL DEFAULT '',
			fully_synced INTEGER NOT NULL DEFAULT 0,
			synced_at TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE postings (
			id INTEGER PRIMARY KEY,
			box_id INTEGER NOT NULL DEFAULT 0,
			box_kind TEXT NOT NULL,
			topic_id INTEGER NOT NULL DEFAULT 0,
			kind TEXT NOT NULL DEFAULT 'topic',
			subject TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '',
			sender_name TEXT NOT NULL DEFAULT '',
			sender_email TEXT NOT NULL DEFAULT '',
			seen INTEGER NOT NULL DEFAULT 0,
			bubbled_up INTEGER NOT NULL DEFAULT 0,
			active_at TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL DEFAULT '',
			entry_count INTEGER NOT NULL DEFAULT 1,
			has_attachments INTEGER NOT NULL DEFAULT 0,
			blocked_trackers INTEGER NOT NULL DEFAULT 0,
			app_url TEXT NOT NULL DEFAULT '',
			hydrated INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE entries (
			id INTEGER PRIMARY KEY,
			topic_id INTEGER NOT NULL,
			kind TEXT NOT NULL DEFAULT 'message',
			sender_name TEXT NOT NULL DEFAULT '',
			sender_email TEXT NOT NULL DEFAULT '',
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
			topic_id INTEGER NOT NULL DEFAULT 0,
			sender_name TEXT NOT NULL DEFAULT '',
			sender_email TEXT NOT NULL DEFAULT '',
			subject TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE VIRTUAL TABLE mail_fts USING fts5(topic_id UNINDEXED, subject, sender, summary, body, tokenize='unicode61')`,
	}
	for _, stmt := range stmts {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("legacy ddl %q: %v", stmt, err)
		}
	}

	// Checkpoint initial schema, then insert data that stays in -wal while DB remains open.
	if _, err := db.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO boxes(id, kind, name, fully_synced) VALUES(1, 'imbox', 'Imbox', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO postings(id, box_id, box_kind, topic_id, subject, summary, sender_name, sender_email, active_at, created_at, hydrated)
		VALUES(101, 1, 'imbox', 501, 'WAL frame subject', 'In uncheckpointed WAL', 'Grace Hopper', 'grace@example.com', '2026-12-05T12:00:00Z', '2026-12-05T12:00:00Z', 1)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO entries(id, topic_id, sender_name, sender_email, to_list, subject, body_html, body_text, created_at, has_body)
		VALUES(1001, 501, 'Grace Hopper', 'grace@example.com', 'ada@example.com', 'WAL frame subject', '<p>WAL body</p>', 'WAL body', '2026-12-05T12:00:00Z', 1)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO mail_fts(topic_id, subject, sender, summary, body)
		VALUES(501, 'WAL frame subject', 'Grace Hopper grace@example.com', 'In uncheckpointed WAL', 'WAL body')
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO clearances(id, topic_id, sender_name, sender_email, subject, summary, created_at)
		VALUES(901, 701, 'Alan Turing', 'alan@example.org', 'Screener subject', 'Screener summary', '2026-12-05T10:00:00Z')
	`); err != nil {
		t.Fatal(err)
	}

	// Verify WAL file actually holds uncommitted/uncheckpointed frames.
	walInfo, err := os.Stat(legacyDB + "-wal")
	if err != nil || walInfo.Size() == 0 {
		t.Fatalf("expected non-empty legacy -wal before migration, err=%v", err)
	}

	auditContent := `{"ts":"2026-12-05T10:00:00Z","cmd":["hey","seen","101"],"mutating":true,"exit_code":0,"ok":true,"duration_ms":40}` + "\n"
	if err := os.WriteFile(filepath.Join(legacyDir, "cli-audit.jsonl"), []byte(auditContent), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAutoMigrateFromLegacyHeyQtPreservesWALAndAuditLog(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("HEY_DB_PATH", "")
	t.Setenv("HEY_AUDIT_LOG", "")
	t.Setenv("HEY_AVATARS_DIR", "")

	legacyDir := filepath.Join(xdg, "hey-qt")
	createLegacyHeyQtDBWithUncheckpointedWAL(t, legacyDir)

	legacyDBInfoBefore, err := os.Stat(filepath.Join(legacyDir, "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	// Small sleep not needed; we verify content and existence remain intact.
	_ = time.Millisecond

	s, err := Open(t.Context(), Options{})
	if err != nil {
		t.Fatalf("Open (auto-migrate): %v", err)
	}
	defer func() { _ = s.Close() }()

	// Verify WAL frame data arrived.
	postings, total, err := s.PostingsForBox(t.Context(), 0, "imbox", 10, 0)
	if err != nil || total != 1 || len(postings) != 1 || postings[0].Subject != "WAL frame subject" {
		t.Fatalf("migrated postings = %#v, total=%d, err=%v", postings, total, err)
	}
	entries, err := s.EntriesForTopic(t.Context(), 501)
	if err != nil || len(entries) != 1 || entries[0].BodyText != "WAL body" {
		t.Fatalf("migrated entries = %#v, err=%v", entries, err)
	}
	clearances, cTotal, err := s.Clearances(t.Context(), 0, 10, 0)
	if err != nil || cTotal != 1 || clearances[0].ID != 901 {
		t.Fatalf("migrated clearances = %#v, total=%d, err=%v", clearances, cTotal, err)
	}

	// Verify FTS search works over migrated rows.
	matches, mTotal, err := s.Search(t.Context(), SearchQuery{Query: "WAL"})
	if err != nil || mTotal != 1 || len(matches) != 1 || matches[0].TopicID != 501 {
		t.Fatalf("migrated FTS search = %#v, total=%d, err=%v", matches, mTotal, err)
	}

	// Verify meta keys.
	ver, _ := s.GetMeta(t.Context(), "schema_version")
	migAt, _ := s.GetMeta(t.Context(), "migrated_from_hey_qt")
	if ver != SchemaVersion || migAt == "" {
		t.Fatalf("meta schema_version=%q migrated_from_hey_qt=%q", ver, migAt)
	}

	// Verify 0600 permissions on target DB and audit log, and zero leftover .tmp files.
	targetDB := filepath.Join(xdg, "hey", "mail.db")
	dbInfo, err := os.Stat(targetDB)
	if err != nil || dbInfo.Mode().Perm() != 0o600 {
		t.Fatalf("target db perm = %v, err=%v", dbInfo, err)
	}
	targetAudit := filepath.Join(xdg, "hey", "cli-audit.jsonl")
	auditBytes, err := os.ReadFile(targetAudit)
	if err != nil || len(auditBytes) == 0 {
		t.Fatalf("migrated audit log read: %v", err)
	}
	auditInfo, err := os.Stat(targetAudit)
	if err != nil || auditInfo.Mode().Perm() != 0o600 {
		t.Fatalf("target audit perm = %v, err=%v", auditInfo, err)
	}
	if _, err := os.Stat(targetDB + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("expected no leftover .tmp file, stat err=%v", err)
	}

	// Verify source hey-qt files were NOT deleted or shrunk.
	legacyDBInfoAfter, err := os.Stat(filepath.Join(legacyDir, "mail.db"))
	if err != nil || legacyDBInfoAfter.Size() != legacyDBInfoBefore.Size() {
		t.Fatalf("legacy db changed: before=%d after=%v err=%v", legacyDBInfoBefore.Size(), legacyDBInfoAfter, err)
	}
	if !Exists(filepath.Join(legacyDir, "cli-audit.jsonl")) {
		t.Fatal("legacy cli-audit.jsonl was removed")
	}

	// Running MigrateFromLegacy again when target exists is a no-op.
	migrated, err := MigrateFromLegacy(t.Context(), MigrateOptions{
		TargetDBPath:    targetDB,
		TargetAuditPath: targetAudit,
		LegacyDBPath:    filepath.Join(legacyDir, "mail.db"),
		LegacyAuditPath: filepath.Join(legacyDir, "cli-audit.jsonl"),
	})
	if err != nil || migrated {
		t.Fatalf("second MigrateFromLegacy = %v, %v; want false, nil", migrated, err)
	}
}

func TestFallbackCheckpointCopy(t *testing.T) {
	root := t.TempDir()
	legacyDir := filepath.Join(root, "legacy")
	createLegacyHeyQtDBWithUncheckpointedWAL(t, legacyDir)

	targetDir := filepath.Join(root, "target")
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tmpPath := filepath.Join(targetDir, "mail.db.tmp")
	if err := fallbackCheckpointCopy(t.Context(), filepath.Join(legacyDir, "mail.db"), targetDir, tmpPath); err != nil {
		t.Fatalf("fallbackCheckpointCopy: %v", err)
	}
	if err := prepareMigratedTmpDB(t.Context(), tmpPath); err != nil {
		t.Fatalf("prepareMigratedTmpDB: %v", err)
	}
	if err := enableWALMode(t.Context(), tmpPath); err != nil {
		t.Fatalf("enableWALMode: %v", err)
	}

	s, err := Open(t.Context(), Options{DBPath: tmpPath, SkipMigrate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	p, ok, err := s.PostingByTopicID(t.Context(), 501)
	if err != nil || !ok || p.Subject != "WAL frame subject" {
		t.Fatalf("fallback migrated posting = %#v, ok=%v, err=%v", p, ok, err)
	}
}

func TestCustomDBPathDoesNotAutoMigrateLegacy(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	customDB := filepath.Join(t.TempDir(), "isolated.db")
	t.Setenv("HEY_DB_PATH", customDB)

	createLegacyHeyQtDBWithUncheckpointedWAL(t, filepath.Join(xdg, "hey-qt"))

	s, err := Open(t.Context(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	st, err := s.Stats(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.TotalPostings != 0 {
		t.Fatalf("custom HEY_DB_PATH unexpectedly auto-migrated legacy rows: %d", st.TotalPostings)
	}
}

func TestAutoMigratePreservesLegacyAuditLogWhenTargetAuditExists(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("HEY_DB_PATH", "")
	t.Setenv("HEY_AUDIT_LOG", "")
	t.Setenv("HEY_AVATARS_DIR", "")

	legacyDir := filepath.Join(xdg, "hey-qt")
	createLegacyHeyQtDBWithUncheckpointedWAL(t, legacyDir)

	// Simulate an earlier `hey` command (e.g. `hey auth status` or `hey watch`)
	// having already created <DataDir>/cli-audit.jsonl before the first `hey sync`.
	targetDir := filepath.Join(xdg, "hey")
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	targetAudit := filepath.Join(targetDir, "cli-audit.jsonl")
	preExistingLine := `{"ts":"2026-12-05T11:00:00Z","cmd":["hey","auth","status"],"mutating":false,"exit_code":0,"ok":true,"duration_ms":5}` + "\n"
	if err := os.WriteFile(targetAudit, []byte(preExistingLine), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := Open(t.Context(), Options{})
	if err != nil {
		t.Fatalf("Open (auto-migrate): %v", err)
	}
	defer func() { _ = s.Close() }()

	auditBytes, err := os.ReadFile(targetAudit)
	if err != nil {
		t.Fatalf("read target audit log: %v", err)
	}
	got := string(auditBytes)
	if !strings.Contains(got, `"seen","101"`) {
		t.Fatalf("legacy cli-audit.jsonl entry was lost when target cli-audit.jsonl pre-existed:\n%s", got)
	}
	if !strings.Contains(got, `"auth","status"`) {
		t.Fatalf("pre-existing cli-audit.jsonl entry was lost during migration:\n%s", got)
	}
	if strings.Index(got, `"seen","101"`) > strings.Index(got, `"auth","status"`) {
		t.Fatalf("expected legacy audit line before pre-existing line:\n%s", got)
	}

	// Re-opening / running MigrateFromLegacy again must not duplicate legacy lines.
	if _, err := MigrateFromLegacy(t.Context(), MigrateOptions{
		TargetDBPath:    filepath.Join(targetDir, "mail.db"),
		TargetAuditPath: targetAudit,
		LegacyDBPath:    filepath.Join(legacyDir, "mail.db"),
		LegacyAuditPath: filepath.Join(legacyDir, "cli-audit.jsonl"),
	}); err != nil {
		t.Fatalf("second MigrateFromLegacy: %v", err)
	}
	auditBytes2, err := os.ReadFile(targetAudit)
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(auditBytes2), `"seen","101"`); count != 1 {
		t.Fatalf("legacy audit line duplicated on re-open (count=%d):\n%s", count, auditBytes2)
	}
}

func TestVacuumIntoWALPreservesSource(t *testing.T) {
	root := t.TempDir()
	legacyDir := filepath.Join(root, "legacy")
	createLegacyHeyQtDBWithUncheckpointedWAL(t, legacyDir)

	legacyDB := filepath.Join(legacyDir, "mail.db")
	dbBefore, err := os.Stat(legacyDB)
	if err != nil {
		t.Fatal(err)
	}
	walBefore, err := os.Stat(legacyDB + "-wal")
	if err != nil {
		t.Fatal(err)
	}

	targetDir := filepath.Join(root, "target")
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tmpPath := filepath.Join(targetDir, "mail.db.tmp")
	if err := vacuumInto(t.Context(), legacyDB, tmpPath); err != nil {
		t.Fatalf("vacuumInto failed (should not require fallback): %v", err)
	}

	// Ensure tmpPath has zero -wal sidecar and contains the uncheckpointed WAL row.
	if Exists(tmpPath + "-wal") {
		t.Fatal("vacuumInto left -wal beside DELETE-mode tmp DB")
	}
	if err := prepareMigratedTmpDB(t.Context(), tmpPath); err != nil {
		t.Fatalf("prepareMigratedTmpDB: %v", err)
	}
	if err := enableWALMode(t.Context(), tmpPath); err != nil {
		t.Fatalf("enableWALMode: %v", err)
	}

	s, err := Open(t.Context(), Options{DBPath: tmpPath, SkipMigrate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	p, ok, err := s.PostingByTopicID(t.Context(), 501)
	if err != nil || !ok || p.Subject != "WAL frame subject" {
		t.Fatalf("vacuumInto migrated posting = %#v, ok=%v, err=%v", p, ok, err)
	}

	dbAfter, err := os.Stat(legacyDB)
	if err != nil || dbAfter.Size() != dbBefore.Size() {
		t.Fatalf("source db modified: before=%d after=%v err=%v", dbBefore.Size(), dbAfter, err)
	}
	walAfter, err := os.Stat(legacyDB + "-wal")
	if err != nil || walAfter.Size() != walBefore.Size() {
		t.Fatalf("source -wal modified: before=%d after=%v err=%v", walBefore.Size(), walAfter, err)
	}
}
