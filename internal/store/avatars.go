package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	avatarWorkers  = 4
	avatarTimeout  = 10 * time.Second
	maxAvatarBytes = 2 << 20 // 2 MiB
	maxRedirects   = 10
	fallbackImgExt = ".img"
)

// AvatarSyncOptions configures downloading and caching contact avatars.
type AvatarSyncOptions struct {
	BaseURL      string
	AvatarsDir   string
	HTTPClient   *http.Client
	Authenticate func(ctx context.Context, req *http.Request) error
	Limit        int
}

// AvatarStats reports the outcome of a SyncAvatars pass.
type AvatarStats struct {
	Candidates int
	Cached     int
	Downloaded int
	Failed     int
}

type avatarTarget struct {
	contactID int64
	avatarURL string
	knownPath string
}

// AvatarHash returns the lowercase SHA-256 hex digest of avatarURL.
func AvatarHash(avatarURL string) string {
	sum := sha256.Sum256([]byte(avatarURL))
	return hex.EncodeToString(sum[:])
}

// AvatarExtension maps an image Content-Type (and optional URL fallback) to a
// safe deterministic file extension.
func AvatarExtension(contentType string) string {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.TrimSpace(strings.Split(contentType, ";")[0])
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	switch mediaType {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "image/svg+xml":
		return ".svg"
	default:
		return fallbackImgExt
	}
}

// AvatarFilename returns the deterministic cached filename for avatarURL and Content-Type.
func AvatarFilename(avatarURL, contentType string) string {
	return AvatarHash(avatarURL) + AvatarExtension(contentType)
}

// SyncAvatars downloads missing contact avatars (and current-user avatar if set in meta),
// saves them atomically with 0600 permissions under AvatarsDir, and propagates
// cached filenames to contacts, postings, entries, clearances, and meta.
// Individual download errors never fail the batch.
func (s *Store) SyncAvatars(ctx context.Context, opts AvatarSyncOptions) (AvatarStats, error) {
	if s.readOnly {
		return AvatarStats{}, errors.New("store is opened read-only")
	}
	avatarsDir := opts.AvatarsDir
	if avatarsDir == "" {
		avatarsDir = s.avatarsDir
	}
	if avatarsDir == "" {
		return AvatarStats{}, errors.New("avatars directory is not configured")
	}
	if err := os.MkdirAll(avatarsDir, 0o700); err != nil {
		return AvatarStats{}, fmt.Errorf("create avatars dir %s: %w", avatarsDir, err)
	}
	if err := os.Chmod(avatarsDir, 0o700); err != nil {
		return AvatarStats{}, fmt.Errorf("secure avatars dir %s: %w", avatarsDir, err)
	}

	targets, err := s.avatarTargets(ctx, avatarsDir, opts.Limit)
	if err != nil {
		return AvatarStats{}, err
	}

	userAvatarURL, err := s.GetMeta(ctx, "user_avatar_url")
	if err != nil {
		return AvatarStats{}, err
	}
	userAvatarPath, err := s.GetMeta(ctx, "user_avatar_path")
	if err != nil {
		return AvatarStats{}, err
	}

	// Include user avatar URL if valid and not yet cached on disk.
	needUserAvatar := isAllowedAvatarURL(userAvatarURL) &&
		(userAvatarPath == "" || !Exists(filepath.Join(avatarsDir, userAvatarPath)))
	if needUserAvatar {
		alreadyQueued := false
		for _, t := range targets {
			if t.avatarURL == userAvatarURL {
				alreadyQueued = true
				break
			}
		}
		if !alreadyQueued {
			targets = append(targets, avatarTarget{avatarURL: userAvatarURL, knownPath: userAvatarPath})
		}
	}

	var stats AvatarStats
	if len(targets) == 0 {
		return stats, nil
	}

	// Deduplicate downloads by avatar_url while remembering all contact IDs needing update.
	byURL := make(map[string][]avatarTarget)
	var uniqueURLs []string
	for _, t := range targets {
		if !isAllowedAvatarURL(t.avatarURL) {
			continue
		}
		if _, exists := byURL[t.avatarURL]; !exists {
			uniqueURLs = append(uniqueURLs, t.avatarURL)
		}
		byURL[t.avatarURL] = append(byURL[t.avatarURL], t)
	}
	stats.Candidates = len(uniqueURLs)
	if len(uniqueURLs) == 0 {
		return stats, nil
	}

	baseOrigin, _ := normalizedOrigin(opts.BaseURL)
	client := buildAvatarHTTPClient(opts.HTTPClient, baseOrigin)

	type urlResult struct {
		avatarURL  string
		filename   string
		downloaded bool
		failed     bool
	}

	results := make([]urlResult, len(uniqueURLs))
	var mu sync.Mutex
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(avatarWorkers)

	for i, rawURL := range uniqueURLs {
		idx := i
		targetURL := rawURL
		g.Go(func() error {
			// Check if an existing file already exists on disk for any contact or matching hash.
			for _, t := range byURL[targetURL] {
				if t.knownPath != "" && isSafeAvatarFilename(t.knownPath) && Exists(filepath.Join(avatarsDir, t.knownPath)) {
					mu.Lock()
					results[idx] = urlResult{avatarURL: targetURL, filename: t.knownPath}
					mu.Unlock()
					return nil
				}
			}
			if existing := findCachedAvatarByHash(avatarsDir, targetURL); existing != "" {
				mu.Lock()
				results[idx] = urlResult{avatarURL: targetURL, filename: existing}
				mu.Unlock()
				return nil
			}

			filename, err := downloadAvatar(gCtx, client, targetURL, avatarsDir, baseOrigin, opts.Authenticate)
			mu.Lock()
			if err != nil {
				results[idx] = urlResult{avatarURL: targetURL, failed: true}
			} else {
				results[idx] = urlResult{avatarURL: targetURL, filename: filename, downloaded: true}
			}
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return stats, err
	}

	fetchedAt := time.Now().UTC().Format(time.RFC3339)
	resolved := make(map[string]string)
	for _, r := range results {
		if r.failed || r.filename == "" {
			stats.Failed++
			continue
		}
		stats.Cached++
		if r.downloaded {
			stats.Downloaded++
		}
		resolved[r.avatarURL] = r.filename
	}

	if len(resolved) > 0 {
		if err := s.applyCachedAvatars(ctx, resolved, userAvatarURL, fetchedAt); err != nil {
			return stats, err
		}
	}

	return stats, nil
}

func (s *Store) avatarTargets(ctx context.Context, avatarsDir string, limit int) ([]avatarTarget, error) {
	// Fetch contacts with avatar_url whose avatar_path is empty, plus any postings/entries/clearances
	// that carry an avatar_url with empty sender_avatar_path.
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, avatar_url, avatar_path
		FROM contacts
		WHERE avatar_url <> ''
		ORDER BY updated_at DESC, id DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("query avatar candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []avatarTarget
	seenURL := make(map[string]bool)
	for rows.Next() {
		var t avatarTarget
		if err := rows.Scan(&t.contactID, &t.avatarURL, &t.knownPath); err != nil {
			return nil, fmt.Errorf("scan avatar candidate: %w", err)
		}
		if t.knownPath != "" && Exists(filepath.Join(avatarsDir, t.knownPath)) {
			continue
		}
		seenURL[t.avatarURL] = true
		out = append(out, t)
		if limit > 0 && len(out) >= limit {
			return out, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate avatar candidates: %w", err)
	}
	_ = rows.Close()

	// Also pick up avatar URLs appearing directly on postings/clearances/entries without a contact row.
	extraQueries := []string{
		`SELECT sender_contact_id, sender_avatar_url, sender_avatar_path FROM postings WHERE sender_avatar_url <> '' AND sender_avatar_path = ''`,
		`SELECT sender_contact_id, sender_avatar_url, sender_avatar_path FROM clearances WHERE sender_avatar_url <> '' AND sender_avatar_path = ''`,
		`SELECT sender_contact_id, sender_avatar_url, sender_avatar_path FROM entries WHERE sender_avatar_url <> '' AND sender_avatar_path = ''`,
	}
	for _, q := range extraQueries {
		erows, err := s.db.QueryContext(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("query extra avatar candidates: %w", err)
		}
		for erows.Next() {
			var t avatarTarget
			if scanErr := erows.Scan(&t.contactID, &t.avatarURL, &t.knownPath); scanErr != nil {
				_ = erows.Close()
				return nil, scanErr
			}
			if seenURL[t.avatarURL] {
				continue
			}
			seenURL[t.avatarURL] = true
			out = append(out, t)
			if limit > 0 && len(out) >= limit {
				_ = erows.Close()
				return out, nil
			}
		}
		if iterErr := erows.Err(); iterErr != nil {
			_ = erows.Close()
			return nil, iterErr
		}
		_ = erows.Close()
	}

	return out, nil
}

func (s *Store) applyCachedAvatars(ctx context.Context, resolved map[string]string, userAvatarURL, fetchedAt string) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		cStmt, err := tx.PrepareContext(ctx, `UPDATE contacts SET avatar_path = ?, avatar_fetched_at = ? WHERE avatar_url = ?`)
		if err != nil {
			return err
		}
		defer func() { _ = cStmt.Close() }()

		pStmt, err := tx.PrepareContext(ctx, `UPDATE postings SET sender_avatar_path = ? WHERE sender_avatar_url = ?`)
		if err != nil {
			return err
		}
		defer func() { _ = pStmt.Close() }()

		eStmt, err := tx.PrepareContext(ctx, `UPDATE entries SET sender_avatar_path = ? WHERE sender_avatar_url = ?`)
		if err != nil {
			return err
		}
		defer func() { _ = eStmt.Close() }()

		clStmt, err := tx.PrepareContext(ctx, `UPDATE clearances SET sender_avatar_path = ? WHERE sender_avatar_url = ?`)
		if err != nil {
			return err
		}
		defer func() { _ = clStmt.Close() }()

		for avatarURL, filename := range resolved {
			if _, err := cStmt.ExecContext(ctx, filename, fetchedAt, avatarURL); err != nil {
				return err
			}
			if _, err := pStmt.ExecContext(ctx, filename, avatarURL); err != nil {
				return err
			}
			if _, err := eStmt.ExecContext(ctx, filename, avatarURL); err != nil {
				return err
			}
			if _, err := clStmt.ExecContext(ctx, filename, avatarURL); err != nil {
				return err
			}
			if userAvatarURL != "" && avatarURL == userAvatarURL {
				if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('user_avatar_path', ?)`, filename); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func buildAvatarHTTPClient(base *http.Client, baseOrigin string) *http.Client {
	var transport http.RoundTripper
	if base != nil {
		transport = base.Transport
	}
	return &http.Client{
		Transport: transport,
		Timeout:   avatarTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("stopped after too many redirects")
			}
			if !isAllowedAvatarURL(req.URL.String()) {
				return errors.New("disallowed redirect URL scheme")
			}
			reqOrigin, err := normalizedOrigin(req.URL.String())
			if err != nil || baseOrigin == "" || reqOrigin != baseOrigin {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
			}
			return nil
		},
	}
}

func downloadAvatar(
	ctx context.Context,
	client *http.Client,
	avatarURL, avatarsDir, baseOrigin string,
	authenticate func(ctx context.Context, req *http.Request) error,
) (string, error) {
	if !isAllowedAvatarURL(avatarURL) {
		return "", errors.New("disallowed avatar URL")
	}

	reqCtx, cancel := context.WithTimeout(ctx, avatarTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, avatarURL, nil)
	if err != nil {
		return "", err
	}

	reqOrigin, err := normalizedOrigin(avatarURL)
	if err == nil && baseOrigin != "" && reqOrigin == baseOrigin && authenticate != nil {
		if authErr := authenticate(reqCtx, req); authErr != nil {
			return "", authErr
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if !strings.HasPrefix(ct, "image/") {
		return "", fmt.Errorf("unexpected content-type %q", ct)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAvatarBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) == 0 || len(data) > maxAvatarBytes {
		return "", fmt.Errorf("invalid avatar size %d", len(data))
	}

	filename := AvatarFilename(avatarURL, ct)
	dstPath := filepath.Join(avatarsDir, filename)

	tmp, err := os.CreateTemp(avatarsDir, ".avatar-*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return "", err
	}
	cleanup = false
	return filename, nil
}

func isAllowedAvatarURL(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return true
	}
	if scheme == "http" {
		host := strings.ToLower(u.Hostname())
		return host == "127.0.0.1" || host == "localhost" || host == "::1"
	}
	return false
}

func normalizedOrigin(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("empty URL")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid URL %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	joined := host
	if port != "" {
		joined = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		joined = "[" + host + "]"
	}
	return scheme + "://" + joined, nil
}

func isSafeAvatarFilename(name string) bool {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return false
	}
	return filepath.Base(name) == name
}

func findCachedAvatarByHash(avatarsDir, avatarURL string) string {
	prefix := AvatarHash(avatarURL)
	matches, err := filepath.Glob(filepath.Join(avatarsDir, prefix+".*"))
	if err != nil || len(matches) == 0 {
		return ""
	}
	for _, m := range matches {
		if Exists(m) {
			return filepath.Base(m)
		}
	}
	return ""
}
