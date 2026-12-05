package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/cobra"

	"github.com/basecamp/hey-cli/internal/config"
)

type auditRecord struct {
	TS         string   `json:"ts"`
	Cmd        []string `json:"cmd"`
	Mutating   bool     `json:"mutating"`
	ExitCode   int      `json:"exit_code"`
	OK         bool     `json:"ok"`
	DurationMS int64    `json:"duration_ms"`
	Error      string   `json:"error,omitempty"`
	Phase      string   `json:"phase,omitempty"`
}

type auditSession struct {
	mu              sync.Mutex
	start           time.Time
	cmd             []string
	cmdPath         string
	skip            bool
	loggedCompleted bool
}

var (
	activeAuditMu sync.Mutex
	activeAudit   *auditSession
)

func startAuditSession(args []string) *auditSession {
	sess := &auditSession{
		start: time.Now(),
		cmd:   redactAuditArgs(args),
		skip:  shouldSkipAuditArgs(args),
	}
	activeAuditMu.Lock()
	activeAudit = sess
	activeAuditMu.Unlock()
	return sess
}

func currentAuditSession() *auditSession {
	activeAuditMu.Lock()
	defer activeAuditMu.Unlock()
	return activeAudit
}

func clearAuditSession(sess *auditSession) {
	activeAuditMu.Lock()
	if activeAudit == sess {
		activeAudit = nil
	}
	activeAuditMu.Unlock()
}

func noteAuditCommand(cmd *cobra.Command) {
	sess := currentAuditSession()
	if sess == nil || cmd == nil {
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if cmd.Name() == cobra.ShellCompRequestCmd || cmd.Name() == cobra.ShellCompNoDescRequestCmd {
		sess.skip = true
		return
	}
	sess.cmdPath = cmd.CommandPath()
}

func logAuditStartIfLongRunning(cmd *cobra.Command) {
	if cmd == nil {
		return
	}
	sess := currentAuditSession()
	if sess == nil {
		return
	}
	path := cmd.CommandPath()
	switch path {
	case "hey watch", "hey tui", "hey hey", "hey mcp":
	default:
		return
	}
	sess.mu.Lock()
	if sess.skip {
		sess.mu.Unlock()
		return
	}
	sess.cmdPath = path
	rec := auditRecord{
		TS:         time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Cmd:        sess.cmd,
		Mutating:   false,
		ExitCode:   0,
		OK:         true,
		DurationMS: 0,
		Phase:      "start",
	}
	sess.mu.Unlock()
	_ = writeAuditRecord(config.AuditLogPath(), rec)
}

func finishCurrentAudit(exitCode int, err error) {
	sess := currentAuditSession()
	if sess == nil {
		return
	}
	sess.finish(exitCode, err)
}

func (s *auditSession) finish(exitCode int, err error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.skip || s.loggedCompleted {
		s.mu.Unlock()
		return
	}
	s.loggedCompleted = true
	mutating := isMutatingAuditCommand(s.cmdPath, s.cmd)
	rec := auditRecord{
		TS:         time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Cmd:        s.cmd,
		Mutating:   mutating,
		ExitCode:   exitCode,
		OK:         exitCode == 0,
		DurationMS: time.Since(s.start).Milliseconds(),
	}
	if rec.DurationMS < 0 {
		rec.DurationMS = 0
	}
	if !rec.OK && err != nil {
		rec.Error = err.Error()
	}
	s.mu.Unlock()
	_ = writeAuditRecord(config.AuditLogPath(), rec)
}

func shouldSkipAuditArgs(args []string) bool {
	if len(args) > 1 {
		switch args[1] {
		case cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
			return true
		}
	}
	return false
}

func redactAuditArgs(args []string) []string {
	if len(args) == 0 {
		return []string{"hey"}
	}
	out := make([]string, len(args))
	copy(out, args)
	if base := filepath.Base(out[0]); base != "" && base != "." && base != string(filepath.Separator) {
		out[0] = base
	}
	redactNext := false
	for i := 1; i < len(out); i++ {
		arg := out[i]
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
			continue
		}
		if strings.HasPrefix(arg, "--token=") {
			out[i] = "--token=[REDACTED]"
		}
	}
	return out
}

func writeAuditRecord(auditPath string, rec auditRecord) error {
	if auditPath == "" {
		return nil
	}
	dir := filepath.Dir(auditPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}

	lockPath := auditPath + ".lock"
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	_ = lockFile.Close()
	if err := os.Chmod(lockPath, 0o600); err != nil {
		return err
	}

	fl := flock.New(lockPath)
	if err := fl.Lock(); err != nil {
		return err
	}
	defer func() { _ = fl.Unlock() }()

	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	f, err := os.OpenFile(auditPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

var mutatingCommandPaths = map[string]bool{
	"hey seen":                      true,
	"hey unseen":                    true,
	"hey move":                      true,
	"hey trash":                     true,
	"hey restore":                   true,
	"hey spam":                      true,
	"hey ignore":                    true,
	"hey stop-ignoring":             true,
	"hey share":                     true,
	"hey unshare":                   true,
	"hey reply":                     true,
	"hey forward":                   true,
	"hey compose":                   true,
	"hey bulk-reply send":           true,
	"hey bulk-reply undo":           true,
	"hey bubble up":                 true,
	"hey bubble pop":                true,
	"hey screener approve":          true,
	"hey screener deny":             true,
	"hey screener clear":            true,
	"hey draft edit":                true,
	"hey draft send":                true,
	"hey draft delete":              true,
	"hey thread update":             true,
	"hey thread comment":            true,
	"hey label add":                 true,
	"hey label create":              true,
	"hey label remove":              true,
	"hey set-aside group create":    true,
	"hey set-aside group add":       true,
	"hey set-aside group remove":    true,
	"hey set-aside group delete":    true,
	"hey collection add":            true,
	"hey collection create":         true,
	"hey collection update":         true,
	"hey collection remove":         true,
	"hey workflow create":           true,
	"hey workflow update":           true,
	"hey workflow delete":           true,
	"hey workflow stage create":     true,
	"hey workflow stage update":     true,
	"hey workflow stage delete":     true,
	"hey workflow add":              true,
	"hey workflow move":             true,
	"hey workflow remove":           true,
	"hey contact add":               true,
	"hey contact update":            true,
	"hey contact hide":              true,
	"hey contact show-again":        true,
	"hey contact bundle":            true,
	"hey contact unbundle":          true,
	"hey contact deliver":           true,
	"hey contact note set":          true,
	"hey contact note delete":       true,
	"hey contact photo set":         true,
	"hey contact photo remove":      true,
	"hey clip create":               true,
	"hey clip delete":               true,
	"hey snippet create":            true,
	"hey snippet update":            true,
	"hey snippet delete":            true,
	"hey event add":                 true,
	"hey event edit":                true,
	"hey event delete":              true,
	"hey todo add":                  true,
	"hey todo complete":             true,
	"hey todo uncomplete":           true,
	"hey todo delete":               true,
	"hey habit create":              true,
	"hey habit edit":                true,
	"hey habit delete":              true,
	"hey habit complete":            true,
	"hey habit uncomplete":          true,
	"hey timetrack start":           true,
	"hey timetrack stop":            true,
	"hey timetrack edit":            true,
	"hey timetrack delete":          true,
	"hey timetrack category create": true,
	"hey timetrack category delete": true,
	"hey timetrack category rename": true,
	"hey journal write":             true,
}

func isMutatingAuditCommand(cmdPath string, args []string) bool {
	if cmdPath != "" {
		return mutatingCommandPaths[cmdPath]
	}
	// Fallback when Cobra failed before PersistentPreRunE: inspect positional tokens.
	var tokens []string
	for i := 1; i < len(args) && len(tokens) < 4; i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "-") {
			if !strings.Contains(a, "=") && flagTakesValue(a) {
				i++
			}
			continue
		}
		tokens = append(tokens, a)
	}
	for n := len(tokens); n >= 1; n-- {
		candidate := "hey " + strings.Join(tokens[:n], " ")
		if mutatingCommandPaths[candidate] {
			return true
		}
	}
	return false
}

func flagTakesValue(flag string) bool {
	switch flag {
	case "--account", "--profile", "-P", "--base-url", "--jq", "--token", "--box", "--to", "--from", "--subject", "-m", "--message":
		return true
	default:
		return false
	}
}
