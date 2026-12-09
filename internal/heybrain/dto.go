package heybrain

import (
	"encoding/json"

	"github.com/basecamp/hey-cli/internal/mail"
	"github.com/basecamp/hey-cli/internal/mailhtml"
)

// Config configures a heybrain.Engine instance.
type Config struct {
	BaseURL        string
	OAuthIssuerURL string
	OAuthTokenURL  string
	ClientID       string
	RedirectURI    string
	FilesDir       string
	CacheDir       string
	AvatarsDir     string
	DBPath         string
	AccountID      string
	AuthManager    any `json:"-"` // optional pre-configured *auth.Manager (used by desktop CLI `hey rpc`)
}

// ChangeListener receives post-commit store invalidation events.
// Implementations must never assume any Engine lock is held when invoked.
type ChangeListener interface {
	OnStoreChanged(eventJSON string)
}

// ChangeEvent describes a committed store or auth state change.
type ChangeEvent struct {
	Kind    string `json:"kind"`
	TopicID int64  `json:"topic_id,omitempty"`
	BoxKind string `json:"box_kind,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// AuthStatusDTO reports the current authentication and user identity state.
type AuthStatusDTO struct {
	Authenticated  bool   `json:"authenticated"`
	BaseURL        string `json:"base_url"`
	UserName       string `json:"user_name,omitempty"`
	UserEmail      string `json:"user_email,omitempty"`
	UserAvatarPath string `json:"user_avatar_path,omitempty"`
	UserInitials   string `json:"user_initials,omitempty"`
	InstallID      string `json:"install_id,omitempty"`
}

// SyncResultDTO summarizes a SyncOnce run.
type SyncResultDTO struct {
	DBPath            string `json:"db_path"`
	BoxesSynced       int    `json:"boxes_synced"`
	ClearancesSynced  int    `json:"clearances_synced"`
	TopicsHydrated    int    `json:"topics_hydrated"`
	AvatarsDownloaded int    `json:"avatars_downloaded"`
}

// PostingDTO represents a mailbox row for UI rendering.
type PostingDTO struct {
	ID                    int64  `json:"id"`
	AccountID             int64  `json:"account_id"`
	BoxID                 int64  `json:"box_id"`
	BoxKind               string `json:"box_kind"`
	TopicID               int64  `json:"topic_id"`
	Kind                  string `json:"kind"`
	Subject               string `json:"subject"`
	Summary               string `json:"summary"`
	SenderName            string `json:"sender_name"`
	AlternativeSenderName string `json:"alternative_sender_name,omitempty"`
	SenderEmail           string `json:"sender_email"`
	SenderContactID       int64  `json:"sender_contact_id"`
	SenderAvatarPath      string `json:"sender_avatar_path,omitempty"`
	SenderAvatarColor     string `json:"sender_avatar_color,omitempty"`
	SenderInitials        string `json:"sender_initials"`
	Seen                  bool   `json:"seen"`
	BubbledUp             bool   `json:"bubbled_up"`
	BubbleUpAt            string `json:"bubble_up_at,omitempty"`
	BubbleUpSurprise      bool   `json:"bubble_up_surprise,omitempty"`
	ActiveAt              string `json:"active_at"`
	CreatedAt             string `json:"created_at"`
	EntryCount            int    `json:"entry_count"`
	HasAttachments        bool   `json:"has_attachments"`
	BlockedTrackers       bool   `json:"blocked_trackers"`
	AppURL                string `json:"app_url,omitempty"`
	Hydrated              bool   `json:"hydrated"`
}

// ImboxStateDTO bundles the Imbox sections and counts for the home screen.
type ImboxStateDTO struct {
	UserName             string       `json:"user_name,omitempty"`
	UserEmail            string       `json:"user_email,omitempty"`
	UserAvatarPath       string       `json:"user_avatar_path,omitempty"`
	UserInitials         string       `json:"user_initials,omitempty"`
	LocalCount           int          `json:"local_count"`
	ScreenerPendingCount int          `json:"screener_pending_count"`
	BubbledUp            []PostingDTO `json:"bubbled_up"`
	NewForYou            []PostingDTO `json:"new_for_you"`
	PreviouslySeen       []PostingDTO `json:"previously_seen"`
	ReplyLater           []PostingDTO `json:"reply_later"`
	SetAside             []PostingDTO `json:"set_aside"`
}

// BoxListDTO holds a paginated box listing.
type BoxListDTO struct {
	BoxKind    string       `json:"box_kind"`
	TotalCount int          `json:"total_count"`
	Items      []PostingDTO `json:"items"`
}

// BoxSyncResultDTO summarizes an on-demand box.sync / SyncBox call.
type BoxSyncResultDTO struct {
	BoxKind    string `json:"box_kind"`
	Synced     int    `json:"synced"`
	HasMore    bool   `json:"has_more"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// SearchResultDTO holds FTS5 search results.
type SearchResultDTO struct {
	Query string       `json:"query"`
	Items []PostingDTO `json:"items"`
}

// EntryDTO represents a single message/comment entry in a thread.
type EntryDTO struct {
	ID                    int64  `json:"id"`
	TopicID               int64  `json:"topic_id"`
	AccountID             int64  `json:"account_id"`
	Kind                  string `json:"kind"`
	SenderName            string `json:"sender_name"`
	AlternativeSenderName string `json:"alternative_sender_name,omitempty"`
	SenderEmail           string `json:"sender_email"`
	SenderAvatarPath      string `json:"sender_avatar_path,omitempty"`
	SenderAvatarColor     string `json:"sender_avatar_color,omitempty"`
	SenderInitials        string `json:"sender_initials"`
	ToList                string `json:"to_list,omitempty"`
	CCList                string `json:"cc_list,omitempty"`
	Subject               string `json:"subject"`
	BodyHTML              string `json:"body_html,omitempty"`
	BodyText              string `json:"body_text,omitempty"`
	CreatedAt             string `json:"created_at"`
	HasBody               bool   `json:"has_body"`
}

// ThreadDTO represents a full thread with entries, labels, and attachments.
type ThreadDTO struct {
	TopicID     int64                    `json:"topic_id"`
	Subject     string                   `json:"subject"`
	Posting     *PostingDTO              `json:"posting,omitempty"`
	Entries     []EntryDTO               `json:"entries"`
	Labels      []mailhtml.LabelDTO      `json:"labels"`
	Attachments []mailhtml.AttachmentDTO `json:"attachments"`
}

// ThreadHTMLRequest configures RenderThreadHTMLWithState.
type ThreadHTMLRequest struct {
	TopicID           int64                `json:"topic_id"`
	Palette           mailhtml.ThemeTokens `json:"palette"`
	AllowRemoteImages bool                 `json:"allow_remote_images"`
	ExpandedEntryIDs  []int64              `json:"expanded_entry_ids"`
	ExpandedQuoteIDs  []int64              `json:"expanded_quote_ids"`
}

// ClearanceDTO represents a pending Screener sender.
type ClearanceDTO struct {
	ID                int64  `json:"id"`
	AccountID         int64  `json:"account_id"`
	TopicID           int64  `json:"topic_id"`
	SenderName        string `json:"sender_name"`
	SenderEmail       string `json:"sender_email"`
	SenderAvatarPath  string `json:"sender_avatar_path,omitempty"`
	SenderAvatarColor string `json:"sender_avatar_color,omitempty"`
	SenderInitials    string `json:"sender_initials"`
	Subject           string `json:"subject"`
	Summary           string `json:"summary"`
	ScreenerExcerpt   string `json:"screener_excerpt"`
	CreatedAt         string `json:"created_at"`
}

// ScreenerListDTO wraps Screener clearances for JSON transport.
type ScreenerListDTO struct {
	Items []ClearanceDTO `json:"items"`
}

// ReplyPrefillDTO carries server-computed or fallback reply addressing.
type ReplyPrefillDTO struct {
	TopicID        int64            `json:"topic_id"`
	EntryID        int64            `json:"entry_id"`
	AccountID      int64            `json:"account_id"`
	Subject        string           `json:"subject"`
	ActingSenderID int64            `json:"acting_sender_id"`
	From           mail.ReplySender `json:"from"`
	To             []string         `json:"to"`
	CC             []string         `json:"cc"`
	BCC            []string         `json:"bcc"`
}

// SendMessageRequest describes a reply, compose, or forward operation.
type SendMessageRequest struct {
	Kind            string   `json:"kind"` // "reply", "compose", "forward"
	TopicID         int64    `json:"topic_id,omitempty"`
	EntryID         int64    `json:"entry_id,omitempty"`
	From            string   `json:"from,omitempty"`
	ActingSenderID  int64    `json:"acting_sender_id,omitempty"`
	To              []string `json:"to,omitempty"`
	CC              []string `json:"cc,omitempty"`
	BCC             []string `json:"bcc,omitempty"`
	Subject         string   `json:"subject,omitempty"`
	BodyMarkdown    string   `json:"body_markdown,omitempty"`
	BodyHTML        string   `json:"body_html,omitempty"`
	AttachmentPaths []string `json:"attachment_paths,omitempty"`
	DraftID         string   `json:"draft_id,omitempty"`
	NoNameTag       bool     `json:"no_name_tag,omitempty"`
}

// SendMessageResult summarizes a sent message.
type SendMessageResult struct {
	MessageID int64 `json:"message_id"`
	TopicID   int64 `json:"topic_id"`
	Delayed   bool  `json:"delayed"`
}

// ContactDTO represents a HEY contact.
type ContactDTO struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	EmailAddress string `json:"email_address"`
	AvatarPath   string `json:"avatar_path,omitempty"`
	AvatarColor  string `json:"avatar_color,omitempty"`
	Initials     string `json:"initials"`
}

// FileItemDTO represents an attachment in the Files directory.
type FileItemDTO struct {
	mailhtml.AttachmentDTO
	TopicID     int64  `json:"topic_id"`
	Subject     string `json:"subject"`
	SenderName  string `json:"sender_name"`
	SenderEmail string `json:"sender_email"`
	CreatedAt   string `json:"created_at"`
}

// AttachmentResultDTO describes a saved attachment file.
type AttachmentResultDTO struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	Path        string `json:"path"`
	ByteSize    int64  `json:"byte_size"`
	ContentType string `json:"content_type,omitempty"`
}

// CollectionDTO represents a HEY collection.
type CollectionDTO struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type StickyDTO struct {
	ID        int64  `json:"id"`
	Body      string `json:"body"`
	Size      string `json:"size"`
	CreatedAt string `json:"created_at,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

// ContactDetailDTO bundles a contact's profile, delivery/note preferences,
// recent threads, and shared files.
type ContactDetailDTO struct {
	Contact     ContactDTO    `json:"contact"`
	Destination string        `json:"destination,omitempty"`
	Bundled     bool          `json:"bundled,omitempty"`
	NoteHTML    string        `json:"note_html,omitempty"`
	NoteText    string        `json:"note_text,omitempty"`
	Threads     []PostingDTO  `json:"threads"`
	Files       []FileItemDTO `json:"files"`
}

// BundleDTO represents a contact bundle and its contained postings.
type BundleDTO struct {
	BundlePostingID int64        `json:"bundle_posting_id"`
	Contact         ContactDTO   `json:"contact"`
	Postings        []PostingDTO `json:"postings"`
}

// MutationRequest describes an offline-capable mutation enqueued into the persistent outbox.
type MutationRequest struct {
	ClientOpID      string   `json:"client_op_id,omitempty"`
	Kind            string   `json:"kind"` // send_compose, send_reply, send_forward, move, seen, trash, bubble_up, pop_bubble, screen, label_add, label_remove, label_create, rename, comment, contact_deliver, contact_bundle, contact_note
	PostingIDs      []int64  `json:"posting_ids,omitempty"`
	PostingID       int64    `json:"posting_id,omitempty"`
	TopicID         int64    `json:"topic_id,omitempty"`
	EntryID         int64    `json:"entry_id,omitempty"`
	ClearanceID     int64    `json:"clearance_id,omitempty"`
	FolderID        int64    `json:"folder_id,omitempty"`
	ContactID       int64    `json:"contact_id,omitempty"`
	TargetBoxKind   string   `json:"target_box_kind,omitempty"`
	Seen            *bool    `json:"seen,omitempty"`
	Slot            string   `json:"slot,omitempty"`
	OnDate          string   `json:"on_date,omitempty"`
	Decision        string   `json:"decision,omitempty"`
	Name            string   `json:"name,omitempty"`
	From            string   `json:"from,omitempty"`
	ActingSenderID  int64    `json:"acting_sender_id,omitempty"`
	To              []string `json:"to,omitempty"`
	CC              []string `json:"cc,omitempty"`
	BCC             []string `json:"bcc,omitempty"`
	Subject         string   `json:"subject,omitempty"`
	BodyMarkdown    string   `json:"body_markdown,omitempty"`
	BodyHTML        string   `json:"body_html,omitempty"`
	AttachmentPaths []string `json:"attachment_paths,omitempty"`
	DraftID         string   `json:"draft_id,omitempty"`
	NoNameTag       bool     `json:"no_name_tag,omitempty"`
	Destination     string   `json:"destination,omitempty"`
	Bundled         *bool    `json:"bundled,omitempty"`
	NoteMarkdown    string   `json:"note_markdown,omitempty"`
	NoteHTML        string   `json:"note_html,omitempty"`
	StickyID        int64    `json:"sticky_id,omitempty"`
	StickyBody      string   `json:"sticky_body,omitempty"`
	StickySize      string   `json:"sticky_size,omitempty"`
	StickyPosition  *int     `json:"sticky_position,omitempty"`
}

// MutationResult summarizes an enqueued optimistic mutation.
type MutationResult struct {
	OutboxID      int64  `json:"outbox_id"`
	ClientOpID    string `json:"client_op_id"`
	Kind          string `json:"kind"`
	TempPostingID int64  `json:"temp_posting_id,omitempty"`
	TempTopicID   int64  `json:"temp_topic_id,omitempty"`
	TempEntryID   int64  `json:"temp_entry_id,omitempty"`
	TempFolderID  int64  `json:"temp_folder_id,omitempty"`
	TempStickyID  int64  `json:"temp_sticky_id,omitempty"`
	PendingCount  int    `json:"pending_count"`
}

// OutboxFlushResult summarizes a FlushOutbox pass.
type OutboxFlushResult struct {
	Processed int `json:"processed"`
	Succeeded int `json:"succeeded"`
	Coalesced int `json:"coalesced"`
	Deferred  int `json:"deferred"`
	Failed    int `json:"failed"`
	Remaining int `json:"remaining"`
}

// AgentHandler is implemented by M3 (internal/heybrain/agent.go + internal/fastagent)
// and registered on Engine so `hey rpc --json` can dispatch agent.turn/search/screen
// without modifying rpc.go across milestone boundaries.
type AgentHandler interface {
	Turn(ctx json.RawMessage) (any, error)
	Search(query string, limit int) (any, error)
	Screen(ctx json.RawMessage) (any, error)
}
