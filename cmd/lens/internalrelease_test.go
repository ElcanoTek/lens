// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ElcanoTek/lens/internal/opscli"
	"github.com/ElcanoTek/lens/internal/release"
	"github.com/ElcanoTek/lens/internal/runner"
	"github.com/ElcanoTek/lens/internal/runner/runnertest"
	"github.com/ElcanoTek/lens/internal/trust"
)

type fakeHome struct {
	deps   homeDeps
	runs   []runner.Spec
	users  []string
	stderr bytes.Buffer
}

func newFakeHome(euid int, trusted bool, acct runner.Account) *fakeHome {
	f := &fakeHome{}
	f.deps = homeDeps{
		geteuid: func() int { return euid },
		trusted: func(string) error {
			if trusted {
				return nil
			}
			return errors.New("not root-trusted (test)")
		},
		lookup: func(name string) (runner.Account, error) {
			if name != acct.Name {
				return runner.Account{}, errors.New("unknown user")
			}
			return acct, nil
		},
		run: func(_ context.Context, user, home string, spec runner.Spec) (int, error) {
			f.users = append(f.users, user+" "+home)
			f.runs = append(f.runs, spec)
			return 0, nil
		},
		stdout: &bytes.Buffer{}, stderr: &f.stderr,
	}
	return f
}

var lensAcct = runner.Account{Name: "lens", UID: 987, GID: 986}

// `lens internal podman` runs podman, and only podman, as the service
// through the runner, with the home as HOME and a timeout.
func TestInternalPodmanRunsPodmanAsTheService(t *testing.T) {
	f := newFakeHome(0, true, lensAcct)
	if code := f.deps.podmanMain([]string{"--app-dir", "/opt/lens/", "--user", "lens", "--", "image", "exists", "x"}); code != 0 {
		t.Fatalf("exit %d: %s", code, f.stderr.String())
	}
	if len(f.runs) != 1 || f.runs[0].Binary != runner.PodmanPath || strings.Join(f.runs[0].Args, " ") != "image exists x" ||
		f.runs[0].Timeout != podmanTimeout || f.users[0] != "lens /opt/lens" {
		t.Fatalf("runs %+v users %v", f.runs, f.users)
	}
}

// Every refusal: not root, a home that is not root-trusted, an unknown or
// root service account, a relative home, no podman arguments.
func TestInternalHomeVerbsRefuse(t *testing.T) {
	root := runner.Account{Name: "root"}
	for _, tc := range []struct {
		name    string
		f       *fakeHome
		args    []string
		code    int
		message string
	}{
		{"not root", newFakeHome(1000, true, lensAcct), []string{"--app-dir", "/opt/lens", "--", "ps"}, 1, "needs root"},
		{"untrusted", newFakeHome(0, false, lensAcct), []string{"--app-dir", "/opt/lens", "--", "ps"}, 1, "not on the new layout"},
		{"unknown account", newFakeHome(0, true, lensAcct), []string{"--app-dir", "/opt/lens", "--user", "x", "--", "ps"}, 1, "missing"},
		{"root account", newFakeHome(0, true, root), []string{"--app-dir", "/opt/lens", "--user", "root", "--", "ps"}, 1, "is root"},
		{"relative home", newFakeHome(0, true, lensAcct), []string{"--app-dir", "opt/lens", "--", "ps"}, 2, "usage"},
		{"no arguments", newFakeHome(0, true, lensAcct), []string{"--app-dir", "/opt/lens"}, 2, "usage"},
	} {
		if code := tc.f.deps.podmanMain(tc.args); code != tc.code || !strings.Contains(tc.f.stderr.String(), tc.message) || len(tc.f.runs) != 0 {
			t.Errorf("%s: exit %d, runs %v, stderr %q", tc.name, code, tc.f.runs, tc.f.stderr.String())
		}
	}
	f := newFakeHome(1000, true, lensAcct)
	if code := f.deps.serviceDirsMain([]string{"--app-dir", "/opt/lens"}); code != 1 || !strings.Contains(f.stderr.String(), "needs root") {
		t.Errorf("service-dirs as non-root: exit %d %q", code, f.stderr.String())
	}
	f = newFakeHome(0, true, lensAcct)
	if code := f.deps.serviceDirsMain([]string{"--app-dir", "/opt/lens", "extra"}); code != 2 {
		t.Errorf("service-dirs with an extra argument: exit %d", code)
	}
}

// release-seal and release-verify take one absolute directory, and say why
// a release does not hold.
func TestInternalReleaseVerbs(t *testing.T) {
	var stderr bytes.Buffer
	for _, args := range [][]string{nil, {"rel"}, {"/a", "/b"}, {"--"}} {
		if code := releaseVerb("release-verify", args, &stderr); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	dir := t.TempDir()
	for name, body := range map[string]string{"bin/lens": "#!/bin/sh\n", release.LayoutFile: "2\n"} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stderr.Reset()
	if code := releaseVerb("release-seal", []string{"--", dir}, &stderr); code != 0 {
		t.Fatalf("seal: exit %d: %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, release.ManifestName)); err != nil {
		t.Fatalf("no manifest: %v", err)
	}
	if code := releaseVerb("release-seal", []string{dir}, &stderr); code != 1 || !strings.Contains(stderr.String(), "lens: ") {
		t.Fatalf("a second seal: exit %d %q", code, stderr.String())
	}
}

// R5: as root on the new layout `lens run` and `lens manage` refuse to run
// the pipeline; R1: so do they, and serve, in a folder that is not
// root-trusted (an old-layout home the service owns, /tmp), whose .env and
// config.json root would load. In a trusted folder with no release folders
// they run. lens migrate-access-db never runs as root.
func TestRootPipelineIsRefusedOnTheNewLayoutAndOffTrustedFolders(t *testing.T) {
	runnertest.RequireRoot(t)
	t.Setenv("LENS_HOME", "")
	t.Setenv("LENS_APP_DIR", t.TempDir())
	t.Chdir(t.TempDir())
	if !refuseRootPipeline("run") || !refuseRootPipeline("manage") {
		t.Fatal("the pipeline runs as root in a folder that is not root-trusted")
	}
	if code := run([]string{"serve", "--help"}); code != 2 {
		t.Fatalf("lens serve as root in an untrusted folder: exit %d, want the refusal (2)", code)
	}
	if code := run([]string{"migrate-access-db", "--help"}); code != 1 {
		t.Fatalf("lens migrate-access-db as root off the new layout: exit %d, want the refusal (1)", code)
	}
	plain := runnertest.TrustedScratch(t, "lens-plain-wd-", trust.Check)
	t.Chdir(plain)
	if refuseRootPipeline("run") {
		t.Fatal("refused in a root-trusted folder that is no Lens home")
	}
	t.Setenv("LENS_HOME", t.TempDir())
	if code := run([]string{"serve", "--help"}); code != 2 {
		t.Fatalf("lens serve as root with an untrusted LENS_HOME: exit %d, want the refusal (2)", code)
	}
	t.Setenv("LENS_HOME", "")
	home := runnertest.TrustedScratch(t, "lens-pipeline-", trust.Check)
	t.Setenv("LENS_APP_DIR", home)
	if refuseRootPipeline("run") {
		t.Fatal("refused on a trusted home without release folders")
	}
	bin := filepath.Join(home, "releases", "v2026.12.20.1", "bin", "lens")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Release folders but no current release: neither layout, so root
	// runs neither the pipeline nor submit or the migration there.
	if !refuseRootPipeline("run") || !refuseBrokenHome("submit") || !refuseBrokenHome("migrate-access-db") {
		t.Fatal("a home with release folders but no current release is not refused")
	}
	if err := os.Symlink("releases/v2026.12.20.1", filepath.Join(home, "current")); err != nil {
		t.Fatal(err)
	}
	if !refuseRootPipeline("run") || !refuseRootPipeline("manage") || refuseBrokenHome("submit") {
		t.Fatal("the pipeline runs as root on the new layout, or submit is refused there")
	}
	// Through the dispatcher: `--help` returns 0 from serve and the
	// migration when they run, and the refusal returns before either does.
	if code := run([]string{"serve", "--help"}); code != 2 {
		t.Fatalf("lens serve as root on the new layout: exit %d, want the refusal (2)", code)
	}
	if code := run([]string{"migrate-access-db", "--help"}); code != 1 {
		t.Fatalf("lens migrate-access-db as root on the new layout: exit %d, want the refusal (1)", code)
	}
	// The old layout (a home that is not root-trusted): serve runs only in
	// a trusted folder, and migrate-access-db not at all.
	t.Setenv("LENS_APP_DIR", t.TempDir())
	if run([]string{"serve", "--help"}) != 0 || run([]string{"migrate-access-db", "--help"}) != 1 {
		t.Fatal("serve --help refused in a trusted folder, or migrate-access-db ran as root, with an old-layout LENS_APP_DIR")
	}
}

// The root refusals ask about the home the command really uses, not only
// LENS_APP_DIR: serve's LENS_HOME, the pipeline's working directory, and
// the homes migrate-access-db's --env-file and --legacy name. A release home
// there is refused even when LENS_APP_DIR names an old-layout home.
func TestRootRefusalsCheckTheHomeTheCommandUses(t *testing.T) {
	runnertest.RequireRoot(t)
	t.Setenv("LENS_APP_DIR", t.TempDir())
	t.Setenv("LENS_HOME", "")
	home := runnertest.TrustedScratch(t, "lens-used-home-", trust.Check)
	bin := filepath.Join(home, "releases", "v2026.12.20.1", "bin", "lens")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("releases/v2026.12.20.1", filepath.Join(home, "current")); err != nil {
		t.Fatal(err)
	}
	migrate := []string{"migrate-access-db", "--legacy", filepath.Join(home, "data", "access.db"),
		"--env-file", filepath.Join(home, ".env"), "--help"}

	t.Setenv("LENS_HOME", home)
	if code := run([]string{"serve", "--help"}); code != 2 {
		t.Errorf("lens serve as root with LENS_HOME on the new layout: exit %d, want the refusal (2)", code)
	}
	t.Setenv("LENS_HOME", "")
	t.Chdir(home)
	if !refuseRootPipeline("run") || !refuseRootPipeline("manage") {
		t.Error("lens run or manage as root in a new-layout home's working directory is not refused")
	}
	if code := run([]string{"serve", "--help"}); code != 2 {
		t.Errorf("lens serve as root from a new-layout home: exit %d, want the refusal (2)", code)
	}
	t.Chdir(t.TempDir())
	if code := run(migrate); code != 1 {
		t.Errorf("lens migrate-access-db as root on a new-layout home's files: exit %d, want the refusal (1)", code)
	}

	// A folder below the home is still the home's (the commands walk up to
	// its .env), a relative path is the same home, and every path
	// migrate-access-db is given counts, however it is spelled.
	sub := filepath.Join(home, "managed-files")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	if !refuseRootPipeline("run") {
		t.Error("lens run as root below a new-layout home is not refused")
	}
	t.Chdir(filepath.Dir(home))
	if err := opscli.RootRefusal(filepath.Base(home)); err == nil || !strings.Contains(err.Error(), "on the new layout") {
		t.Errorf("a relative path to a new-layout home: %v", err)
	}
	t.Chdir(t.TempDir())
	elsewhere := t.TempDir()
	for _, args := range [][]string{
		{"--target", filepath.Join(home, "managed-files", "access.db"), "--legacy", filepath.Join(elsewhere, "data", "access.db"), "--env-file", filepath.Join(elsewhere, ".env")},
		{"--env-file=" + filepath.Join(home, ".env") + "/", "--legacy", filepath.Join(elsewhere, "data", "access.db")},
		{"--legacy", filepath.Join(home, "access.db"), "--env-file", filepath.Join(elsewhere, ".env")},
	} {
		if code := run(append(append([]string{"migrate-access-db"}, args...), "--help")); code != 1 {
			t.Errorf("lens migrate-access-db %v as root: exit %d, want the refusal (1)", args, code)
		}
	}

	// A broken release home in use is refused too.
	if err := os.Remove(filepath.Join(home, "current")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LENS_HOME", home)
	if code := run([]string{"serve", "--help"}); code != 2 {
		t.Errorf("lens serve as root with LENS_HOME on a broken release home: exit %d, want the refusal (2)", code)
	}
	t.Setenv("LENS_HOME", "")

	// No release home in use, in a root-trusted folder: the pipeline runs.
	// A root-owned working directory holding a file named current is not a
	// release home. migrate-access-db is root's never.
	plain := runnertest.TrustedScratch(t, "lens-plain-", trust.Check)
	if err := os.WriteFile(filepath.Join(plain, "current"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(plain)
	if refuseRootPipeline("run") || run([]string{"serve", "--help"}) != 0 {
		t.Error("refused in a working directory that is not a Lens home")
	}
	old := t.TempDir()
	if run([]string{"migrate-access-db", "--legacy", filepath.Join(old, "data", "access.db"),
		"--env-file", filepath.Join(old, ".env"), "--help"}) != 1 {
		t.Error("lens migrate-access-db ran as root on an old-layout home")
	}
}
