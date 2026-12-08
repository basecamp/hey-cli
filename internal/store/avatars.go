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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/basecamp/hey-cli/internal/config"
)

const (
	avatarWorkers  = 8
	avatarTimeout  = 10 * time.Second
	maxAvatarBytes = 2 << 20
	maxRedirects   = 10
)

var avatarExts = map[string]string{
	"image/png":     ".png",
	"image/jpeg":    ".jpg",
	"image/jpg":     ".jpg",
	"image/webp":    ".webp",
	"image/gif":     ".gif",
	"image/svg+xml": ".svg",
}

type AvatarSyncOptions struct {
	BaseURL      string
	HTTPClient   *http.Client
	Authenticate func(ctx context.Context, req *http.Request) error
}

type AvatarStats struct {
	Downloaded int
	Failed     int
}

type avatarCandidate struct{ url, knownPath string }

func AvatarFilename(avatarURL, contentType string) string {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.TrimSpace(strings.Split(contentType, ";")[0])
	}
	ext := avatarExts[strings.ToLower(strings.TrimSpace(mediaType))]
	if ext == "" {
		ext = ".img"
	}
	sum := sha256.Sum256([]byte(avatarURL))
	return hex.EncodeToString(sum[:]) + ext
}

func (s *Store) SyncAvatars(ctx context.Context, opts AvatarSyncOptions) (AvatarStats, error) {
	return s.syncAvatarsWithLimit(ctx, opts, 0)
}

// SyncPriorityAvatars downloads the user's avatar plus up to limit hot Imbox
// avatars (ordered newest-first) so a first sync shows faces without waiting for
// thousands of historical avatars.
func (s *Store) SyncPriorityAvatars(ctx context.Context, opts AvatarSyncOptions, limit int) (AvatarStats, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.syncAvatarsWithLimit(ctx, opts, limit)
}

func (s *Store) syncAvatarsWithLimit(ctx context.Context, opts AvatarSyncOptions, priorityLimit int) (AvatarStats, error) {
	if s.avatarsDir == "" {
		return AvatarStats{}, errors.New("avatars directory is not configured")
	}
	if err := os.MkdirAll(s.avatarsDir, 0o700); err != nil {
		return AvatarStats{}, err
	}
	cache := scanAvatarCache(s.avatarsDir)
	candidates, err := s.avatarCandidates(ctx, cache, priorityLimit)
	if err != nil || len(candidates) == 0 {
		return AvatarStats{}, err
	}

	baseOrigin, _ := config.Origin(opts.BaseURL)
	var transport http.RoundTripper
	if opts.HTTPClient != nil {
		transport = opts.HTTPClient.Transport
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   avatarTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects || !isAllowedAvatarURL(req.URL.String()) {
				return errors.New("disallowed redirect")
			}
			if reqOrigin, oErr := config.Origin(req.URL.String()); oErr != nil || baseOrigin == "" || reqOrigin != baseOrigin {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
			}
			return nil
		},
	}

	type urlResult struct {
		url, filename string
		downloaded    bool
		failed        bool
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
			if existing := cache.lookup(c.url, c.knownPath); existing != "" {
				results[idx] = urlResult{url: c.url, filename: existing}
				return
			}
			if filename, dlErr := downloadAvatar(ctx, client, c.url, s.avatarsDir, baseOrigin, opts.Authenticate); dlErr != nil {
				results[idx] = urlResult{url: c.url, failed: true}
			} else {
				results[idx] = urlResult{url: c.url, filename: filename, downloaded: true}
			}
		}(i, cand)
	}
	wg.Wait()

	var stats AvatarStats
	resolved := make(map[string]string, len(results))
	for _, r := range results {
		if r.url == "" {
			continue
		}
		if r.failed || r.filename == "" {
			stats.Failed++
			continue
		}
		if r.downloaded {
			stats.Downloaded++
		}
		resolved[r.url] = r.filename
	}
	if len(resolved) > 0 {
		if err := s.applyCachedAvatars(ctx, resolved); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

func (s *Store) avatarCandidates(ctx context.Context, cache *avatarCache, priorityLimit int) ([]avatarCandidate, error) {
	var out []avatarCandidate
	seen := make(map[string]bool)

	if userURL, _ := s.GetMeta(ctx, "user_avatar_url"); isAllowedAvatarURL(userURL) {
		if userPath, _ := s.GetMeta(ctx, "user_avatar_path"); !cache.hasFile(userPath) {
			seen[userURL] = true
			out = append(out, avatarCandidate{url: userURL, knownPath: userPath})
		}
	}

	var query string
	var args []any
	if priorityLimit > 0 {
		query = `
			SELECT url, MAX(path), MIN(CASE WHEN path = '' THEN 0 ELSE 1 END) FROM (
				SELECT sender_avatar_url AS url, sender_avatar_path AS path, active_at AS sort_at
				FROM postings
				WHERE sender_avatar_url <> '' AND box_kind = 'imbox'
				UNION ALL
				SELECT sender_avatar_url, sender_avatar_path, created_at AS sort_at
				FROM clearances
				WHERE sender_avatar_url <> ''
			) GROUP BY url ORDER BY 3 ASC, MAX(sort_at) DESC, url ASC LIMIT ?
		`
		args = []any{priorityLimit}
	} else {
		query = `
			SELECT url, MAX(path), MIN(CASE WHEN path = '' THEN 0 ELSE 1 END) FROM (
				SELECT sender_avatar_url AS url, sender_avatar_path AS path FROM postings WHERE sender_avatar_url <> ''
				UNION ALL
				SELECT sender_avatar_url, sender_avatar_path FROM clearances WHERE sender_avatar_url <> ''
				UNION ALL
				SELECT sender_avatar_url, sender_avatar_path FROM entries WHERE sender_avatar_url <> ''
			) GROUP BY url ORDER BY 3 ASC, url ASC
		`
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var rawURL, knownPath string
		var allHave int
		if scanErr := rows.Scan(&rawURL, &knownPath, &allHave); scanErr != nil {
			return nil, scanErr
		}
		if seen[rawURL] || !isAllowedAvatarURL(rawURL) || (allHave == 1 && cache.hasFile(knownPath)) {
			continue
		}
		seen[rawURL] = true
		out = append(out, avatarCandidate{url: rawURL, knownPath: knownPath})
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, iterErr
	}
	return out, nil
}

func (s *Store) applyCachedAvatars(ctx context.Context, resolved map[string]string) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		tableQueries := []string{
			`UPDATE postings SET sender_avatar_path = ? WHERE sender_avatar_url = ? AND sender_avatar_path <> ?`,
			`UPDATE entries SET sender_avatar_path = ? WHERE sender_avatar_url = ? AND sender_avatar_path <> ?`,
			`UPDATE clearances SET sender_avatar_path = ? WHERE sender_avatar_url = ? AND sender_avatar_path <> ?`,
		}
		tableStmts := make([]*sql.Stmt, len(tableQueries))
		for i, q := range tableQueries {
			st, err := tx.PrepareContext(ctx, q)
			if err != nil {
				return err
			}
			tableStmts[i] = st
			defer func() { _ = st.Close() }()
		}
		metaStmt, err := tx.PrepareContext(ctx, `
			INSERT OR REPLACE INTO meta(key, value)
			SELECT 'user_avatar_path', ?
			WHERE EXISTS (SELECT 1 FROM meta WHERE key = 'user_avatar_url' AND value = ?)
			  AND NOT EXISTS (SELECT 1 FROM meta WHERE key = 'user_avatar_path' AND value = ?)
		`)
		if err != nil {
			return err
		}
		defer func() { _ = metaStmt.Close() }()

		for avatarURL, filename := range resolved {
			for _, st := range tableStmts {
				if _, err := st.ExecContext(ctx, filename, avatarURL, filename); err != nil {
					return err
				}
			}
			if _, err := metaStmt.ExecContext(ctx, filename, avatarURL, filename); err != nil {
				return err
			}
		}
		return nil
	})
}

type avatarCache struct {
	files  map[string]struct{}
	byHash map[string]string
}

func scanAvatarCache(avatarsDir string) *avatarCache {
	c := &avatarCache{
		files:  make(map[string]struct{}),
		byHash: make(map[string]string),
	}
	entries, err := os.ReadDir(avatarsDir)
	if err != nil {
		return c
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !isSafeAvatarName(name) {
			continue
		}
		c.files[name] = struct{}{}
		if stem, _, ok := strings.Cut(name, "."); ok && len(stem) == 64 {
			if _, exists := c.byHash[stem]; !exists {
				c.byHash[stem] = name
			}
		}
	}
	return c
}

func isSafeAvatarName(name string) bool {
	return name != "" && !strings.ContainsAny(name, `/\`) && name != "." && name != ".." &&
		!strings.HasPrefix(name, ".") && filepath.Base(name) == name
}

func (c *avatarCache) hasFile(name string) bool {
	if !isSafeAvatarName(name) {
		return false
	}
	_, ok := c.files[name]
	return ok
}

func (c *avatarCache) lookup(avatarURL, knownPath string) string {
	if c.hasFile(knownPath) {
		return knownPath
	}
	sum := sha256.Sum256([]byte(avatarURL))
	return c.byHash[hex.EncodeToString(sum[:])]
}

func downloadAvatar(ctx context.Context, client *http.Client, avatarURL, avatarsDir, baseOrigin string, authenticate func(context.Context, *http.Request) error) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, avatarTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, avatarURL, nil)
	if err != nil {
		return "", err
	}
	if reqOrigin, oErr := config.Origin(avatarURL); oErr == nil && baseOrigin != "" && reqOrigin == baseOrigin && authenticate != nil {
		if authErr := authenticate(reqCtx, req); authErr != nil {
			return "", authErr
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !strings.HasPrefix(ct, "image/") {
		return "", fmt.Errorf("unexpected avatar response status=%d content-type=%q", resp.StatusCode, ct)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAvatarBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxAvatarBytes {
		return "", fmt.Errorf("invalid avatar body size=%d err=%w", len(data), err)
	}

	filename := AvatarFilename(avatarURL, ct)
	tmp, err := os.CreateTemp(avatarsDir, ".avatar-*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if err := writeAvatarTemp(tmp, data); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, filepath.Join(avatarsDir, filename)); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return filename, nil
}

func writeAvatarTemp(tmp *os.File, data []byte) error {
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	return tmp.Close()
}

func isAllowedAvatarURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return true
	case "http":
		h := strings.ToLower(u.Hostname())
		return h == "127.0.0.1" || h == "localhost" || h == "::1"
	default:
		return false
	}
}
