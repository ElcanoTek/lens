// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package jobs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ErrServeLocked says another process holds the managed-files lock.
var ErrServeLocked = errors.New("in use by a running lens serve or lens prune --offline")

// ServeLockPath is managed-files/.serve.lock. Whoever holds it owns the job
// table: lens serve for as long as it runs, or lens prune --offline.
func (d Dirs) ServeLockPath() string {
	return filepath.Join(filepath.Dir(d.Outputs), ".serve.lock")
}

// LockServe takes the lock without waiting and returns its release, or
// ErrServeLocked when another process has it. The kernel drops the lock when
// its holder exits, however it exits; the file itself stays. Job
// subprocesses do not inherit it (Go opens files close-on-exec).
func (d Dirs) LockServe() (release func(), err error) {
	path := d.ServeLockPath()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // fixed name in the Lens home
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s: %w", path, ErrServeLocked)
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() { _ = f.Close() }, nil
}
