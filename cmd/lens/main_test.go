// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// `lens token` / `lens access` must read the instance's .env even when run
// (as the service user) from a directory with no .env of its own.
func TestLoadInstanceEnvUsesAppDirNotCwd(t *testing.T) {
	app := t.TempDir()
	if err := os.WriteFile(filepath.Join(app, ".env"), []byte("LENS_API_TOKEN_DB=/srv/tokens.db\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	t.Setenv("LENS_HOME", "")
	t.Setenv("LENS_APP_DIR", app)
	t.Setenv("LENS_API_TOKEN_DB", "")
	if err := os.Unsetenv("LENS_API_TOKEN_DB"); err != nil {
		t.Fatal(err)
	}
	loadInstanceEnv()
	if got := os.Getenv("LENS_API_TOKEN_DB"); got != "/srv/tokens.db" {
		t.Fatalf("LENS_API_TOKEN_DB = %q, want the app dir's value", got)
	}
}

func TestLoadInstanceEnvPrefersLensHome(t *testing.T) {
	home, app := t.TempDir(), t.TempDir()
	_ = os.WriteFile(filepath.Join(home, ".env"), []byte("LENS_ACCESS_DB=/home.db\n"), 0o600)
	_ = os.WriteFile(filepath.Join(app, ".env"), []byte("LENS_ACCESS_DB=/app.db\n"), 0o600)
	t.Setenv("LENS_HOME", home)
	t.Setenv("LENS_APP_DIR", app)
	t.Setenv("LENS_ACCESS_DB", "")
	_ = os.Unsetenv("LENS_ACCESS_DB")
	loadInstanceEnv()
	if got := os.Getenv("LENS_ACCESS_DB"); got != "/home.db" {
		t.Fatalf("LENS_ACCESS_DB = %q, want LENS_HOME's", got)
	}
}

// Root's commands start from umask 022, whatever the caller's shell had;
// other users' commands keep theirs.
func TestSetRootUmask(t *testing.T) {
	for _, tc := range []struct {
		euid int
		want []int
	}{{0, []int{0o022}}, {1000, nil}} {
		var got []int
		setRootUmask(func() int { return tc.euid }, func(m int) int { got = append(got, m); return 0o002 })
		if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
			t.Errorf("euid %d: umask calls %o, want %o", tc.euid, got, tc.want)
		}
	}
}

// `lens internal check-trusted` is how the deploy scripts ask the T check:
// 0 only when every path is root-trusted, 1 when any is not, 2 on misuse.
func TestInternalCheckTrustedExitStatus(t *testing.T) {
	untrusted := t.TempDir() // under the world-writable temp dir, and not root's
	// A root-owned regular file every Linux host has; check-trusted-tree of
	// it is a plain path check.
	const rootFile = "/etc/passwd"
	if got := run([]string{"internal", "check-trusted", rootFile}); got != 0 {
		t.Fatalf("fixture: %s is not root-trusted on this host (%d)", rootFile, got)
	}
	for _, tc := range []struct {
		args []string
		want int
	}{
		{[]string{"internal", "check-trusted", "/"}, 0},
		{[]string{"internal", "check-trusted", "--", "/"}, 0},
		{[]string{"internal", "check-trusted", untrusted}, 1},
		{[]string{"internal", "check-trusted", "/", untrusted}, 1},
		{[]string{"internal", "check-trusted", "relative/path"}, 1},
		{[]string{"internal", "check-trusted-tree", rootFile}, 0},
		{[]string{"internal", "check-trusted-tree", "--", rootFile}, 0},
		{[]string{"internal", "check-trusted-tree", "/proc/self"}, 1},
		{[]string{"internal", "check-trusted-tree", untrusted}, 1},
		// No options: an argument that looks like one is a path, and a
		// relative one, so a variable holding "--tree" or "-x" can never
		// change what the others are checked for.
		{[]string{"internal", "check-trusted", "--tree", rootFile}, 1},
		{[]string{"internal", "check-trusted", rootFile, "--tree"}, 1},
		{[]string{"internal", "check-trusted", "--", "--tree", rootFile}, 1},
		{[]string{"internal", "check-trusted-tree", "-x", rootFile}, 1},
		{[]string{"internal", "check-trusted"}, 2},
		{[]string{"internal", "check-trusted", "--"}, 2},
		{[]string{"internal", "check-trusted-tree"}, 2},
		{[]string{"internal"}, 2},
		{[]string{"internal", "nope"}, 2},
	} {
		if got := run(tc.args); got != tc.want {
			t.Errorf("lens %v = %d, want %d", tc.args, got, tc.want)
		}
	}
}

// `lens internal prune` deletes the service's files, so root is refused (CI
// also runs this package as root); anyone else reaches lens prune itself.
func TestInternalPruneRefusesRoot(t *testing.T) {
	t.Setenv("LENS_HOME", t.TempDir()) // no managed-files: exit 1, not 2
	want := 1
	if os.Geteuid() == 0 {
		want = 2
	}
	if got := run([]string{"internal", "prune", "--offline"}); got != want {
		t.Fatalf("lens internal prune = %d, want %d", got, want)
	}
}
