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
	paths := ResolveDataPaths()
	if paths.DBPath != filepath.Join(wantData, "mail.db") {
		t.Fatalf("DBPath = %q", paths.DBPath)
	}
	if paths.AuditLogPath != filepath.Join(wantData, "cli-audit.jsonl") {
		t.Fatalf("AuditLogPath = %q", paths.AuditLogPath)
	}
	if paths.AvatarsDir != filepath.Join(wantData, "avatars") {
		t.Fatalf("AvatarsDir = %q", paths.AvatarsDir)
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
		t.Fatalf("AuditLogPath() = %q, want %q", got, filepath.Join(customDir, "cli-audit.jsonl"))
	}
	if got := AvatarsDir(); got != filepath.Join(customDir, "avatars") {
		t.Fatalf("AvatarsDir() = %q, want %q", got, filepath.Join(customDir, "avatars"))
	}

	customAudit := filepath.Join(t.TempDir(), "audit.jsonl")
	customAvatars := filepath.Join(t.TempDir(), "img")
	t.Setenv("HEY_AUDIT_LOG", customAudit)
	t.Setenv("HEY_AVATARS_DIR", customAvatars)

	paths := ResolveDataPaths()
	if paths.AuditLogPath != customAudit {
		t.Fatalf("AuditLogPath = %q, want %q", paths.AuditLogPath, customAudit)
	}
	if paths.AvatarsDir != customAvatars {
		t.Fatalf("AvatarsDir = %q, want %q", paths.AvatarsDir, customAvatars)
	}
}
