package heybrain

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"
)

// DraftRecord holds an unsent compose, reply, or forward draft stored outside mail.db
// so full cache rebuilds never discard user writing.
type DraftRecord struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"` // "compose", "reply", "forward"
	TopicID         int64    `json:"topic_id,omitempty"`
	EntryID         int64    `json:"entry_id,omitempty"`
	To              []string `json:"to,omitempty"`
	CC              []string `json:"cc,omitempty"`
	BCC             []string `json:"bcc,omitempty"`
	Subject         string   `json:"subject,omitempty"`
	BodyMarkdown    string   `json:"body_markdown,omitempty"`
	BodyHTML        string   `json:"body_html,omitempty"`
	AttachmentPaths []string `json:"attachment_paths,omitempty"`
	UpdatedAt       string   `json:"updated_at"`
}

// DraftStore persists local user drafts in a dedicated 0600 JSON file.
type DraftStore struct {
	mu   sync.Mutex
	path string
}

// NewDraftStore creates a DraftStore backed by path (typically <FilesDir>/hey/drafts.json).
func NewDraftStore(path string) *DraftStore {
	return &DraftStore{path: path}
}

// Save upserts a draft, minting an ID if empty, and persists atomically.
func (d *DraftStore) Save(draft DraftRecord) (DraftRecord, error) {
	if d == nil || d.path == "" {
		return DraftRecord{}, errors.New("draft store path is not configured")
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	all, err := d.loadLocked()
	if err != nil {
		return DraftRecord{}, err
	}
	if draft.ID == "" {
		draft.ID = newDraftID()
	}
	if draft.Kind == "" {
		draft.Kind = "compose"
	}
	draft.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	replaced := false
	for i := range all {
		if all[i].ID == draft.ID {
			all[i] = draft
			replaced = true
			break
		}
	}
	if !replaced {
		all = append(all, draft)
	}
	if err := d.saveLocked(all); err != nil {
		return DraftRecord{}, err
	}
	return draft, nil
}

// List returns all saved local drafts sorted newest-first.
func (d *DraftStore) List() ([]DraftRecord, error) {
	if d == nil || d.path == "" {
		return nil, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	all, err := d.loadLocked()
	if err != nil {
		return nil, err
	}
	sort.SliceStable(all, func(i, j int) bool {
		return all[i].UpdatedAt > all[j].UpdatedAt
	})
	return all, nil
}

// Delete removes the draft with id if present.
func (d *DraftStore) Delete(id string) error {
	if d == nil || d.path == "" || id == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	all, err := d.loadLocked()
	if err != nil {
		return err
	}
	filtered := make([]DraftRecord, 0, len(all))
	changed := false
	for _, item := range all {
		if item.ID == id {
			changed = true
			continue
		}
		filtered = append(filtered, item)
	}
	if !changed {
		return nil
	}
	return d.saveLocked(filtered)
}

// Clear removes all saved local drafts (used on explicit sign-out / identity reset).
func (d *DraftStore) Clear() error {
	if d == nil || d.path == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := os.Remove(d.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (d *DraftStore) loadLocked() ([]DraftRecord, error) {
	data, err := os.ReadFile(d.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	var all []DraftRecord
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	return all, nil
}

func (d *DraftStore) saveLocked(all []DraftRecord) error {
	dir := filepath.Dir(d.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".drafts-*.json.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, d.path); err != nil {
		if runtime.GOOS == "windows" {
			_ = os.Remove(d.path)
			return os.Rename(tmpPath, d.path)
		}
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func newDraftID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "draft-" + hex.EncodeToString(b[:])
}
