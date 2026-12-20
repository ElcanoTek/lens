// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package runnertest holds the fixtures the root-only tests of the service
// runner and its users share. A fixture skips only when what it needs is
// absent from the machine; a failure of the code under test (account
// resolution, the root-trusted check) is never a skip.
package runnertest

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
	"testing"
)

// RequireRoot skips the test unless it runs as root (CI's root step and the
// factory's container run do).
func RequireRoot(t testing.TB) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root (CI's root step; the factory's container run)")
	}
}

// RequireAccount skips the test when the machine has no account name, and
// only then: any other lookup error fails it.
func RequireAccount(t testing.TB, name string) {
	t.Helper()
	_, err := user.Lookup(name)
	var unknown user.UnknownUserError
	switch {
	case err == nil:
	case errors.As(err, &unknown):
		t.Skipf("this machine has no %s account", name)
	default:
		t.Fatalf("looking up %s: %v", name, err)
	}
}

// bases are the scratch parents tried, in order; /tmp is sticky and
// world-writable, so nothing under it is root-trusted.
var bases = []string{"/run", "/var/cache", "/opt"}

// TrustedScratch makes a 0755 temp dir, removed after the test, under the
// first base whose every component from / a plain lstat shows to be a real
// directory owned by root and closed to group and others. It skips only when
// no base looks like that. Then check, the root-trusted check under test,
// must accept the dir, or the test fails.
func TrustedScratch(t testing.TB, prefix string, check func(string) error) string {
	t.Helper()
	for _, base := range bases {
		if !looksRootsOwn(base) {
			continue
		}
		dir, err := os.MkdirTemp(base, prefix)
		if err != nil {
			t.Fatalf("scratch dir in %s: %v", base, err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // the service account must enter it
			t.Fatal(err)
		}
		if err := check(dir); err != nil {
			t.Fatalf("%s, root's own 0755 dir under %s, is not root-trusted: %v", dir, base, err)
		}
		return dir
	}
	t.Skipf("none of %v is a root-owned directory closed to group and others", bases)
	return ""
}

// looksRootsOwn is the fixture's own precondition, independent of the check
// under test: path and every parent are directories (no symlink), uid 0,
// without group or other write.
func looksRootsOwn(path string) bool {
	for p := path; ; p = filepath.Dir(p) {
		var st syscall.Stat_t
		if err := syscall.Lstat(p, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFDIR ||
			st.Uid != 0 || st.Mode&0o022 != 0 {
			return false
		}
		if p == "/" {
			return true
		}
	}
}
