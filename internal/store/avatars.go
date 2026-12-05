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

type avatarCandidate struct {
	url       string
	knownPath string
}

// AvatarHash returns the lowercase SHA-256 hex digest of avatarURL.
func AvatarHash(avatarURL string) string {
	sum := sha256.Sum256([]byte(avatarURL))
	return hex.EncodeToString(sum[:])
}

// AvatarExtension maps an image Content-Type to a safe deterministic file extension.
func AvatarExtension(contentType string) string {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.TrimSpace(strings.Split(contentType, ";")[0])
	}
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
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

	candidates, err := s.avatarCandidates(ctx, avatarsDir, opts.Limit)
	if err != nil {
		return AvatarStats{}, err
	}
	stats := AvatarStats{Candidates: len(candidates)}
	if len(candidates) == 0 {
		return stats, nil
	}

	baseOrigin, _ := normalizedOrigin(opts.BaseURL)
	client := buildAvatarHTTPClient(opts.HTTPClient, baseOrigin)

	type urlResult struct {
		url        string
		filename   string
		downloaded bool
		failed     bool
	}
	results := make([]urlResult, len(candidates))

	sem := make(chan struct{}, avatarWorkers)
	var wg sync.WaitGroup
	for i, cand := range candidates {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, c avatarCandidate) {
			defer wg.Done()
			defer func() { <-sem }()

			if c.knownPath != "" && isSafeAvatarFilename(c.knownPath) && Exists(filepath.Join(avatarsDir, c.knownPath)) {
				results[idx] = urlResult{url: c.url, filename: c.knownPath}
				return
			}
			if existing := findCachedAvatarByHash(avatarsDir, c.url); existing != "" {
				results[idx] = urlResult{url: c.url, filename: existing}
				return
			}
			filename, dlErr := downloadAvatar(ctx, client, c.url, avatarsDir, baseOrigin, opts.Authenticate)
			if dlErr != nil {
				results[idx] = urlResult{url: c.url, failed: true}
				return
			}
			results[idx] = urlResult{url: c.url, filename: filename, downloaded: true}
		}(i, cand)
	}
	wg.Wait()

	resolved := make(map[string]string, len(results))
	for _, r := range results {
		if r.url == "" {
			continue
		}
		if r.failed || r.filename == "" {
			stats.Failed++
			continue
		}
		stats.Cached++
		if r.downloaded {
			stats.Downloaded++
		}
		resolved[r.url] = r.filename
	}

	if len(resolved) > 0 {
		fetchedAt := time.Now().UTC().Format(time.RFC3339)
		if err := s.applyCachedAvatars(ctx, resolved, fetchedAt); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

func (s *Store) avatarCandidates(ctx context.Context, avatarsDir string, limit int) ([]avatarCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT url, MAX(path) AS known_path, MIN(CASE WHEN path = '' THEN 0 ELSE 1 END) AS all_have_path
		FROM (
			SELECT avatar_url AS url, avatar_path AS path FROM contacts WHERE avatar_url <> ''
			UNION ALL
			SELECT sender_avatar_url, sender_avatar_path FROM postings WHERE sender_avatar_url <> ''
			UNION ALL
			SELECT sender_avatar_url, sender_avatar_path FROM clearances WHERE sender_avatar_url <> ''
			UNION ALL
			SELECT sender_avatar_url, sender_avatar_path FROM entries WHERE sender_avatar_url <> ''
		)
		GROUP BY url
		ORDER BY all_have_path ASC, url ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("query avatar candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []avatarCandidate
	seen := make(map[string]bool)
	for rows.Next() {
		var rawURL, knownPath string
		var allHavePath int
		if scanErr := rows.Scan(&rawURL, &knownPath, &allHavePath); scanErr != nil {
			return nil, fmt.Errorf("scan avatar candidate: %w", scanErr)
		}
		if !isAllowedAvatarURL(rawURL) {
			continue
		}
		if allHavePath == 1 && isSafeAvatarFilename(knownPath) && Exists(filepath.Join(avatarsDir, knownPath)) {
			continue
		}
		seen[rawURL] = true
		out = append(out, avatarCandidate{url: rawURL, knownPath: knownPath})
		if limit > 0 && len(out) >= limit {
			return out, nil
		}
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("iterate avatar candidates: %w", iterErr)
	}

	userURL, err := s.GetMeta(ctx, "user_avatar_url")
	if err != nil {
		return nil, err
	}
	userPath, err := s.GetMeta(ctx, "user_avatar_path")
	if err != nil {
		return nil, err
	}
	if isAllowedAvatarURL(userURL) && !seen[userURL] && (userPath == "" || !isSafeAvatarFilename(userPath) || !Exists(filepath.Join(avatarsDir, userPath))) {
		if limit == 0 || len(out) < limit {
			out = append(out, avatarCandidate{url: userURL, knownPath: userPath})
		}
	}
	return out, nil
}

func (s *Store) applyCachedAvatars(ctx context.Context, resolved map[string]string, fetchedAt string) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		cStmt, err := tx.PrepareContext(ctx, `UPDATE contacts SET avatar_path = ?, avatar_fetched_at = ? WHERE avatar_url = ?`)
		if err != nil {
			return err
		}
		defer func() { _ = cStmt.Close() }()

		senderQueries := []string{
			`UPDATE postings SET sender_avatar_path = ? WHERE sender_avatar_url = ?`,
			`UPDATE entries SET sender_avatar_path = ? WHERE sender_avatar_url = ?`,
			`UPDATE clearances SET sender_avatar_path = ? WHERE sender_avatar_url = ?`,
			`INSERT OR REPLACE INTO meta(key, value) SELECT 'user_avatar_path', ? WHERE EXISTS (SELECT 1 FROM meta WHERE key = 'user_avatar_url' AND value = ?)`,
		}
		stmts := make([]*sql.Stmt, len(senderQueries))
		for i, q := range senderQueries {
			st, prepErr := tx.PrepareContext(ctx, q)
			if prepErr != nil {
				return prepErr
			}
			stmts[i] = st
			defer func() { _ = st.Close() }()
		}

		for avatarURL, filename := range resolved {
			if _, execErr := cStmt.ExecContext(ctx, filename, fetchedAt, avatarURL); execErr != nil {
				return execErr
			}
			for _, st := range stmts {
				if _, execErr := st.ExecContext(ctx, filename, avatarURL); execErr != nil {
					return execErr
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
