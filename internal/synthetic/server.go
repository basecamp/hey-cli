package synthetic

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1" //nolint:gosec // RFC 6455 Sec-WebSocket-Accept handshake requires SHA-1
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/basecamp/hey-cli/internal/store"
)

const (
	wsGUID               = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	syncEntriesBudgetMax = 8 << 20 // 8 MiB per /sync/entries.json response
)

type changePostingEvent struct {
	postingID int64
	at        time.Time
}

type deletedPostingEvent struct {
	id int64
	at time.Time
}

// ProtocolServer is an in-process HTTP + Action Cable WebSocket server
// implementing haystack's fast-cli-sync and HEY REST wire protocol against
// a synthetic Dataset with haystack itself completely untouched.
type ProtocolServer struct {
	baseURLMu     sync.RWMutex
	httpSrv       *httptest.Server
	customSrv     *http.Server
	customAddr    string
	serverBaseURL string

	mu              sync.RWMutex
	ds              *Dataset
	changesSince    time.Time
	boxes           []store.BoxRecord
	boxByID         map[int64]store.BoxRecord
	boxByKind       map[string]store.BoxRecord
	folders         []store.FolderRecord
	folderByID      map[int64]store.FolderRecord
	contacts        map[int64]store.ContactRecord
	clearances      []ClearanceMeta
	clearanceByID   map[int64]*ClearanceMeta
	postings        []store.PostingRecord
	postingByID     map[int64]*store.PostingRecord
	postingFolders  map[int64][]int64
	mutedPostings   map[int64]bool
	entriesByTopic  map[int64][]EntryMeta
	updatedPostings []changePostingEvent
	deletedPostings []deletedPostingEvent
	nextID          int64
	requestCount    atomic.Int64

	exportMu      sync.Mutex
	cachedArchive []byte
	archiveSince  time.Time
	exportCounter int64

	cableMu    sync.Mutex
	cableConns map[*cableConn]struct{}
}

// NewProtocolServer starts an httptest.Server backed by ds.
// Call Close() when done.
func NewProtocolServer(ds *Dataset) *ProtocolServer {
	ps := newProtocolServerState(ds)
	srv := httptest.NewServer(ps.Handler())
	ps.baseURLMu.Lock()
	ps.httpSrv = srv
	ps.serverBaseURL = srv.URL
	ps.baseURLMu.Unlock()
	return ps
}

// NewProtocolHandler constructs a ProtocolServer without starting httptest.Server,
// suitable for custom net.Listener serving (e.g. `hey synthetic serve`).
func NewProtocolHandler(ds *Dataset, baseURL string) *ProtocolServer {
	ps := newProtocolServerState(ds)
	ps.baseURLMu.Lock()
	ps.serverBaseURL = strings.TrimRight(baseURL, "/")
	ps.baseURLMu.Unlock()
	return ps
}

func newProtocolServerState(ds *Dataset) *ProtocolServer {
	ps := &ProtocolServer{
		ds:             ds,
		changesSince:   ds.WindowEnd.Add(-30 * time.Second),
		boxByID:        make(map[int64]store.BoxRecord, len(ds.Boxes)),
		boxByKind:      make(map[string]store.BoxRecord, len(ds.Boxes)),
		folderByID:     make(map[int64]store.FolderRecord, len(ds.Folders)),
		contacts:       make(map[int64]store.ContactRecord, len(ds.Contacts)+len(ds.Clearances)+1),
		clearanceByID:  make(map[int64]*ClearanceMeta, len(ds.Clearances)),
		postingByID:    make(map[int64]*store.PostingRecord, len(ds.Postings)),
		postingFolders: make(map[int64][]int64, len(ds.PostingFolders)),
		mutedPostings:  make(map[int64]bool, len(ds.MutedPostingIDs)),
		entriesByTopic: make(map[int64][]EntryMeta, len(ds.EntriesByTopic)),
		nextID:         1_000_000,
		cableConns:     make(map[*cableConn]struct{}),
	}

	ps.boxes = append([]store.BoxRecord(nil), ds.Boxes...)
	for _, b := range ps.boxes {
		ps.boxByID[b.ID] = b
		ps.boxByKind[b.Kind] = b
	}
	ps.folders = append([]store.FolderRecord(nil), ds.Folders...)
	for _, f := range ps.folders {
		ps.folderByID[f.ID] = f
	}
	ps.contacts[ds.User.ID] = ds.User
	for _, c := range ds.Contacts {
		ps.contacts[c.ID] = c
	}
	for _, cm := range ds.Clearances {
		cp := cm
		ps.clearances = append(ps.clearances, cp)
		ps.clearanceByID[cp.Record.ID] = &ps.clearances[len(ps.clearances)-1]
		ps.contacts[cp.Petitioner.ID] = cp.Petitioner
	}
	ps.postings = append([]store.PostingRecord(nil), ds.Postings...)
	sortPostingsNewestFirst(ps.postings)
	for i := range ps.postings {
		p := &ps.postings[i]
		ps.postingByID[p.ID] = p
	}
	for pid, fids := range ds.PostingFolders {
		ps.postingFolders[pid] = append([]int64(nil), fids...)
	}
	for pid, v := range ds.MutedPostingIDs {
		ps.mutedPostings[pid] = v
	}
	for tid, idxs := range ds.EntriesByTopic {
		list := make([]EntryMeta, 0, len(idxs))
		for _, idx := range idxs {
			list = append(list, ds.Entries[idx])
		}
		ps.entriesByTopic[tid] = list
	}
	return ps
}

func sortPostingsNewestFirst(list []store.PostingRecord) {
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].ActiveAt != list[j].ActiveAt {
			return list[i].ActiveAt > list[j].ActiveAt
		}
		return list[i].ID > list[j].ID
	})
}

// URL returns the server's base URL.
func (s *ProtocolServer) URL() string {
	s.baseURLMu.RLock()
	defer s.baseURLMu.RUnlock()
	if s.serverBaseURL != "" {
		return s.serverBaseURL
	}
	if s.httpSrv != nil {
		return s.httpSrv.URL
	}
	return s.customAddr
}

// PrewarmArchive pre-builds the cached .ndjson.gz archive so subsequent
// /sync/exports.json downloads measure pure client sync throughput.
func (s *ProtocolServer) PrewarmArchive() error {
	_, _, _, _, err := s.ensureArchiveLocked()
	return err
}

// RequestCount returns the number of HTTP requests handled.
func (s *ProtocolServer) RequestCount() int64 {
	return s.requestCount.Load()
}

// ServeAddr starts listening on addr (e.g. "127.0.0.1:0") and returns the bound URL.
func (s *ProtocolServer) ServeAddr(addr string) (string, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", addr)
	if err != nil {
		return "", err
	}
	baseURL := "http://" + ln.Addr().String()
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	s.baseURLMu.Lock()
	s.serverBaseURL = baseURL
	s.customAddr = baseURL
	s.customSrv = srv
	s.baseURLMu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()
	return baseURL, nil
}

// Close shuts down the HTTP server and active WebSocket connections.
func (s *ProtocolServer) Close() {
	s.cableMu.Lock()
	for c := range s.cableConns {
		_ = c.close()
	}
	s.cableMu.Unlock()

	s.baseURLMu.RLock()
	httpSrv := s.httpSrv
	customSrv := s.customSrv
	s.baseURLMu.RUnlock()

	if httpSrv != nil {
		httpSrv.Close()
	}
	if customSrv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = customSrv.Shutdown(ctx)
		cancel()
	}
}

// BroadcastDoorbell sends a Postings::ChangesChannel notification to all connected WebSocket clients.
func (s *ProtocolServer) BroadcastDoorbell(boxID int64) {
	msg, _ := json.Marshal(map[string]any{
		"identifier": `{"channel":"Postings::ChangesChannel"}`,
		"message": map[string]any{
			"box_id":     boxID,
			"account_id": s.ds.Config.AccountID,
		},
	})
	s.cableMu.Lock()
	conns := make([]*cableConn, 0, len(s.cableConns))
	for c := range s.cableConns {
		if c.subscribed {
			conns = append(conns, c)
		}
	}
	s.cableMu.Unlock()
	for _, c := range conns {
		_ = c.writeText(msg)
	}
}

// Handler returns the http.Handler implementing all HEY + fast-cli-sync routes.
func (s *ProtocolServer) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requestCount.Add(1)
		path := r.URL.Path

		if path == "/cable" {
			s.handleCable(w, r)
			return
		}
		if strings.HasPrefix(path, "/avatars/") {
			s.handleAvatar(w, r)
			return
		}
		if strings.HasPrefix(path, "/sync/exports/") && strings.HasSuffix(path, "/download.ndjson.gz") {
			s.handleSyncExportDownload(w, r)
			return
		}

		w.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Type", "application/json")

		normPath := strings.TrimSuffix(path, ".json")

		switch {
		case r.Method == http.MethodGet && normPath == "/identity":
			s.handleIdentity(w)
		case r.Method == http.MethodGet && normPath == "/accounts":
			s.handleAccounts(w)
		case r.Method == http.MethodGet && (normPath == "/my/navigation" || normPath == "/navigation"):
			s.handleNavigation(w)
		case r.Method == http.MethodGet && normPath == "/boxes":
			s.handleBoxesList(w)
		case r.Method == http.MethodGet && (normPath == "/imbox" || normPath == "/feedbox" || normPath == "/paper_trail" || normPath == "/trailbox" || normPath == "/set_aside" || normPath == "/asidebox" || normPath == "/reply_later" || normPath == "/laterbox" || normPath == "/bubble_up" || normPath == "/bubblebox"):
			s.handleLegacyBoxShow(w, r, normPath)
		case r.Method == http.MethodGet && strings.HasPrefix(normPath, "/boxes/") && strings.HasSuffix(normPath, "/postings/changes"):
			s.handleBoxPostingChanges(w, r, normPath)
		case r.Method == http.MethodPost && strings.HasPrefix(normPath, "/boxes/") && strings.HasSuffix(normPath, "/designations"):
			s.handleBoxDesignationCreate(w, r, normPath)
		case r.Method == http.MethodGet && strings.HasPrefix(normPath, "/boxes/"):
			s.handleBoxByID(w, r, normPath)
		case r.Method == http.MethodGet && (normPath == "/clearances" || normPath == "/my/clearances"):
			s.handleClearancesList(w)
		case (r.Method == http.MethodPatch || r.Method == http.MethodPut) && strings.HasPrefix(normPath, "/clearances/"):
			s.handleClearanceUpdate(w, r, normPath)

		// Fast sync API (/sync/*)
		case r.Method == http.MethodGet && normPath == "/sync/snapshot":
			s.handleSyncSnapshot(w)
		case r.Method == http.MethodGet && strings.HasPrefix(normPath, "/sync/boxes/") && strings.HasSuffix(normPath, "/postings"):
			s.handleSyncBoxPostings(w, r, normPath)
		case r.Method == http.MethodGet && normPath == "/sync/folders/postings":
			s.handleSyncFoldersPostings(w, r)
		case r.Method == http.MethodGet && normPath == "/sync/entries":
			s.handleSyncEntries(w, r)
		case r.Method == http.MethodPost && normPath == "/sync/exports":
			s.handleSyncExportCreate(w)
		case r.Method == http.MethodGet && strings.HasPrefix(normPath, "/sync/exports/"):
			s.handleSyncExportShow(w, normPath)
		case r.Method == http.MethodGet && normPath == "/sync/changes":
			s.handleSyncChanges(w, r)

		// Topics, entries, messages
		case r.Method == http.MethodGet && strings.HasPrefix(normPath, "/topics/") && strings.HasSuffix(normPath, "/entries"):
			s.handleTopicEntries(w, normPath)
		case r.Method == http.MethodPost && strings.HasPrefix(normPath, "/topics/") && strings.HasSuffix(normPath, "/comments"):
			s.handleTopicCommentCreate(w, r, normPath)
		case (r.Method == http.MethodPatch || r.Method == http.MethodPut) && strings.HasPrefix(normPath, "/topics/"):
			s.handleTopicRename(w, r, normPath)
		case r.Method == http.MethodGet && strings.HasPrefix(normPath, "/topics/"):
			s.handleTopicShow(w, normPath)

		case r.Method == http.MethodGet && strings.HasPrefix(normPath, "/messages/") && strings.HasSuffix(normPath, "/edit"):
			http.NotFound(w, r)
		case r.Method == http.MethodGet && strings.HasPrefix(normPath, "/messages/"):
			s.handleMessageShow(w, normPath)
		case r.Method == http.MethodPost && normPath == "/messages":
			s.handleMessageCreate(w, r)
		case r.Method == http.MethodGet && strings.HasPrefix(normPath, "/entries/") && strings.HasSuffix(normPath, "/replies/new"):
			s.handleReplyNew(w, normPath)
		case r.Method == http.MethodPost && strings.HasPrefix(normPath, "/entries/") && strings.HasSuffix(normPath, "/replies"):
			s.handleReplyCreate(w, r, normPath)
		case r.Method == http.MethodGet && strings.HasPrefix(normPath, "/entries/") && strings.HasSuffix(normPath, "/forwards/new"):
			s.handleForwardNew(w, normPath)

		// Postings mutations
		case r.Method == http.MethodPost && normPath == "/postings/seen":
			s.handlePostingsSeen(w, r, true)
		case r.Method == http.MethodPost && normPath == "/postings/unseen":
			s.handlePostingsSeen(w, r, false)
		case r.Method == http.MethodPost && normPath == "/postings/moves":
			s.handlePostingsMove(w, r)
		case r.Method == http.MethodPost && normPath == "/postings/trash":
			s.handlePostingsTrash(w, r)
		case r.Method == http.MethodPost && normPath == "/postings/mutings":
			s.handlePostingsMute(w, r, true)
		case r.Method == http.MethodDelete && normPath == "/postings/mutings":
			s.handlePostingsMute(w, r, false)
		case r.Method == http.MethodPost && normPath == "/postings/filings":
			s.handlePostingsFile(w, r)
		case r.Method == http.MethodDelete && (normPath == "/postings/filings" || normPath == "/postings/unfilings"):
			s.handlePostingsUnfile(w, r)
		case r.Method == http.MethodPost && normPath == "/postings/folders":
			s.handlePostingsFolderCreate(w, r)
		case r.Method == http.MethodPost && normPath == "/postings/bulk_bubble_up_now":
			s.handlePostingsBubble(w, r, true)
		case r.Method == http.MethodPost && normPath == "/postings/bubble_up":
			s.handlePostingsBubble(w, r, true)
		case r.Method == http.MethodDelete && normPath == "/postings/bubble_up":
			s.handlePostingsBubble(w, r, false)

		// Bundles and contacts
		case r.Method == http.MethodGet && strings.HasPrefix(normPath, "/postings/") && strings.HasSuffix(normPath, "/bundles/unseen"):
			s.handleBundleUnseen(w, normPath)
		case r.Method == http.MethodGet && normPath == "/contacts":
			s.handleContactsList(w, r)
		case r.Method == http.MethodGet && strings.HasPrefix(normPath, "/contacts/"):
			s.handleContactShow(w, normPath)
		case r.Method == http.MethodPost && strings.HasPrefix(normPath, "/contacts/") && strings.HasSuffix(normPath, "/bundle"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasPrefix(normPath, "/contacts/") && strings.HasSuffix(normPath, "/bundle"):
			w.WriteHeader(http.StatusNoContent)
		case (r.Method == http.MethodPost || r.Method == http.MethodPatch) && strings.HasPrefix(normPath, "/contacts/") && strings.HasSuffix(normPath, "/note"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":1,"content":"<p>Updated note</p>"}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(normPath, "/contacts/") && strings.HasSuffix(normPath, "/note"):
			w.WriteHeader(http.StatusNoContent)

		default:
			http.NotFound(w, r)
		}
	})
}

func (s *ProtocolServer) contactURL(c store.ContactRecord) string {
	if c.AvatarPath == "" {
		return ""
	}
	base := s.URL()
	if base == "" {
		return c.AvatarURL
	}
	slug := avatarSlug(c.EmailAddress)
	return base + "/avatars/" + slug + ".svg"
}

func (s *ProtocolServer) serializeContact(c store.ContactRecord) map[string]any {
	return map[string]any{
		"id":                      c.ID,
		"account_id":              c.AccountID,
		"name":                    c.Name,
		"email_address":           c.EmailAddress,
		"initials":                c.Initials,
		"avatar_background_color": c.AvatarBackgroundColor,
		"avatar_url":              s.contactURL(c),
	}
}

func (s *ProtocolServer) serializePosting(p store.PostingRecord) map[string]any {
	base := s.URL()
	var c store.ContactRecord
	if found, ok := s.contacts[p.SenderContactID]; ok {
		c = found
	} else {
		c = store.ContactRecord{
			ID:                    p.SenderContactID,
			AccountID:             p.AccountID,
			Name:                  p.SenderName,
			EmailAddress:          p.SenderEmail,
			AvatarBackgroundColor: p.SenderAvatarColor,
			Initials:              syntheticInitials(p.SenderName),
			AvatarPath:            p.SenderAvatarPath,
		}
	}
	var topicID any
	if p.TopicID > 0 {
		topicID = p.TopicID
	}
	appURL := p.AppURL
	if base != "" {
		if p.TopicID > 0 {
			appURL = fmt.Sprintf("%s/topics/%d", base, p.TopicID)
		} else {
			appURL = fmt.Sprintf("%s/contacts/%d", base, p.SenderContactID)
		}
	}
	fids := s.postingFolders[p.ID]
	if fids == nil {
		fids = []int64{}
	}
	out := map[string]any{
		"id":                   p.ID,
		"account_id":           p.AccountID,
		"box_id":               p.BoxID,
		"box_kind":             p.BoxKind,
		"topic_id":             topicID,
		"kind":                 p.Kind,
		"name":                 p.Subject,
		"summary":              p.Summary,
		"seen":                 p.Seen,
		"bubbled_up":           p.BubbledUp,
		"muted":                s.mutedPostings[p.ID],
		"active_at":            p.ActiveAt,
		"created_at":           p.CreatedAt,
		"updated_at":           p.ActiveAt,
		"visible_entry_count":  p.EntryCount,
		"includes_attachments": p.HasAttachments,
		"blocked_trackers":     p.BlockedTrackers,
		"app_url":              appURL,
		"folder_ids":           fids,
		"creator":              s.serializeContact(c),
	}
	if p.BubbleUpAt != "" || p.BubbleUpSurprise {
		if p.BubbleUpAt != "" {
			out["bubble_up_at"] = p.BubbleUpAt
		}
		if p.BubbleUpSurprise {
			out["bubble_up_surprise"] = true
		}
		out["bubble_up_schedule"] = map[string]any{
			"bubble_up_at": p.BubbleUpAt,
			"surprise_me":  p.BubbleUpSurprise,
		}
	}
	return out
}

func (s *ProtocolServer) serializeClearance(cm ClearanceMeta) map[string]any {
	return map[string]any{
		"id":         cm.Record.ID,
		"account_id": cm.Record.AccountID,
		"status":     "pending",
		"created_at": cm.Record.CreatedAt,
		"updated_at": cm.Record.CreatedAt,
		"petitioner": s.serializeContact(cm.Petitioner),
		"most_recent_entry": map[string]any{
			"id":       cm.Record.ID*10 + 1,
			"topic_id": cm.Record.TopicID,
			"subject":  cm.Record.Subject,
			"summary":  cm.Record.Summary,
		},
	}
}

func (s *ProtocolServer) handleIdentity(w http.ResponseWriter) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":              s.ds.Config.UserID,
		"name":            s.ds.User.Name,
		"avatar_url":      s.contactURL(s.ds.User),
		"primary_contact": s.serializeContact(s.ds.User),
		"accounts": []map[string]any{
			{
				"id":      s.ds.Config.AccountID,
				"name":    s.ds.AccountName,
				"purpose": "personal",
				"status":  "active",
			},
		},
		"senders": []map[string]any{
			{
				"id":            1,
				"account_id":    s.ds.Config.AccountID,
				"name":          s.ds.User.Name,
				"email_address": s.ds.User.EmailAddress,
				"default":       true,
			},
		},
	})
}

func (s *ProtocolServer) handleAccounts(w http.ResponseWriter) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_ = json.NewEncoder(w).Encode([]map[string]any{
		{
			"id":         s.ds.Config.AccountID,
			"name":       s.ds.AccountName,
			"purpose":    "personal",
			"status":     "active",
			"user_id":    s.ds.Config.UserID,
			"contact_id": s.ds.User.ID,
			"owned":      true,
			"readonly":   false,
		},
	})
}

func (s *ProtocolServer) handleNavigation(w http.ResponseWriter) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]map[string]any, 0, len(s.folders))
	for _, f := range s.folders {
		items = append(items, map[string]any{
			"title":   f.Name,
			"app_url": fmt.Sprintf("/folders/%d", f.ID),
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"items": []map[string]any{
			{
				"title":      "Labels",
				"icon":       map[string]any{"name": "folders"},
				"menu_items": items,
			},
		},
	})
}

func (s *ProtocolServer) handleBoxesList(w http.ResponseWriter) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	base := s.URL()
	since := s.changesSince.UTC().Format("2006-01-02T15:04:05.000Z")
	out := make([]map[string]any, 0, len(s.boxes))
	for _, b := range s.boxes {
		out = append(out, map[string]any{
			"id":                  b.ID,
			"account_id":          b.AccountID,
			"kind":                b.Kind,
			"name":                b.Name,
			"posting_changes_url": fmt.Sprintf("%s/boxes/%d/postings/changes.json?since=%s&v=1", base, b.ID, url.QueryEscape(since)),
		})
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (s *ProtocolServer) handleLegacyBoxShow(w http.ResponseWriter, r *http.Request, normPath string) {
	kindMap := map[string]string{
		"/imbox":       "imbox",
		"/feedbox":     "feedbox",
		"/paper_trail": "trailbox",
		"/trailbox":    "trailbox",
		"/set_aside":   "asidebox",
		"/asidebox":    "asidebox",
		"/reply_later": "laterbox",
		"/laterbox":    "laterbox",
		"/bubble_up":   "bubblebox",
		"/bubblebox":   "bubblebox",
	}
	kind := kindMap[normPath]
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.boxByKind[kind]
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.writeLegacyBoxPageLocked(w, b)
}

func (s *ProtocolServer) handleBoxByID(w http.ResponseWriter, r *http.Request, normPath string) {
	idStr := strings.TrimPrefix(normPath, "/boxes/")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.boxByID[id]
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.writeLegacyBoxPageLocked(w, b)
}

func (s *ProtocolServer) writeLegacyBoxPageLocked(w http.ResponseWriter, b store.BoxRecord) {
	base := s.URL()
	since := s.changesSince.UTC().Format("2006-01-02T15:04:05.000Z")
	var items []map[string]any
	for _, p := range s.postings {
		if p.BoxID == b.ID {
			items = append(items, s.serializePosting(p))
			if len(items) >= 50 {
				break
			}
		}
	}
	if items == nil {
		items = []map[string]any{}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":                  b.ID,
		"kind":                b.Kind,
		"name":                b.Name,
		"posting_changes_url": fmt.Sprintf("%s/boxes/%d/postings/changes.json?since=%s&v=1", base, b.ID, url.QueryEscape(since)),
		"postings":            items,
	})
}

func (s *ProtocolServer) handleBoxPostingChanges(w http.ResponseWriter, r *http.Request, normPath string) {
	parts := strings.Split(strings.Trim(normPath, "/"), "/")
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	boxID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	since := parseTimeParam(r.URL.Query().Get("since"))
	now := time.Now().UTC()

	s.mu.RLock()
	var updated []map[string]any
	seen := make(map[int64]bool)
	for _, ev := range s.updatedPostings {
		if !since.IsZero() && !ev.at.After(since) {
			continue
		}
		if seen[ev.postingID] {
			continue
		}
		if p, ok := s.postingByID[ev.postingID]; ok && p.BoxID == boxID {
			seen[ev.postingID] = true
			updated = append(updated, s.serializePosting(*p))
		}
	}
	var deleted []map[string]any
	for _, ev := range s.deletedPostings {
		if !since.IsZero() && !ev.at.After(since) {
			continue
		}
		deleted = append(deleted, map[string]any{"id": ev.id})
	}
	base := s.URL()
	s.mu.RUnlock()

	if updated == nil {
		updated = []map[string]any{}
	}
	if deleted == nil {
		deleted = []map[string]any{}
	}
	nextSince := now.Format("2006-01-02T15:04:05.000Z")
	w.Header().Set("Link", fmt.Sprintf(`<%s/boxes/%d/postings/changes.json?since=%s&v=1>; rel="next"`, base, boxID, url.QueryEscape(nextSince)))
	_ = json.NewEncoder(w).Encode(map[string]any{
		"added":   []any{},
		"updated": updated,
		"deleted": deleted,
	})
}

func (s *ProtocolServer) handleClearancesList(w http.ResponseWriter) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]map[string]any, 0, len(s.clearances))
	for _, cm := range s.clearances {
		items = append(items, s.serializeClearance(cm))
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"pending_clearances_count": len(items),
		"clearances":               items,
	})
}

func (s *ProtocolServer) handleSyncSnapshot(w http.ResponseWriter) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	base := s.URL()
	nowStr := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	sinceStr := s.changesSince.UTC().Format("2006-01-02T15:04:05.000Z")

	boxes := make([]map[string]any, 0, len(s.boxes))
	for _, b := range s.boxes {
		boxes = append(boxes, map[string]any{
			"id":                b.ID,
			"account_id":        b.AccountID,
			"kind":              b.Kind,
			"name":              b.Name,
			"sync_postings_url": fmt.Sprintf("%s/sync/boxes/%d/postings.json", base, b.ID),
		})
	}
	folders := make([]map[string]any, 0, len(s.folders))
	for _, f := range s.folders {
		folders = append(folders, map[string]any{
			"id":         f.ID,
			"name":       f.Name,
			"created_at": f.CreatedAt,
			"updated_at": f.UpdatedAt,
		})
	}
	clearances := make([]map[string]any, 0, len(s.clearances))
	for _, cm := range s.clearances {
		clearances = append(clearances, s.serializeClearance(cm))
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"server_time":     nowStr,
		"changes_since":   sinceStr,
		"changes_version": 1,
		"changes_url":     fmt.Sprintf("%s/sync/changes.json?since=%s&v=1", base, url.QueryEscape(sinceStr)),
		"identity": map[string]any{
			"id":              s.ds.Config.UserID,
			"name":            s.ds.User.Name,
			"primary_contact": s.serializeContact(s.ds.User),
		},
		"accounts": []map[string]any{
			{
				"id":         s.ds.Config.AccountID,
				"name":       s.ds.AccountName,
				"purpose":    "personal",
				"status":     "active",
				"user_id":    s.ds.Config.UserID,
				"contact_id": s.ds.User.ID,
				"owned":      true,
				"readonly":   false,
			},
		},
		"boxes":   boxes,
		"folders": folders,
		"clearances": map[string]any{
			"items":     clearances,
			"truncated": false,
		},
	})
}

func (s *ProtocolServer) handleSyncBoxPostings(w http.ResponseWriter, r *http.Request, normPath string) {
	parts := strings.Split(strings.Trim(normPath, "/"), "/")
	if len(parts) < 3 {
		http.NotFound(w, r)
		return
	}
	boxID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	limit := 500
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 {
			limit = min(n, 500)
		}
	}
	cursorActive, cursorID := decodeSyncCursor(r.URL.Query().Get("cursor"), boxID)

	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.boxByID[boxID]
	if !ok {
		http.NotFound(w, r)
		return
	}

	var matched []store.PostingRecord
	for _, p := range s.postings {
		if p.BoxID != boxID {
			continue
		}
		if cursorID > 0 {
			if p.ActiveAt > cursorActive || (p.ActiveAt == cursorActive && p.ID >= cursorID) {
				continue
			}
		}
		matched = append(matched, p)
		if len(matched) > limit {
			break
		}
	}

	hasMore := len(matched) > limit
	if hasMore {
		matched = matched[:limit]
	}

	serialized := make([]map[string]any, 0, len(matched))
	for _, p := range matched {
		serialized = append(serialized, s.serializePosting(p))
	}

	var nextCursor, nextURL string
	if hasMore && len(matched) > 0 {
		last := matched[len(matched)-1]
		nextCursor = encodeSyncCursor(boxID, last.ActiveAt, last.ID)
		nextURL = fmt.Sprintf("%s/sync/boxes/%d/postings.json?cursor=%s&limit=%d", s.URL(), boxID, url.QueryEscape(nextCursor), limit)
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"box_id":      b.ID,
		"box_kind":    b.Kind,
		"has_more":    hasMore,
		"next_cursor": nextCursor,
		"next_url":    nextURL,
		"postings":    serialized,
	})
}

func (s *ProtocolServer) handleSyncFoldersPostings(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = min(n, 200)
		}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	fids := make([]int64, 0, len(s.folders))
	for _, f := range s.folders {
		fids = append(fids, f.ID)
	}
	var out []map[string]any
	for _, p := range s.postings {
		if len(s.postingFolders[p.ID]) > 0 {
			out = append(out, s.serializePosting(p))
			if len(out) >= limit {
				break
			}
		}
	}
	if out == nil {
		out = []map[string]any{}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"folder_ids": fids,
		"postings":   out,
	})
}

func (s *ProtocolServer) handleSyncEntries(w http.ResponseWriter, r *http.Request) {
	rawIDs := r.URL.Query().Get("topic_ids")
	if rawIDs == "" {
		http.Error(w, "topic_ids required", http.StatusBadRequest)
		return
	}
	parts := strings.Split(rawIDs, ",")
	var topicIDs []int64
	for _, part := range parts {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id > 0 {
			topicIDs = append(topicIDs, id)
		}
	}
	var afterID int64
	if rawAfter := r.URL.Query().Get("after_id"); rawAfter != "" {
		afterID, _ = strconv.ParseInt(rawAfter, 10, 64)
	}
	includeBodies := r.URL.Query().Get("include_bodies") != "false"

	s.mu.RLock()
	defer s.mu.RUnlock()

	topicsOut := make([]map[string]any, 0, len(topicIDs))
	omitted := make([]int64, 0)
	remaining := make([]int64, 0)
	bytesBudget := 0

	for idx, tid := range topicIDs {
		entries, ok := s.entriesByTopic[tid]
		if !ok {
			omitted = append(omitted, tid)
			continue
		}
		if idx > 0 && bytesBudget >= syncEntriesBudgetMax {
			remaining = append(remaining, topicIDs[idx:]...)
			break
		}

		serialized := make([]map[string]any, 0, len(entries))
		complete := true
		var nextAfter *int64

		for _, em := range entries {
			if afterID > 0 && em.Record.ID <= afterID {
				continue
			}
			var content string
			if includeBodies {
				if em.Record.BodyHTML != "" {
					content = em.Record.BodyHTML
				} else {
					content, _ = RenderEntryContent(em)
				}
			}
			if len(serialized) > 0 && bytesBudget+len(content) > syncEntriesBudgetMax {
				complete = false
				lastID := entries[len(serialized)-1].Record.ID
				nextAfter = &lastID
				break
			}
			bytesBudget += len(content)
			serialized = append(serialized, s.serializeEntry(em, content, includeBodies))
		}

		topicsOut = append(topicsOut, map[string]any{
			"topic_id":      tid,
			"account_id":    s.ds.Config.AccountID,
			"screened_in":   true,
			"complete":      complete,
			"next_after_id": nextAfter,
			"entries":       serialized,
		})
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"topics":              topicsOut,
		"omitted_topic_ids":   omitted,
		"remaining_topic_ids": remaining,
	})
}

func (s *ProtocolServer) serializeEntry(em EntryMeta, htmlBody string, includeBody bool) map[string]any {
	e := em.Record
	creator := s.ds.User
	if e.SenderEmail != s.ds.User.EmailAddress {
		if p, ok := s.postingByID[e.TopicID]; ok {
			if c, cok := s.contacts[p.SenderContactID]; cok {
				creator = c
			}
		} else {
			for _, c := range s.contacts {
				if c.EmailAddress == e.SenderEmail {
					creator = c
					break
				}
			}
		}
	}
	if creator.EmailAddress != e.SenderEmail {
		creator = store.ContactRecord{
			ID:                    e.ID,
			AccountID:             e.AccountID,
			Name:                  e.SenderName,
			EmailAddress:          e.SenderEmail,
			AvatarBackgroundColor: e.SenderAvatarColor,
			Initials:              syntheticInitials(e.SenderName),
			AvatarPath:            e.SenderAvatarPath,
		}
	}
	m := map[string]any{
		"id":         e.ID,
		"topic_id":   e.TopicID,
		"account_id": e.AccountID,
		"kind":       e.Kind,
		"subject":    e.Subject,
		"created_at": e.CreatedAt,
		"creator":    s.serializeContact(creator),
		"addressed": map[string]any{
			"directly": parseContactList(e.ToList, e.AccountID),
			"copied":   parseContactList(e.CCList, e.AccountID),
		},
	}
	if includeBody {
		m["content"] = htmlBody
	}
	return m
}

func parseContactList(raw string, accID int64) []map[string]any {
	if strings.TrimSpace(raw) == "" {
		return []map[string]any{}
	}
	parts := strings.Split(raw, ",")
	out := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		name, email := p, p
		if lt := strings.IndexByte(p, '<'); lt >= 0 {
			if gt := strings.IndexByte(p[lt:], '>'); gt > 0 {
				name = strings.TrimSpace(p[:lt])
				email = strings.TrimSpace(p[lt+1 : lt+gt])
			}
		}
		out = append(out, map[string]any{
			"account_id":    accID,
			"name":          name,
			"email_address": email,
		})
	}
	return out
}

func (s *ProtocolServer) ensureArchiveLocked() ([]byte, time.Time, int, int, error) {
	s.exportMu.Lock()
	defer s.exportMu.Unlock()
	if len(s.cachedArchive) > 0 {
		s.mu.RLock()
		pc := len(s.postings)
		ec := 0
		for _, list := range s.entriesByTopic {
			ec += len(list)
		}
		s.mu.RUnlock()
		return s.cachedArchive, s.archiveSince, pc, ec, nil
	}

	s.mu.RLock()
	boxes := append([]store.BoxRecord(nil), s.boxes...)
	folders := append([]store.FolderRecord(nil), s.folders...)
	clearances := append([]ClearanceMeta(nil), s.clearances...)
	postings := append([]store.PostingRecord(nil), s.postings...)
	since := s.changesSince
	// Snapshot entries slice cleanly.
	totalEntries := 0
	for _, p := range postings {
		if p.TopicID > 0 {
			totalEntries += len(s.entriesByTopic[p.TopicID])
		}
	}
	for _, cm := range clearances {
		totalEntries += len(s.entriesByTopic[cm.Record.TopicID])
	}
	allEntries := make([]EntryMeta, 0, totalEntries)
	seenTopics := make(map[int64]bool, len(postings)+len(clearances))
	for _, p := range postings {
		if p.TopicID > 0 && !seenTopics[p.TopicID] {
			seenTopics[p.TopicID] = true
			allEntries = append(allEntries, s.entriesByTopic[p.TopicID]...)
		}
	}
	for _, cm := range clearances {
		if cm.Record.TopicID > 0 && !seenTopics[cm.Record.TopicID] {
			seenTopics[cm.Record.TopicID] = true
			allEntries = append(allEntries, s.entriesByTopic[cm.Record.TopicID]...)
		}
	}
	// Pre-serialize non-entry records under RLock.
	clearanceLines := make([][]byte, 0, len(clearances))
	for _, cm := range clearances {
		m := s.serializeClearance(cm)
		m["t"] = "clearance"
		b, _ := json.Marshal(m)
		clearanceLines = append(clearanceLines, b)
	}
	postingLines := make([][]byte, 0, len(postings))
	for _, p := range postings {
		m := s.serializePosting(p)
		m["t"] = "posting"
		b, _ := json.Marshal(m)
		postingLines = append(postingLines, b)
	}
	entryPre := make([]map[string]any, len(allEntries))
	for i, em := range allEntries {
		entryPre[i] = s.serializeEntry(em, "", false)
	}
	s.mu.RUnlock()

	// Render entry HTML and marshal entry NDJSON lines in parallel.
	renderedEntryLines := make([][]byte, len(allEntries))
	workers := max(runtime.GOMAXPROCS(0), 1)
	var ewg sync.WaitGroup
	ejobs := make(chan int, 256)
	for range workers {
		ewg.Add(1)
		go func() {
			defer ewg.Done()
			for idx := range ejobs {
				em := allEntries[idx]
				htmlBody := em.Record.BodyHTML
				if htmlBody == "" {
					htmlBody, _ = RenderEntryContent(em)
				}
				m := entryPre[idx]
				m["t"] = "entry"
				m["content"] = htmlBody
				b, _ := json.Marshal(m)
				renderedEntryLines[idx] = b
			}
		}()
	}
	for i := range allEntries {
		ejobs <- i
	}
	close(ejobs)
	ewg.Wait()

	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, time.Time{}, 0, 0, err
	}

	writeLine := func(v any) error {
		b, mErr := json.Marshal(v)
		if mErr != nil {
			return mErr
		}
		_, wErr := gz.Write(append(b, '\n'))
		return wErr
	}

	sinceStr := since.UTC().Format("2006-01-02T15:04:05.000Z")
	if err := writeLine(map[string]any{
		"t":               "header",
		"v":               1,
		"server_time":     time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"changes_since":   sinceStr,
		"changes_version": 1,
	}); err != nil {
		return nil, time.Time{}, 0, 0, err
	}
	for _, b := range boxes {
		if err := writeLine(map[string]any{
			"t": "box", "id": b.ID, "account_id": b.AccountID, "kind": b.Kind, "name": b.Name,
		}); err != nil {
			return nil, time.Time{}, 0, 0, err
		}
	}
	for _, f := range folders {
		if err := writeLine(map[string]any{
			"t": "folder", "id": f.ID, "name": f.Name, "created_at": f.CreatedAt, "updated_at": f.UpdatedAt,
		}); err != nil {
			return nil, time.Time{}, 0, 0, err
		}
	}
	for _, cl := range clearanceLines {
		if _, err := gz.Write(append(cl, '\n')); err != nil {
			return nil, time.Time{}, 0, 0, err
		}
	}
	for _, pl := range postingLines {
		if _, err := gz.Write(append(pl, '\n')); err != nil {
			return nil, time.Time{}, 0, 0, err
		}
	}
	for _, el := range renderedEntryLines {
		if _, err := gz.Write(append(el, '\n')); err != nil {
			return nil, time.Time{}, 0, 0, err
		}
	}
	if err := writeLine(map[string]any{
		"t":             "footer",
		"posting_count": len(postingLines),
		"entry_count":   len(allEntries),
	}); err != nil {
		return nil, time.Time{}, 0, 0, err
	}
	if err := gz.Close(); err != nil {
		return nil, time.Time{}, 0, 0, err
	}

	s.cachedArchive = buf.Bytes()
	s.archiveSince = since
	return s.cachedArchive, since, len(postingLines), len(allEntries), nil
}

func (s *ProtocolServer) handleSyncExportCreate(w http.ResponseWriter) {
	data, since, pc, ec, err := s.ensureArchiveLocked()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.exportMu.Lock()
	s.exportCounter++
	id := s.exportCounter
	s.exportMu.Unlock()

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":              id,
		"status":          "processed",
		"changes_since":   since.UTC().Format("2006-01-02T15:04:05.000Z"),
		"changes_version": 1,
		"posting_count":   pc,
		"entry_count":     ec,
		"byte_size":       len(data),
		"expires_at":      time.Now().UTC().Add(6 * time.Hour).Format("2006-01-02T15:04:05.000Z"),
		"download_url":    fmt.Sprintf("%s/sync/exports/%d/download.ndjson.gz", s.URL(), id),
	})
}

func (s *ProtocolServer) handleSyncExportShow(w http.ResponseWriter, normPath string) {
	idStr := strings.TrimPrefix(normPath, "/sync/exports/")
	id, _ := strconv.ParseInt(idStr, 10, 64)
	if id <= 0 {
		id = 1
	}
	data, since, pc, ec, err := s.ensureArchiveLocked()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":              id,
		"status":          "processed",
		"changes_since":   since.UTC().Format("2006-01-02T15:04:05.000Z"),
		"changes_version": 1,
		"posting_count":   pc,
		"entry_count":     ec,
		"byte_size":       len(data),
		"expires_at":      time.Now().UTC().Add(6 * time.Hour).Format("2006-01-02T15:04:05.000Z"),
		"download_url":    fmt.Sprintf("%s/sync/exports/%d/download.ndjson.gz", s.URL(), id),
	})
}

func (s *ProtocolServer) handleSyncExportDownload(w http.ResponseWriter, _ *http.Request) {
	data, _, _, _, err := s.ensureArchiveLocked()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

func (s *ProtocolServer) handleSyncChanges(w http.ResponseWriter, r *http.Request) {
	since := parseTimeParam(r.URL.Query().Get("since"))
	now := time.Now().UTC()

	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := make(map[int64]bool)
	upserted := make([]map[string]any, 0)
	for _, ev := range s.updatedPostings {
		if !since.IsZero() && !ev.at.After(since) {
			continue
		}
		if seen[ev.postingID] {
			continue
		}
		if p, ok := s.postingByID[ev.postingID]; ok {
			seen[ev.postingID] = true
			upserted = append(upserted, s.serializePosting(*p))
		}
	}
	deleted := make([]map[string]any, 0)
	for _, ev := range s.deletedPostings {
		if !since.IsZero() && !ev.at.After(since) {
			continue
		}
		deleted = append(deleted, map[string]any{"id": ev.id})
	}
	allFolderIDs := make([]int64, 0, len(s.folders))
	foldersOut := make([]map[string]any, 0, len(s.folders))
	for _, f := range s.folders {
		allFolderIDs = append(allFolderIDs, f.ID)
		foldersOut = append(foldersOut, map[string]any{
			"id": f.ID, "name": f.Name, "created_at": f.CreatedAt, "updated_at": f.UpdatedAt,
		})
	}
	pendingClearanceIDs := make([]int64, 0, len(s.clearances))
	clearancesOut := make([]map[string]any, 0, len(s.clearances))
	for _, cm := range s.clearances {
		pendingClearanceIDs = append(pendingClearanceIDs, cm.Record.ID)
		clearancesOut = append(clearancesOut, s.serializeClearance(cm))
	}

	nextSince := now.Format("2006-01-02T15:04:05.000Z")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"next_since":       nextSince,
		"next_changes_url": fmt.Sprintf("%s/sync/changes.json?since=%s&v=1", s.URL(), url.QueryEscape(nextSince)),
		"has_more":         false,
		"postings": map[string]any{
			"upserted": upserted,
			"deleted":  deleted,
		},
		"folders": map[string]any{
			"upserted": foldersOut,
			"all_ids":  allFolderIDs,
		},
		"clearances": map[string]any{
			"upserted":    clearancesOut,
			"pending_ids": pendingClearanceIDs,
			"truncated":   false,
		},
	})
}

func (s *ProtocolServer) handleTopicShow(w http.ResponseWriter, normPath string) {
	idStr := strings.TrimPrefix(normPath, "/topics/")
	tid, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entries, ok := s.entriesByTopic[tid]
	if !ok {
		http.NotFound(w, nil)
		return
	}
	var subject string
	for _, p := range s.postings {
		if p.TopicID == tid {
			subject = p.Subject
			break
		}
	}
	if subject == "" && len(entries) > 0 {
		subject = entries[0].Record.Subject
	}
	eList := make([]map[string]any, 0, len(entries))
	for _, em := range entries {
		eList = append(eList, s.serializeEntry(em, "", false))
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":         tid,
		"account_id": s.ds.Config.AccountID,
		"name":       subject,
		"entries":    eList,
	})
}

func (s *ProtocolServer) handleTopicEntries(w http.ResponseWriter, normPath string) {
	parts := strings.Split(strings.Trim(normPath, "/"), "/")
	tid, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entries, ok := s.entriesByTopic[tid]
	if !ok {
		http.NotFound(w, nil)
		return
	}
	out := make([]map[string]any, 0, len(entries))
	for _, em := range entries {
		htmlBody := em.Record.BodyHTML
		if htmlBody == "" {
			htmlBody, _ = RenderEntryContent(em)
		}
		out = append(out, s.serializeEntry(em, htmlBody, true))
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (s *ProtocolServer) handleTopicRename(w http.ResponseWriter, r *http.Request, normPath string) {
	idStr := strings.TrimPrefix(normPath, "/topics/")
	tid, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Topic struct {
			Name string `json:"name"`
		} `json:"topic"`
		Name string `json:"name"`
	}
	if decErr := json.NewDecoder(r.Body).Decode(&body); decErr != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(body.Topic.Name)
	if name == "" {
		name = strings.TrimSpace(body.Name)
	}
	now := time.Now().UTC()

	s.mu.Lock()
	var touchedBoxID int64
	for i := range s.postings {
		if s.postings[i].TopicID == tid {
			s.postings[i].Subject = name
			s.postings[i].ActiveAt = now.Format(time.RFC3339)
			s.updatedPostings = append(s.updatedPostings, changePostingEvent{postingID: s.postings[i].ID, at: now})
			touchedBoxID = s.postings[i].BoxID
		}
	}
	s.mu.Unlock()
	if touchedBoxID > 0 {
		s.BroadcastDoorbell(touchedBoxID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *ProtocolServer) handleTopicCommentCreate(w http.ResponseWriter, r *http.Request, normPath string) {
	parts := strings.Split(strings.Trim(normPath, "/"), "/")
	tid, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Comment struct {
			Content string `json:"content"`
		} `json:"comment"`
		Content string `json:"content"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	content := body.Comment.Content
	if content == "" {
		content = body.Content
	}
	now := time.Now().UTC()

	s.mu.Lock()
	s.nextID++
	eid := s.nextID
	em := EntryMeta{
		Record: store.EntryRecord{
			ID:                eid,
			TopicID:           tid,
			AccountID:         s.ds.Config.AccountID,
			Kind:              "comment",
			SenderName:        s.ds.User.Name,
			SenderEmail:       s.ds.User.EmailAddress,
			SenderAvatarColor: s.ds.User.AvatarBackgroundColor,
			BodyHTML:          content,
			CreatedAt:         now.Format(time.RFC3339),
			HasBody:           true,
		},
	}
	s.entriesByTopic[tid] = append(s.entriesByTopic[tid], em)
	for i := range s.postings {
		if s.postings[i].TopicID == tid {
			s.postings[i].EntryCount++
			s.postings[i].ActiveAt = now.Format(time.RFC3339)
			s.updatedPostings = append(s.updatedPostings, changePostingEvent{postingID: s.postings[i].ID, at: now})
		}
	}
	s.mu.Unlock()

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":       eid,
		"topic_id": tid,
		"kind":     "comment",
		"content":  content,
	})
}

func (s *ProtocolServer) handleMessageShow(w http.ResponseWriter, normPath string) {
	idStr := strings.TrimPrefix(normPath, "/messages/")
	eid, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, list := range s.entriesByTopic {
		for _, em := range list {
			if em.Record.ID == eid {
				htmlBody := em.Record.BodyHTML
				if htmlBody == "" {
					htmlBody, _ = RenderEntryContent(em)
				}
				_ = json.NewEncoder(w).Encode(s.serializeEntry(em, htmlBody, true))
				return
			}
		}
	}
	http.NotFound(w, nil)
}

func (s *ProtocolServer) handleMessageCreate(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		Subject string `json:"subject"`
		Content string `json:"content"`
		Message struct {
			Subject string `json:"subject"`
			Content string `json:"content"`
		} `json:"message"`
	}
	_ = json.Unmarshal(raw, &body)
	subj := body.Subject
	if subj == "" {
		subj = body.Message.Subject
	}
	content := body.Content
	if content == "" {
		content = body.Message.Content
	}
	if subj == "" {
		subj = "Synthetic Message"
	}

	now := time.Now().UTC()
	s.mu.Lock()
	s.nextID++
	pid := s.nextID
	s.nextID++
	tid := s.nextID
	s.nextID++
	eid := s.nextID

	imbox := s.boxByKind["imbox"]
	p := store.PostingRecord{
		ID:                pid,
		AccountID:         s.ds.Config.AccountID,
		BoxID:             imbox.ID,
		BoxKind:           "imbox",
		TopicID:           tid,
		Kind:              "topic",
		Subject:           subj,
		SenderName:        s.ds.User.Name,
		SenderEmail:       s.ds.User.EmailAddress,
		SenderContactID:   s.ds.User.ID,
		SenderAvatarColor: s.ds.User.AvatarBackgroundColor,
		SenderAvatarPath:  s.ds.User.AvatarPath,
		Seen:              true,
		ActiveAt:          now.Format(time.RFC3339),
		CreatedAt:         now.Format(time.RFC3339),
		EntryCount:        1,
		Hydrated:          true,
	}
	s.postings = append([]store.PostingRecord{p}, s.postings...)
	s.postingByID[pid] = &s.postings[0]
	s.entriesByTopic[tid] = []EntryMeta{{
		Record: store.EntryRecord{
			ID:          eid,
			TopicID:     tid,
			AccountID:   s.ds.Config.AccountID,
			Kind:        "message",
			SenderName:  s.ds.User.Name,
			SenderEmail: s.ds.User.EmailAddress,
			Subject:     subj,
			BodyHTML:    content,
			CreatedAt:   now.Format(time.RFC3339),
			HasBody:     true,
		},
	}}
	s.updatedPostings = append(s.updatedPostings, changePostingEvent{postingID: pid, at: now})
	s.mu.Unlock()

	s.BroadcastDoorbell(imbox.ID)
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":       eid,
		"topic_id": tid,
		"delayed":  false,
	})
}

func (s *ProtocolServer) handleReplyNew(w http.ResponseWriter, normPath string) {
	parts := strings.Split(strings.Trim(normPath, "/"), "/")
	eid, _ := strconv.ParseInt(parts[1], 10, 64)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, list := range s.entriesByTopic {
		for _, em := range list {
			if em.Record.ID == eid {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"acting_sender_id": 1,
					"message": map[string]any{
						"subject": "Re: " + em.Record.Subject,
					},
					"entry": map[string]any{
						"addressed": map[string]any{
							"directly": []string{em.Record.SenderEmail},
						},
					},
				})
				return
			}
		}
	}
	http.NotFound(w, nil)
}

func (s *ProtocolServer) handleReplyCreate(w http.ResponseWriter, r *http.Request, normPath string) {
	parts := strings.Split(strings.Trim(normPath, "/"), "/")
	parentEID, _ := strconv.ParseInt(parts[1], 10, 64)
	var body struct {
		Message struct {
			Subject string `json:"subject"`
			Content string `json:"content"`
		} `json:"message"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	now := time.Now().UTC()

	s.mu.Lock()
	var tid int64
	for t, list := range s.entriesByTopic {
		for _, em := range list {
			if em.Record.ID == parentEID {
				tid = t
				break
			}
		}
		if tid > 0 {
			break
		}
	}
	if tid == 0 {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	s.nextID++
	eid := s.nextID
	s.entriesByTopic[tid] = append(s.entriesByTopic[tid], EntryMeta{
		Record: store.EntryRecord{
			ID:          eid,
			TopicID:     tid,
			AccountID:   s.ds.Config.AccountID,
			Kind:        "message",
			SenderName:  s.ds.User.Name,
			SenderEmail: s.ds.User.EmailAddress,
			Subject:     body.Message.Subject,
			BodyHTML:    body.Message.Content,
			CreatedAt:   now.Format(time.RFC3339),
			HasBody:     true,
		},
	})
	var touchedBoxID int64
	for i := range s.postings {
		if s.postings[i].TopicID == tid {
			s.postings[i].EntryCount++
			s.postings[i].ActiveAt = now.Format(time.RFC3339)
			s.updatedPostings = append(s.updatedPostings, changePostingEvent{postingID: s.postings[i].ID, at: now})
			touchedBoxID = s.postings[i].BoxID
		}
	}
	s.mu.Unlock()
	if touchedBoxID > 0 {
		s.BroadcastDoorbell(touchedBoxID)
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":       eid,
		"topic_id": tid,
		"delayed":  false,
	})
}

func (s *ProtocolServer) handleForwardNew(w http.ResponseWriter, normPath string) {
	parts := strings.Split(strings.Trim(normPath, "/"), "/")
	eid, _ := strconv.ParseInt(parts[1], 10, 64)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, list := range s.entriesByTopic {
		for _, em := range list {
			if em.Record.ID == eid {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":      eid,
					"subject": "Fwd: " + em.Record.Subject,
					"content": "",
				})
				return
			}
		}
	}
	http.NotFound(w, nil)
}

func (s *ProtocolServer) handlePostingsSeen(w http.ResponseWriter, r *http.Request, seen bool) {
	var body struct {
		PostingIDs []int64 `json:"posting_ids"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	now := time.Now().UTC()
	boxes := make(map[int64]bool)

	s.mu.Lock()
	for _, pid := range body.PostingIDs {
		if p, ok := s.postingByID[pid]; ok {
			p.Seen = seen
			s.updatedPostings = append(s.updatedPostings, changePostingEvent{postingID: pid, at: now})
			boxes[p.BoxID] = true
		}
	}
	s.mu.Unlock()
	for bid := range boxes {
		s.BroadcastDoorbell(bid)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *ProtocolServer) handlePostingsMove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PostingIDs []int64 `json:"posting_ids"`
		BoxID      int64   `json:"box_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	now := time.Now().UTC()
	boxes := make(map[int64]bool)

	s.mu.Lock()
	targetBox, ok := s.boxByID[body.BoxID]
	if !ok {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	for _, pid := range body.PostingIDs {
		if p, pok := s.postingByID[pid]; pok {
			boxes[p.BoxID] = true
			p.BoxID = targetBox.ID
			p.BoxKind = targetBox.Kind
			boxes[targetBox.ID] = true
			s.updatedPostings = append(s.updatedPostings, changePostingEvent{postingID: pid, at: now})
		}
	}
	s.mu.Unlock()
	for bid := range boxes {
		s.BroadcastDoorbell(bid)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *ProtocolServer) handlePostingsTrash(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PostingIDs []int64 `json:"posting_ids"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	now := time.Now().UTC()
	drop := make(map[int64]bool, len(body.PostingIDs))
	boxes := make(map[int64]bool)

	s.mu.Lock()
	for _, pid := range body.PostingIDs {
		drop[pid] = true
		if p, ok := s.postingByID[pid]; ok {
			boxes[p.BoxID] = true
			delete(s.postingByID, pid)
		}
		delete(s.postingFolders, pid)
		s.deletedPostings = append(s.deletedPostings, deletedPostingEvent{id: pid, at: now})
	}
	filtered := s.postings[:0]
	for i := range s.postings {
		if !drop[s.postings[i].ID] {
			filtered = append(filtered, s.postings[i])
		}
	}
	s.postings = filtered
	// Rebuild pointers after compacting slice.
	for i := range s.postings {
		s.postingByID[s.postings[i].ID] = &s.postings[i]
	}
	s.mu.Unlock()
	for bid := range boxes {
		s.BroadcastDoorbell(bid)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *ProtocolServer) handlePostingsMute(w http.ResponseWriter, r *http.Request, muted bool) {
	var ids []int64
	if r.Method == http.MethodPost {
		var body struct {
			PostingIDs []int64 `json:"posting_ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ids = body.PostingIDs
	} else {
		ids = parseQueryIDList(r.URL.Query().Get("posting_ids"))
	}
	now := time.Now().UTC()
	s.mu.Lock()
	for _, pid := range ids {
		s.mutedPostings[pid] = muted
		s.updatedPostings = append(s.updatedPostings, changePostingEvent{postingID: pid, at: now})
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *ProtocolServer) handlePostingsFile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PostingIDs []int64 `json:"posting_ids"`
		FolderID   int64   `json:"folder_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	now := time.Now().UTC()
	s.mu.Lock()
	for _, pid := range body.PostingIDs {
		cur := s.postingFolders[pid]
		found := false
		for _, fid := range cur {
			if fid == body.FolderID {
				found = true
				break
			}
		}
		if !found {
			s.postingFolders[pid] = append(cur, body.FolderID)
		}
		s.updatedPostings = append(s.updatedPostings, changePostingEvent{postingID: pid, at: now})
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *ProtocolServer) handlePostingsUnfile(w http.ResponseWriter, r *http.Request) {
	ids := parseQueryIDList(r.URL.Query().Get("posting_ids"))
	var folderID int64
	if raw := r.URL.Query().Get("folder_id"); raw != "" {
		folderID, _ = strconv.ParseInt(raw, 10, 64)
	}
	now := time.Now().UTC()
	s.mu.Lock()
	for _, pid := range ids {
		if folderID == 0 {
			delete(s.postingFolders, pid)
		} else {
			cur := s.postingFolders[pid]
			next := cur[:0]
			for _, fid := range cur {
				if fid != folderID {
					next = append(next, fid)
				}
			}
			s.postingFolders[pid] = next
		}
		s.updatedPostings = append(s.updatedPostings, changePostingEvent{postingID: pid, at: now})
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *ProtocolServer) handlePostingsFolderCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PostingIDs []int64 `json:"posting_ids"`
		Folder     struct {
			Name string `json:"name"`
		} `json:"folder"`
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	name := strings.TrimSpace(body.Folder.Name)
	if name == "" {
		name = strings.TrimSpace(body.Name)
	}
	if name == "" || len(body.PostingIDs) == 0 {
		http.Error(w, `{"error":"Name and posting_ids are required"}`, http.StatusUnprocessableEntity)
		return
	}

	now := time.Now().UTC()
	s.mu.Lock()
	for _, f := range s.folders {
		if strings.EqualFold(f.Name, name) {
			s.mu.Unlock()
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":"Folder name already taken"}`))
			return
		}
	}
	s.nextID++
	fid := s.nextID
	nf := store.FolderRecord{
		ID:        fid,
		Name:      name,
		CreatedAt: now.Format(time.RFC3339),
		UpdatedAt: now.Format(time.RFC3339),
	}
	s.folders = append(s.folders, nf)
	s.folderByID[fid] = nf
	for _, pid := range body.PostingIDs {
		s.postingFolders[pid] = append(s.postingFolders[pid], fid)
		s.updatedPostings = append(s.updatedPostings, changePostingEvent{postingID: pid, at: now})
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
}

func (s *ProtocolServer) handlePostingsBubble(w http.ResponseWriter, r *http.Request, bubbled bool) {
	var ids []int64
	if r.Method == http.MethodPost {
		var body struct {
			PostingIDs []int64 `json:"posting_ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ids = body.PostingIDs
	} else {
		ids = parseQueryIDList(r.URL.Query().Get("posting_ids"))
	}
	now := time.Now().UTC()
	s.mu.Lock()
	for _, pid := range ids {
		if p, ok := s.postingByID[pid]; ok {
			p.BubbledUp = bubbled
			s.updatedPostings = append(s.updatedPostings, changePostingEvent{postingID: pid, at: now})
		}
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *ProtocolServer) handleClearanceUpdate(w http.ResponseWriter, r *http.Request, normPath string) {
	idStr := strings.TrimPrefix(normPath, "/clearances/")
	cid, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Status           string `json:"status"`
		DesignationBoxID int64  `json:"designation_box_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	s.mu.Lock()
	cm, ok := s.clearanceByID[cid]
	if !ok {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	resp := s.serializeClearance(*cm)
	resp["status"] = body.Status
	delete(s.clearanceByID, cid)
	kept := s.clearances[:0]
	for _, item := range s.clearances {
		if item.Record.ID != cid {
			kept = append(kept, item)
		}
	}
	s.clearances = kept
	for i := range s.clearances {
		s.clearanceByID[s.clearances[i].Record.ID] = &s.clearances[i]
	}
	s.mu.Unlock()

	_ = json.NewEncoder(w).Encode(resp)
}

func (s *ProtocolServer) handleContactsList(w http.ResponseWriter, r *http.Request) {
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]map[string]any, 0, 100)
	for _, c := range s.contacts {
		if q == "" || strings.Contains(strings.ToLower(c.Name), q) || strings.Contains(strings.ToLower(c.EmailAddress), q) {
			out = append(out, s.serializeContact(c))
			if len(out) >= 100 {
				break
			}
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (s *ProtocolServer) handleBundleUnseen(w http.ResponseWriter, normPath string) {
	idStr := strings.TrimSuffix(strings.TrimPrefix(normPath, "/postings/"), "/bundles/unseen")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, posting := range s.postings {
		if posting.ID == id && posting.Kind == "bundle" {
			contact := s.contacts[posting.SenderContactID]
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": id, "contact": s.serializeContact(contact),
				"postings": s.contactPostingsLocked(contact.ID, true),
			})
			return
		}
	}
	http.NotFound(w, nil)
}

// The caller holds s.mu while reading and serializing the posting directory.
func (s *ProtocolServer) contactPostingsLocked(contactID int64, unseenOnly bool) []map[string]any {
	postings := make([]map[string]any, 0)
	for _, posting := range s.postings {
		if posting.SenderContactID != contactID || posting.Kind == "bundle" || posting.TopicID <= 0 {
			continue
		}
		if unseenOnly && posting.Seen {
			continue
		}
		postings = append(postings, s.serializePosting(posting))
	}
	return postings
}

func (s *ProtocolServer) handleContactShow(w http.ResponseWriter, normPath string) {
	idStr := strings.TrimPrefix(normPath, "/contacts/")
	cid, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.contacts[cid]
	if !ok {
		http.NotFound(w, nil)
		return
	}
	contact := s.serializeContact(c)
	contact["entries_title"] = fmt.Sprintf("All threads with %s", c.Name)
	contact["postings"] = s.contactPostingsLocked(cid, false)
	_ = json.NewEncoder(w).Encode(contact)
}

func (s *ProtocolServer) handleBoxDesignationCreate(w http.ResponseWriter, _ *http.Request, _ string) {
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})
}

func (s *ProtocolServer) handleAvatar(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/avatars/")
	name = strings.TrimSuffix(name, ".svg")
	color := synthAvatarColors[0]
	initials := "SY"
	var seed int64 = 1

	s.mu.RLock()
	for _, c := range s.contacts {
		if avatarSlug(c.EmailAddress) == name {
			color = c.AvatarBackgroundColor
			initials = c.Initials
			seed = c.ID
			break
		}
	}
	s.mu.RUnlock()

	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write([]byte(RenderAvatarSVG(initials, color, seed)))
}

// --- Minimal RFC 6455 Action Cable WebSocket Server ---

type cableConn struct {
	netConn    net.Conn
	rw         *bufio.ReadWriter
	writeMu    sync.Mutex
	subscribed bool
}

func (c *cableConn) close() error {
	return c.netConn.Close()
}

func (c *cableConn) writeText(payload []byte) error {
	return c.writeFrame(0x1, payload)
}

func (c *cableConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var hdr [10]byte
	hdr[0] = 0x80 | opcode
	n := len(payload)
	hdrLen := 2
	switch {
	case n <= 125:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}
	if _, err := c.rw.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.rw.Write(payload); err != nil {
			return err
		}
	}
	return c.rw.Flush()
}

func (c *cableConn) readFrame() (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.rw, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.rw, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.rw, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 1<<20 {
		return 0, nil, errors.New("frame too large")
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.rw, maskKey[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(c.rw, payload); err != nil {
			return 0, nil, err
		}
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return opcode, payload, nil
}

func (s *ProtocolServer) handleCable(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "websocket required", http.StatusBadRequest)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	netConn, rw, err := hj.Hijack()
	if err != nil {
		return
	}

	h := sha1.Sum([]byte(key + wsGUID)) //nolint:gosec // RFC 6455 Sec-WebSocket-Accept handshake requires SHA-1
	accept := base64.StdEncoding.EncodeToString(h[:])

	var resp strings.Builder
	resp.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	resp.WriteString("Upgrade: websocket\r\n")
	resp.WriteString("Connection: Upgrade\r\n")
	resp.WriteString("Sec-WebSocket-Accept: " + accept + "\r\n")
	if proto := r.Header.Get("Sec-WebSocket-Protocol"); proto != "" {
		resp.WriteString("Sec-WebSocket-Protocol: actioncable-v1-json\r\n")
	}
	resp.WriteString("\r\n")
	if _, err := rw.WriteString(resp.String()); err != nil {
		_ = netConn.Close()
		return
	}
	if err := rw.Flush(); err != nil {
		_ = netConn.Close()
		return
	}

	cc := &cableConn{netConn: netConn, rw: rw}
	s.cableMu.Lock()
	s.cableConns[cc] = struct{}{}
	s.cableMu.Unlock()

	defer func() {
		s.cableMu.Lock()
		delete(s.cableConns, cc)
		s.cableMu.Unlock()
		_ = cc.close()
	}()

	_ = cc.writeText([]byte(`{"type":"welcome"}`))

	for {
		op, payload, err := cc.readFrame()
		if err != nil {
			return
		}
		switch op {
		case 0x8: // close
			_ = cc.writeFrame(0x8, nil)
			return
		case 0x9: // ping
			_ = cc.writeFrame(0xA, payload)
		case 0x1: // text
			var cmd struct {
				Command    string `json:"command"`
				Identifier string `json:"identifier"`
			}
			if json.Unmarshal(payload, &cmd) == nil && cmd.Command == "subscribe" {
				s.cableMu.Lock()
				cc.subscribed = true
				s.cableMu.Unlock()
				ack, _ := json.Marshal(map[string]any{
					"identifier": cmd.Identifier,
					"type":       "confirm_subscription",
				})
				_ = cc.writeText(ack)
			}
		}
	}
}

func encodeSyncCursor(boxID int64, activeAt string, postingID int64) string {
	payload, _ := json.Marshal(map[string]any{
		"b":  boxID,
		"u":  activeAt,
		"id": postingID,
	})
	return base64.RawURLEncoding.EncodeToString(payload)
}

func decodeSyncCursor(raw string, boxID int64) (string, int64) {
	if raw == "" {
		return "", 0
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		decoded, err = base64.URLEncoding.DecodeString(raw)
		if err != nil {
			return "", 0
		}
	}
	var c struct {
		B  int64  `json:"b"`
		U  string `json:"u"`
		ID int64  `json:"id"`
	}
	if json.Unmarshal(decoded, &c) != nil || c.B != boxID {
		return "", 0
	}
	return c.U, c.ID
}

func parseTimeParam(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func parseQueryIDList(raw string) []int64 {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]int64, 0, len(parts))
	for _, p := range parts {
		if id, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}
