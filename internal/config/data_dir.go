package config

import (
	"os"
	"path/filepath"
)

const (
	dataDirName    = "hey"
	mailDBFile     = "mail.db"
	auditLogFile   = "cli-audit.jsonl"
	avatarsDirName = "avatars"
)

// DataPaths holds the resolved filesystem locations for the local mail store,
// cached avatars directory, and CLI audit log.
type DataPaths struct {
	DBPath       string
	AvatarsDir   string
	AuditLogPath string
}

// ResolveDataPaths resolves all local mail data paths once, honoring
// HEY_DB_PATH, HEY_AVATARS_DIR, HEY_AUDIT_LOG, and XDG_DATA_HOME.
func ResolveDataPaths() DataPaths {
	dbPath := DBPath()
	baseDir := DataDir()
	if dbPath != "" {
		baseDir = filepath.Dir(dbPath)
	}
	avatarsDir := os.Getenv("HEY_AVATARS_DIR")
	if avatarsDir == "" && baseDir != "" {
		avatarsDir = filepath.Join(baseDir, avatarsDirName)
	}
	auditLogPath := os.Getenv("HEY_AUDIT_LOG")
	if auditLogPath == "" && baseDir != "" {
		auditLogPath = filepath.Join(baseDir, auditLogFile)
	}
	return DataPaths{
		DBPath:       dbPath,
		AvatarsDir:   avatarsDir,
		AuditLogPath: auditLogPath,
	}
}

// DataDir returns the canonical HEY mail data directory ($XDG_DATA_HOME/hey or
// ~/.local/share/hey).
func DataDir() string {
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, dataDirName)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", dataDirName)
}

// DBPath returns the SQLite mail database path (HEY_DB_PATH override or
// <DataDir>/mail.db).
func DBPath() string {
	if override := os.Getenv("HEY_DB_PATH"); override != "" {
		return override
	}
	dir := DataDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, mailDBFile)
}

// AuditLogPath returns the persistent CLI audit log path (HEY_AUDIT_LOG override
// or <filepath.Dir(DBPath)>/cli-audit.jsonl).
func AuditLogPath() string {
	return ResolveDataPaths().AuditLogPath
}

// AvatarsDir returns the cached contact avatars directory (HEY_AVATARS_DIR
// override or <filepath.Dir(DBPath)>/avatars).
func AvatarsDir() string {
	return ResolveDataPaths().AvatarsDir
}
