// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package web

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ElcanoTek/lens/internal/config"
	"github.com/ElcanoTek/lens/internal/jobs"
)

const (
	// RetentionInitialDelay is how long after startup the first automatic
	// pruning runs, and RetentionInterval the time between later ones.
	RetentionInitialDelay = time.Minute
	RetentionInterval     = 24 * time.Hour

	// serveLockWait is how long lens serve waits for the managed-files lock:
	// a lens prune --offline may still be finishing.
	serveLockWait = 10 * time.Second
)

// runRetention prunes by config.json's job_retention_days and
// job_retention_threshold_gb until ctx is done.
// Like the spool watcher it never dies: a panic in one pass is logged.
func (s *Server) runRetention(ctx context.Context) {
	timer := time.NewTimer(s.retentionDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		func() {
			defer func() {
				if p := recover(); p != nil {
					logger.Error(fmt.Sprintf("automatic pruning failed: %v", p))
				}
			}()
			s.pruneByRetention(ctx)
		}()
		timer.Reset(s.retentionInterval)
	}
}

func (s *Server) pruneByRetention(ctx context.Context) {
	res, err := s.manager.Prune(ctx, jobs.PruneOptions{
		OlderThan:       config.Days(s.cfg.JobRetentionDays),
		MinManagedBytes: config.GiB(s.cfg.JobRetentionThresholdGB),
		IncludeInputs:   s.cfg.PruneUnreferencedInputs,
		IncludeOrphans:  true,
		VacuumCache:     true,
		CacheTTL:        config.Days(s.cfg.CacheTTLDays),
	})
	if err != nil && ctx.Err() == nil {
		logger.Warn(fmt.Sprintf("Automatic pruning failed: %v", err))
	}
	logPrune("Automatic pruning", res)
}

// logPrune logs a pass that reclaimed something, and what it could not do.
func logPrune(who string, res jobs.PruneResult) {
	if res.Reclaimed() {
		logger.Info(fmt.Sprintf("%s removed %d finished jobs (%s), %d orphaned output files (%s), %d unused inputs (%s), %d stale sidecars and %d expired cache rows (cache.db %s -> %s)",
			who, res.JobsRemoved, jobs.FormatSize(res.JobBytes), res.OrphanFilesRemoved, jobs.FormatSize(res.OrphanBytes),
			res.InputsRemoved, jobs.FormatSize(res.InputBytes), res.SidecarsRemoved, res.CacheRowsPurged,
			jobs.FormatSize(res.CacheBytesBefore), jobs.FormatSize(res.CacheBytesAfter)))
	}
	if len(res.Errors) > 0 {
		logger.Warn(fmt.Sprintf("%s could not prune everything: %s", who, strings.Join(res.Errors, "; ")))
	}
}

// lockServe takes the managed-files lock for lens serve, waiting up to wait
// for a lens prune --offline to finish. It makes the directories first, as
// the lock lives there.
func lockServe(ctx context.Context, dirs jobs.Dirs, wait time.Duration) (func(), error) {
	if err := dirs.Ensure(); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		unlock, err := dirs.LockServe()
		if !errors.Is(err, jobs.ErrServeLocked) || time.Now().After(deadline) {
			return unlock, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(200 * time.Millisecond):
		}
	}
}
