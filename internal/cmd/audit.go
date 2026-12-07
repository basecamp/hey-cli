package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var auditMu sync.Mutex

type auditRecord struct {
	TS         string   `json:"ts"`
	Cmd        []string `json:"cmd"`
	ExitCode   int      `json:"exit_code"`
	DurationMS int64    `json:"duration_ms"`
}

// logAudit appends a single JSONL audit record to HEY_AUDIT_LOG when set.
// When HEY_AUDIT_LOG is empty, auditing is disabled (opt-in).
func logAudit(args []string, exitCode int, dur time.Duration) {
	auditPath := os.Getenv("HEY_AUDIT_LOG")
	if auditPath == "" {
		return
	}
	if len(args) > 1 && (args[1] == "__complete" || args[1] == "__completeNoDesc") {
		return
	}
	line, err := json.Marshal(auditRecord{
		TS:         time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Cmd:        redactAuditArgs(args),
		ExitCode:   exitCode,
		DurationMS: max(dur.Milliseconds(), 0),
	})
	if err != nil {
		return
	}
	line = append(line, '\n')
	auditMu.Lock()
	defer auditMu.Unlock()
	if mkErr := os.MkdirAll(filepath.Dir(auditPath), 0o700); mkErr != nil {
		return
	}
	f, err := os.OpenFile(auditPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(line)
	_ = f.Close()
}

func redactAuditArgs(args []string) []string {
	if len(args) <= 1 {
		return nil
	}
	out := make([]string, len(args)-1)
	copy(out, args[1:])
	redactNext := false
	for i, arg := range out {
		if redactNext {
			out[i] = "[REDACTED]"
			redactNext = false
			continue
		}
		if arg == "--" {
			break
		}
		if arg == "--token" {
			redactNext = true
		} else if strings.HasPrefix(arg, "--token=") {
			out[i] = "--token=[REDACTED]"
		}
	}
	return out
}
