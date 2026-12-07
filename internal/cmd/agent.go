package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/fastagent"
	"github.com/basecamp/hey-cli/internal/heybrain"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/terminal"
)

func init() {
	registeredAgentHandler = func(eng *heybrain.Engine) heybrain.AgentHandler {
		return heybrain.NewAgentHandler(eng)
	}
}

func newAgentCommand() *cobra.Command {
	var (
		topicID     int64
		postingID   int64
		boxKind     string
		localLLMURL string
		dbPath      string
		limit       int
		noExecute   bool
	)

	cmd := &cobra.Command{
		Use:   "agent <prompt>",
		Short: "Run the fast tiered local email agent (Tier 0 fast-path, Tier 1 local LLM, Tier 2 escalation)",
		Long: "Execute natural-language email triage, Screener decisions, FTS5 queries, thread summaries, " +
			"and draft reply prefills using HEY's tiered fast-agent engine. Runs Tier 0 offline in <15ms, " +
			"optionally routes ambiguous prompts to a warm local OpenAI-compatible LLM (Tier 1), " +
			"and returns structured escalation + pre-injected context when Tier 2 frontier reasoning is needed.",
		Example: `  hey agent "unread from ledgerflow" --json
  hey agent "archive" --topic 5001 --json
  hey agent "add label Receipts" --posting 1001`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			prompt := strings.TrimSpace(strings.Join(args, " "))
			if prompt == "" {
				return apierr.ErrUsage("prompt is required")
			}

			resolvedDB := strings.TrimSpace(dbPath)
			if resolvedDB == "" {
				resolvedDB = config.DBPath()
			}
			engCfg := heybrain.Config{
				BaseURL:        cfg.BaseURL,
				OAuthIssuerURL: cfg.OAuthIssuerURL,
				OAuthTokenURL:  cfg.OAuthTokenURL,
				DBPath:         resolvedDB,
				AvatarsDir:     config.AvatarsDir(),
				CacheDir:       config.CacheDir(),
				AccountID:      cfg.AccountID,
				AuthManager:    authMgr,
			}
			eng, err := heybrain.Open(cmd.Context(), engCfg, nil, nil)
			if err != nil {
				return fmt.Errorf("open heybrain engine: %w", err)
			}
			defer func() { _ = eng.Close() }()

			tctx := fastagent.TurnContext{
				SelectedTopicID:   topicID,
				SelectedPostingID: postingID,
				CurrentBox:        fastagent.NormalizeBoxTarget(boxKind),
			}
			if tctx.CurrentBox == "" && strings.TrimSpace(boxKind) != "" {
				tctx.CurrentBox = strings.TrimSpace(boxKind)
			}

			resp, err := eng.FastAgentTurn(cmd.Context(), fastagent.TurnRequest{
				Prompt:      prompt,
				Context:     tctx,
				Execute:     !noExecute,
				LocalLLMURL: localLLMURL,
				Limit:       limit,
			})
			if err != nil {
				return err
			}
			if !resp.OK && resp.Error != "" {
				return apierr.ErrAPI(0, resp.Error)
			}

			if writer.IsStyled() {
				out := cmd.OutOrStdout()
				if resp.Escalate {
					fmt.Fprintf(out, "[Escalate to Tier 2: %s]\n", terminal.SanitizeLine(resp.EscalateReason))
					if resp.Context != nil && len(resp.Context.FTSMatches) > 0 {
						fmt.Fprintf(out, "Pre-injected %d FTS match(es):\n", len(resp.Context.FTSMatches))
						for _, m := range resp.Context.FTSMatches {
							fmt.Fprintf(out, "  - #%d %s (%s)\n", m.ID, terminal.SanitizeLine(m.Subject), terminal.SanitizeLine(m.SenderEmail))
						}
					}
					return nil
				}
				fmt.Fprintln(out, terminal.Sanitize(resp.Answer))
				return nil
			}

			summary := fmt.Sprintf("Tier %d (%s) in %.2fms", resp.Tier, resp.Engine, resp.LatencyMs)
			if resp.Escalate {
				summary = fmt.Sprintf("Escalated to Tier 2 (%s) in %.2fms", resp.EscalateReason, resp.LatencyMs)
			}
			return writeOK(resp, output.WithSummary(summary))
		},
	}

	cmd.Flags().Int64Var(&topicID, "topic", 0, "Selected topic ID for context")
	cmd.Flags().Int64Var(&postingID, "posting", 0, "Selected posting ID for context")
	cmd.Flags().StringVar(&boxKind, "box", "", "Current box kind (imbox, feedbox, trailbox, laterbox, asidebox)")
	cmd.Flags().StringVar(&localLLMURL, "local-llm-url", "", "Override Tier 1 OpenAI-compatible local LLM URL")
	cmd.Flags().StringVar(&dbPath, "db", "", "Override SQLite mail database path")
	cmd.Flags().IntVar(&limit, "limit", 20, "Maximum matches to return for queries")
	cmd.Flags().BoolVar(&noExecute, "no-execute", false, "Return hey-actions without executing outbox mutations")
	return cmd
}
