package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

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

type auditContextKey struct{}

type auditSession struct {
	mu              sync.Mutex
	start           time.Time
	cmd             []string
	cmdPath         string
	skip            bool
	loggedCompleted bool
}

func newAuditSession(args []string) *auditSession {
	return &auditSession{
		start: time.Now(),
		cmd:   []string{"hey"},
		skip:  shouldSkipAuditArgs(args),
	}
}

func withAuditSession(ctx context.Context, sess *auditSession) context.Context {
	return context.WithValue(ctx, auditContextKey{}, sess)
}

func auditSessionFromContext(ctx context.Context) *auditSession {
	if ctx == nil {
		return nil
	}
	sess, _ := ctx.Value(auditContextKey{}).(*auditSession)
	return sess
}

func (s *auditSession) noteCommand(cmd *cobra.Command) {
	if s == nil || cmd == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cmd.Name() == cobra.ShellCompRequestCmd || cmd.Name() == cobra.ShellCompNoDescRequestCmd {
		s.skip = true
		return
	}
	s.cmdPath = cmd.CommandPath()
	s.cmd = safeAuditCmd(cmd)
}

// noteFallbackCommand resolves command path + flag names when Cobra fails
// before PersistentPreRunE (e.g. invalid flag or argument count) without
// logging raw positional arguments or flag values.
func (s *auditSession) noteFallbackCommand(root *cobra.Command, args []string) {
	if s == nil || root == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.skip || s.cmdPath != "" {
		return
	}
	if len(args) > 1 {
		if found, _, err := root.Find(args[1:]); err == nil && found != nil {
			if found.Name() == cobra.ShellCompRequestCmd || found.Name() == cobra.ShellCompNoDescRequestCmd {
				s.skip = true
				return
			}
			s.cmdPath = found.CommandPath()
			s.cmd = safeAuditCmdWithRawFlags(found, args[1:])
		}
	}
}

func (s *auditSession) logStartIfLongRunning(cmd *cobra.Command) {
	if s == nil || cmd == nil {
		return
	}
	path := cmd.CommandPath()
	switch path {
	case "hey watch", "hey tui", "hey hey", "hey mcp":
	default:
		return
	}
	s.mu.Lock()
	if s.skip {
		s.mu.Unlock()
		return
	}
	s.cmdPath = path
	s.cmd = safeAuditCmd(cmd)
	rec := auditRecord{
		TS:         time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Cmd:        append([]string(nil), s.cmd...),
		Mutating:   false,
		ExitCode:   0,
		OK:         true,
		DurationMS: 0,
		Phase:      "start",
	}
	s.mu.Unlock()
	_ = writeAuditRecord(config.AuditLogPath(), rec)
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
	rec := auditRecord{
		TS:         time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Cmd:        append([]string(nil), s.cmd...),
		Mutating:   mutatingCommandPaths[s.cmdPath],
		ExitCode:   exitCode,
		OK:         exitCode == 0,
		DurationMS: max(time.Since(s.start).Milliseconds(), 0),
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

// safeAuditCmd builds the audit command slice from the resolved Cobra command
// path plus sorted changed flag names, omitting raw flag values and positional
// arguments (compose bodies, recipients, search terms, tokens).
func safeAuditCmd(cmd *cobra.Command) []string {
	out := strings.Fields(cmd.CommandPath())
	if len(out) == 0 {
		out = []string{"hey"}
	}
	var flags []string
	cmd.Flags().Visit(func(f *pflag.Flag) {
		flags = append(flags, "--"+f.Name)
	})
	sort.Strings(flags)
	return append(out, flags...)
}

func safeAuditCmdWithRawFlags(cmd *cobra.Command, rawArgs []string) []string {
	out := strings.Fields(cmd.CommandPath())
	if len(out) == 0 {
		out = []string{"hey"}
	}
	seen := make(map[string]bool)
	var flags []string
	for _, a := range rawArgs {
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		name := a
		if idx := strings.IndexByte(name, '='); idx >= 0 {
			name = name[:idx]
		}
		if !seen[name] {
			seen[name] = true
			flags = append(flags, name)
		}
	}
	sort.Strings(flags)
	return append(out, flags...)
}

func writeAuditRecord(auditPath string, rec auditRecord) error {
	if auditPath == "" {
		return nil
	}
	dir := filepath.Dir(auditPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	lockPath := auditPath + ".lock"
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	_ = lockFile.Close()
	if chmodErr := os.Chmod(lockPath, 0o600); chmodErr != nil {
		return chmodErr
	}

	fl := flock.New(lockPath)
	if lockErr := fl.Lock(); lockErr != nil {
		return lockErr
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
	if chmodErr := f.Chmod(0o600); chmodErr != nil {
		_ = f.Close()
		return chmodErr
	}
	if _, writeErr := f.Write(line); writeErr != nil {
		_ = f.Close()
		return writeErr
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
