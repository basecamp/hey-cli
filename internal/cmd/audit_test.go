package cmd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/basecamp/hey-cli/internal/output"
)

func TestAuditRedactionAndClassification(t *testing.T) {
	args := []string{
		"/usr/local/bin/hey",
		"auth", "login",
		"--token", "super-secret-1",
		"--token=super-secret-2",
		"--json",
	}
	redacted := redactAuditArgs(args)
	want := []string{"hey", "auth", "login", "--token", "[REDACTED]", "--token=[REDACTED]", "--json"}
	if len(redacted) != len(want) {
		t.Fatalf("redacted = %v, want %v", redacted, want)
	}
	for i := range want {
		if redacted[i] != want[i] {
			t.Fatalf("redacted[%d] = %q, want %q", i, redacted[i], want[i])
		}
	}

	if !shouldSkipAuditArgs([]string{"hey", "__complete", "bo"}) {
		t.Fatal("expected __complete skipped")
	}
	if !shouldSkipAuditArgs([]string{"hey", "__completeNoDesc", ""}) {
		t.Fatal("expected __completeNoDesc skipped")
	}
	if shouldSkipAuditArgs([]string{"hey", "box", "list"}) {
		t.Fatal("did not expect normal command skipped")
	}

	mutatingCases := []struct {
		path string
		args []string
		want bool
	}{
		{"hey seen", nil, true},
		{"hey unseen", nil, true},
		{"hey move", nil, true},
		{"hey trash", nil, true},
		{"hey restore", nil, true},
		{"hey spam", nil, true},
		{"hey ignore", nil, true},
		{"hey stop-ignoring", nil, true},
		{"hey bubble up", nil, true},
		{"hey bubble pop", nil, true},
		{"hey screener approve", nil, true},
		{"hey screener deny", nil, true},
		{"hey screener clear", nil, true},
		{"hey reply", nil, true},
		{"hey bulk-reply send", nil, true},
		{"hey bulk-reply undo", nil, true},
		{"hey forward", nil, true},
		{"hey compose", nil, true},
		{"hey draft edit", nil, true},
		{"hey draft send", nil, true},
		{"hey draft delete", nil, true},
		{"hey thread update", nil, true},
		{"hey thread comment", nil, true},
		{"hey label add", nil, true},
		{"hey set-aside group create", nil, true},
		{"hey collection create", nil, true},
		{"hey workflow add", nil, true},
		{"hey contact deliver", nil, true},
		{"hey clip create", nil, true},
		{"hey snippet update", nil, true},
		{"hey event add", nil, true},
		{"hey todo complete", nil, true},
		{"hey habit complete", nil, true},
		{"hey timetrack start", nil, true},
		{"hey journal write", nil, true},
		{"hey box view", nil, false},
		{"hey search", nil, false},
		{"hey thread read", nil, false},
		{"hey sync", nil, false},
		{"", []string{"hey", "--json", "seen", "--unknown"}, true},
	}
	for _, tc := range mutatingCases {
		if got := isMutatingAuditCommand(tc.path, tc.args); got != tc.want {
			t.Errorf("isMutatingAuditCommand(%q, %v) = %v, want %v", tc.path, tc.args, got, tc.want)
		}
	}
}

func TestAuditConcurrentFlockWrites(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "hey", "cli-audit.jsonl")
	t.Setenv("HEY_AUDIT_LOG", auditPath)

	const workers = 16
	const perWorker = 10
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range perWorker {
				err := writeAuditRecord(auditPath, auditRecord{
					TS:         "2026-12-05T18:00:00.000Z",
					Cmd:        []string{"hey", "seen", "123"},
					Mutating:   true,
					ExitCode:   0,
					OK:         true,
					DurationMS: int64(id*10 + i),
				})
				if err != nil {
					t.Errorf("writeAuditRecord: %v", err)
				}
			}
		}(w)
	}
	wg.Wait()

	info, err := os.Stat(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("audit log perm = %o, want 0600", perm)
	}

	f, err := os.Open(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	lines := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var rec auditRecord
		if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
			t.Fatalf("corrupted JSON line %q: %v", scanner.Text(), err)
		}
		if !rec.Mutating || !rec.OK || rec.Error != "" {
			t.Fatalf("unexpected record: %+v", rec)
		}
		lines++
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if lines != workers*perWorker {
		t.Fatalf("line count = %d, want %d", lines, workers*perWorker)
	}
}

func TestAuditSubprocessExecuteLogsSuccessAndOsExit(t *testing.T) {
	if os.Getenv("HEY_AUDIT_SUBPROCESS") == "1" {
		os.Args = []string{"hey", "auth", "login", "--token", "secret-val", "--help"}
		Execute()
		return
	}
	if os.Getenv("HEY_AUDIT_SUBPROCESS") == "2" {
		os.Args = []string{"hey", "seen", "not-an-id", "--token=inline-secret"}
		Execute()
		return
	}

	dataHome := t.TempDir()
	cfgHome := t.TempDir()
	auditPath := filepath.Join(dataHome, "hey", "cli-audit.jsonl")

	// 1. Successful command via Execute()
	cmd1 := exec.Command(os.Args[0], "-test.run=TestAuditSubprocessExecuteLogsSuccessAndOsExit")
	cmd1.Env = append(os.Environ(),
		"HEY_AUDIT_SUBPROCESS=1",
		"HEY_NO_KEYRING=1",
		"XDG_DATA_HOME="+dataHome,
		"XDG_CONFIG_HOME="+cfgHome,
		"XDG_STATE_HOME="+cfgHome,
		"XDG_CACHE_HOME="+cfgHome,
	)
	if out, err := cmd1.CombinedOutput(); err != nil {
		t.Fatalf("subprocess 1 failed: %v\n%s", err, out)
	}

	// 2. Failing command hitting os.Exit(ExitUsage)
	cmd2 := exec.Command(os.Args[0], "-test.run=TestAuditSubprocessExecuteLogsSuccessAndOsExit")
	cmd2.Env = append(os.Environ(),
		"HEY_AUDIT_SUBPROCESS=2",
		"HEY_NO_KEYRING=1",
		"XDG_DATA_HOME="+dataHome,
		"XDG_CONFIG_HOME="+cfgHome,
		"XDG_STATE_HOME="+cfgHome,
		"XDG_CACHE_HOME="+cfgHome,
	)
	err := cmd2.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != output.ExitUsage {
		t.Fatalf("subprocess 2 exit = %v, want exit code %d", err, output.ExitUsage)
	}

	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read audit log %s: %v", auditPath, err)
	}
	lines := bufio.NewScanner(bytes.NewReader(raw))
	var records []auditRecord
	for lines.Scan() {
		var r auditRecord
		if err := json.Unmarshal(lines.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		records = append(records, r)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 audit records, got %d: %s", len(records), string(raw))
	}

	if !records[0].OK || records[0].Mutating || records[0].ExitCode != 0 || records[0].Cmd[4] != "[REDACTED]" {
		t.Fatalf("unexpected record 0: %+v", records[0])
	}
	if records[1].OK || !records[1].Mutating || records[1].ExitCode != output.ExitUsage || records[1].Error == "" || records[1].Cmd[3] != "--token=[REDACTED]" {
		t.Fatalf("unexpected record 1: %+v", records[1])
	}
}
