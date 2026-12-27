// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ElcanoTek/lens/internal/cache"
)

var pruneNow = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

const pruneDay = 24 * time.Hour

// stamp is a job timestamp days before pruneNow.
func stamp(days int) string {
	return pruneNow.Add(-time.Duration(days) * pruneDay).Format("2006-01-02T15:04:05.000000+00:00")
}

func pruneManager(t *testing.T, list ...Job) *Manager {
	t.Helper()
	m := NewManager(t.TempDir())
	m.Now = func() time.Time { return pruneNow }
	if err := m.Dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	for _, j := range list {
		if j.Mode == "" {
			j.Mode = "auto"
		}
		if j.InputFile == "" {
			j.InputFile = "in.csv"
		}
		if j.CreatedAt == "" {
			j.CreatedAt = stamp(200)
		}
		m.jobs[j.ID] = &j
	}
	if err := m.save(); err != nil {
		t.Fatal(err)
	}
	return m
}

// put writes a file last modified days before pruneNow.
func put(t *testing.T, path, body string, days int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	at := pruneNow.Add(-time.Duration(days) * pruneDay)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func jobIDs(m *Manager) string {
	list := m.List()
	ids := make([]string, 0, len(list))
	for _, j := range list {
		ids = append(ids, j.ID)
	}
	sort.Strings(ids)
	return strings.Join(ids, " ")
}

// tree is every path under managed-files.
func tree(t *testing.T, m *Manager) []string {
	t.Helper()
	var out []string
	base := filepath.Dir(m.Dirs.Outputs)
	if err := filepath.WalkDir(base, func(p string, _ os.DirEntry, err error) error {
		out = append(out, strings.TrimPrefix(p, base+"/"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustPrune(t *testing.T, m *Manager, o PruneOptions) PruneResult {
	t.Helper()
	res, err := m.Prune(context.Background(), o)
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("Prune: %v, errors %v", err, res.Errors)
	}
	return res
}

func TestParseAge(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"30d": 30 * pruneDay, "14d": 14 * pruneDay, "0d": 0, "0": 0, "24h": pruneDay, "30m": 30 * time.Minute,
	} {
		if got, err := ParseAge(in); err != nil || got != want {
			t.Errorf("ParseAge(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	// A huge day count must not overflow into a negative age.
	for _, in := range []string{"", "d", "-1d", "+1d", "-24h", "1.5d", "30", "soon", "200000d", "99999999999999999999d"} {
		if got, err := ParseAge(in); err == nil {
			t.Errorf("ParseAge(%q) = %v, want an error", in, got)
		}
	}
}

// Only finished jobs past the cutoff go, whatever the age of the others.
func TestPruneTakesOnlyOldFinishedJobs(t *testing.T) {
	m := pruneManager(t,
		Job{ID: "old-done", Status: StatusCompleted, FinishedAt: stamp(91)},
		Job{ID: "old-failed", Status: StatusFailed, FinishedAt: stamp(100)},
		Job{ID: "old-cancelled", Status: StatusCancelled}, // never finished: its creation counts
		Job{ID: "new-done", Status: StatusCompleted, FinishedAt: stamp(89)},
		Job{ID: "bad-finish", Status: StatusCompleted, FinishedAt: "yesterday"},
		Job{ID: "bad-create", Status: StatusFailed, CreatedAt: "2026"},
		Job{ID: "a-queued", Status: StatusQueued}, Job{ID: "a-running", Status: StatusRunning},
		Job{ID: "a-pausing", Status: StatusPausing}, Job{ID: "a-paused", Status: StatusPaused},
		Job{ID: "a-cancelling", Status: StatusCancelling},
		Job{ID: "winding-down", Status: StatusCompleted, FinishedAt: stamp(95)},
	)
	m.running["winding-down"] = nil
	res := mustPrune(t, m, PruneOptions{OlderThan: 90 * pruneDay})
	const want = "a-cancelling a-paused a-pausing a-queued a-running bad-create bad-finish new-done winding-down"
	if got := jobIDs(m); res.JobsRemoved != 3 || got != want {
		t.Fatalf("removed %d, left %s", res.JobsRemoved, got)
	}
	onDisk := NewManager(m.Home)
	onDisk.LoadUnsaved()
	if got := jobIDs(onDisk); got != want {
		t.Fatalf("_jobs.json holds %s", got)
	}
}

func TestPruneKeepRecent(t *testing.T) {
	m := pruneManager(t,
		Job{ID: "j1", Status: StatusCompleted, FinishedAt: stamp(100)},
		Job{ID: "j2", Status: StatusCompleted, FinishedAt: stamp(110)},
		Job{ID: "j3", Status: StatusFailed, FinishedAt: stamp(120)},
		Job{ID: "q", Status: StatusQueued}, // not finished: does not use up a place
	)
	if res := mustPrune(t, m, PruneOptions{OlderThan: 90 * pruneDay, KeepRecent: 2}); res.JobsRemoved != 1 || jobIDs(m) != "j1 j2 q" {
		t.Fatalf("removed %d, left %s", res.JobsRemoved, jobIDs(m))
	}
}

func fillJobFiles(t *testing.T, m *Manager, id string, days int) {
	for _, suffix := range []string{"_output.csv", "_progress.json", "_progress.json.tmp", ".log", "_output.csv.categories.json"} {
		put(t, filepath.Join(m.Dirs.Outputs, id+suffix), "12345", days)
	}
	put(t, filepath.Join(m.Dirs.Outputs, ProgressCacheDirname, id+"_progress.json.json"), "12345", days)
}

func TestPruneDeletesFilesOrphansAndInputs(t *testing.T) {
	m := pruneManager(t,
		Job{ID: "gone", Status: StatusCompleted, FinishedAt: stamp(100), InputFile: "gone.csv",
			OutputFile: "gone_output.csv", ProgressFile: "gone_progress.json", LogFile: "gone.log"},
		Job{ID: "paused", Status: StatusPaused, InputFile: "paused.csv"}, // records no files, but owns them
		Job{ID: "kept", Status: StatusCompleted, FinishedAt: stamp(1), InputFile: "kept.csv", OutputFile: "renamed.csv"},
	)
	out, in := m.Dirs.Outputs, m.Dirs.Inputs
	fillJobFiles(t, m, "gone", 100)
	fillJobFiles(t, m, "paused", 100)
	put(t, filepath.Join(out, "renamed.csv"), "x", 100)
	fillJobFiles(t, m, "orphan", 100)
	fillJobFiles(t, m, "fresh", 1)
	put(t, filepath.Join(out, ProgressCacheDirname, "vanished_progress.json.json"), "123", 1)
	put(t, filepath.Join(out, JobsStateFilename+".tmp"), "x", 100)
	put(t, filepath.Join(out, "dir", "inside.csv"), "x", 100)
	stateAt := pruneNow.Add(-100 * pruneDay)
	if err := os.Chtimes(m.Dirs.StatePath(), stateAt, stateAt); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gone.csv", "paused.csv", "kept.csv", "unused.csv"} {
		put(t, filepath.Join(in, name), "12345", 100)
		put(t, filepath.Join(in, BreakdownCacheDirname, name+".json"), "123", 100)
	}
	put(t, filepath.Join(in, "new.csv"), "x", 1)
	put(t, filepath.Join(in, BreakdownCacheDirname, "vanished.csv.json"), "123", 1)
	// Symlinks: neither they nor what they point at go.
	outside := filepath.Join(t.TempDir(), "outside.csv")
	put(t, outside, "x", 100)
	for _, link := range []string{filepath.Join(out, "link.csv"), filepath.Join(in, "link.csv")} {
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
	}

	opts := PruneOptions{OlderThan: 90 * pruneDay, IncludeInputs: true, IncludeOrphans: true, DryRun: true}
	before, table := tree(t, m), jobIDs(m)
	state, _ := os.ReadFile(m.Dirs.StatePath())
	dry := mustPrune(t, m, opts)
	after, _ := os.ReadFile(m.Dirs.StatePath())
	if !slices.Equal(tree(t, m), before) || jobIDs(m) != table || string(after) != string(state) {
		t.Fatal("the dry run changed something")
	}

	opts.DryRun = false
	res := mustPrune(t, m, opts)
	want := PruneResult{ManagedBytes: dry.ManagedBytes, JobsRemoved: 1, JobBytes: 30, OrphanFilesRemoved: 5, OrphanBytes: 33,
		InputsRemoved: 2, InputBytes: 19, SidecarsRemoved: 2}
	if a, b := asJSON(t, res), asJSON(t, want); a != b {
		t.Fatalf("result\n%s\nwant\n%s", a, b)
	}
	dry.DryRun = false
	if a, b := asJSON(t, dry), asJSON(t, res); a != b {
		t.Fatalf("the dry run promised\n%s\nbut the prune did\n%s", a, b)
	}
	left := tree(t, m)
	for _, p := range before {
		if strings.HasSuffix(p, JobsStateFilename+".tmp") {
			continue // the save renamed it over _jobs.json
		}
		doomed := strings.HasPrefix(filepath.Base(p), "gone") || strings.HasPrefix(filepath.Base(p), "orphan") ||
			strings.HasPrefix(filepath.Base(p), "unused") || strings.HasPrefix(filepath.Base(p), "vanished")
		if slices.Contains(left, p) == doomed {
			t.Errorf("%s: deleted %v, want %v", p, !doomed, doomed)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Error("a symlink was followed")
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Inputs and orphans stay unless asked for.
func TestPruneKeepsInputsAndOrphansByDefault(t *testing.T) {
	m := pruneManager(t)
	put(t, filepath.Join(m.Dirs.Inputs, "unused.csv"), "x", 1000)
	put(t, filepath.Join(m.Dirs.Outputs, "orphan.csv"), "x", 1000)
	before := tree(t, m)
	if res := mustPrune(t, m, PruneOptions{OlderThan: 90 * pruneDay}); res.Reclaimed() || !slices.Equal(tree(t, m), before) {
		t.Fatalf("res %+v", res)
	}
}

// Below the size threshold no job or file goes, but the cache is compacted.
func TestPruneSizeThreshold(t *testing.T) {
	m := pruneManager(t, Job{ID: "gone", Status: StatusCompleted, FinishedAt: stamp(100)})
	putCacheRow(t, m)
	put(t, filepath.Join(m.Dirs.Outputs, "orphan.csv"), strings.Repeat("x", 1000), 100)
	// Outputs on another disk still count; links inside do not.
	elsewhere := filepath.Join(t.TempDir(), "outputs")
	if err := os.Rename(m.Dirs.Outputs, elsewhere); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, m.Dirs.Outputs); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(m.Dirs.Inputs, BreakdownCacheDirname, "a.csv.json"), "12345", 1)
	if err := os.Symlink(m.Dirs.CachePath(), filepath.Join(m.Dirs.Inputs, "link.csv")); err != nil {
		t.Fatal(err)
	}
	state, err := os.Stat(m.Dirs.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	size := state.Size() + 1000 + 5

	opts := PruneOptions{OlderThan: 90 * pruneDay, IncludeOrphans: true, IncludeInputs: true, VacuumCache: true, CacheTTL: pruneDay, MinManagedBytes: size}
	res := mustPrune(t, m, opts)
	if !res.SkippedBelowThreshold || res.ManagedBytes != size || res.JobsRemoved+res.OrphanFilesRemoved+res.SidecarsRemoved != 0 ||
		res.CacheRowsPurged != 1 || jobIDs(m) != "gone" {
		t.Fatalf("at the threshold (%d): %+v", size, res)
	}
	opts.MinManagedBytes = size - 1
	if res := mustPrune(t, m, opts); res.SkippedBelowThreshold || res.JobsRemoved != 1 || res.OrphanFilesRemoved != 1 {
		t.Fatalf("over it: %+v", res)
	}
	opts.MinManagedBytes = -1
	if _, err := m.Prune(context.Background(), opts); err == nil {
		t.Fatal("accepted a negative threshold")
	}
}

func TestPruneSaveFailureDeletesNothing(t *testing.T) {
	m := pruneManager(t, Job{ID: "gone", Status: StatusCompleted, FinishedAt: stamp(100)})
	fillJobFiles(t, m, "gone", 100)
	// A directory in the way of the temp file makes save fail, as root too.
	if err := os.MkdirAll(filepath.Join(m.Dirs.StatePath()+".tmp", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	before := tree(t, m)
	_, err := m.Prune(context.Background(), PruneOptions{OlderThan: 0, IncludeInputs: true, IncludeOrphans: true})
	if !errors.Is(err, ErrNotSaved) {
		t.Fatalf("err = %v", err)
	}
	if jobIDs(m) != "gone" || !slices.Equal(tree(t, m), before) {
		t.Fatal("a prune that could not be saved changed something")
	}
}

// With _jobs.json unreadable every file looks orphaned: nothing may go.
func TestPruneRefusesWhenTheJobTableDidNotLoad(t *testing.T) {
	m := pruneManager(t)
	put(t, filepath.Join(m.Dirs.Outputs, "a_output.csv"), "paid for", 1000)
	put(t, m.Dirs.StatePath(), "{broken", 0)
	m.Load()
	if _, err := m.Prune(context.Background(), PruneOptions{IncludeOrphans: true}); err == nil {
		t.Fatal("pruned without a job table")
	}
	if _, err := os.Stat(filepath.Join(m.Dirs.Outputs, "a_output.csv")); err != nil {
		t.Fatal(err)
	}
	if _, err := pruneManager(t).Prune(context.Background(), PruneOptions{OlderThan: -1}); err == nil {
		t.Fatal("accepted a negative age")
	}
}

func putCacheRow(t *testing.T, m *Manager) {
	t.Helper()
	st, err := cache.Open(m.Dirs.CachePath(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(context.Background(), cache.Entry{ContentType: cache.TypeWebsite, Identifier: "a.com",
		Content: strings.Repeat("x", 30000), UpdatedAt: time.Now().Add(-100 * pruneDay)}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPruneLeavesTheCacheToARunningJob(t *testing.T) {
	m := pruneManager(t, Job{ID: "r", Status: StatusRunning})
	putCacheRow(t, m)
	opts := PruneOptions{VacuumCache: true, CacheTTL: 30 * pruneDay, DryRun: true}
	if res := mustPrune(t, m, opts); res.CacheSkippedBusy || res.CacheRowsPurged != 1 || res.CacheBytesBefore == 0 {
		t.Fatalf("dry run: %+v", res)
	}
	opts.DryRun = false
	if res := mustPrune(t, m, opts); !res.CacheSkippedBusy || res.CacheRowsPurged != 0 {
		t.Fatalf("busy: %+v", res)
	}
	m.jobs["r"].Status = StatusCompleted
	m.jobs["r"].FinishedAt = stamp(0)
	if res := mustPrune(t, m, opts); res.CacheSkippedBusy || res.CacheRowsPurged != 1 || !res.CacheVacuumed || res.CacheBytesAfter >= res.CacheBytesBefore {
		t.Fatalf("idle: %+v", res)
	}
}

// No job starts while the cache is being rewritten; it starts right after.
func TestNoJobStartsWhileCompacting(t *testing.T) {
	home, exe := fakeRunner(t, "exit 0")
	m := NewManager(home)
	m.Executable = exe
	_ = m.Dirs.Ensure()
	m.compacting = true
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	job, err := m.Create(NewJob{InputFile: "a.csv", Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if j, _ := m.Get(job.ID); j.Status != StatusQueued {
		t.Fatalf("job is %s during compaction", j.Status)
	}
	m.mu.Lock()
	m.compacting = false
	m.mu.Unlock()
	m.signal()
	waitFor(t, m, job.ID, StatusCompleted)
}

// Prune runs beside a live queue (for the race detector).
func TestPruneBesideARunningQueue(t *testing.T) {
	home, exe := fakeRunner(t, "exit 0")
	m := NewManager(home)
	m.Executable = exe
	_ = m.Dirs.Ensure()
	putCacheRow(t, m)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	pruned := make(chan struct{})
	go func() {
		defer close(pruned)
		for range 20 {
			_, _ = m.Prune(ctx, PruneOptions{OlderThan: time.Hour, IncludeInputs: true, IncludeOrphans: true, VacuumCache: true})
		}
	}()
	var last *Job
	for range 5 {
		j, err := m.Create(NewJob{InputFile: "a.csv", Mode: "auto"})
		if err != nil {
			t.Fatal(err)
		}
		last = j
	}
	<-pruned
	waitFor(t, m, last.ID, StatusCompleted)
}

func TestServeLockIsExclusive(t *testing.T) {
	d := pruneManager(t).Dirs
	release, err := d.LockServe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.LockServe(); !errors.Is(err, ErrServeLocked) {
		t.Fatalf("second lock: %v", err)
	}
	release()
	again, err := d.LockServe()
	if err != nil {
		t.Fatal(err)
	}
	again()
}

// Uploading a file again renews it, so it is not pruned as old.
func TestStoreUniqueInputRenewsAnIdenticalFile(t *testing.T) {
	m := pruneManager(t)
	path := filepath.Join(m.Dirs.Inputs, "a.csv")
	put(t, path, "same", 400)
	name, err := StoreUniqueInput(m.Dirs.Inputs, "a.csv", []byte("same"))
	st, serr := os.Stat(path)
	if err != nil || serr != nil || name != "a.csv" || time.Since(st.ModTime()) > time.Hour {
		t.Fatalf("name %q err %v, mtime %v", name, err, st.ModTime())
	}
}

// A pruning waits for an upload that is being queued, even one that began
// first, then finds the file in use.
func TestPruneWaitsForAnInputBeingQueued(t *testing.T) {
	m := pruneManager(t)
	path := filepath.Join(m.Dirs.Inputs, "a.csv")
	put(t, path, "same", 400)
	release := m.HoldInputs()
	pruned := make(chan error, 1)
	go func() {
		_, err := m.Prune(context.Background(), PruneOptions{IncludeInputs: true, Now: func() time.Time { return time.Now().Add(time.Hour) }})
		pruned <- err
	}()
	select {
	case <-pruned:
		t.Fatal("pruned inputs while one was being queued")
	case <-time.After(50 * time.Millisecond):
	}
	name, err := StoreUniqueInput(m.Dirs.Inputs, "a.csv", []byte("same"))
	if err != nil || name != "a.csv" {
		t.Fatalf("stored %q, %v", name, err)
	}
	if _, err := m.Create(NewJob{InputFile: name, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-pruned; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the queued job lost its input: %v", err)
	}
}

// Many uploads reuse old identical files while prunings run throughout.
func TestReusedInputsSurviveConcurrentPrunes(t *testing.T) {
	m := pruneManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_, _ = m.Prune(ctx, PruneOptions{OlderThan: 90 * pruneDay, IncludeInputs: true})
		}
	}()
	defer func() { cancel(); <-done }()
	var uploads sync.WaitGroup
	for w := range 4 {
		uploads.Go(func() {
			for i := range 50 {
				file := fmt.Sprintf("f%d-%d.csv", w, i)
				path := filepath.Join(m.Dirs.Inputs, file)
				old := pruneNow.Add(-400 * pruneDay)
				_ = os.WriteFile(path, []byte("same"), 0o600)
				_ = os.Chtimes(path, old, old)
				release := m.HoldInputs()
				name, err := StoreUniqueInput(m.Dirs.Inputs, file, []byte("same"))
				if err == nil {
					_, err = m.Create(NewJob{InputFile: name, Mode: "auto"})
				}
				release()
				if err != nil {
					t.Error(err)
				} else if _, err := os.Stat(filepath.Join(m.Dirs.Inputs, name)); err != nil {
					t.Errorf("the queued job lost its input: %v", err)
				}
			}
		})
	}
	uploads.Wait()
}

// One record Load has to skip makes the table incomplete: its files, and its
// input, would look unused. The other jobs load as ever.
func TestPruneRefusesWhenAJobRecordWasSkipped(t *testing.T) {
	const good = `{"id": "good", "input_file": "good.csv", "mode": "auto", "status": "completed", "created_at": "2020-01-01T00:00:00.000000+00:00"}`
	for name, tc := range map[string]struct {
		record string
		refuse bool
	}{
		"wrong type":   {`{"id": "lost", "input_file": "lost.csv", "mode": "auto", "status": "paused", "paused_seconds": "12"}`, true},
		"unknown mode": {`{"id": "lost", "input_file": "lost.csv", "mode": "newer", "status": "paused"}`, true},
		"readable":     {`{"id": "lost", "input_file": "lost.csv", "mode": "auto", "status": "paused"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			m := pruneManager(t)
			put(t, m.Dirs.StatePath(), `{"jobs": [`+tc.record+`, `+good+`]}`, 0)
			lost := []string{filepath.Join(m.Dirs.Outputs, "lost_output.csv"), filepath.Join(m.Dirs.Inputs, "lost.csv")}
			for _, path := range lost {
				put(t, path, "x", 400)
			}
			m.Load()
			if _, ok := m.Get("good"); !ok {
				t.Fatal("the readable job did not load")
			}
			before := tree(t, m)
			_, err := m.Prune(context.Background(), PruneOptions{OlderThan: 90 * pruneDay, IncludeOrphans: true, IncludeInputs: true})
			if (err != nil) != tc.refuse {
				t.Fatalf("err = %v, want a refusal: %v", err, tc.refuse)
			}
			if _, ok := m.Get("good"); ok != tc.refuse || tc.refuse && !slices.Equal(tree(t, m), before) {
				t.Fatal("a refused prune changed something, or an allowed one did nothing")
			}
			for _, path := range lost {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("the skipped job lost a file: %v", err)
				}
			}
		})
	}
}
