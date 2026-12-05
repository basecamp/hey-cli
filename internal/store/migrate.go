package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
)

// MigrateOptions configures one-time migration from legacy ~/.local/share/hey-qt/.
type MigrateOptions struct {
	TargetDBPath    string
	TargetAuditPath string
	LegacyDBPath    string
	LegacyAuditPath string
}

// MigrateFromLegacy safely snapshots a live legacy hey-qt database (including
// uncheckpointed WAL frames) and audit log into TargetDBPath / TargetAuditPath
// without mutating or deleting the source files.
// It returns migrated=true when a new database was created from legacy data.
func MigrateFromLegacy(ctx context.Context, opts MigrateOptions) (bool, error) {
	if opts.TargetDBPath == "" || opts.LegacyDBPath == "" {
		return false, nil
	}
	if Exists(opts.TargetDBPath) {
		if err := migrateLegacyAuditLog(ctx, opts.LegacyAuditPath, opts.TargetAuditPath); err != nil {
			return false, err
		}
		return false, nil
	}
	if !Exists(opts.LegacyDBPath) {
		return false, nil
	}

	targetDir := filepath.Dir(opts.TargetDBPath)
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		return false, fmt.Errorf("create target data dir %s: %w", targetDir, err)
	}
	if err := os.Chmod(targetDir, 0o700); err != nil {
		return false, fmt.Errorf("secure target data dir %s: %w", targetDir, err)
	}

	lockPath := filepath.Join(targetDir, ".migrate.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, fmt.Errorf("create migration lock %s: %w", lockPath, err)
	}
	_ = lockFile.Close()
	if err := os.Chmod(lockPath, 0o600); err != nil {
		return false, fmt.Errorf("secure migration lock %s: %w", lockPath, err)
	}

	fl := flock.New(lockPath)
	locked, err := fl.TryLockContext(ctx, 50*time.Millisecond)
	if err != nil {
		return false, fmt.Errorf("acquire migration lock: %w", err)
	}
	if !locked {
		return false, errors.New("timed out waiting for migration lock")
	}
	defer func() { _ = fl.Unlock() }()

	// Re-check under the lock in case another process completed migration first.
	if Exists(opts.TargetDBPath) {
		if err := migrateLegacyAuditLog(ctx, opts.LegacyAuditPath, opts.TargetAuditPath); err != nil {
			return false, err
		}
		return false, nil
	}
	if !Exists(opts.LegacyDBPath) {
		return false, nil
	}

	removeStaleTempFiles(targetDir, filepath.Base(opts.TargetDBPath)+".tmp*")

	needed := legacyDBBytes(opts.LegacyDBPath)
	if err := checkDiskSpace(targetDir, needed); err != nil {
		return false, err
	}

	tmpPath := filepath.Join(targetDir, filepath.Base(opts.TargetDBPath)+".tmp")
	defer func() {
		_ = os.Remove(tmpPath)
		_ = os.Remove(tmpPath + "-wal")
		_ = os.Remove(tmpPath + "-shm")
		_ = os.Remove(tmpPath + "-journal")
	}()

	if err := snapshotLegacyDB(ctx, opts.LegacyDBPath, targetDir, tmpPath); err != nil {
		return false, err
	}

	if err := prepareMigratedTmpDB(ctx, tmpPath); err != nil {
		return false, err
	}

	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return false, fmt.Errorf("chmod migrated database: %w", err)
	}
	if err := os.Rename(tmpPath, opts.TargetDBPath); err != nil {
		return false, fmt.Errorf("install migrated database: %w", err)
	}

	if err := enableWALMode(ctx, opts.TargetDBPath); err != nil {
		return false, err
	}

	if err := migrateLegacyAuditLog(ctx, opts.LegacyAuditPath, opts.TargetAuditPath); err != nil {
		return false, err
	}

	return true, nil
}

func snapshotLegacyDB(ctx context.Context, legacyDBPath, targetDir, tmpPath string) error {
	vacuumErr := vacuumInto(ctx, legacyDBPath, tmpPath)
	if vacuumErr == nil {
		return nil
	}
	_ = os.Remove(tmpPath)
	if fallbackErr := fallbackCheckpointCopy(ctx, legacyDBPath, targetDir, tmpPath); fallbackErr != nil {
		return fmt.Errorf("migrate legacy database (vacuum: %v; fallback: %w)", vacuumErr, fallbackErr)
	}
	return nil
}

func vacuumInto(ctx context.Context, legacyDBPath, tmpPath string) error {
	dsn := sqliteDSN(legacyDBPath, []string{
		"_pragma=busy_timeout(10000)",
	})
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open legacy db for snapshot: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(ctx, "VACUUM main INTO ?", tmpPath); err != nil {
		return fmt.Errorf("vacuum main into %s: %w", tmpPath, err)
	}
	return nil
}

func fallbackCheckpointCopy(ctx context.Context, legacyDBPath, targetDir, tmpPath string) error {
	scratchDir, err := os.MkdirTemp(targetDir, ".migrate-scratch-*")
	if err != nil {
		return fmt.Errorf("create migration scratch dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(scratchDir) }()
	if err := os.Chmod(scratchDir, 0o700); err != nil {
		return fmt.Errorf("secure migration scratch dir: %w", err)
	}

	scratchDB := filepath.Join(scratchDir, "mail.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		src := legacyDBPath + suffix
		if !Exists(src) {
			if suffix == "" {
				return fmt.Errorf("legacy database missing: %s", src)
			}
			continue
		}
		if err := copyFileAtomic(src, scratchDB+suffix, 0o600); err != nil {
			return fmt.Errorf("copy legacy %s: %w", filepath.Base(src), err)
		}
	}

	dsn := sqliteDSN(scratchDB, []string{
		"_pragma=busy_timeout(10000)",
	})
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open scratch db: %w", err)
	}
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		_ = db.Close()
		return fmt.Errorf("checkpoint scratch db: %w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=DELETE"); err != nil {
		_ = db.Close()
		return fmt.Errorf("set DELETE journal mode on scratch db: %w", err)
	}
	if err := db.Close(); err != nil {
		return fmt.Errorf("close scratch db: %w", err)
	}

	if err := os.Rename(scratchDB, tmpPath); err != nil {
		return fmt.Errorf("move checkpointed scratch db: %w", err)
	}
	return nil
}

func prepareMigratedTmpDB(ctx context.Context, tmpPath string) error {
	dsn := sqliteDSN(tmpPath, []string{
		"_pragma=busy_timeout(10000)",
		"_pragma=journal_mode(DELETE)",
	})
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open migrated tmp db: %w", err)
	}
	db.SetMaxOpenConns(1)

	if err := initSchema(ctx, db); err != nil {
		_ = db.Close()
		return fmt.Errorf("migrate schema: %w", err)
	}

	migratedAt := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('migrated_from_hey_qt', ?)`, migratedAt); err != nil {
		_ = db.Close()
		return fmt.Errorf("record migration timestamp: %w", err)
	}

	var postingsCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM postings`).Scan(&postingsCount); err != nil {
		_ = db.Close()
		return fmt.Errorf("verify migrated postings table: %w", err)
	}

	if err := db.Close(); err != nil {
		return fmt.Errorf("close migrated tmp db: %w", err)
	}
	return nil
}

func enableWALMode(ctx context.Context, dbPath string) error {
	dsn := sqliteDSN(dbPath, []string{
		"_pragma=busy_timeout(10000)",
		"_pragma=journal_mode(WAL)",
		"_pragma=synchronous(NORMAL)",
	})
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open migrated db for WAL: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return fmt.Errorf("enable WAL mode: %w", err)
	}
	return db.Close()
}

func migrateLegacyAuditLog(ctx context.Context, legacyAuditPath, targetAuditPath string) error {
	if legacyAuditPath == "" || targetAuditPath == "" {
		return nil
	}
	if !Exists(legacyAuditPath) {
		return nil
	}
	targetDir := filepath.Dir(targetAuditPath)
	markerPath := filepath.Join(targetDir, ".legacy-audit-migrated")
	if Exists(markerPath) {
		return nil
	}
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		return fmt.Errorf("create audit log dir: %w", err)
	}
	if err := os.Chmod(targetDir, 0o700); err != nil {
		return fmt.Errorf("secure audit log dir: %w", err)
	}

	lockPath := targetAuditPath + ".lock"
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("create audit migration lock %s: %w", lockPath, err)
	}
	_ = lockFile.Close()
	if err := os.Chmod(lockPath, 0o600); err != nil {
		return fmt.Errorf("secure audit migration lock %s: %w", lockPath, err)
	}

	fl := flock.New(lockPath)
	locked, err := fl.TryLockContext(ctx, 50*time.Millisecond)
	if err != nil {
		return fmt.Errorf("acquire audit migration lock: %w", err)
	}
	if !locked {
		return errors.New("timed out waiting for audit migration lock")
	}
	defer func() { _ = fl.Unlock() }()

	if Exists(markerPath) {
		return nil
	}

	if !Exists(targetAuditPath) {
		if err := copyFileAtomic(legacyAuditPath, targetAuditPath, 0o600); err != nil {
			return fmt.Errorf("migrate audit log: %w", err)
		}
	} else {
		if err := prependAuditLogAtomic(legacyAuditPath, targetAuditPath); err != nil {
			return fmt.Errorf("prepend legacy audit log: %w", err)
		}
	}

	if err := writeFileAtomic(markerPath, []byte("1\n"), 0o600); err != nil {
		return fmt.Errorf("write audit migration marker: %w", err)
	}
	return nil
}

func prependAuditLogAtomic(legacyAuditPath, targetAuditPath string) error {
	legacyData, err := os.ReadFile(legacyAuditPath)
	if err != nil {
		return err
	}
	if len(legacyData) == 0 {
		return nil
	}
	existingData, err := os.ReadFile(targetAuditPath)
	if err != nil {
		return err
	}

	dir := filepath.Dir(targetAuditPath)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(targetAuditPath)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(legacyData); err != nil {
		_ = tmp.Close()
		return err
	}
	if legacyData[len(legacyData)-1] != '\n' {
		if _, err := tmp.Write([]byte{'\n'}); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(existingData); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, targetAuditPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func writeFileAtomic(dstPath string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(dstPath)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dstPath)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func copyFileAtomic(srcPath, dstPath string, mode os.FileMode) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	dir := filepath.Dir(dstPath)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dstPath)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func removeStaleTempFiles(dir, pattern string) {
	matches, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		return
	}
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

func legacyDBBytes(legacyDBPath string) int64 {
	var total int64
	for _, p := range []string{legacyDBPath, legacyDBPath + "-wal"} {
		if info, err := os.Stat(p); err == nil {
			total += info.Size()
		}
	}
	return total
}
