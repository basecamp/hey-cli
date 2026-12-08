package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/synthetic"
)

func newSyntheticCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "synthetic",
		Short: "Generate, verify, and serve synthetic non-PII mailbox data for testing and benchmarks",
	}
	cmd.AddCommand(
		newSyntheticGenerateCommand(),
		newSyntheticVerifyCommand(),
		newSyntheticServeCommand(),
	)
	return cmd
}

func newSyntheticGenerateCommand() *cobra.Command {
	var (
		dbPath     string
		avatarsDir string
		count      int
		seed       int64
	)
	cmd := &cobra.Command{
		Use:   "generate",
		Short: "Generate a deterministic synthetic SQLite mail database",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(dbPath) == "" {
				return apierr.ErrUsage("--db is required")
			}
			absDB, err := filepath.Abs(dbPath)
			if err != nil {
				return err
			}
			if realDB := config.DBPath(); realDB != "" {
				if absReal, rErr := filepath.Abs(realDB); rErr == nil && filepath.Clean(absDB) == filepath.Clean(absReal) {
					return apierr.ErrUsage("refusing to overwrite real mail database at " + absReal)
				}
			}
			stats, err := synthetic.ExportSQLiteContext(cmd.Context(), absDB, synthetic.Config{
				Count:      count,
				Seed:       seed,
				AvatarsDir: avatarsDir,
			})
			if err != nil {
				return err
			}
			summary := fmt.Sprintf("Generated %d synthetic postings (%d entries) at %s in %dms",
				stats.PostingCount, stats.EntryCount, absDB, stats.ExportDurationMs)
			if writer.IsStyled() {
				fmt.Fprintln(cmd.OutOrStdout(), summary)
				return nil
			}
			return writeOK(stats, output.WithSummary(summary))
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Output SQLite database path (required)")
	cmd.Flags().StringVar(&avatarsDir, "avatars-dir", "", "Output directory for synthetic SVG avatars (defaults to <db-dir>/avatars)")
	cmd.Flags().IntVar(&count, "count", synthetic.DefaultCount, "Number of postings to generate")
	cmd.Flags().Int64Var(&seed, "seed", synthetic.DefaultSeed, "Deterministic PRNG seed")
	return cmd
}

func newSyntheticVerifyCommand() *cobra.Command {
	var (
		dbPath      string
		checkRealDB bool
	)
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Verify shape distributions, FTS5 index, and zero-PII compliance of a synthetic database",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(dbPath) == "" {
				return apierr.ErrUsage("--db is required")
			}
			rep, err := synthetic.VerifyDB(cmd.Context(), dbPath, checkRealDB)
			if err != nil {
				return err
			}
			summary := fmt.Sprintf("Verified %s: postings=%d entries=%d fts=%d passed=%v",
				rep.DBPath, rep.PostingCount, rep.EntryCount, rep.FTSRowCount, rep.Passed)
			if !rep.Passed {
				if !writer.IsStyled() {
					_ = writer.OK(rep, output.WithSummary(summary))
				}
				return apierr.ErrAPI(0, "synthetic verification failed: "+strings.Join(rep.Failures, "; "))
			}
			if writer.IsStyled() {
				fmt.Fprintln(cmd.OutOrStdout(), summary)
				return nil
			}
			return writeOK(rep, output.WithSummary(summary))
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "SQLite database path to verify (required)")
	cmd.Flags().BoolVar(&checkRealDB, "check-real-db", false, "Verify zero salted-hash overlap against ~/.local/share/hey/mail.db (read-only)")
	return cmd
}

func newSyntheticServeCommand() *cobra.Command {
	var (
		addr  string
		count int
		seed  int64
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run a local HTTP + Action Cable protocol server backed by a synthetic dataset",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ds, err := synthetic.Generate(synthetic.Config{
				Count: count,
				Seed:  seed,
			})
			if err != nil {
				return err
			}
			srv := synthetic.NewProtocolHandler(ds, "")
			boundURL, err := srv.ServeAddr(addr)
			if err != nil {
				return err
			}
			defer srv.Close()

			info := map[string]any{
				"url":        boundURL,
				"count":      ds.Stats.PostingCount,
				"entries":    ds.Stats.EntryCount,
				"seed":       ds.Stats.Seed,
				"boxes":      len(ds.Boxes),
				"folders":    len(ds.Folders),
				"clearances": len(ds.Clearances),
			}
			if writer.IsStyled() {
				fmt.Fprintf(cmd.OutOrStdout(), "Serving synthetic HEY protocol (%d postings, %d entries) at %s\n",
					ds.Stats.PostingCount, ds.Stats.EntryCount, boundURL)
			} else {
				b, _ := json.Marshal(info)
				fmt.Fprintln(cmd.OutOrStdout(), string(b))
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			<-ctx.Done()
			return nil
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:0", "TCP listen address")
	cmd.Flags().IntVar(&count, "count", synthetic.DefaultCount, "Number of postings to generate")
	cmd.Flags().Int64Var(&seed, "seed", synthetic.DefaultSeed, "Deterministic PRNG seed")
	return cmd
}

func isSyntheticCommand(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	parts := strings.Fields(cmd.CommandPath())
	return len(parts) >= 2 && parts[1] == "synthetic"
}
