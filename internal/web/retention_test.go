// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ElcanoTek/lens/internal/config"
	"github.com/ElcanoTek/lens/internal/jobs"
)

const oldJobs = `{"jobs": [
 {"id": "old", "input_file": "old.csv", "mode": "auto", "status": "completed", "created_at": "2020-01-01T00:00:00.000000+00:00",
  "finished_at": "2020-01-02T00:00:00.000000+00:00", "output_file": "old_output.csv"},
 {"id": "held", "input_file": "held.csv", "mode": "auto", "status": "paused", "created_at": "2020-01-01T00:00:00.000000+00:00"}]}`

// seedOldJobs fills a home (before its server loads it) with an old finished
// job, an old paused one, and an old upload no job uses.
func seedOldJobs(t *testing.T, home string) jobs.Dirs {
	t.Helper()
	dirs := jobs.DirsFor(home)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	for path, body := range map[string]string{
		dirs.StatePath(): oldJobs,
		filepath.Join(dirs.Outputs, "old_output.csv"): "Domain\r\n",
		filepath.Join(dirs.Inputs, "unused.csv"):      "Domain\n",
		filepath.Join(dirs.Inputs, "held.csv"):        "Domain\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	return dirs
}

func withOldJobs(t *testing.T, cfg *config.Config) harnessOpt {
	return func(o *Options) {
		seedOldJobs(t, o.Home)
		o.Config = cfg
		o.RetentionInitialDelay, o.RetentionInterval = 10*time.Millisecond, 10*time.Millisecond
	}
}

func (h *harness) pruneEntry(name, body string) string {
	h.t.Helper()
	entry := filepath.Join(h.dirs.Spool, name)
	if err := os.MkdirAll(entry, 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entry, "request.json"), []byte(body), 0o600); err != nil {
		h.t.Fatal(err)
	}
	return entry
}

func pruneBody(apply bool) string {
	raw, _ := json.Marshal(jobs.PruneRequest{Action: jobs.PruneAction, OlderThan: "90d", IncludeInputs: true, Orphans: true, Cache: true, Apply: apply})
	return string(raw)
}

func TestSpoolPruneChangesTheLiveTable(t *testing.T) {
	h := newHarness(t, false, withOldJobs(t, config.Default()))
	output := filepath.Join(h.dirs.Outputs, "old_output.csv")

	entry := h.pruneEntry("prune-dry", pruneBody(false))
	h.srv.ProcessSpoolOnce()
	res := spoolResult(t, entry)
	if res["dry_run"] != true || res["jobs_removed"] != 1.0 || res["inputs_removed"] != 1.0 || len(h.jobs()) != 2 || !exists(output) {
		t.Fatalf("dry run: %v, %d jobs", res, len(h.jobs()))
	}

	entry = h.pruneEntry("prune-live", pruneBody(true))
	h.srv.ProcessSpoolOnce()
	res = spoolResult(t, entry)
	if res["dry_run"] != false || res["jobs_removed"] != 1.0 || exists(output) {
		t.Fatalf("live: %v", res)
	}
	if list := h.jobs(); len(list) != 1 || list[0].ID != "held" {
		t.Fatalf("live table: %+v", list)
	}
	state, _ := os.ReadFile(h.dirs.StatePath())
	if strings.Contains(string(state), `"old"`) || !strings.Contains(string(state), `"held"`) {
		t.Fatalf("_jobs.json: %s", state)
	}
	if exists(filepath.Join(h.dirs.Inputs, "unused.csv")) || !exists(filepath.Join(h.dirs.Inputs, "held.csv")) {
		t.Fatal("wrong inputs deleted")
	}
}

func TestSpoolPruneRefusals(t *testing.T) {
	h := newHarness(t, false, withOldJobs(t, config.Default()))
	for name, body := range map[string]string{
		"no age":         `{"action": "prune", "apply": true}`,
		"negative age":   `{"action": "prune", "older_than": "-1d", "apply": true}`,
		"negative keep":  `{"action": "prune", "older_than": "1d", "keep_recent": -1, "apply": true}`,
		"unknown field":  `{"action": "prune", "older_than": "1d", "only_failed": true, "apply": true}`,
		"unknown action": `{"action": "purge", "older_than": "1d", "apply": true}`,
		"stale":          pruneBody(true),
	} {
		entry := h.pruneEntry("prune-x", body)
		if name == "stale" {
			old := time.Now().Add(-2 * spoolPruneMaxAge)
			if err := os.Chtimes(filepath.Join(entry, "request.json"), old, old); err != nil {
				t.Fatal(err)
			}
		}
		h.srv.ProcessSpoolOnce()
		if msg, _ := spoolResult(t, entry)["error"].(string); msg == "" {
			t.Errorf("%s: accepted", name)
		}
		_ = os.RemoveAll(entry)
	}
	if len(h.jobs()) != 2 {
		t.Fatal("a refused request pruned")
	}
}

// byAge is the default configuration without its size threshold.
func byAge() *config.Config {
	cfg := config.Default()
	cfg.JobRetentionThresholdGB = 0
	return cfg
}

func TestRetentionLoopPrunesButKeepsInputs(t *testing.T) {
	h := newHarness(t, true, withOldJobs(t, byAge()))
	for deadline := time.Now().Add(10 * time.Second); len(h.jobs()) != 1; waitShort() {
		if time.Now().After(deadline) {
			t.Fatal("the retention loop never pruned")
		}
	}
	time.Sleep(50 * time.Millisecond) // a few more passes
	if !exists(filepath.Join(h.dirs.Inputs, "unused.csv")) {
		t.Fatal("an upload was deleted without prune_unreferenced_inputs")
	}
}

func TestRetentionLoopPrunesInputsWhenAsked(t *testing.T) {
	cfg := byAge()
	cfg.PruneUnreferencedInputs = true
	h := newHarness(t, true, withOldJobs(t, cfg))
	for deadline := time.Now().Add(10 * time.Second); exists(filepath.Join(h.dirs.Inputs, "unused.csv")); waitShort() {
		if time.Now().After(deadline) {
			t.Fatal("the unused upload was never pruned")
		}
	}
}

// Off below the size threshold, which the defaults set; off with 0, and off when config.json could not be read: the operator may
// have set another age, or 0.
func TestRetentionLoopOff(t *testing.T) {
	for name, body := range map[string]string{"defaults": `{}`, "zero": `{"job_retention_days": 0, "job_retention_threshold_gb": 0}`,
		"negative": `{"job_retention_days": -5, "job_retention_threshold_gb": 0}`, "broken": `{"job_retention_days": 0,}`} {
		h := newHarness(t, true, withOldJobs(t, config.Parse([]byte(body), "config.json")))
		time.Sleep(100 * time.Millisecond)
		if len(h.jobs()) != 2 {
			t.Errorf("%s: pruned", name)
		}
	}
}

func TestLockServeWaitsForAnOfflinePrune(t *testing.T) {
	dirs := jobs.DirsFor(t.TempDir())
	release, err := lockServe(context.Background(), dirs, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockServe(context.Background(), dirs, 0); err == nil {
		t.Fatal("locked twice")
	}
	time.AfterFunc(100*time.Millisecond, release)
	again, err := lockServe(context.Background(), dirs, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	again()
}

func TestServeHoldsTheLockWhileItRuns(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LENS_HOME", home)
	t.Setenv("LENS_AUTH_MODE", "elcano")
	t.Setenv("LENS_API_TOKEN_DB", filepath.Join(home, "tokens.db"))
	done, ready := make(chan int, 1), make(chan string, 1)
	go func() {
		done <- serve([]string{"--addr", "127.0.0.1:0"}, io.Discard, func(addr string) { ready <- addr })
	}()
	select {
	case <-ready:
	case code := <-done:
		t.Fatalf("serve exited %d", code)
	}
	if release, err := jobs.DirsFor(home).LockServe(); err == nil {
		release()
		t.Error("lens serve does not hold the lock")
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	if code := <-done; code != 0 {
		t.Fatalf("exit %d", code)
	}
	release, err := jobs.DirsFor(home).LockServe()
	if err != nil {
		t.Fatalf("the lock outlived lens serve: %v", err)
	}
	release()
}

// The server's cache_ttl_days is a guess when its config.json did not load.
func TestSpoolPruneRefusesTheCacheWithoutAConfig(t *testing.T) {
	h := newHarness(t, false, withOldJobs(t, config.Parse([]byte(`{"cache_ttl_days": 0,}`), "config.json")))
	entry := h.pruneEntry("prune-cache", pruneBody(true))
	h.srv.ProcessSpoolOnce()
	if msg, _ := spoolResult(t, entry)["error"].(string); !strings.Contains(msg, "--no-cache") || len(h.jobs()) != 2 {
		t.Fatalf("error %q, %d jobs", msg, len(h.jobs()))
	}
	entry = h.pruneEntry("prune-no-cache", `{"action": "prune", "older_than": "90d", "apply": true}`)
	h.srv.ProcessSpoolOnce()
	if res := spoolResult(t, entry); res["jobs_removed"] != 1.0 {
		t.Fatalf("without the cache: %v", res)
	}
}

// pruneAll prunes every unused input, whatever its age, until stop is called.
func pruneAll(m *jobs.Manager) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_, _ = m.Prune(ctx, jobs.PruneOptions{IncludeInputs: true})
		}
	}()
	return func() { cancel(); <-done }
}

// A run queued by lens submit or the dashboard never loses its input to a
// pruning that runs meanwhile.
func TestQueuedInputsSurviveAConcurrentPrune(t *testing.T) {
	h := newHarness(t, false)
	stop := pruneAll(h.srv.Manager())
	defer stop()
	const body = "Domain\nexample.com\n"
	for i := range 60 {
		h.writeInput("sites.csv", body) // an identical old upload to reuse
		entry := h.spoolEntry(fmt.Sprintf("submit-%d", i), []byte(body), nil)
		h.srv.ProcessSpoolOnce()
		if msg, failed := spoolResult(t, entry)["error"]; failed {
			t.Fatalf("submit: %v", msg)
		}
		picked := fmt.Sprintf("picked-%d.csv", i)
		h.writeInput(picked, body)
		h.postForm("/jobs", url.Values{"input_file": {picked}}) // queued, or refused as already pruned
		for _, j := range h.jobs() {
			if !exists(filepath.Join(h.dirs.Inputs, j.InputFile)) {
				t.Fatalf("round %d: queued job %s lost %s", i, j.ID, j.InputFile)
			}
			if err := h.srv.Manager().Cancel(j.ID); err != nil {
				t.Fatal(err)
			}
			// pruneAll uses OlderThan: 0, so it may already have deleted the
			// freshly-cancelled job before Delete runs.
			if err := h.srv.Manager().Delete(j.ID); err != nil && !errors.Is(err, jobs.ErrUnknownJob) {
				t.Fatal(err)
			}
		}
	}
}
