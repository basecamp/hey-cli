package fastagent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// MutationSpec describes an offline-capable outbox mutation executed by fastagent.
type MutationSpec struct {
	Kind          string
	PostingIDs    []int64
	PostingID     int64
	TopicID       int64
	ClearanceID   int64
	FolderID      int64
	ContactID     int64
	TargetBoxKind string
	Seen          *bool
	Slot          string
	OnDate        string
	Decision      string
	Name          string
}

// MutationExecResult summarizes an enqueued outbox mutation.
type MutationExecResult struct {
	OutboxID     int64
	ClientOpID   string
	TempFolderID int64
}

// MutationExecutor executes mutations through heybrain's offline-safe outbox.
type MutationExecutor interface {
	ExecuteMutation(ctx context.Context, spec MutationSpec) (MutationExecResult, error)
}

// LabelRef identifies a label/folder.
type LabelRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// PostingSummary is a lightweight posting summary for agent context and answers.
type PostingSummary struct {
	ID             int64  `json:"posting_id"`
	TopicID        int64  `json:"topic_id"`
	BoxKind        string `json:"box_kind"`
	Subject        string `json:"subject"`
	Summary        string `json:"summary,omitempty"`
	SenderName     string `json:"sender_name,omitempty"`
	SenderEmail    string `json:"sender_email,omitempty"`
	Seen           bool   `json:"seen"`
	BubbledUp      bool   `json:"bubbled_up"`
	ActiveAt       string `json:"active_at,omitempty"`
	HasAttachments bool   `json:"has_attachments,omitempty"`
}

// ClearanceSummary is a lightweight Screener item for agent context.
type ClearanceSummary struct {
	ID          int64  `json:"clearance_id"`
	TopicID     int64  `json:"topic_id"`
	SenderName  string `json:"sender_name,omitempty"`
	SenderEmail string `json:"sender_email,omitempty"`
	Subject     string `json:"subject,omitempty"`
	Summary     string `json:"summary,omitempty"`
}

// ContactSummary is a lightweight contact match for Tier 2 pre-injected context.
type ContactSummary struct {
	ID           int64  `json:"contact_id"`
	Name         string `json:"name,omitempty"`
	EmailAddress string `json:"email_address,omitempty"`
}

// HistoryMessage is a prior chat turn.
type HistoryMessage struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// TurnContext provides active UI/selection context to the fast agent.
type TurnContext struct {
	TodayISO          string             `json:"today_iso,omitempty"`
	UserEmail         string             `json:"user_email,omitempty"`
	ActivePage        string             `json:"active_page,omitempty"`
	CurrentBox        string             `json:"current_box,omitempty"`
	SearchQuery       string             `json:"search_query,omitempty"`
	SelectedPostingID int64              `json:"selected_posting_id,omitempty"`
	SelectedTopicID   int64              `json:"selected_topic_id,omitempty"`
	SelectedSubject   string             `json:"selected_subject,omitempty"`
	SelectedSender    string             `json:"selected_sender,omitempty"`
	SelectedBoxKind   string             `json:"selected_box_kind,omitempty"`
	SelectedSeen      *bool              `json:"selected_seen,omitempty"`
	SelectedBubbledUp *bool              `json:"selected_bubbled_up,omitempty"`
	SelectedLabels    []string           `json:"selected_labels,omitempty"`
	ThreadPlainText   string             `json:"thread_plain_text,omitempty"`
	AvailableLabels   []LabelRef         `json:"available_labels,omitempty"`
	VisiblePostings   []PostingSummary   `json:"visible_postings,omitempty"`
	ScreenerItems     []ClearanceSummary `json:"screener_items,omitempty"`
	HasImages         bool               `json:"has_images,omitempty"`
	History           []HistoryMessage   `json:"history,omitempty"`
}

// TurnRequest invokes the tiered fast agent.
type TurnRequest struct {
	Prompt      string      `json:"prompt"`
	Context     TurnContext `json:"context,omitempty"`
	Execute     bool        `json:"execute,omitempty"`
	LocalLLMURL string      `json:"local_llm_url,omitempty"`
	Model       string      `json:"model,omitempty"`
	Limit       int         `json:"limit,omitempty"`
}

// UndoMetadata describes how to reverse an agent action.
type UndoMetadata struct {
	Kind            string `json:"kind"`
	UndoAction      string `json:"undo_action"`
	PostingID       int64  `json:"posting_id,omitempty"`
	TopicID         int64  `json:"topic_id,omitempty"`
	ClearanceID     int64  `json:"clearance_id,omitempty"`
	PreviousBoxKind string `json:"previous_box_kind,omitempty"`
	PreviousSeen    *bool  `json:"previous_seen,omitempty"`
	LabelID         int64  `json:"label_id,omitempty"`
	Label           string `json:"label,omitempty"`
}

// Action matches hey-qt's hey-actions schema and carries optional execution/undo metadata.
type Action struct {
	Type        string        `json:"type"`
	PostingID   int64         `json:"posting_id,omitempty"`
	TopicID     int64         `json:"topic_id,omitempty"`
	ClearanceID int64         `json:"clearance_id,omitempty"`
	LabelID     int64         `json:"label_id,omitempty"`
	Target      string        `json:"target,omitempty"`
	Decision    string        `json:"decision,omitempty"`
	Label       string        `json:"label,omitempty"`
	When        string        `json:"when,omitempty"`
	OnDate      string        `json:"on_date,omitempty"`
	Body        string        `json:"body,omitempty"`
	SaveDraft   bool          `json:"save_draft,omitempty"`
	PostingIDs  []int64       `json:"posting_ids,omitempty"`
	Summary     string        `json:"summary,omitempty"`
	Reason      string        `json:"reason,omitempty"`
	Executed    bool          `json:"executed,omitempty"`
	ClientOpID  string        `json:"client_op_id,omitempty"`
	OutboxID    int64         `json:"outbox_id,omitempty"`
	Undo        *UndoMetadata `json:"undo,omitempty"`
}

// PreInjectedContext gives Tier 2 frontier agents instant SQLite findings to avoid redundant tool calls.
type PreInjectedContext struct {
	FTSMatches       []PostingSummary `json:"fts_matches,omitempty"`
	MatchingContacts []ContactSummary `json:"matching_contacts,omitempty"`
	SelectedThread   string           `json:"selected_thread,omitempty"`
	AvailableLabels  []LabelRef       `json:"available_labels,omitempty"`
}

// TurnResponse is returned by Agent.Turn.
type TurnResponse struct {
	OK                 bool                `json:"ok"`
	Tier               int                 `json:"tier"`
	Engine             string              `json:"engine"`
	Escalate           bool                `json:"escalate"`
	EscalateReason     string              `json:"escalate_reason,omitempty"`
	Answer             string              `json:"answer,omitempty"`
	HeyActionsMarkdown string              `json:"hey_actions_markdown,omitempty"`
	Actions            []Action            `json:"actions,omitempty"`
	Matches            []PostingSummary    `json:"matches,omitempty"`
	Context            *PreInjectedContext `json:"pre_injected_context,omitempty"`
	LatencyMs          float64             `json:"latency_ms"`
	Error              string              `json:"error,omitempty"`
}

// SearchRequest configures Agent.Search.
type SearchRequest struct {
	Query       string `json:"query"`
	Limit       int    `json:"limit,omitempty"`
	LocalLLMURL string `json:"local_llm_url,omitempty"`
	Model       string `json:"model,omitempty"`
	UseTier1    bool   `json:"use_tier1,omitempty"`
}

// ConceptualPlan mirrors hey-qt's ConceptualQuery struct.
type ConceptualPlan struct {
	Queries        []string `json:"queries,omitempty"`
	SenderHints    []string `json:"sender_hints,omitempty"`
	BoxKind        string   `json:"box_kind,omitempty"`
	DateFrom       string   `json:"date_from,omitempty"`
	DateTo         string   `json:"date_to,omitempty"`
	HasAttachments bool     `json:"has_attachments,omitempty"`
}

// SearchResponse is returned by Agent.Search.
type SearchResponse struct {
	OK         bool                `json:"ok"`
	Tier       int                 `json:"tier"`
	Escalate   bool                `json:"escalate"`
	Query      string              `json:"query"`
	Summary    string              `json:"summary"`
	PostingIDs []int64             `json:"posting_ids"`
	Items      []PostingSummary    `json:"items,omitempty"`
	Plan       *ConceptualPlan     `json:"plan,omitempty"`
	Context    *PreInjectedContext `json:"pre_injected_context,omitempty"`
	LatencyMs  float64             `json:"latency_ms"`
	Error      string              `json:"error,omitempty"`
}

// ScreenItem is one pending Screener sender input.
type ScreenItem struct {
	ClearanceID int64  `json:"clearance_id"`
	SenderName  string `json:"sender_name,omitempty"`
	SenderEmail string `json:"sender_email,omitempty"`
	EmailDomain string `json:"email_domain,omitempty"`
	SpoofDomain bool   `json:"spoof_domain,omitempty"`
	Subject     string `json:"subject,omitempty"`
	Summary     string `json:"summary,omitempty"`
	Body        string `json:"body,omitempty"`
}

// ScreenRequest configures Agent.Screen.
type ScreenRequest struct {
	Items        []ScreenItem `json:"items"`
	Instructions string       `json:"instructions,omitempty"`
	TodayISO     string       `json:"today_iso,omitempty"`
	LocalLLMURL  string       `json:"local_llm_url,omitempty"`
	Model        string       `json:"model,omitempty"`
	UseTier1     bool         `json:"use_tier1,omitempty"`
}

// ScreenDecision represents one Screener classification.
type ScreenDecision struct {
	ClearanceID int64  `json:"clearance_id"`
	Decision    string `json:"decision"`
	Confidence  string `json:"confidence"`
	Reason      string `json:"reason"`
}

// ScreenResponse is returned by Agent.Screen.
type ScreenResponse struct {
	OK        bool             `json:"ok"`
	Tier      int              `json:"tier"`
	Escalate  bool             `json:"escalate"`
	Summary   string           `json:"summary"`
	Decisions []ScreenDecision `json:"decisions"`
	LatencyMs float64          `json:"latency_ms"`
	Error     string           `json:"error,omitempty"`
}

// NormalizeBoxTarget normalizes user or model box names into canonical HEY box_kind values.
func NormalizeBoxTarget(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	k = strings.NewReplacer("-", "_", " ", "_").Replace(k)
	switch k {
	case "imbox", "inbox":
		return "imbox"
	case "feedbox", "feed", "the_feed":
		return "feedbox"
	case "trailbox", "trail", "paper_trail", "papertrail":
		return "trailbox"
	case "laterbox", "later", "reply_later", "replylater":
		return "laterbox"
	case "asidebox", "aside", "set_aside", "setaside":
		return "asidebox"
	case "bubblebox", "bubble", "bubble_up", "bubbleup":
		return "bubblebox"
	default:
		return ""
	}
}

// NormalizeBubbleWhen normalizes bubble-up slot names for both heybrain and hey-qt.
func NormalizeBubbleWhen(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	k = strings.NewReplacer("-", "_", " ", "_").Replace(k)
	switch k {
	case "", "now":
		return "now"
	case "today", "later_today":
		return "later_today"
	case "tomorrow":
		return "tomorrow"
	case "weekend", "this_weekend":
		return "weekend"
	case "next_week":
		return "next_week"
	case "on", "date", "on_date":
		return "on_date"
	default:
		return ""
	}
}

// NormalizeScreenerDecision normalizes Screener decisions.
func NormalizeScreenerDecision(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	k = strings.NewReplacer("-", "_", " ", "_").Replace(k)
	switch k {
	case "imbox", "yes", "approve", "approved", "in":
		return "imbox"
	case "feedbox", "feed", "the_feed":
		return "feedbox"
	case "trailbox", "trail", "paper_trail", "papertrail":
		return "trailbox"
	case "deny", "denied", "no", "reject", "block", "screen_out", "out":
		return "deny"
	case "ask_human", "ask", "unsure", "review", "human":
		return "ask_human"
	default:
		return ""
	}
}

// HumanBoxName returns a friendly UI label for a canonical box_kind or screener decision.
func HumanBoxName(boxKind string) string {
	switch boxKind {
	case "imbox":
		return "Imbox"
	case "feedbox":
		return "The Feed"
	case "trailbox":
		return "Paper Trail"
	case "laterbox":
		return "Reply Later"
	case "asidebox":
		return "Set Aside"
	case "bubblebox":
		return "Bubbled Up"
	case "deny":
		return "Screened Out"
	default:
		return boxKind
	}
}

// FormatHeyActionsMarkdown builds Markdown with a trailing ```hey-actions block
// compatible with hey-qt's MailAgent::parseChatResponse.
func FormatHeyActionsMarkdown(answer string, actions []Action) string {
	trimmed := strings.TrimSpace(answer)
	if len(actions) == 0 {
		return trimmed
	}
	payload := struct {
		Actions []Action `json:"actions"`
	}{Actions: actions}
	b, err := json.Marshal(payload)
	if err != nil {
		return trimmed
	}
	if trimmed == "" {
		trimmed = "Done."
	}
	return fmt.Sprintf("%s\n\n```hey-actions\n%s\n```", trimmed, string(b))
}

func postingLink(subject string, postingID int64) string {
	subj := strings.TrimSpace(subject)
	if subj == "" {
		subj = fmt.Sprintf("Thread #%d", postingID)
	}
	subj = strings.NewReplacer("[", "(", "]", ")", "\n", " ", "\r", " ").Replace(subj)
	return fmt.Sprintf("[%s](hey://posting/%d)", subj, postingID)
}
