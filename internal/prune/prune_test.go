// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package prune

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ElcanoTek/lens/internal/jobs"
)

const state = `{"jobs": [
 {"id": "old", "input_file": "used.csv", "mode": "auto", "status": "completed", "created_at": "2020-01-01T00:00:00.000000+00:00", "finished_at": "2020-01-01T00:00:00.000000+00:00"},
 {"id": "run", "input_file": "in.csv", "mode": "auto", "status": "running", "created_at": "2020-01-01T00:00:00.000000+00:00"}]}`

const dryRunLine = "Dry run — nothing deleted. Re-run with --yes to apply."

type box struct {
	t    *testing.T
	home string
	dirs jobs.Dirs
}

func newBox(t *testing.T) *box {
	t.Helper()
	b := &box{t: t, home: t.TempDir()}
	b.dirs = jobs.DirsFor(b.home)
	if err := b.dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for path, body := range map[string]string{
		b.dirs.StatePath():                              state,
		filepath.Join(b.dirs.Outputs, "old.log"):        "log",
		filepath.Join(b.dirs.Outputs, "lost.csv"):       "orphan",
		filepath.Join(b.dirs.Outputs, "run_output.csv"): "partial",
		filepath.Join(b.dirs.Inputs, "used.csv"):        "input",
	} {
		b.write(path, body)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func (b *box) write(path, body string) {
	b.t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		b.t.Fatal(err)
	}
}

func (b *box) has(path string) bool { _, err := os.Lstat(path); return err == nil }

func (b *box) run(args ...string) (int, string, string) {
	b.t.Helper()
	var stdout, stderr bytes.Buffer
	c := &command{home: b.home, stdout: &stdout, stderr: &stderr, timeout: 300 * time.Millisecond, poll: 5 * time.Millisecond}
	code := c.run(context.Background(), args)
	return code, stdout.String(), stderr.String()
}

func TestUsageErrors(t *testing.T) {
	b := newBox(t)
	for _, args := range [][]string{
		{"extra"}, {"--nope"}, {"--yes", "--dry-run"}, {"--keep-recent", "-1"}, {"--older-than", "-3d"}, {"--older-than", "soon"},
		{"--if-over-gb", "-1"}, {"--if-over-gb", "NaN"},
		{"--no-inputs"}, // inputs are opt-in, so there is nothing to opt out of
	} {
		if code, _, _ := b.run(append(args, "--offline")...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if code, _, errOut := b.run("--help"); code != 0 || !strings.Contains(errOut, "--include-inputs") {
		t.Errorf("--help: exit %d\n%s", code, errOut)
	}
}

func TestOfflineDryRunIsTheDefault(t *testing.T) {
	b := newBox(t)
	code, out, errOut := b.run("--offline")
	if code != 0 || !strings.Contains(out, "older than 90d") || !strings.HasSuffix(strings.TrimSpace(out), dryRunLine) {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	// Not even the recovered status of the interrupted run is written back.
	if raw, _ := os.ReadFile(b.dirs.StatePath()); string(raw) != state {
		t.Fatalf("_jobs.json changed: %s", raw)
	}
	for _, f := range []string{"old.log", "lost.csv", "run_output.csv"} {
		if !b.has(filepath.Join(b.dirs.Outputs, f)) {
			t.Errorf("%s deleted by a dry run", f)
		}
	}
}

func TestOfflineApply(t *testing.T) {
	b := newBox(t)
	code, out, errOut := b.run("--offline", "--yes", "--no-orphans", "--json")
	var res jobs.PruneResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || code != 0 || res.DryRun || res.JobsRemoved != 1 || res.OrphanFilesRemoved != 0 {
		t.Fatalf("exit %d, %v\n%s\n%s", code, err, out, errOut)
	}
	if b.has(filepath.Join(b.dirs.Outputs, "old.log")) || !b.has(filepath.Join(b.dirs.Outputs, "lost.csv")) ||
		!b.has(filepath.Join(b.dirs.Outputs, "run_output.csv")) || !b.has(filepath.Join(b.dirs.Inputs, "used.csv")) {
		t.Fatal("the wrong files went")
	}
	if code, out, _ := b.run("--offline", "--yes", "--include-inputs"); code != 0 || strings.Contains(out, dryRunLine) {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if b.has(filepath.Join(b.dirs.Outputs, "lost.csv")) || b.has(filepath.Join(b.dirs.Inputs, "used.csv")) {
		t.Fatal("the orphan or the unused input stayed")
	}
}

func TestIfOverGB(t *testing.T) {
	b := newBox(t)
	// config.json's threshold is the daily pruning's, not this command's.
	b.write(filepath.Join(b.home, "config.json"), `{"job_retention_threshold_gb": 500}`)
	if code, out, _ := b.run("--offline", "--yes", "--if-over-gb", "0.5"); code != 0 || !strings.Contains(out, "(512.0 MB), so runs and files are kept") ||
		!b.has(filepath.Join(b.dirs.Outputs, "old.log")) {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if code, out, _ := b.run("--offline", "--yes"); code != 0 || b.has(filepath.Join(b.dirs.Outputs, "old.log")) {
		t.Fatalf("without a threshold: exit %d\n%s", code, out)
	}
}

func TestAgeComesFromConfig(t *testing.T) {
	b := newBox(t)
	for body, want := range map[string]string{
		`{"job_retention_days": 14}`: "older than 14d", `{"job_retention_days": 0}`: "older than 90d",
	} {
		b.write(filepath.Join(b.home, "config.json"), body)
		if _, out, _ := b.run("--offline"); !strings.Contains(out, want) {
			t.Errorf("%s:\n%s", body, out)
		}
	}
	b.write(filepath.Join(b.home, "config.json"), `{broken`)
	if code, _, errOut := b.run("--offline", "--yes"); code != 1 || !strings.Contains(errOut, "--older-than") || !strings.Contains(errOut, "--no-cache") {
		t.Errorf("broken config: exit %d\n%s", code, errOut)
	}
	// Nor does an explicit age say how old the cache may get.
	if code, _, errOut := b.run("--offline", "--yes", "--older-than", "36h"); code != 1 || !strings.Contains(errOut, "--no-cache") ||
		!b.has(filepath.Join(b.dirs.Outputs, "old.log")) {
		t.Errorf("broken config, cache included: exit %d\n%s", code, errOut)
	}
	if code, out, _ := b.run("--offline", "--older-than", "36h", "--no-cache"); code != 0 || !strings.Contains(out, "older than 36h0m0s") {
		t.Errorf("explicit age: exit %d\n%s", code, out)
	}
}

func TestOfflineRefusesWhileServeRuns(t *testing.T) {
	b := newBox(t)
	release, err := b.dirs.LockServe() // as lens serve does
	if err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := b.run("--offline", "--yes"); code != 1 || !strings.Contains(errOut, "lens stop") {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	if !b.has(filepath.Join(b.dirs.Outputs, "old.log")) {
		t.Fatal("pruned under a running server")
	}
	release()
	if code, _, errOut := b.run("--offline", "--yes"); code != 0 {
		t.Fatalf("after the server stopped: exit %d\n%s", code, errOut)
	}
}

// answer stands in for lens serve: it answers the first request.
func (b *box) answer(result string) <-chan string {
	got := make(chan string, 1)
	go func() {
		for range 1000 {
			entries, _ := filepath.Glob(filepath.Join(b.dirs.Spool, "prune-*", "request.json"))
			if len(entries) == 1 {
				raw, _ := os.ReadFile(entries[0])
				tmp := filepath.Join(filepath.Dir(entries[0]), "result.json.tmp")
				_ = os.WriteFile(tmp, []byte(result), 0o600)
				_ = os.Rename(tmp, strings.TrimSuffix(tmp, ".tmp"))
				got <- string(raw)
				return
			}
			time.Sleep(time.Millisecond)
		}
		got <- ""
	}()
	return got
}

func (b *box) spoolEmpty() bool {
	entries, err := os.ReadDir(b.dirs.Spool)
	return err == nil && len(entries) == 0
}

func TestLiveAsksTheServer(t *testing.T) {
	b := newBox(t)
	got := b.answer(`{"dry_run": false, "jobs_removed": 7, "job_bytes": 2048, "cache_skipped_busy": true}`)
	code, out, errOut := b.run("--yes", "--older-than", "14d", "--keep-recent", "3", "--if-over-gb", "2")
	if code != 0 || !strings.Contains(out, "7  (2 KB)") || !strings.Contains(out, "a run is using it") || strings.Contains(out, dryRunLine) {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	opts, err := jobs.ParsePruneRequest([]byte(<-got))
	if err != nil || opts.OlderThan != 14*24*time.Hour || opts.KeepRecent != 3 || opts.MinManagedBytes != 2<<30 || opts.DryRun ||
		opts.IncludeInputs || !opts.IncludeOrphans || !opts.VacuumCache {
		t.Fatalf("request %+v, %v", opts, err)
	}
	if !b.spoolEmpty() {
		t.Fatal("the spool entry was left behind")
	}

	got = b.answer(`{"error": "no luck"}`)
	if code, _, errOut := b.run(); code != 1 || !strings.Contains(errOut, "no luck") || !b.spoolEmpty() {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	if opts, err := jobs.ParsePruneRequest([]byte(<-got)); err != nil || !opts.DryRun {
		t.Fatalf("without --yes the request is %+v, %v", opts, err)
	}
	b.answer(`{"errors": ["remove x: busy"]}`)
	if code, _, errOut := b.run("--yes"); code != 1 || !strings.Contains(errOut, "remove x: busy") {
		t.Fatalf("partial: exit %d\n%s", code, errOut)
	}
}

func TestLiveTimesOutAndWithdraws(t *testing.T) {
	b := newBox(t)
	if code, _, errOut := b.run("--yes"); code != 2 || !strings.Contains(errOut, "--offline") {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	if !b.spoolEmpty() {
		t.Fatal("the request was left for the next start")
	}
	_ = os.RemoveAll(filepath.Join(b.home, "managed-files"))
	for _, args := range [][]string{{}, {"--offline"}} {
		if code, _, _ := b.run(args...); code != 1 {
			t.Errorf("%v without managed-files: exit %d", args, code)
		}
	}
	if b.has(filepath.Join(b.home, "managed-files")) {
		t.Fatal("managed-files was created")
	}
}
