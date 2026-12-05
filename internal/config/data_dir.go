package config

import (
	"os"
	"path/filepath"
)

const (
	dataDirName         = "hey"
	legacyQtDataDirName = "hey-qt"
	mailDBFile          = "mail.db"
	auditLogFile        = "cli-audit.jsonl"
	avatarsDirName      = "avatars"
)

// DataDir returns the canonical HEY mail data directory ($XDG_DATA_HOME/hey or
// ~/.local/share/hey).
func DataDir() string {
	return xdgDataSubdir(dataDirName)
}

// LegacyQtDataDir returns the legacy hey-qt data directory ($XDG_DATA_HOME/hey-qt
// or ~/.local/share/hey-qt).
func LegacyQtDataDir() string {
	return xdgDataSubdir(legacyQtDataDirName)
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
	if override := os.Getenv("HEY_AUDIT_LOG"); override != "" {
		return override
	}
	dir := dbDirOrDataDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, auditLogFile)
}

// AvatarsDir returns the cached contact avatars directory (HEY_AVATARS_DIR
// override or <filepath.Dir(DBPath)>/avatars).
func AvatarsDir() string {
	if override := os.Getenv("HEY_AVATARS_DIR"); override != "" {
		return override
	}
	dir := dbDirOrDataDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, avatarsDirName)
}

// LegacyQtDBPath returns the legacy hey-qt mail database path.
func LegacyQtDBPath() string {
	dir := LegacyQtDataDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, mailDBFile)
}

// LegacyQtAuditLogPath returns the legacy hey-qt CLI audit log path.
func LegacyQtAuditLogPath() string {
	dir := LegacyQtDataDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, auditLogFile)
}

// IsCanonicalDBPath reports whether dbPath points to the canonical <DataDir>/mail.db
// location (used to guard automatic legacy migration when HEY_DB_PATH points elsewhere).
func IsCanonicalDBPath(dbPath string) bool {
	if dbPath == "" {
		return false
	}
	dir := DataDir()
	if dir == "" {
		return false
	}
	return filepath.Clean(dbPath) == filepath.Clean(filepath.Join(dir, mailDBFile))
}

func dbDirOrDataDir() string {
	if db := DBPath(); db != "" {
		return filepath.Dir(db)
	}
	return DataDir()
}

func xdgDataSubdir(name string) string {
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, name)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", name)
}
