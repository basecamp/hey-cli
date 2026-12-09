package config

import (
	"os"
	"path/filepath"
)

const (
	dataDirName    = "hey"
	mailDBFile     = "mail.db"
	avatarsDirName = "avatars"
)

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

// AvatarsDir returns the cached contact avatars directory (HEY_AVATARS_DIR
// override or <filepath.Dir(DBPath)>/avatars).
func AvatarsDir() string {
	if override := os.Getenv("HEY_AVATARS_DIR"); override != "" {
		return override
	}
	if db := DBPath(); db != "" {
		return filepath.Join(filepath.Dir(db), avatarsDirName)
	}
	dir := DataDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, avatarsDirName)
}
