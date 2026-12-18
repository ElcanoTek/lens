// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package submit

import (
	"bytes"
	"context"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ElcanoTek/lens/internal/runner"
	"github.com/ElcanoTek/lens/internal/trust"
)

// These tests need root: they switch to a real non-root service account
// (nobody) through the real runner. CI's go job runs them in its root step,
// and the factory runs them as root in a ubi9 container.

func needRoot(t *testing.T) runner.Account {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root (CI's root step; the factory's container run)")
	}
	acct, err := runner.LookupAccount("nobody")
	if err != nil {
		t.Skipf("no nobody account: %v", err)
	}
	return acct
}

// trustedHome is a Lens home root trusts (outside the sticky /tmp), with a
// release binary that is this test binary, so the runner can start the
// service half from it.
func trustedHome(t *testing.T) (string, string) {
	t.Helper()
	var home string
	for _, base := range []string{"/run", "/var/cache", "/opt"} {
		d, err := os.MkdirTemp(base, "lens-submit-test-")
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(d) })
		if err := os.Chmod(d, 0o755); err == nil && trust.Check(d) == nil {
			home = d
			break
		}
	}
	if home == "" {
		t.Skip("no root-trusted scratch location")
	}
	bin := filepath.Join(home, "releases", "r1", "bin", "lens")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	return home, bin
}

// TestServiceHalfHelper is the service half when the runner starts this test
// binary as a release binary; it does nothing otherwise.
func TestServiceHalfHelper(t *testing.T) {
	args := flag.Args()
	if len(args) == 0 || args[0] != "submit-service-helper" {
		t.Skip("helper process")
	}
	os.Exit(NewRunner().ServiceMain(args[1:], os.Stdin))
}

// A spool the service account replaced with a symlink to a directory only
// root can write: the service half runs as the service, so the kernel stops
// it there, and the symlink's target is left exactly as it was. (On the old
// path root itself made the entry, through the symlink.)
func TestSymlinkedSpoolLeavesItsTargetUnchanged(t *testing.T) {
	acct := needRoot(t)
	home, bin := trustedHome(t)
	victim := filepath.Join(home, "victim")
	if err := os.Mkdir(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	mf := filepath.Join(home, "managed-files")
	if err := os.Mkdir(mf, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(mf, int(acct.UID), int(acct.GID)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(mf, "spool")); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(filepath.Join(mf, "spool"), int(acct.UID), int(acct.GID)); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	in := filepath.Join(dir, "sites.csv")
	mustWrite(t, in, "Domain\nexample.com\n", 0o600)
	var stream bytes.Buffer
	if code := openAndStream(selfOpener(t), in, "", &stream, io.Discard); code != 0 {
		t.Fatal("opener failed")
	}
	var out, errOut bytes.Buffer
	code, err := runner.New("nobody", home).Run(context.Background(), runner.Spec{
		Binary: bin, Args: []string{"-test.run=^TestServiceHalfHelper$", "--", "submit-service-helper", "--input", "sites.csv"},
		Stdin: &stream, Stdout: &out, Stderr: &errOut,
	})
	if err != nil {
		t.Fatal(err)
	}
	if code == 0 {
		t.Fatalf("the service half queued through a symlinked spool: %s", out.String())
	}
	if !strings.Contains(errOut.String(), "permission denied") {
		t.Fatalf("stderr %q, want the kernel's permission denied", errOut.String())
	}
	if entries, _ := os.ReadDir(victim); len(entries) != 0 {
		t.Fatalf("the symlink's target changed: %v", entries)
	}
}

// A symlink in a directory the service account owns (and so can write) is
// refused by the opener, even for root, whose rights would follow it.
func TestOpenerRefusesASymlinkInAServiceDirectory(t *testing.T) {
	acct := needRoot(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "sites.csv")
	mustWrite(t, file, "x", 0o600)
	svc := filepath.Join(dir, "service")
	if err := os.Mkdir(svc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, filepath.Join(svc, "link.csv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(svc, int(acct.UID), int(acct.GID)); err != nil {
		t.Fatal(err)
	}
	o := opener{caller: 0, privateGID: -1}
	wantRefused(t, o, filepath.Join(svc, "link.csv"), "owned by uid")
	// Even a root-owned link there is refused: the directory is the
	// service's.
	if err := os.Lchown(filepath.Join(svc, "link.csv"), 0, 0); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, o, filepath.Join(svc, "link.csv"), "owned by uid")
}

// From a root shell (`sudo -i`), the caller is root, and root's own file in
// the shared /tmp opens: /tmp is sticky, and the entries in it are root's.
func TestOpenerAcceptsARootShellTmpFile(t *testing.T) {
	needRoot(t)
	dir, err := os.MkdirTemp("/tmp", "lens-submit-root-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	file := filepath.Join(dir, "sites.csv")
	mustWrite(t, file, "Domain\n", 0o600)
	caller, err := callerOf(func(k string) string {
		return map[string]string{"SUDO_UID": "1000", "SUDO_COMMAND": "/bin/bash"}[k]
	}, "/usr/local/bin/lens", func(string) (runner.Account, error) { return runner.Account{UID: 1000}, nil })
	if err != nil || caller.UID != 0 {
		t.Fatalf("sudo -i caller %+v %v", caller, err)
	}
	f, err := opener{caller: caller.UID, privateGID: -1}.open(file)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	// A file another account planted in /tmp is not root's own: refused.
	if err := os.Chown(file, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, opener{caller: 0, privateGID: -1}, file, "not by you")
}
