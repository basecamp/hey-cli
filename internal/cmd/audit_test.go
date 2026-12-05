package cmd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/basecamp/hey-cli/internal/output"
)

func TestAuditSafeCmdAndClassification(t *testing.T) {
	if !shouldSkipAuditArgs([]string{"hey", "__complete", "bo"}) {
		t.Fatal("expected __complete skipped")
	}
	if !shouldSkipAuditArgs([]string{"hey", "__completeNoDesc", ""}) {
		t.Fatal("expected __completeNoDesc skipped")
	}
	if shouldSkipAuditArgs([]string{"hey", "box", "list"}) {
		t.Fatal("did not expect normal command skipped")
	}

	root := newRootCmd()
	found, _, err := root.Find([]string{"compose"})
	if err != nil || found == nil {
		t.Fatalf("find compose: %v", err)
	}
	cmdSlice := safeAuditCmdWithRawFlags(found, []string{
		"compose", "--to", "alice@example.com", "--subject=Secret", "-m", "Private body", "--json",
	})
	joined := strings.Join(cmdSlice, " ")
	for _, secret := range []string{"alice@example.com", "Secret", "Private body"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("audit command leaked sensitive value %q: %v", secret, cmdSlice)
		}
	}
	for _, want := range []string{"hey", "compose", "--to", "--subject", "-m", "--json"} {
		if !slices.Contains(cmdSlice, want) {
			t.Fatalf("expected %q in %v", want, cmdSlice)
		}
	}

	mutatingCases := []struct {
		path string
		want bool
	}{
		{"hey seen", true},
		{"hey unseen", true},
		{"hey move", true},
		{"hey trash", true},
		{"hey restore", true},
		{"hey spam", true},
		{"hey ignore", true},
		{"hey stop-ignoring", true},
		{"hey bubble up", true},
		{"hey bubble pop", true},
		{"hey screener approve", true},
		{"hey screener deny", true},
		{"hey screener clear", true},
		{"hey reply", true},
		{"hey bulk-reply send", true},
		{"hey bulk-reply undo", true},
		{"hey forward", true},
		{"hey compose", true},
		{"hey draft edit", true},
		{"hey draft send", true},
		{"hey draft delete", true},
		{"hey thread update", true},
		{"hey thread comment", true},
		{"hey label add", true},
		{"hey set-aside group create", true},
		{"hey collection create", true},
		{"hey workflow add", true},
		{"hey contact deliver", true},
		{"hey clip create", true},
		{"hey snippet update", true},
		{"hey event add", true},
		{"hey todo complete", true},
		{"hey habit complete", true},
		{"hey timetrack start", true},
		{"hey journal write", true},
		{"hey box view", false},
		{"hey search", false},
		{"hey thread read", false},
		{"hey sync", false},
	}
	for _, tc := range mutatingCases {
		if got := mutatingCommandPaths[tc.path]; got != tc.want {
			t.Errorf("mutatingCommandPaths[%q] = %v, want %v", tc.path, got, tc.want)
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
					Cmd:        []string{"hey", "seen"},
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
	cmd1 := exec.CommandContext(t.Context(), os.Args[0], "-test.run=TestAuditSubprocessExecuteLogsSuccessAndOsExit")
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
	cmd2 := exec.CommandContext(t.Context(), os.Args[0], "-test.run=TestAuditSubprocessExecuteLogsSuccessAndOsExit")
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
	if strings.Contains(string(raw), "secret-val") || strings.Contains(string(raw), "inline-secret") {
		t.Fatalf("audit log leaked token values: %s", string(raw))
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

	if !records[0].OK || records[0].Mutating || records[0].ExitCode != 0 {
		t.Fatalf("unexpected record 0: %+v", records[0])
	}
	if records[1].OK || !records[1].Mutating || records[1].ExitCode != output.ExitUsage || records[1].Error == "" {
		t.Fatalf("unexpected record 1: %+v", records[1])
	}
}
