// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package cache

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStorePutGetAndExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	st, err := Open(path, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return now }

	ctx := context.Background()
	if _, ok := st.Get(ctx, TypeWebsite, "example.com"); ok {
		t.Fatal("expected cache miss on empty store")
	}

	rating := 4.5
	count := 1200
	entry := Entry{
		ContentType:   TypeIOS,
		Identifier:    "389801252",
		LLMModel:      "~openai/gpt-luna-latest",
		ScrapeMode:    "ios_api",
		ContentLength: 42,
		AppMeta: AppMeta{
			AppName:       "Harbor Tides",
			Developer:     "Saltmarsh",
			PrimaryGenre:  "Weather",
			Rating:        &rating,
			RatingCount:   &count,
			ContentForLLM: "App Name: Harbor Tides",
		},
		Classification: Classification{
			Quality:       "Premium",
			Justification: "Well-known weather app",
			Tier1:         "News and Politics",
			Language:      "English",
			Source:        "openrouter",
		},
		ScrapedAt: "2026-11-25T12:00:00",
	}
	if err := st.Put(ctx, entry); err != nil {
		t.Fatalf("Put: %v", err)
	}

	got, ok := st.Get(ctx, TypeIOS, " 389801252 ")
	if !ok {
		t.Fatal("expected cache hit")
	}
	if got.AppMeta.AppName != "Harbor Tides" || got.Classification.Quality != "Premium" || got.AppMeta.Rating == nil || *got.AppMeta.Rating != 4.5 {
		t.Fatalf("got = %+v", got)
	}
	if !st.HasFresh(ctx, TypeIOS, "389801252") {
		t.Fatal("expected HasFresh=true")
	}

	// Advance clock past TTL: entry expires and is evicted from SQLite.
	st.now = func() time.Time { return now.Add(25 * time.Hour) }
	if _, ok := st.Get(ctx, TypeIOS, "389801252"); ok {
		t.Fatal("expected cache miss after TTL expiry")
	}
	if st.HasFresh(ctx, TypeIOS, "389801252") {
		t.Fatal("expected HasFresh=false after TTL expiry")
	}
	var remaining int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM result_cache`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("expired row was not evicted: count=%d", remaining)
	}

	// Website normalization lowercases scheme/host but preserves path/query case.
	st.now = func() time.Time { return now }
	if err := st.Put(ctx, Entry{
		ContentType: TypeWebsite,
		Identifier:  "HTTPS://Example.COM/News?Sort=Top",
		Title:       "Upper",
	}); err != nil {
		t.Fatal(err)
	}
	if got, ok := st.Get(ctx, TypeWebsite, "https://example.com/News?Sort=Top"); !ok || got.Title != "Upper" {
		t.Fatalf("case-insensitive host lookup failed: ok=%v got=%+v", ok, got)
	}
	if _, ok := st.Get(ctx, TypeWebsite, "https://example.com/news?Sort=Top"); ok {
		t.Fatal("distinct case-sensitive path collided in cache")
	}
}

func TestCompact(t *testing.T) {
	ctx := context.Background()
	const day = 24 * time.Hour
	// A name with URI characters: the path must be escaped, not parsed.
	path := filepath.Join(t.TempDir(), "ca?che#1%20.db")

	if res, err := Compact(ctx, path, day, false); err != nil || res != (CompactResult{}) {
		t.Fatalf("missing: %+v, %v", res, err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 0 {
		t.Fatalf("a missing cache was created: %v", entries)
	}

	// Open's own DSN does not escape; make the database under a plain name.
	plain := filepath.Join(filepath.Dir(path), "cache.db")
	st, err := Open(plain, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 60 {
		at := time.Now().Add(-40 * day)
		if i < 5 {
			at = time.Now()
		}
		if err := st.Put(ctx, Entry{ContentType: TypeWebsite, Identifier: fmt.Sprintf("s%d.com", i),
			Content: strings.Repeat("x", 30_000), UpdatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(plain, path); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)

	res, err := Compact(ctx, path, 30*day, true)
	if err != nil || res.RowsPurged != 55 || res.Vacuumed || res.BytesBefore != int64(len(before)) || res.BytesAfter != res.BytesBefore {
		t.Fatalf("dry run: %+v, %v", res, err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("the dry run changed cache.db")
	}

	// Nothing expires without a ttl, and with nothing free nothing is rewritten.
	if res, err := Compact(ctx, path, 0, false); err != nil || res.RowsPurged != 0 || res.Vacuumed {
		t.Fatalf("no ttl: %+v, %v", res, err)
	}

	res, err = Compact(ctx, path, 30*day, false)
	fi, serr := os.Stat(path)
	if err != nil || serr != nil || res.RowsPurged != 55 || !res.Vacuumed || fi.Size() != res.BytesAfter || res.BytesAfter > res.BytesBefore/4 {
		t.Fatalf("live: %+v, %v, size %v", res, err, fi)
	}
	if res, err := Compact(ctx, path, 30*day, false); err != nil || res.RowsPurged != 0 || res.Vacuumed {
		t.Fatalf("again: %+v, %v", res, err)
	}
	if err := os.Rename(path, plain); err != nil {
		t.Fatal(err)
	}
	if st, err = Open(plain, 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if !st.HasFresh(ctx, TypeWebsite, "s0.com") || st.HasFresh(ctx, TypeWebsite, "s9.com") {
		t.Fatal("the wrong rows went")
	}
	link := filepath.Join(t.TempDir(), "link.db")
	if err := os.Symlink(plain, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Compact(ctx, link, 30*day, false); err == nil {
		t.Fatal("followed a symlink")
	}
}

// Space freed earlier (by Open's own purge) is returned even when no row
// expires now.
func TestCompactReturnsFreePages(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cache.db")
	st, err := Open(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		if err := st.Put(ctx, Entry{ContentType: TypeWebsite, Identifier: fmt.Sprintf("s%d.com", i), Content: strings.Repeat("x", 30_000)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.db.ExecContext(ctx, `DELETE FROM result_cache`); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	dry, err := Compact(ctx, path, 0, true)
	if err != nil || dry.FreelistBytes < 1_000_000 {
		t.Fatalf("dry run: %+v, %v", dry, err)
	}
	res, err := Compact(ctx, path, 0, false)
	if err != nil || !res.Vacuumed || res.BytesBefore-res.BytesAfter < 1_000_000 {
		t.Fatalf("live: %+v, %v", res, err)
	}
}
