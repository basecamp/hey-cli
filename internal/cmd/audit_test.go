package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAuditOptInAndRedaction(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "hey", "cli-audit.jsonl")

	// Opt-in: nothing written when HEY_AUDIT_LOG is unset.
	t.Setenv("HEY_AUDIT_LOG", "")
	logAudit([]string{"hey", "seen", "1001"}, 0, 5*time.Millisecond)
	if _, err := os.Stat(auditPath); !os.IsNotExist(err) {
		t.Fatalf("expected no audit file when HEY_AUDIT_LOG unset, err=%v", err)
	}

	// Writes JSONL with non-secret subcommand & IDs preserved and --token redacted.
	t.Setenv("HEY_AUDIT_LOG", auditPath)
	logAudit([]string{"/usr/local/bin/hey", "seen", "1001"}, 0, 12*time.Millisecond)
	logAudit([]string{"hey", "auth", "login", "--token", "secret-1", "--token=secret-2"}, 3, 4*time.Millisecond)
	logAudit([]string{"hey", "__complete", "bo"}, 0, time.Millisecond)

	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-1") || strings.Contains(string(raw), "secret-2") {
		t.Fatalf("audit log leaked token: %s", string(raw))
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 audit lines (completion skipped), got %d: %s", len(lines), string(raw))
	}

	var rec1, rec2 auditRecord
	if err := json.Unmarshal([]byte(lines[0]), &rec1); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rec1.Cmd, []string{"seen", "1001"}) || rec1.ExitCode != 0 {
		t.Fatalf("unexpected rec1: %+v", rec1)
	}
	if err := json.Unmarshal([]byte(lines[1]), &rec2); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rec2.Cmd, []string{"auth", "login", "--token", "[REDACTED]", "--token=[REDACTED]"}) || rec2.ExitCode != 3 {
		t.Fatalf("unexpected rec2: %+v", rec2)
	}
}
