// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package runner

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/ElcanoTek/lens/internal/trust"
)

// StageSelf copies the running binary into StageDir so the service account
// can execute it, and returns the copy's path and a function that removes
// it. update.sh and bootstrap.sh verify (or build) the new release binary in
// a root-only 0700 directory the service cannot enter; this is how its
// service-side steps (migrate-access-db) run that same verified binary.
//
// The running binary must itself be root-trusted. StageDir is made
// root:root 0755 when missing and refused when it is anything but a real
// directory root trusts; the copy is created O_EXCL under a random name, so
// nothing else can have opened it.
func StageSelf() (string, func(), error) {
	self, err := os.Executable()
	if err != nil {
		return "", nil, err
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return "", nil, err
	}
	return stage(self, StageDir, trust.Check)
}

func stage(src, dir string, trusted func(string) error) (string, func(), error) {
	if err := trusted(src); err != nil {
		return "", nil, fmt.Errorf("refusing to stage %s: %w", src, err)
	}
	// 0755: the service account must traverse it to execute the staged copy.
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) { //nolint:gosec // see above
		return "", nil, err
	}
	if err := trusted(dir); err != nil {
		return "", nil, fmt.Errorf("refusing to stage into %s: %w", dir, err)
	}
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // root-trusted, checked above
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = in.Close() }()
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, "lens-"+hex.EncodeToString(suffix[:]))
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o700) //nolint:gosec // fresh name in a root-trusted directory
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.Remove(path) }
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(0o755)
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}
