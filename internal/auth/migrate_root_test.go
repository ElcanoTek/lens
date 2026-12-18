// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package auth

import (
	"bytes"
	"context"
	"flag"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ElcanoTek/lens/internal/runner"
	"github.com/ElcanoTek/lens/internal/trust"
)

// On the new layout migrate-access-db runs as the service through the
// runner, so whatever the service planted in its own directories, the kernel
// holds the step to the service's rights. These tests need root to switch to
// a real non-root account (nobody); CI's root step and the factory's ubi9
// container run them.

// TestMigrateHelper is `lens migrate-access-db` when the runner starts this
// test binary as a release binary; it does nothing otherwise.
func TestMigrateHelper(t *testing.T) {
	args := flag.Args()
	if len(args) == 0 || args[0] != "migrate-helper" {
		t.Skip("helper process")
	}
	os.Exit(MigrateAccessDBMain(args[1:]))
}

type serviceBox struct {
	home, bin, state, legacy, target, env string
	acct                                  runner.Account
}

func newServiceBox(t *testing.T) serviceBox {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root (CI's root step; the factory's container run)")
	}
	acct, err := runner.LookupAccount("nobody")
	if err != nil {
		t.Skipf("no nobody account: %v", err)
	}
	var home string
	for _, base := range []string{"/run", "/var/cache", "/opt"} {
		d, err := os.MkdirTemp(base, "lens-migrate-test-")
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(d) })
		if os.Chmod(d, 0o755) == nil && trust.Check(d) == nil {
			home = d
			break
		}
	}
	if home == "" {
		t.Skip("no root-trusted scratch location")
	}
	b := serviceBox{home: home, acct: acct, bin: filepath.Join(home, "releases", "r1", "bin", "lens"),
		state: filepath.Join(home, "state"), env: filepath.Join(home, ".env")}
	b.legacy, b.target = filepath.Join(home, "data", "access.db"), filepath.Join(b.state, "access.db")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(b.bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.bin, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{b.state, filepath.Dir(b.legacy)} {
		if err := os.Mkdir(d, 0o750); err != nil {
			t.Fatal(err)
		}
		b.chown(t, d)
	}
	// root:<service> 0640, as the new layout's .env is.
	if err := os.WriteFile(b.env, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(b.env, 0, int(acct.GID)); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b serviceBox) chown(t *testing.T, path string) {
	t.Helper()
	if err := os.Lchown(path, int(b.acct.UID), int(b.acct.GID)); err != nil {
		t.Fatal(err)
	}
}

// run migrates as the service through the runner and returns the exit code.
func (b serviceBox) run(t *testing.T) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code, err := runner.New("nobody", b.home).Run(context.Background(), runner.Spec{
		Binary: b.bin,
		Args: []string{"-test.run=^TestMigrateHelper$", "--", "migrate-helper", "--legacy", b.legacy,
			"--target", b.target, "--env-file", b.env, "--owner", "nobody", "--keep-env"},
		Stdout: &out, Stderr: &out,
	})
	if err != nil {
		t.Fatal(err)
	}
	return code, out.String()
}

// victim is a root-owned file the service must not change.
func victim(t *testing.T, dir string) (string, func(t *testing.T)) {
	t.Helper()
	path := filepath.Join(dir, "victim")
	if err := os.WriteFile(path, []byte("root's\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path, func(t *testing.T) {
		t.Helper()
		var st syscall.Stat_t
		if err := syscall.Stat(path, &st); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(path)
		if string(raw) != "root's\n" || st.Uid != 0 || st.Mode&0o7777 != 0o644 {
			t.Fatalf("victim changed: %q uid %d mode %o", raw, st.Uid, st.Mode&0o7777)
		}
	}
}

// access.db, or its -wal, replaced with a symlink to a root file: the step
// fails or skips, and the symlink's target is untouched.
func TestSymlinkedAccessDBLeavesItsTargetUnchanged(t *testing.T) {
	for _, name := range []string{"access.db", "access.db-wal", "access.db-shm"} {
		t.Run(name, func(t *testing.T) {
			b := newServiceBox(t)
			v, unchanged := victim(t, b.home)
			if name != "access.db" {
				walOnlyDB(t, b.target, "service-state")
				b.chown(t, b.target)
				b.chown(t, b.target+"-wal")
				if name == "access.db-wal" {
					_ = os.Remove(b.target + "-wal")
				}
			}
			link := filepath.Join(b.state, name)
			if err := os.Symlink(v, link); err != nil {
				t.Fatal(err)
			}
			b.chown(t, link)
			code, out := b.run(t)
			t.Logf("exit %d: %s", code, out)
			unchanged(t)
		})
	}
}

// The legacy data/ replaced with a symlink to a root-only directory holding a
// root-only database: root itself (the old path) would copy that database
// into the service's state directory; run as the service, nothing is copied.
func TestSymlinkedLegacyDirectoryLeaksNothing(t *testing.T) {
	b := newServiceBox(t)
	secret := filepath.Join(b.home, "root-only")
	if err := os.Mkdir(secret, 0o700); err != nil {
		t.Fatal(err)
	}
	createMarkerDB(t, filepath.Join(secret, "access.db"), "root-only-data")
	if err := os.Remove(filepath.Dir(b.legacy)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Dir(b.legacy)); err != nil {
		t.Fatal(err)
	}
	b.chown(t, filepath.Dir(b.legacy))

	// Contrast: root running the same migration reads through the link.
	if ok, err := MigrateAccessDatabase(context.Background(), b.legacy, b.target, int(b.acct.UID), int(b.acct.GID)); err != nil || !ok {
		t.Fatalf("as root: %v %v", ok, err)
	}
	if readMarker(t, b.target) != "root-only-data" {
		t.Fatal("as root: not copied, so this test proves nothing")
	}
	if err := os.Remove(b.target); err != nil {
		t.Fatal(err)
	}

	code, out := b.run(t)
	if _, err := os.Stat(b.target); !os.IsNotExist(err) {
		t.Fatalf("exit %d (%s): the service got a copy of a root-only database", code, out)
	}
}

// F2's WAL case, for real: the service's own database with a -wal and no
// -shm validates when the service runs the step.
func TestServiceMigratesItsOwnWALDatabase(t *testing.T) {
	b := newServiceBox(t)
	walOnlyDB(t, b.target, "service-wal-state")
	for _, p := range []string{b.target, b.target + "-wal"} {
		b.chown(t, p)
	}
	if code, out := b.run(t); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if readMarker(t, b.target) != "service-wal-state" {
		t.Fatal("state lost")
	}
}
