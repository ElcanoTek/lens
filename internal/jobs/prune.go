// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ElcanoTek/lens/internal/cache"
	"github.com/ElcanoTek/lens/internal/progress"
)

// maxAgeDays keeps "Nd" inside time.Duration.
const maxAgeDays = 36500

// ParseAge reads an age: whole days ("30d", "0d"), "0", or anything
// time.ParseDuration takes ("24h", "30m"). A negative age is an error.
func ParseAge(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseUint(days, 10, 32)
		if err != nil || n > maxAgeDays {
			return 0, fmt.Errorf("invalid age %q: want 0d to %dd", s, maxAgeDays)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid age %q: want days (30d) or a duration (24h)", s)
	}
	if d < 0 {
		return 0, fmt.Errorf("invalid age %q: it is negative", s)
	}
	return d, nil
}

// PruneOptions choose what Prune deletes.
type PruneOptions struct {
	// OlderThan is the age a job (since it finished) or a file (since it was
	// last written) must exceed.
	OlderThan time.Duration
	// KeepRecent finished jobs, the newest ones, stay whatever their age.
	KeepRecent int
	// MinManagedBytes, when positive, leaves every job and file alone while
	// the inputs and outputs directories together hold no more than this.
	// The cache is pruned either way.
	MinManagedBytes int64
	// IncludeInputs also deletes old uploads no remaining job uses.
	IncludeInputs bool
	// IncludeOrphans also deletes old output files no remaining job owns.
	IncludeOrphans bool
	// VacuumCache also drops cache.db rows older than CacheTTL (0: none)
	// and shrinks the file.
	VacuumCache bool
	CacheTTL    time.Duration
	// DryRun reports what would be deleted and changes nothing.
	DryRun bool
	// Now overrides the manager's clock (tests).
	Now func() time.Time
}

// PruneAction is the "action" of a PruneRequest.
const PruneAction = "prune"

// PruneRequest is the spool request.json by which lens prune asks the running
// lens serve to prune. Nothing is deleted unless Apply is true.
type PruneRequest struct {
	Action        string `json:"action"`
	OlderThan     string `json:"older_than"`
	KeepRecent    int    `json:"keep_recent"`
	MinBytes      int64  `json:"min_managed_bytes"`
	IncludeInputs bool   `json:"include_inputs"`
	Orphans       bool   `json:"include_orphans"`
	Cache         bool   `json:"vacuum_cache"`
	Apply         bool   `json:"apply"`
}

// Options are the options the request asks for (without CacheTTL, which is
// the server's setting).
func (r PruneRequest) Options() (PruneOptions, error) {
	age, err := ParseAge(r.OlderThan)
	if err != nil {
		return PruneOptions{}, err
	}
	return PruneOptions{
		OlderThan: age, KeepRecent: r.KeepRecent, MinManagedBytes: r.MinBytes, IncludeInputs: r.IncludeInputs,
		IncludeOrphans: r.Orphans, VacuumCache: r.Cache, DryRun: !r.Apply,
	}, nil
}

// ParsePruneRequest reads a request strictly: a field this release does not
// know may be a limit it would ignore.
func ParsePruneRequest(raw []byte) (PruneOptions, error) {
	var r PruneRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return PruneOptions{}, fmt.Errorf("invalid prune request: %w", err)
	}
	return r.Options()
}

// PruneResult counts what Prune deleted or, in a dry run, would delete.
type PruneResult struct {
	DryRun bool `json:"dry_run"`
	// ManagedBytes is what the inputs and outputs directories held before
	// the pass. SkippedBelowThreshold says that was not more than
	// MinManagedBytes, so no job or file was considered.
	ManagedBytes          int64 `json:"managed_bytes"`
	SkippedBelowThreshold bool  `json:"skipped_below_threshold"`

	JobsRemoved        int   `json:"jobs_removed"`
	JobBytes           int64 `json:"job_bytes"`
	OrphanFilesRemoved int   `json:"orphan_files_removed"`
	OrphanBytes        int64 `json:"orphan_bytes"`
	InputsRemoved      int   `json:"inputs_removed"`
	InputBytes         int64 `json:"input_bytes"`
	// SidecarsRemoved counts leftover cache files (.breakdowns,
	// .progress-cache) whose input or progress file was already gone. Their
	// bytes are in InputBytes and OrphanBytes.
	SidecarsRemoved    int   `json:"sidecars_removed"`
	CacheRowsPurged    int64 `json:"cache_rows_purged"`
	CacheBytesBefore   int64 `json:"cache_bytes_before"`
	CacheBytesAfter    int64 `json:"cache_bytes_after"`
	CacheFreelistBytes int64 `json:"cache_freelist_bytes"`
	CacheVacuumed      bool  `json:"cache_vacuumed"`
	// CacheSkippedBusy says cache.db was left alone because a run was using
	// it.
	CacheSkippedBusy bool `json:"cache_skipped_busy"`
	// Errors are files, or the cache, that could not be pruned. Everything
	// counted above was. At most maxPruneErrors are listed.
	Errors []string `json:"errors,omitempty"`
}

const maxPruneErrors = 20

// Reclaimed reports whether the pass deleted or shrank anything.
func (r PruneResult) Reclaimed() bool {
	return r.JobsRemoved > 0 || r.OrphanFilesRemoved > 0 || r.InputsRemoved > 0 || r.SidecarsRemoved > 0 ||
		r.CacheRowsPurged > 0 || r.CacheBytesAfter < r.CacheBytesBefore
}

func (r *PruneResult) fail(err error) {
	if len(r.Errors) < maxPruneErrors {
		r.Errors = append(r.Errors, err.Error())
	}
}

// HasActiveJobs reports whether a run is, or may still be, in progress.
func (m *Manager) HasActiveJobs() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hasActive()
}

func (m *Manager) hasActive() bool {
	if len(m.running) > 0 {
		return true
	}
	for _, j := range m.jobs {
		switch j.Status {
		case StatusRunning, StatusPausing, StatusCancelling:
			return true
		}
	}
	return false
}

// Prune deletes finished jobs older than opts.OlderThan with their files
// and, as opts asks, old files no remaining job uses and the cache's expired
// rows. Jobs that are not finished, and their files, are never touched, and
// neither is a job whose finish time cannot be read. An error means nothing
// was deleted, except that a cancelled ctx may stop it part way; files that
// could not be deleted are listed in PruneResult.Errors instead.
func (m *Manager) Prune(ctx context.Context, opts PruneOptions) (PruneResult, error) {
	res := PruneResult{DryRun: opts.DryRun}
	if opts.OlderThan < 0 || opts.KeepRecent < 0 || opts.MinManagedBytes < 0 {
		return res, errors.New("prune: the age, the number of jobs to keep and the size threshold cannot be negative")
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	now := opts.Now
	if now == nil {
		now = m.Now
	}
	res.ManagedBytes = m.Dirs.managedBytes(&res)
	res.SkippedBelowThreshold = opts.MinManagedBytes > 0 && res.ManagedBytes <= opts.MinManagedBytes
	if !res.SkippedBelowThreshold {
		if err := m.pruneUnderLocks(ctx, opts, now().Add(-opts.OlderThan), &res); err != nil {
			return res, err
		}
	}
	if opts.VacuumCache && ctx.Err() == nil {
		m.pruneCache(ctx, opts, &res)
	}
	return res, ctx.Err()
}

// managedBytes is the size of every regular file under the inputs and
// outputs directories, which may themselves be symlinks to another disk; no
// symlink inside them is followed. What cannot be read is reported and not
// counted, which errs towards keeping files.
func (d Dirs) managedBytes(res *PruneResult) int64 {
	var total int64
	for _, dir := range []string{d.Inputs, d.Outputs} {
		root, err := filepath.EvalSymlinks(dir)
		if err == nil {
			err = filepath.WalkDir(root, func(_ string, e os.DirEntry, err error) error {
				if err == nil && e.Type().IsRegular() {
					var st os.FileInfo
					if st, err = e.Info(); err == nil {
						total += st.Size()
					}
				}
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					res.fail(err)
				}
				return nil
			})
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			res.fail(err)
		}
	}
	return total
}

// pruneUnderLocks waits for uploads that are being queued (HoldInputs)
// before any input is judged unused, and holds off new ones until it is done.
func (m *Manager) pruneUnderLocks(ctx context.Context, opts PruneOptions, cutoff time.Time, res *PruneResult) error {
	if opts.IncludeInputs && !opts.DryRun {
		m.inputs.Lock()
		defer m.inputs.Unlock()
	}
	return m.pruneFiles(ctx, opts, cutoff, res)
}

// pruneFiles holds m.mu throughout, so no job can be queued, started or
// deleted between deciding that a file is unused and deleting it.
func (m *Manager) pruneFiles(ctx context.Context, opts PruneOptions, cutoff time.Time, res *PruneResult) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stateErr != nil {
		// Jobs are missing from the table: their files would look orphaned.
		return fmt.Errorf("prune: %s could not be read in full, so nothing is known to be unused: %w", JobsStateFilename, m.stateErr)
	}

	doomed := m.expiredJobs(cutoff, opts.KeepRecent)
	// remaining is the table without them; m.jobs itself changes only when
	// that is saved.
	remaining := make(map[string]*Job, len(m.jobs))
	for id, j := range m.jobs {
		remaining[id] = j
	}
	for _, j := range doomed {
		delete(remaining, j.ID)
	}
	if len(doomed) > 0 && !opts.DryRun {
		// Forget the jobs durably before deleting any file, as Delete does.
		before := m.jobs
		m.jobs = remaining
		if err := m.save(); err != nil {
			m.jobs = before
			return notSaved(err)
		}
		for _, j := range doomed {
			m.removeQueued(j.ID)
			if m.current == j.ID {
				m.current = ""
			}
		}
	}
	res.JobsRemoved = len(doomed)

	p := &pruner{dirs: m.Dirs, cutoff: cutoff, dryRun: opts.DryRun, res: res, used: newUsage(remaining), seen: map[string]bool{}}
	for _, j := range doomed {
		res.JobBytes += p.jobFiles(j)
	}
	if opts.IncludeOrphans && ctx.Err() == nil {
		p.orphans()
	}
	if opts.IncludeInputs && ctx.Err() == nil {
		p.inputs()
	}
	return nil
}

// expiredJobs lists the finished jobs older than cutoff, sparing the newest
// keep finished jobs. Callers hold m.mu.
func (m *Manager) expiredJobs(cutoff time.Time, keep int) []*Job {
	type finished struct {
		job *Job
		at  time.Time
	}
	var list []finished
	for _, j := range m.jobs {
		if !IsTerminal(j.Status) {
			continue
		}
		if _, windingDown := m.running[j.ID]; windingDown {
			continue
		}
		if at, ok := finishedAt(j); ok {
			list = append(list, finished{j, at})
		}
	}
	sort.Slice(list, func(a, b int) bool {
		if !list[a].at.Equal(list[b].at) {
			return list[a].at.After(list[b].at)
		}
		return list[a].job.ID > list[b].job.ID
	})
	var out []*Job
	for i, f := range list {
		if i >= keep && f.at.Before(cutoff) {
			out = append(out, f.job)
		}
	}
	return out
}

// finishedAt is when a job finished, or was created when it records no
// finish. A finish time that does not parse gives no answer, rather than the
// (older) creation time.
func finishedAt(j *Job) (time.Time, bool) {
	stamp := j.FinishedAt
	if stamp == "" {
		stamp = j.CreatedAt
	}
	at, err := time.Parse(time.RFC3339Nano, stamp)
	return at, err == nil
}

// pruneCache compacts cache.db. It runs without m.mu, since rewriting a
// large file takes a while, and keeps jobs from starting meanwhile.
func (m *Manager) pruneCache(ctx context.Context, opts PruneOptions, res *PruneResult) {
	if !opts.DryRun {
		m.mu.Lock()
		if m.compacting || m.hasActive() {
			m.mu.Unlock()
			res.CacheSkippedBusy = true
			return
		}
		m.compacting = true
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			m.compacting = false
			m.mu.Unlock()
			m.signal()
		}()
	}
	c, err := cache.Compact(ctx, m.Dirs.CachePath(), opts.CacheTTL, opts.DryRun)
	if err != nil {
		res.fail(err)
	}
	res.CacheRowsPurged, res.CacheVacuumed = c.RowsPurged, c.Vacuumed
	res.CacheBytesBefore, res.CacheBytesAfter, res.CacheFreelistBytes = c.BytesBefore, c.BytesAfter, c.FreelistBytes
}

// usage is what the remaining jobs own.
type usage struct {
	ids     map[string]bool
	inputs  map[string]bool
	outputs map[string]bool
}

func newUsage(jobs map[string]*Job) usage {
	u := usage{ids: map[string]bool{}, inputs: map[string]bool{}, outputs: map[string]bool{
		JobsStateFilename: true, JobsStateFilename + progress.TempSuffix: true,
	}}
	for id, j := range jobs {
		u.ids[id] = true
		u.inputs[j.InputFile] = true
		for _, name := range []string{j.OutputFile, j.ProgressFile, j.LogFile} {
			if name != "" {
				u.outputs[name] = true
				u.outputs[name+progress.TempSuffix] = true
			}
		}
	}
	return u
}

// output reports whether a remaining job owns an output file. Besides the
// names a job records it owns every "<id>_..." and "<id>....": a job records
// its files only once its process has started, and writes others beside them.
func (u usage) output(name string) bool {
	if u.outputs[name] {
		return true
	}
	for i, c := range name {
		if (c == '_' || c == '.') && u.ids[name[:i]] {
			return true
		}
	}
	return false
}

// pruner deletes files, or in a dry run measures them.
type pruner struct {
	dirs   Dirs
	cutoff time.Time
	dryRun bool
	res    *PruneResult
	used   usage
	// seen holds the output names already handled with their job, so a dry
	// run (which leaves them there) does not count them again as orphans.
	seen map[string]bool
}

// remove deletes path when it is a regular file, never following a symlink,
// and reports its size and whether it is gone (or, in a dry run, would be).
func (p *pruner) remove(path string) (size int64, ok bool) {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return 0, false
	}
	if !p.dryRun {
		if err := os.Remove(path); err != nil {
			p.res.fail(err)
			return 0, false
		}
	}
	return st.Size(), true
}

// output deletes one output file with its progress sidecar.
func (p *pruner) output(name string) (size int64, ok bool) {
	path := filepath.Join(p.dirs.Outputs, name)
	size, ok = p.remove(path)
	if !ok || !strings.HasSuffix(name, "_progress.json") {
		return size, ok
	}
	if isDir(filepath.Dir(progressSidecarPath(path))) {
		sidecar, _ := p.remove(progressSidecarPath(path))
		size += sidecar
	}
	if !p.dryRun {
		RemoveProgressCache(path) // the copy in memory
	}
	return size, true
}

// jobFiles deletes a pruned job's files: the ones it records, and the ones
// `lens run` was told to write for its id.
func (p *pruner) jobFiles(j *Job) int64 {
	var total int64
	for _, name := range []string{
		j.OutputFile, j.ProgressFile, j.LogFile,
		j.ID + "_output.csv", j.ID + "_progress.json", j.ID + ".log",
		j.ID + "_output.csv.categories.json",
	} {
		if name == "" {
			continue
		}
		for _, n := range []string{name, name + progress.TempSuffix} {
			if p.seen[n] || p.used.output(n) {
				continue
			}
			p.seen[n] = true
			size, _ := p.output(n)
			total += size
		}
	}
	return total
}

// orphans deletes old output files no remaining job owns, and progress
// sidecars whose progress file is gone.
func (p *pruner) orphans() {
	for _, name := range p.oldFiles(p.dirs.Outputs) {
		if p.seen[name] || p.used.output(name) {
			continue
		}
		if size, ok := p.output(name); ok {
			p.res.OrphanFilesRemoved++
			p.res.OrphanBytes += size
		}
	}
	p.res.OrphanBytes += p.sidecars(p.dirs.Outputs, ProgressCacheDirname)
}

// inputs deletes old uploads no remaining job uses, with their breakdowns,
// and breakdowns whose upload is gone.
func (p *pruner) inputs() {
	breakdowns := filepath.Join(p.dirs.Inputs, BreakdownCacheDirname)
	for _, name := range p.oldFiles(p.dirs.Inputs) {
		if p.used.inputs[name] {
			continue
		}
		size, ok := p.remove(filepath.Join(p.dirs.Inputs, name))
		if !ok {
			continue
		}
		if isDir(breakdowns) {
			sidecar, _ := p.remove(filepath.Join(breakdowns, name+".json"))
			size += sidecar
		}
		p.res.InputsRemoved++
		p.res.InputBytes += size
	}
	p.res.InputBytes += p.sidecars(p.dirs.Inputs, BreakdownCacheDirname)
}

// oldFiles names the regular files in dir last written before the cutoff.
func (p *pruner) oldFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			p.res.fail(err)
		}
		return nil
	}
	var names []string
	for _, e := range entries {
		// Info is an lstat: a symlink is not a regular file.
		if st, err := e.Info(); err == nil && st.Mode().IsRegular() && st.ModTime().Before(p.cutoff) {
			names = append(names, e.Name())
		}
	}
	return names
}

// sidecars deletes the "<file>.json" entries of dir/cacheDir whose dir/<file>
// no longer exists, and old temp files a crash left there.
func (p *pruner) sidecars(dir, cacheDir string) (bytes int64) {
	cacheDir = filepath.Join(dir, cacheDir)
	if !isDir(cacheDir) {
		return 0
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		p.res.fail(err)
		return 0
	}
	for _, e := range entries {
		if owner, ok := strings.CutSuffix(e.Name(), ".json"); ok {
			if _, err := os.Lstat(filepath.Join(dir, owner)); !errors.Is(err, os.ErrNotExist) {
				continue
			}
		} else if st, err := e.Info(); err != nil || !st.ModTime().Before(p.cutoff) {
			continue // perhaps being written now
		}
		if size, ok := p.remove(filepath.Join(cacheDir, e.Name())); ok {
			p.res.SidecarsRemoved++
			bytes += size
		}
	}
	return bytes
}

// isDir reports whether path is a directory itself, not a symlink to one.
func isDir(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.IsDir()
}
