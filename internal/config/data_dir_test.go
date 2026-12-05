package config

import (
	"path/filepath"
	"testing"
)

func TestDataDirResolution(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("HEY_DB_PATH", "")
	t.Setenv("HEY_AVATARS_DIR", "")

	wantData := filepath.Join(xdg, "hey")
	if got := DataDir(); got != wantData {
		t.Fatalf("DataDir() = %q, want %q", got, wantData)
	}
	if got := DBPath(); got != filepath.Join(wantData, "mail.db") {
		t.Fatalf("DBPath() = %q", got)
	}
	if got := AvatarsDir(); got != filepath.Join(wantData, "avatars") {
		t.Fatalf("AvatarsDir() = %q", got)
	}

	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", home)
	if got := DataDir(); got != filepath.Join(home, ".local", "share", "hey") {
		t.Fatalf("home fallback DataDir() = %q", got)
	}
}

func TestDataDirEnvOverrides(t *testing.T) {
	customDir := t.TempDir()
	customDB := filepath.Join(customDir, "custom.db")
	t.Setenv("HEY_DB_PATH", customDB)
	t.Setenv("HEY_AVATARS_DIR", "")

	if got := DBPath(); got != customDB {
		t.Fatalf("DBPath() = %q, want %q", got, customDB)
	}
	if got := AvatarsDir(); got != filepath.Join(customDir, "avatars") {
		t.Fatalf("AvatarsDir() = %q", got)
	}

	customAvatars := filepath.Join(t.TempDir(), "img")
	t.Setenv("HEY_AVATARS_DIR", customAvatars)
	if got := AvatarsDir(); got != customAvatars {
		t.Fatalf("AvatarsDir() = %q, want %q", got, customAvatars)
	}
}
