package store

import (
	"errors"
	"strings"
)

// CurrentSchemaVersion is stored in PRAGMA user_version (and meta.schema_version).
const CurrentSchemaVersion = 6

const (
	// BoxKindSent is the canonical box_kind for Sent Mail (/topics/sent.json).
	BoxKindSent = "sentbox"
	// SentBoxID is the deterministic synthetic boxes.id for Sent Mail, disjoint from
	// positive HEY box IDs.
	SentBoxID int64 = -100
	// SentPostingIDBase is the negative offset used to derive deterministic postings.id
	// values for Sent Mail rows (SentPostingIDBase - topicID), disjoint from both
	// positive HEY posting IDs and NextTempIDTx negative temporary IDs (-1, -2, ...).
	SentPostingIDBase int64 = -1_000_000_000_000
)

// SentPostingID returns the deterministic synthetic postings.id for a Sent Mail topic.
func SentPostingID(topicID int64) int64 {
	return SentPostingIDBase - topicID
}

// ErrIdentityMismatch is returned when binding a store whose existing
// (origin, user_id) differs from the active identity, or when a populated DB
// has no identity binding.
var ErrIdentityMismatch = errors.New("local mail store belongs to a different user or server")

// ErrSchemaVersionTooNew is returned when mail.db was created by a newer CLI
// schema version than this binary supports.
var ErrSchemaVersionTooNew = errors.New("mail database schema version is newer than supported")

// BoxRecord represents a row in the boxes table.
type BoxRecord struct {
	ID                 int64
	AccountID          int64
	Kind               string
	Name               string
	NextHistoryURL     string
	NextIncrementalURL string
	FeedSince          string
	FeedVersion        string
	SyncGen            int64
	FullySynced        bool
	SyncedAt           string
}

// PostingRecord represents a row in the postings table.
type PostingRecord struct {
	ID                    int64
	AccountID             int64
	BoxID                 int64
	BoxKind               string
	TopicID               int64
	Kind                  string
	Subject               string
	Summary               string
	SenderName            string
	AlternativeSenderName string
	SenderEmail           string
	SenderContactID       int64
	SenderAvatarURL       string
	SenderAvatarColor     string
	SenderAvatarPath      string
	Seen                  bool
	Bundled               bool
	BubbledUp             bool
	BubbleUpAt            string
	BubbleUpSurprise      bool
	ActiveAt              string
	CreatedAt             string
	EntryCount            int
	HasAttachments        bool
	BlockedTrackers       bool
	AppURL                string
	Hydrated              bool
}

func (p PostingRecord) DisplaySenderName() string {
	if name := strings.TrimSpace(p.AlternativeSenderName); name != "" {
		return name
	}
	return p.SenderName
}

// EntryRecord represents a row in the entries table.
type EntryRecord struct {
	ID                    int64
	TopicID               int64
	AccountID             int64
	Kind                  string
	SenderName            string
	AlternativeSenderName string
	SenderEmail           string
	SenderAvatarURL       string
	SenderAvatarColor     string
	SenderAvatarPath      string
	ToList                string
	CCList                string
	Subject               string
	BodyHTML              string
	BodyText              string
	CreatedAt             string
	HasBody               bool
}

func (e EntryRecord) DisplaySenderName() string {
	if name := strings.TrimSpace(e.AlternativeSenderName); name != "" {
		return name
	}
	return e.SenderName
}

// ClearanceRecord represents a row in the clearances table.
type ClearanceRecord struct {
	ID                int64
	AccountID         int64
	TopicID           int64
	SenderName        string
	SenderEmail       string
	SenderAvatarURL   string
	SenderAvatarColor string
	SenderAvatarPath  string
	Subject           string
	Summary           string
	CreatedAt         string
	SenderContactID   int64
}

// FolderRecord represents a row in the folders (labels) table.
type FolderRecord struct {
	ID        int64
	Name      string
	CreatedAt string
	UpdatedAt string
}

// ContactRecord represents a row in the contacts table.
type ContactRecord struct {
	ID                    int64
	AccountID             int64
	Name                  string
	EmailAddress          string
	AvatarURL             string
	AvatarBackgroundColor string
	Initials              string
	AvatarPath            string
	AvatarFetchedAt       string
	UpdatedAt             string
}

// WorldPostRecord represents a row in the world_posts table.
type WorldPostRecord struct {
	Token       string
	WorldPostID int64
	PostingID   int64
	AccountID   int64
	ListEmail   string
	Subject     string
	Summary     string
	BodyHTML    string
	BodyText    string
	PublicURL   string
	AppURL      string
	Delivered   bool
	Deliverable bool
	PinnedAt    string
	CreatedAt   string
	UpdatedAt   string
	Hydrated    bool
}

// UnhydratedWorldPostCandidate represents a world/post posting awaiting hydration.
type UnhydratedWorldPostCandidate struct {
	PostingID int64
	AccountID int64
	AppURL    string
	Subject   string
	Summary   string
	CreatedAt string
	ActiveAt  string
}

// PendingMutationRecord represents a row in the pending_mutations offline outbox table.
type PendingMutationRecord struct {
	ID          int64  `json:"id"`
	ClientOpID  string `json:"client_op_id"`
	Kind        string `json:"kind"`
	PostingID   int64  `json:"posting_id"`
	TopicID     int64  `json:"topic_id"`
	ClearanceID int64  `json:"clearance_id"`
	FolderID    int64  `json:"folder_id"`
	ContactID   int64  `json:"contact_id"`
	PayloadJSON string `json:"payload_json"`
	CreatedAt   string `json:"created_at"`
	Attempts    int    `json:"attempts"`
	NextRetryAt string `json:"next_retry_at"`
	LastError   string `json:"last_error"`
	Status      string `json:"status"`
}

// OutboxStatusSummary summarizes pending, in_flight, and failed_permanent outbox rows.
type OutboxStatusSummary struct {
	Pending         int                     `json:"pending"`
	InFlight        int                     `json:"in_flight"`
	FailedPermanent int                     `json:"failed_permanent"`
	TotalActive     int                     `json:"total_active"`
	Items           []PendingMutationRecord `json:"items"`
}

// BoxPageCommit bundles a synced box page with its durable checkpoint and
// optional membership reconciliation so they commit atomically.
type BoxPageCommit struct {
	BoxID              int64
	Postings           []PostingRecord
	NextHistoryURL     string
	NextIncrementalURL string
	FeedSince          string
	FeedVersion        string
	SetFeedCheckpoint  bool
	FullySynced        bool
	SyncGen            int64
	Reconcile          bool
	SyncedAt           string
}

// SentPageCommit bundles a synced /topics/sent.json page with its synthetic box
// checkpoint and optional reconciliation so they commit atomically.
type SentPageCommit struct {
	Postings       []PostingRecord
	NextHistoryURL string
	FullySynced    bool
	SyncGen        int64
	Reconcile      bool
	SyncedAt       string
}

// FeedBatchCommit bundles a box's incremental feed delta with its durable
// cache checkpoint so they commit atomically.
type FeedBatchCommit struct {
	BoxID           int64
	Upserts         []PostingRecord
	Deletes         []int64
	BatchStartSince string
	NextFeedSince   string
	NextFeedVersion string
	SyncedAt        string
}

// TopicEntriesBatch holds entries fetched for a single topic in a batch commit.
type TopicEntriesBatch struct {
	TopicID  int64
	Entries  []EntryRecord
	Complete bool
}

// SyncChangesCommit bundles an authoritative /sync/changes.json delta with its
// durable checkpoint so all updates commit atomically.
type SyncChangesCommit struct {
	UpsertedPostings   []PostingRecord
	PostingFolders     map[int64][]int64
	DeletedPostingIDs  []int64
	UpsertedFolders    []FolderRecord
	AllFolderIDs       []int64
	HasAllFolderIDs    bool
	UpsertedClearances []ClearanceRecord
	PendingClearanceID []int64
	ClearancesTrunc    bool
	HasClearanceSync   bool
	MarkBoxesSynced    []int64
	NextSince          string
	ChangesVersion     string
	ClearArchiveReplay bool
	SyncedAt           string
}

// ArchiveImportResult summarizes a verified streaming .ndjson.gz archive import.
type ArchiveImportResult struct {
	ChangesSince   string
	ChangesVersion int
	Boxes          int
	Folders        int
	Clearances     int
	Postings       int
	Entries        int
}
