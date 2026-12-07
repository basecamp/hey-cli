package synthetic

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"

	// Register pure-Go SQLite driver for read-only DB verification.
	_ "modernc.org/sqlite"

	"github.com/basecamp/hey-cli/internal/store"
)

// VerifyReport summarizes structural, distributional, and privacy checks on a synthetic DB.
type VerifyReport struct {
	DBPath            string             `json:"db_path"`
	SchemaVersion     int                `json:"schema_version"`
	PostingCount      int                `json:"posting_count"`
	EntryCount        int                `json:"entry_count"`
	BundleCount       int                `json:"bundle_count"`
	ContactCount      int                `json:"contact_count"`
	ClearanceCount    int                `json:"clearance_count"`
	FolderCount       int                `json:"folder_count"`
	LabeledPostings   int                `json:"labeled_postings"`
	FTSRowCount       int                `json:"fts_row_count"`
	FTSSampleHits     int                `json:"fts_sample_hits"`
	BoxPercentages    map[string]float64 `json:"box_percentages"`
	ThreadBucketPct   map[string]float64 `json:"thread_bucket_pct"`
	EntryKindPct      map[string]float64 `json:"entry_kind_pct"`
	NonAllowedEmails  int                `json:"non_allowed_emails"`
	RealDBOverlapHits int                `json:"real_db_overlap_hits"`
	RealDBChecked     bool               `json:"real_db_checked"`
	Passed            bool               `json:"passed"`
	Failures          []string           `json:"failures,omitempty"`
}

// PrivacyReport summarizes zero-PII verification across a Dataset and source files.
type PrivacyReport struct {
	NonAllowedEmails  int      `json:"non_allowed_emails"`
	RealDBChecked     bool     `json:"real_db_checked"`
	DatasetOverlaps   int      `json:"dataset_overlaps"`
	RepoFileOverlaps  int      `json:"repo_file_overlaps"`
	CheckedFilesCount int      `json:"checked_files_count"`
	Passed            bool     `json:"passed"`
	Failures          []string `json:"failures,omitempty"`
}

// IsAllowedSyntheticEmail reports whether email uses one of the RFC 2606 synthetic domains.
func IsAllowedSyntheticEmail(email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return false
	}
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at == len(email)-1 {
		return false
	}
	domain := email[at+1:]
	for _, allowed := range AllowedDomains {
		if domain == allowed || strings.HasSuffix(domain, "."+allowed) {
			return true
		}
	}
	return false
}

// VerifyDB inspects a SQLite mail DB read-only and verifies schema v6, shape targets,
// FTS5 search, RFC 2606 domains, and optional zero-overlap against ~/.local/share/hey/mail.db.
func VerifyDB(ctx context.Context, dbPath string, checkRealDB bool) (*VerifyReport, error) {
	uri, err := store.SQLiteURI(dbPath, "mode=ro")
	if err != nil {
		return nil, fmt.Errorf("resolve db: %w", err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, fmt.Errorf("open db read-only: %w", err)
	}
	defer func() { _ = db.Close() }()

	rep := &VerifyReport{
		DBPath:          dbPath,
		BoxPercentages:  make(map[string]float64),
		ThreadBucketPct: make(map[string]float64),
		EntryKindPct:    make(map[string]float64),
	}

	if scanErr := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&rep.SchemaVersion); scanErr != nil {
		return nil, scanErr
	}
	if rep.SchemaVersion != 6 {
		rep.Failures = append(rep.Failures, fmt.Sprintf("schema user_version=%d, want 6", rep.SchemaVersion))
	}

	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM postings`).Scan(&rep.PostingCount)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM entries`).Scan(&rep.EntryCount)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM postings WHERE kind = 'bundle'`).Scan(&rep.BundleCount)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts`).Scan(&rep.ContactCount)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clearances`).Scan(&rep.ClearanceCount)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM folders`).Scan(&rep.FolderCount)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT posting_id) FROM posting_folders`).Scan(&rep.LabeledPostings)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mail_fts`).Scan(&rep.FTSRowCount)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mail_fts WHERE mail_fts MATCH 'schedule'`).Scan(&rep.FTSSampleHits)

	if rep.PostingCount == 0 {
		rep.Failures = append(rep.Failures, "postings table is empty")
		rep.Passed = false
		return rep, nil
	}

	// Box percentages.
	boxRows, err := db.QueryContext(ctx, `SELECT box_kind, COUNT(*) FROM postings GROUP BY box_kind`)
	if err != nil {
		return nil, err
	}
	boxCounts := make(map[string]int)
	for boxRows.Next() {
		var kind string
		var cnt int
		if sErr := boxRows.Scan(&kind, &cnt); sErr != nil {
			_ = boxRows.Close()
			return nil, sErr
		}
		boxCounts[kind] = cnt
		rep.BoxPercentages[kind] = 100.0 * float64(cnt) / float64(rep.PostingCount)
	}
	_ = boxRows.Close()

	wantBoxPct := map[string]float64{
		"imbox":     86.87,
		"trailbox":  9.86,
		"laterbox":  1.84,
		"asidebox":  1.08,
		"feedbox":   0.32,
		"bubblebox": 0.03,
	}
	for k, want := range wantBoxPct {
		got := rep.BoxPercentages[k]
		if math.Abs(got-want) > 0.5 {
			rep.Failures = append(rep.Failures, fmt.Sprintf("box %s pct=%.2f%%, want %.2f%% (±0.5%%)", k, got, want))
		}
	}

	// Thread-size buckets over topic postings.
	tRows, err := db.QueryContext(ctx, `
		SELECT CASE
			WHEN cnt = 1 THEN '1'
			WHEN cnt = 2 THEN '2'
			WHEN cnt BETWEEN 3 AND 5 THEN '3-5'
			WHEN cnt BETWEEN 6 AND 10 THEN '6-10'
			ELSE '11+'
		END AS bucket, COUNT(*)
		FROM (
			SELECT p.topic_id, COUNT(e.id) AS cnt
			FROM postings p
			JOIN entries e ON e.topic_id = p.topic_id
			WHERE p.topic_id > 0 AND p.kind <> 'bundle'
			GROUP BY p.topic_id
		)
		GROUP BY bucket
	`)
	if err != nil {
		return nil, err
	}
	bucketCounts := make(map[string]int)
	totalTopics := 0
	for tRows.Next() {
		var b string
		var cnt int
		if sErr := tRows.Scan(&b, &cnt); sErr != nil {
			_ = tRows.Close()
			return nil, sErr
		}
		bucketCounts[b] = cnt
		totalTopics += cnt
	}
	_ = tRows.Close()
	if totalTopics > 0 {
		for _, b := range []string{"1", "2", "3-5", "6-10", "11+"} {
			rep.ThreadBucketPct[b] = 100.0 * float64(bucketCounts[b]) / float64(totalTopics)
		}
	}
	wantBuckets := map[string]float64{
		"1":    64.26,
		"2":    12.40,
		"3-5":  14.29,
		"6-10": 5.80,
		"11+":  3.25,
	}
	for b, want := range wantBuckets {
		got := rep.ThreadBucketPct[b]
		if math.Abs(got-want) > 1.0 {
			rep.Failures = append(rep.Failures, fmt.Sprintf("thread bucket %s pct=%.2f%%, want %.2f%% (±1%%)", b, got, want))
		}
	}

	// Entry kinds.
	eRows, err := db.QueryContext(ctx, `SELECT kind, COUNT(*) FROM entries GROUP BY kind`)
	if err != nil {
		return nil, err
	}
	for eRows.Next() {
		var kind string
		var cnt int
		if sErr := eRows.Scan(&kind, &cnt); sErr != nil {
			_ = eRows.Close()
			return nil, sErr
		}
		if rep.EntryCount > 0 {
			rep.EntryKindPct[kind] = 100.0 * float64(cnt) / float64(rep.EntryCount)
		}
	}
	_ = eRows.Close()

	// Email domain verification across all tables.
	emailQueries := []string{
		`SELECT DISTINCT sender_email FROM postings WHERE sender_email <> ''`,
		`SELECT DISTINCT sender_email FROM entries WHERE sender_email <> ''`,
		`SELECT DISTINCT sender_email FROM clearances WHERE sender_email <> ''`,
		`SELECT DISTINCT email_address FROM contacts WHERE email_address <> ''`,
	}
	for _, q := range emailQueries {
		rows, qErr := db.QueryContext(ctx, q)
		if qErr != nil {
			return nil, qErr
		}
		for rows.Next() {
			var em string
			if sErr := rows.Scan(&em); sErr != nil {
				_ = rows.Close()
				return nil, sErr
			}
			if !IsAllowedSyntheticEmail(em) {
				rep.NonAllowedEmails++
			}
		}
		_ = rows.Close()
	}
	if rep.NonAllowedEmails > 0 {
		rep.Failures = append(rep.Failures, fmt.Sprintf("found %d emails outside RFC 2606 synthetic domains", rep.NonAllowedEmails))
	}

	if rep.FTSRowCount == 0 || rep.FTSSampleHits == 0 {
		rep.Failures = append(rep.Failures, fmt.Sprintf("mail_fts not populated (rows=%d, sample_hits=%d)", rep.FTSRowCount, rep.FTSSampleHits))
	}

	if checkRealDB {
		realPath := DefaultRealMailDBPath()
		if info, statErr := os.Stat(realPath); statErr == nil && !info.IsDir() {
			rep.RealDBChecked = true
			salt := randomSalt()
			hashes, hErr := loadRealDBSaltedHashes(ctx, realPath, salt)
			if hErr != nil {
				return nil, fmt.Errorf("read-only real db privacy check: %w", hErr)
			}
			overlaps, oErr := checkDBAgainstHashes(ctx, db, salt, hashes)
			if oErr != nil {
				return nil, oErr
			}
			rep.RealDBOverlapHits = overlaps
			if overlaps > 0 {
				rep.Failures = append(rep.Failures, fmt.Sprintf("privacy guard detected %d salted-hash overlaps with real mail.db", overlaps))
			}
		}
	}

	rep.Passed = len(rep.Failures) == 0
	return rep, nil
}

// VerifyDatasetZeroPII validates that ds contains only RFC 2606 email domains and,
// if realDBPath exists, shares zero salted SHA-256 hashes with real mail.db across
// both ds and any Go files under scanDirs.
func VerifyDatasetZeroPII(ctx context.Context, ds *Dataset, realDBPath string, scanDirs []string) (*PrivacyReport, error) {
	rep := &PrivacyReport{}

	checkEmail := func(em string) {
		if !IsAllowedSyntheticEmail(em) {
			rep.NonAllowedEmails++
		}
	}
	checkEmail(ds.User.EmailAddress)
	for _, c := range ds.Contacts {
		checkEmail(c.EmailAddress)
	}
	for _, p := range ds.Postings {
		checkEmail(p.SenderEmail)
	}
	for _, em := range ds.Entries {
		checkEmail(em.Record.SenderEmail)
	}
	for _, cm := range ds.Clearances {
		checkEmail(cm.Record.SenderEmail)
		checkEmail(cm.Petitioner.EmailAddress)
	}
	if rep.NonAllowedEmails > 0 {
		rep.Failures = append(rep.Failures, fmt.Sprintf("found %d non-RFC-2606 emails in dataset", rep.NonAllowedEmails))
	}

	if realDBPath == "" {
		realDBPath = DefaultRealMailDBPath()
	}
	if info, err := os.Stat(realDBPath); err == nil && !info.IsDir() {
		rep.RealDBChecked = true
		salt := randomSalt()
		hashes, err := loadRealDBSaltedHashes(ctx, realDBPath, salt)
		if err != nil {
			return nil, fmt.Errorf("load real db salted hashes: %w", err)
		}

		checkVal := func(kind, val string) {
			norm := normalizeHashInput(val)
			if norm == "" {
				return
			}
			h := saltedHash(salt, kind, norm)
			if hashes.contains(kind, h) {
				rep.DatasetOverlaps++
			}
		}

		checkVal("email", ds.User.EmailAddress)
		checkVal("name", ds.User.Name)
		for _, c := range ds.Contacts {
			checkVal("email", c.EmailAddress)
			checkVal("name", c.Name)
		}
		for _, p := range ds.Postings {
			checkVal("email", p.SenderEmail)
			checkVal("name", p.SenderName)
			checkVal("subject", p.Subject)
		}
		for _, cm := range ds.Clearances {
			checkVal("email", cm.Record.SenderEmail)
			checkVal("name", cm.Record.SenderName)
			checkVal("subject", cm.Record.Subject)
		}

		if rep.DatasetOverlaps > 0 {
			rep.Failures = append(rep.Failures, fmt.Sprintf("dataset had %d salted-hash overlaps with real mail.db", rep.DatasetOverlaps))
		}

		for _, dir := range scanDirs {
			err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if d.IsDir() {
					return nil
				}
				if !strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, ".rb") {
					return nil
				}
				raw, rErr := os.ReadFile(path) //nolint:gosec // local repo PII scan over caller-specified directory
				if rErr != nil {
					return rErr
				}
				rep.CheckedFilesCount++
				// Scan quoted string literals / email tokens without ever printing or storing real values.
				for _, tok := range extractCandidateTokens(string(raw)) {
					norm := normalizeHashInput(tok)
					if len(norm) < 6 {
						continue
					}
					if hashes.contains("email", saltedHash(salt, "email", norm)) ||
						hashes.contains("subject", saltedHash(salt, "subject", norm)) {
						rep.RepoFileOverlaps++
					}
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
		if rep.RepoFileOverlaps > 0 {
			rep.Failures = append(rep.Failures, fmt.Sprintf("repo files had %d salted-hash overlaps with real mail.db", rep.RepoFileOverlaps))
		}
	}

	rep.Passed = len(rep.Failures) == 0
	return rep, nil
}

// DefaultRealMailDBPath returns ~/.local/share/hey/mail.db.
func DefaultRealMailDBPath() string {
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		dataHome = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dataHome, "hey", "mail.db")
}

type realDBHashes struct {
	emails   map[string]struct{}
	names    map[string]struct{}
	subjects map[string]struct{}
}

func (h *realDBHashes) contains(kind, digest string) bool {
	switch kind {
	case "email":
		_, ok := h.emails[digest]
		return ok
	case "name":
		_, ok := h.names[digest]
		return ok
	case "subject":
		_, ok := h.subjects[digest]
		return ok
	default:
		return false
	}
}

func loadRealDBSaltedHashes(ctx context.Context, realPath string, salt []byte) (*realDBHashes, error) {
	// Open strictly READ-ONLY (immutable=1 avoids touching/creating WAL/SHM on user DB).
	uri, err := store.SQLiteURI(realPath, "mode=ro&immutable=1")
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	out := &realDBHashes{
		emails:   make(map[string]struct{}),
		names:    make(map[string]struct{}),
		subjects: make(map[string]struct{}),
	}

	hashColumn := func(query, kind string, dst map[string]struct{}, minLen int) error {
		rows, qErr := db.QueryContext(ctx, query)
		if qErr != nil {
			// Table may not exist in older DBs; ignore gracefully.
			return nil
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var val sql.NullString
			if sErr := rows.Scan(&val); sErr != nil {
				return sErr
			}
			norm := normalizeHashInput(val.String)
			if len(norm) < minLen {
				continue
			}
			dst[saltedHash(salt, kind, norm)] = struct{}{}
		}
		return rows.Err()
	}

	if err := hashColumn(`SELECT DISTINCT sender_email FROM postings WHERE sender_email <> ''`, "email", out.emails, 5); err != nil {
		return nil, err
	}
	if err := hashColumn(`SELECT DISTINCT email_address FROM contacts WHERE email_address <> ''`, "email", out.emails, 5); err != nil {
		return nil, err
	}
	// Hash full personal names (>= 8 chars with space) and subjects (>= 16 chars) to avoid false positives on generic words.
	if err := hashColumn(`SELECT DISTINCT sender_name FROM postings WHERE length(trim(sender_name)) >= 8`, "name", out.names, 8); err != nil {
		return nil, err
	}
	if err := hashColumn(`SELECT DISTINCT name FROM contacts WHERE length(trim(name)) >= 8`, "name", out.names, 8); err != nil {
		return nil, err
	}
	if err := hashColumn(`SELECT DISTINCT subject FROM postings WHERE length(trim(subject)) >= 16`, "subject", out.subjects, 16); err != nil {
		return nil, err
	}

	return out, nil
}

func checkDBAgainstHashes(ctx context.Context, db *sql.DB, salt []byte, hashes *realDBHashes) (int, error) {
	overlaps := 0
	checkQuery := func(query, kind string) error {
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var val string
			if sErr := rows.Scan(&val); sErr != nil {
				return sErr
			}
			norm := normalizeHashInput(val)
			if norm == "" {
				continue
			}
			if hashes.contains(kind, saltedHash(salt, kind, norm)) {
				overlaps++
			}
		}
		return rows.Err()
	}
	if err := checkQuery(`SELECT DISTINCT sender_email FROM postings WHERE sender_email <> ''`, "email"); err != nil {
		return overlaps, err
	}
	if err := checkQuery(`SELECT DISTINCT email_address FROM contacts WHERE email_address <> ''`, "email"); err != nil {
		return overlaps, err
	}
	if err := checkQuery(`SELECT DISTINCT sender_name FROM postings WHERE sender_name <> ''`, "name"); err != nil {
		return overlaps, err
	}
	if err := checkQuery(`SELECT DISTINCT subject FROM postings WHERE subject <> ''`, "subject"); err != nil {
		return overlaps, err
	}
	return overlaps, nil
}

func randomSalt() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}

func normalizeHashInput(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func saltedHash(salt []byte, kind, val string) string {
	h := sha256.New()
	h.Write(salt)
	h.Write([]byte{':'})
	h.Write([]byte(kind))
	h.Write([]byte{':'})
	h.Write([]byte(val))
	return hex.EncodeToString(h.Sum(nil))
}

func extractCandidateTokens(src string) []string {
	var tokens []string
	var cur strings.Builder
	inQuote := byte(0)
	for i := 0; i < len(src); i++ {
		ch := src[i]
		if inQuote != 0 {
			if ch == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if ch == inQuote {
				if cur.Len() > 0 {
					tokens = append(tokens, cur.String())
					cur.Reset()
				}
				inQuote = 0
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		if ch == '"' || ch == '`' {
			inQuote = ch
			cur.Reset()
		}
	}
	return tokens
}
