// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package runnertest

import (
	"errors"
	"fmt"
	"os"
	"testing"
)

// recorder is a testing.TB that records Fatal and Skip instead of stopping.
type recorder struct {
	testing.TB
	fatal, skip string
}

func (r *recorder) Helper()                        {}
func (r *recorder) Fatalf(format string, a ...any) { r.fatal = fmt.Sprintf(format, a...) }
func (r *recorder) Fatal(a ...any)                 { r.fatal = fmt.Sprint(a...) }
func (r *recorder) Skipf(format string, a ...any)  { r.skip = fmt.Sprintf(format, a...) }
func (r *recorder) Skip(a ...any)                  { r.skip = fmt.Sprint(a...) }
func (r *recorder) Cleanup(f func())               { r.TB.Cleanup(f) }

func TestRequireAccountSkipsOnlyAnAbsentAccount(t *testing.T) {
	r := &recorder{TB: t}
	RequireAccount(r, "lens-no-such-account-f133")
	if r.skip == "" || r.fatal != "" {
		t.Fatalf("absent account: skip %q fatal %q", r.skip, r.fatal)
	}
	r = &recorder{TB: t}
	RequireAccount(r, "root")
	if r.skip != "" || r.fatal != "" {
		t.Fatalf("root: skip %q fatal %q", r.skip, r.fatal)
	}
}

// A check that refuses root's own closed dir fails the test: the check under
// test regressing is never read as "no scratch space here".
func TestTrustedScratchFailsWhenTheCheckRefuses(t *testing.T) {
	RequireRoot(t)
	r := &recorder{TB: t}
	dir := TrustedScratch(r, "lens-runnertest-", func(string) error { return errors.New("broken check") })
	if r.skip != "" {
		t.Fatalf("skipped: %s", r.skip)
	}
	if r.fatal == "" {
		t.Fatalf("a refusing check was accepted for %s", dir)
	}
	r = &recorder{TB: t}
	dir = TrustedScratch(r, "lens-runnertest-", func(string) error { return nil })
	if r.fatal != "" || r.skip != "" {
		t.Fatalf("fatal %q skip %q", r.fatal, r.skip)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("scratch %s: %v %v", dir, fi, err)
	}
}
