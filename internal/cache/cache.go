// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package cache provides a persistent cross-job SQLite cache for scraped
// website/app content and standard LLM classifications so re-scraped sites
// and apps are served from cache instead of re-hitting websites, app stores,
// or OpenRouter.
package cache

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // Pure-Go SQLite driver (keeps CGO_ENABLED=0).
)

// ContentType constants for cache keys.
const (
	TypeWebsite = "website"
	TypeIOS     = "ios"
	TypeAndroid = "android"
)

// maxCachedContentRunes bounds stored source text so cache.db stays compact
// while retaining at least categories.MaxContentChars (24,000 runes) even for
// multi-byte UTF-8 pages.
const maxCachedContentRunes = 32_000

// AppMeta holds cached mobile-app store metadata.
type AppMeta struct {
	AppName       string   `json:"app_name,omitempty"`
	Developer     string   `json:"developer,omitempty"`
	PrimaryGenre  string   `json:"primary_genre,omitempty"`
	Category      string   `json:"category,omitempty"`
	Description   string   `json:"description,omitempty"`
	Rating        *float64 `json:"rating,omitempty"`
	RatingCount   *int     `json:"rating_count,omitempty"`
	Downloads     string   `json:"downloads,omitempty"`
	ContentForLLM string   `json:"content_for_llm,omitempty"`
}

// Classification holds cached standard classification fields.
type Classification struct {
	Quality          string `json:"quality,omitempty"`
	Justification    string `json:"justification,omitempty"`
	Tier1            string `json:"tier1,omitempty"`
	Tier2            string `json:"tier2,omitempty"`
	Tier3            string `json:"tier3,omitempty"`
	Description      string `json:"description,omitempty"`
	Language         string `json:"language,omitempty"`
	PoliticalLeaning string `json:"political_leaning,omitempty"`
	AudienceSize     string `json:"audience_size,omitempty"`
	Source           string `json:"source,omitempty"`
}

// Entry is one cached website or mobile app result.
type Entry struct {
	ContentType       string
	Identifier        string
	LLMModel          string
	ScrapeMode        string
	RejectRedirects   bool
	BotProtection     string
	Title             string
	MetaDescription   string
	Content           string
	ContentLength     int
	AppMeta           AppMeta
	Classification    Classification
	ResearchModel     string
	ResearchQuestions []string
	ScrapedAt         string
	UpdatedAt         time.Time
}

// Store is a concurrent-safe SQLite result cache shared across jobs.
type Store struct {
	db  *sql.DB
	ttl time.Duration
	now func() time.Time
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS result_cache (
	content_type            TEXT NOT NULL,
	identifier              TEXT NOT NULL,
	llm_model               TEXT NOT NULL,
	scrape_mode             TEXT NOT NULL,
	reject_redirects        INTEGER NOT NULL DEFAULT 1,
	bot_protection          TEXT NOT NULL,
	title                   TEXT NOT NULL,
	meta_description        TEXT NOT NULL DEFAULT '',
	content                 TEXT NOT NULL,
	content_length          INTEGER NOT NULL,
	app_meta_json           TEXT NOT NULL,
	classification_json     TEXT NOT NULL,
	research_model          TEXT NOT NULL DEFAULT '',
	research_questions_json TEXT NOT NULL DEFAULT '[]',
	scraped_at              TEXT NOT NULL,
	updated_at              INTEGER NOT NULL,
	PRIMARY KEY (content_type, identifier)
);
`

// Open opens or creates the SQLite cache at path with the given TTL.
// A non-positive ttl disables expiration.
func Open(path string, ttl time.Duration) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("cache path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // managed-files is operator-readable
		return nil, fmt.Errorf("create cache dir: %w", err)
	}
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open cache db: %w", err)
	}
	// Single connection keeps SQLite writes serialized in-process without SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init cache schema: %w", err)
	}
	st := &Store{db: db, ttl: ttl, now: time.Now}
	st.purgeExpired(context.Background())
	return st, nil
}

// purgeExpired removes rows older than ttl so cache.db stays bounded on disk.
func (s *Store) purgeExpired(ctx context.Context) {
	if s == nil || s.db == nil || s.ttl <= 0 {
		return
	}
	cutoff := s.now().UTC().Add(-s.ttl).Unix()
	_, _ = s.db.ExecContext(ctx, `DELETE FROM result_cache WHERE updated_at < ?`, cutoff)
}

// Close closes the underlying SQLite database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// normalizeID trims whitespace and, for website URLs/domains, lowercases only
// the scheme and hostname while preserving case in the path, query and fragment.
func normalizeID(contentType, id string) string {
	s := strings.TrimSpace(id)
	if s == "" || contentType != TypeWebsite {
		return s
	}
	scheme := ""
	rest := s
	if idx := strings.Index(rest, "://"); idx >= 0 {
		scheme = strings.ToLower(rest[:idx+3])
		rest = rest[idx+3:]
	}
	split := strings.IndexAny(rest, "/?#")
	if split < 0 {
		return scheme + strings.ToLower(rest)
	}
	return scheme + strings.ToLower(rest[:split]) + rest[split:]
}

// Get looks up a fresh cached entry for (contentType, identifier).
func (s *Store) Get(ctx context.Context, contentType, identifier string) (*Entry, bool) {
	if s == nil || s.db == nil {
		return nil, false
	}
	norm := normalizeID(contentType, identifier)
	if norm == "" {
		return nil, false
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT llm_model, scrape_mode, reject_redirects, bot_protection, title, meta_description, content, content_length,
		       app_meta_json, classification_json, research_model, research_questions_json, scraped_at, updated_at
		FROM result_cache
		WHERE content_type = ? AND identifier = ?`,
		contentType, norm,
	)
	var (
		e         Entry
		rejectInt int
		appJSON   string
		clsJSON   string
		rqJSON    string
		updatedAt int64
	)
	e.ContentType = contentType
	e.Identifier = norm
	if err := row.Scan(
		&e.LLMModel, &e.ScrapeMode, &rejectInt, &e.BotProtection, &e.Title, &e.MetaDescription, &e.Content, &e.ContentLength,
		&appJSON, &clsJSON, &e.ResearchModel, &rqJSON, &e.ScrapedAt, &updatedAt,
	); err != nil {
		return nil, false
	}
	e.RejectRedirects = rejectInt != 0
	e.UpdatedAt = time.Unix(updatedAt, 0).UTC()
	if s.ttl > 0 && s.now().Sub(e.UpdatedAt) > s.ttl {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM result_cache WHERE content_type = ? AND identifier = ?`, contentType, norm)
		return nil, false
	}
	if appJSON != "" {
		if err := json.Unmarshal([]byte(appJSON), &e.AppMeta); err != nil {
			return nil, false
		}
	}
	if clsJSON != "" {
		if err := json.Unmarshal([]byte(clsJSON), &e.Classification); err != nil {
			return nil, false
		}
	}
	if rqJSON != "" {
		_ = json.Unmarshal([]byte(rqJSON), &e.ResearchQuestions)
	}
	return &e, true
}

// HasFresh reports whether a fresh cached entry exists for (contentType, identifier).
func (s *Store) HasFresh(ctx context.Context, contentType, identifier string) bool {
	if s == nil || s.db == nil {
		return false
	}
	norm := normalizeID(contentType, identifier)
	if norm == "" {
		return false
	}
	var updatedAt int64
	err := s.db.QueryRowContext(ctx,
		`SELECT updated_at FROM result_cache WHERE content_type = ? AND identifier = ?`,
		contentType, norm,
	).Scan(&updatedAt)
	if err != nil {
		return false
	}
	if s.ttl > 0 && s.now().Sub(time.Unix(updatedAt, 0).UTC()) > s.ttl {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM result_cache WHERE content_type = ? AND identifier = ?`, contentType, norm)
		return false
	}
	return true
}

// Put stores or updates a cached entry.
func (s *Store) Put(ctx context.Context, e Entry) error {
	if s == nil || s.db == nil {
		return nil
	}
	norm := normalizeID(e.ContentType, e.Identifier)
	if norm == "" {
		return nil
	}
	content := truncateRunes(e.Content, maxCachedContentRunes)
	appJSON, err := json.Marshal(e.AppMeta)
	if err != nil {
		return err
	}
	clsJSON, err := json.Marshal(e.Classification)
	if err != nil {
		return err
	}
	rq := e.ResearchQuestions
	if rq == nil {
		rq = []string{}
	}
	rqJSON, err := json.Marshal(rq)
	if err != nil {
		return err
	}
	updatedAt := e.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = s.now().UTC()
	}
	rejectInt := 0
	if e.RejectRedirects {
		rejectInt = 1
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO result_cache (
			content_type, identifier, llm_model, scrape_mode, reject_redirects, bot_protection,
			title, meta_description, content, content_length, app_meta_json, classification_json,
			research_model, research_questions_json, scraped_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(content_type, identifier) DO UPDATE SET
			llm_model = excluded.llm_model,
			scrape_mode = excluded.scrape_mode,
			reject_redirects = excluded.reject_redirects,
			bot_protection = excluded.bot_protection,
			title = excluded.title,
			meta_description = excluded.meta_description,
			content = excluded.content,
			content_length = excluded.content_length,
			app_meta_json = excluded.app_meta_json,
			classification_json = excluded.classification_json,
			research_model = excluded.research_model,
			research_questions_json = excluded.research_questions_json,
			scraped_at = excluded.scraped_at,
			updated_at = excluded.updated_at`,
		e.ContentType, norm, e.LLMModel, e.ScrapeMode, rejectInt, e.BotProtection,
		e.Title, e.MetaDescription, content, e.ContentLength, string(appJSON), string(clsJSON),
		e.ResearchModel, string(rqJSON), e.ScrapedAt, updatedAt.Unix(),
	)
	return err
}

func truncateRunes(s string, maxRunes int) string {
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}

// CompactResult reports what Compact did, or in a dry run would do.
type CompactResult struct {
	// RowsPurged counts the expired rows deleted (dry run: found).
	RowsPurged int64
	// BytesBefore and BytesAfter are the size on disk of the database and
	// its write-ahead log; a dry run changes nothing, so they are equal.
	BytesBefore, BytesAfter int64
	// FreelistBytes is the space inside the file that held no data before
	// the call: what VACUUM returns to the disk, besides the expired rows'.
	FreelistBytes int64
	Vacuumed      bool
}

// Compact deletes the rows of the cache at path that are older than ttl (a
// non-positive ttl expires nothing) and, when the file holds free pages,
// rewrites it so the space goes back to the disk: SQLite never shrinks a
// database by itself. A dry run only reads. A missing cache is left missing.
func Compact(ctx context.Context, path string, ttl time.Duration, dryRun bool) (CompactResult, error) {
	var res CompactResult
	st, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return res, nil
	}
	if err != nil {
		return res, err
	}
	if !st.Mode().IsRegular() {
		return res, fmt.Errorf("%s is not a regular file", path)
	}
	res.BytesBefore = diskSize(path)
	res.BytesAfter = res.BytesBefore

	// mode=ro or rw: never create the file, even if it goes between the
	// check above and here. The path is escaped because this is a URI.
	mode := "rw"
	if dryRun {
		mode = "ro"
	}
	uri := "file:" + (&url.URL{Path: path}).EscapedPath() + "?mode=" + mode + "&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return res, fmt.Errorf("open cache db: %w", err)
	}
	db.SetMaxOpenConns(1)
	err = compact(ctx, db, ttl, dryRun, &res)
	if cerr := db.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		err = fmt.Errorf("compact %s: %w", path, err)
	}
	if !dryRun {
		// Measured after Close, which folds the write-ahead log back in.
		res.BytesAfter = diskSize(path)
	}
	return res, err
}

func compact(ctx context.Context, db *sql.DB, ttl time.Duration, dryRun bool, res *CompactResult) error {
	var tables, free, pageSize int64
	for _, q := range []struct {
		sql string
		dst *int64
	}{
		{`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'result_cache'`, &tables},
		{`PRAGMA freelist_count`, &free},
		{`PRAGMA page_size`, &pageSize},
	} {
		if err := db.QueryRowContext(ctx, q.sql).Scan(q.dst); err != nil {
			return err
		}
	}
	res.FreelistBytes = free * pageSize
	if tables > 0 && ttl > 0 {
		cutoff := time.Now().UTC().Add(-ttl).Unix()
		if dryRun {
			return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM result_cache WHERE updated_at < ?`, cutoff).Scan(&res.RowsPurged)
		}
		deleted, err := db.ExecContext(ctx, `DELETE FROM result_cache WHERE updated_at < ?`, cutoff)
		if err != nil {
			return err
		}
		if res.RowsPurged, err = deleted.RowsAffected(); err != nil {
			return err
		}
	}
	if dryRun || (res.RowsPurged == 0 && free == 0) {
		return nil
	}
	// In WAL mode VACUUM writes the new, smaller database to the log; the
	// file itself shrinks at the checkpoint after it.
	for _, stmt := range []string{`PRAGMA wal_checkpoint(TRUNCATE)`, `VACUUM`, `PRAGMA wal_checkpoint(TRUNCATE)`} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	res.Vacuumed = true
	return nil
}

// diskSize is what the database at path and its write-ahead log take up.
func diskSize(path string) int64 {
	var n int64
	for _, p := range []string{path, path + "-wal"} {
		if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() {
			n += st.Size()
		}
	}
	return n
}
