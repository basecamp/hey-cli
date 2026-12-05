package config

import (
	"path/filepath"
	"testing"
)

func TestDataDirResolution(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("HEY_DB_PATH", "")
	t.Setenv("HEY_AUDIT_LOG", "")
	t.Setenv("HEY_AVATARS_DIR", "")

	wantData := filepath.Join(xdg, "hey")
	if got := DataDir(); got != wantData {
		t.Fatalf("DataDir() = %q, want %q", got, wantData)
	}
	if got := LegacyQtDataDir(); got != filepath.Join(xdg, "hey-qt") {
		t.Fatalf("LegacyQtDataDir() = %q", got)
	}
	if got := DBPath(); got != filepath.Join(wantData, "mail.db") {
		t.Fatalf("DBPath() = %q", got)
	}
	if got := AuditLogPath(); got != filepath.Join(wantData, "cli-audit.jsonl") {
		t.Fatalf("AuditLogPath() = %q", got)
	}
	if got := AvatarsDir(); got != filepath.Join(wantData, "avatars") {
		t.Fatalf("AvatarsDir() = %q", got)
	}
	if got := LegacyQtDBPath(); got != filepath.Join(xdg, "hey-qt", "mail.db") {
		t.Fatalf("LegacyQtDBPath() = %q", got)
	}
	if got := LegacyQtAuditLogPath(); got != filepath.Join(xdg, "hey-qt", "cli-audit.jsonl") {
		t.Fatalf("LegacyQtAuditLogPath() = %q", got)
	}
	if !IsCanonicalDBPath(DBPath()) {
		t.Fatalf("IsCanonicalDBPath(DBPath()) = false, want true")
	}
}

func TestDataDirHomeFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", home)
	t.Setenv("HEY_DB_PATH", "")
	t.Setenv("HEY_AUDIT_LOG", "")
	t.Setenv("HEY_AVATARS_DIR", "")

	wantData := filepath.Join(home, ".local", "share", "hey")
	if got := DataDir(); got != wantData {
		t.Fatalf("DataDir() = %q, want %q", got, wantData)
	}
	if got := LegacyQtDataDir(); got != filepath.Join(home, ".local", "share", "hey-qt") {
		t.Fatalf("LegacyQtDataDir() = %q", got)
	}
}

func TestDataDirEnvOverrides(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)

	customDir := t.TempDir()
	customDB := filepath.Join(customDir, "custom.db")
	t.Setenv("HEY_DB_PATH", customDB)
	t.Setenv("HEY_AUDIT_LOG", "")
	t.Setenv("HEY_AVATARS_DIR", "")

	if got := DBPath(); got != customDB {
		t.Fatalf("DBPath() = %q, want %q", got, customDB)
	}
	if got := AuditLogPath(); got != filepath.Join(customDir, "cli-audit.jsonl") {
		t.Fatalf("AuditLogPath() = %q", got)
	}
	if got := AvatarsDir(); got != filepath.Join(customDir, "avatars") {
		t.Fatalf("AvatarsDir() = %q", got)
	}
	if IsCanonicalDBPath(customDB) {
		t.Fatalf("IsCanonicalDBPath(customDB) = true, want false")
	}

	customAudit := filepath.Join(t.TempDir(), "audit.jsonl")
	customAvatars := filepath.Join(t.TempDir(), "img")
	t.Setenv("HEY_AUDIT_LOG", customAudit)
	t.Setenv("HEY_AVATARS_DIR", customAvatars)

	if got := AuditLogPath(); got != customAudit {
		t.Fatalf("AuditLogPath() = %q, want %q", got, customAudit)
	}
	if got := AvatarsDir(); got != customAvatars {
		t.Fatalf("AvatarsDir() = %q, want %q", got, customAvatars)
	}
}
