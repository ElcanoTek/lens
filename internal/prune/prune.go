// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package prune is `lens prune`: delete old finished runs, output files no
// run owns, expired cache rows and, when asked, old uploads no run uses.
//
// It always runs as the service account, never root (cmd/lens hands it over
// through opscli.ServiceCommand and the runner). Normally it asks the running
// lens serve to prune, through managed-files/spool as lens submit does, so
// the one process that owns the job table changes it. With --offline it
// works on managed-files itself, holding the lock lens serve holds while it
// runs.
//
// Exit codes: 0 done, 1 refused or not everything could be pruned, 2 usage
// error or the service did not answer.
package prune

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ElcanoTek/lens/internal/config"
	"github.com/ElcanoTek/lens/internal/jobs"
	"github.com/ElcanoTek/lens/internal/opscli"
)

const usage = `usage: lens prune [--older-than AGE] [--keep-recent N] [--if-over-gb GB]
                  [--include-inputs] [--no-orphans] [--no-cache]
                  [--dry-run | --yes] [--offline] [--json]

Deletes finished runs older than AGE with their files, output files that old
which no run owns, and expired rows of the result cache. Without --yes it only
reports what it would delete. Uploaded inputs are kept unless --include-inputs.

  --older-than AGE   e.g. 90d, 14d, 24h (default: config.json's
                     job_retention_days, or 90d where that is 0)
  --keep-recent N    keep at least the N newest finished runs (default 0)
  --if-over-gb GB    delete runs and files only while managed-files/inputs and
                     outputs together hold more than GB (default 0: always)
  --include-inputs   also delete uploads that old which no remaining run uses
  --no-orphans       leave output files no run owns
  --no-cache         leave cache.db alone
  --dry-run          only report (the default)
  --yes              delete
  --offline          work on managed-files directly while lens.service is stopped
  --json             print the result as JSON
`

const (
	answerTimeout = 20 * time.Second
	pollInterval  = 200 * time.Millisecond
)

// command is one run of lens prune.
type command struct {
	home           string
	stdout, stderr io.Writer
	timeout, poll  time.Duration
}

// Main runs `lens prune args...` on the Lens home (LENS_HOME, which the
// runner sets, else the operator's app dir) and returns the exit status.
func Main(args []string) int {
	home := strings.TrimSpace(os.Getenv("LENS_HOME"))
	if home == "" {
		home = opscli.AppDir()
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	c := &command{home: home, stdout: os.Stdout, stderr: os.Stderr, timeout: answerTimeout, poll: pollInterval}
	return c.run(ctx, args)
}

func (c *command) errorf(format string, args ...any) {
	fmt.Fprintf(c.stderr, "lens prune: "+format+"\n", args...)
}

func (c *command) run(ctx context.Context, args []string) int {
	fl := flag.NewFlagSet("lens prune", flag.ContinueOnError)
	fl.SetOutput(c.stderr)
	fl.Usage = func() { fmt.Fprint(c.stderr, usage) }
	olderThan := fl.String("older-than", "", "")
	keep := fl.Int("keep-recent", 0, "")
	overGB := fl.Float64("if-over-gb", 0, "")
	inputs := fl.Bool("include-inputs", false, "")
	noOrphans := fl.Bool("no-orphans", false, "")
	noCache := fl.Bool("no-cache", false, "")
	dryRun := fl.Bool("dry-run", false, "")
	yes := fl.Bool("yes", false, "")
	offline := fl.Bool("offline", false, "")
	asJSON := fl.Bool("json", false, "")
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	switch {
	case fl.NArg() > 0:
		c.errorf("unexpected argument: %s", fl.Arg(0))
		return 2
	case *dryRun && *yes:
		c.errorf("--dry-run and --yes contradict each other")
		return 2
	case *keep < 0:
		c.errorf("--keep-recent cannot be negative")
		return 2
	case *overGB < 0 || math.IsNaN(*overGB):
		c.errorf("--if-over-gb must be 0 or more")
		return 2
	}

	cfg := config.Load(filepath.Join(c.home, "config.json"))
	age := *olderThan
	if cfg.LoadFailed {
		// Its settings are unknown, and nothing is deleted on defaults: not
		// runs by age, nor cache rows, whose age an --older-than does not
		// say. (Without --offline the server judges the cache, by the
		// config.json it loaded.)
		var need []string
		if age == "" {
			need = append(need, "--older-than (job_retention_days is unknown)")
		}
		if *offline && !*noCache {
			need = append(need, "--no-cache (cache_ttl_days is unknown)")
		}
		if len(need) > 0 {
			c.errorf("%s; fix it, or pass %s. Nothing was deleted", strings.Join(cfg.Warnings, "; "), strings.Join(need, " and "))
			return 1
		}
	}
	if age == "" {
		days := cfg.JobRetentionDays
		if days == 0 {
			days = config.DefaultJobRetentionDays
		}
		age = config.Days(days).String()
	}
	req := jobs.PruneRequest{
		Action: jobs.PruneAction, OlderThan: age, KeepRecent: *keep, MinBytes: config.GiB(*overGB), IncludeInputs: *inputs,
		Orphans: !*noOrphans, Cache: !*noCache, Apply: *yes,
	}
	opts, err := req.Options()
	if err != nil {
		c.errorf("--older-than: %v", err)
		return 2
	}

	var res jobs.PruneResult
	if *offline {
		opts.CacheTTL = config.Days(cfg.CacheTTLDays)
		res, err = c.offline(ctx, opts)
	} else {
		res, err = c.live(ctx, req)
	}
	if err != nil {
		c.errorf("%v", err)
		if errors.Is(err, errNoAnswer) {
			return 2
		}
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(c.stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	} else {
		c.summary(res, opts)
	}
	if len(res.Errors) > 0 {
		return 1
	}
	return 0
}

// offline prunes managed-files in this process, holding lens serve's lock.
func (c *command) offline(ctx context.Context, opts jobs.PruneOptions) (jobs.PruneResult, error) {
	m := jobs.NewManager(c.home)
	base := filepath.Dir(m.Dirs.Outputs)
	if st, err := os.Stat(base); err != nil || !st.IsDir() {
		return jobs.PruneResult{}, fmt.Errorf("no managed-files directory in %s", c.home)
	}
	unlock, err := m.Dirs.LockServe()
	if errors.Is(err, jobs.ErrServeLocked) {
		return jobs.PruneResult{}, fmt.Errorf("%w; run lens prune without --offline, or lens stop first. Nothing was deleted", err)
	}
	if err != nil {
		return jobs.PruneResult{}, err
	}
	defer unlock()
	m.LoadUnsaved()
	return m.Prune(ctx, opts)
}

// errNoAnswer says the running service did not answer in time.
var errNoAnswer = errors.New("no answer from the service; is lens.service running? " +
	"The request was withdrawn, but a pruning it had already started carries on (see lens logs). " +
	"With the service stopped, use --offline")

// live asks the running lens serve to prune, through the spool.
func (c *command) live(ctx context.Context, req jobs.PruneRequest) (jobs.PruneResult, error) {
	var res jobs.PruneResult
	spool := jobs.DirsFor(c.home).Spool
	if st, err := os.Stat(spool); err != nil || !st.IsDir() {
		return res, fmt.Errorf("%s is missing; lens.service creates it when it starts", spool)
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return res, err
	}
	entry := filepath.Join(spool, "prune-"+hex.EncodeToString(suffix))
	if err := os.Mkdir(entry, 0o700); err != nil {
		return res, err
	}
	// Whatever happens, no request outlives this command.
	defer func() { _ = os.RemoveAll(entry) }()
	raw, err := json.Marshal(req)
	if err != nil {
		return res, err
	}
	tmp := filepath.Join(entry, "request.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return res, err
	}
	if err := os.Rename(tmp, filepath.Join(entry, "request.json")); err != nil {
		return res, err
	}

	deadline := time.Now().Add(c.timeout)
	for {
		raw, err = os.ReadFile(filepath.Join(entry, "result.json")) //nolint:gosec // inside our spool entry
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return res, err
		}
		if time.Now().After(deadline) {
			return res, errNoAnswer
		}
		select {
		case <-ctx.Done():
			return res, errors.New("interrupted; a pruning the service had already started carries on")
		case <-time.After(c.poll):
		}
	}
	var answer struct {
		Error string `json:"error"`
		jobs.PruneResult
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return res, fmt.Errorf("unreadable answer: %w", err)
	}
	if answer.Error != "" {
		return res, errors.New(answer.Error)
	}
	return answer.PruneResult, nil
}

func (c *command) summary(res jobs.PruneResult, opts jobs.PruneOptions) {
	verb := "Deleted"
	if res.DryRun {
		verb = "Would delete"
	}
	fmt.Fprintf(c.stdout, "Inputs and outputs hold %s.\n", jobs.FormatSize(res.ManagedBytes))
	line := func(label string, n int, bytes int64) {
		fmt.Fprintf(c.stdout, "  %-22s %6d  (%s)\n", label, n, jobs.FormatSize(bytes))
	}
	if res.SkippedBelowThreshold {
		fmt.Fprintf(c.stdout, "That is not over the --if-over-gb threshold (%s), so runs and files are kept.\n", jobs.FormatSize(opts.MinManagedBytes))
	} else {
		fmt.Fprintf(c.stdout, "%s, older than %s:\n", verb, formatAge(opts.OlderThan))
		line("finished runs", res.JobsRemoved, res.JobBytes)
		if opts.IncludeOrphans {
			line("orphaned output files", res.OrphanFilesRemoved, res.OrphanBytes)
		}
		if opts.IncludeInputs {
			line("unused inputs", res.InputsRemoved, res.InputBytes)
		}
		if res.SidecarsRemoved > 0 {
			fmt.Fprintf(c.stdout, "  %-22s %6d\n", "stale sidecar files", res.SidecarsRemoved)
		}
	}
	if opts.VacuumCache {
		switch {
		case res.CacheSkippedBusy:
			fmt.Fprintln(c.stdout, "Cache: left alone, a run is using it; try again when no run is active")
		case res.DryRun:
			fmt.Fprintf(c.stdout, "Cache: %d expired rows; %s on disk, %s of it already free inside the file\n",
				res.CacheRowsPurged, jobs.FormatSize(res.CacheBytesBefore), jobs.FormatSize(res.CacheFreelistBytes))
		default:
			fmt.Fprintf(c.stdout, "Cache: %d expired rows deleted; %s -> %s on disk\n",
				res.CacheRowsPurged, jobs.FormatSize(res.CacheBytesBefore), jobs.FormatSize(res.CacheBytesAfter))
		}
	}
	for _, e := range res.Errors {
		c.errorf("could not prune: %s", e)
	}
	if res.DryRun {
		fmt.Fprintln(c.stdout, "Dry run — nothing deleted. Re-run with --yes to apply.")
	}
}

// formatAge renders whole days as "90d" and anything else as a duration.
func formatAge(d time.Duration) string {
	const day = 24 * time.Hour
	if d%day == 0 {
		return fmt.Sprintf("%dd", d/day)
	}
	return d.String()
}
