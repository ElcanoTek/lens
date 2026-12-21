// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// plantTools puts env, git and bash first on the caller's PATH, each
// recording that it ran, and sets a variable of the caller's: root's tools
// must use neither.
func plantTools(t *testing.T) (ran string) {
	t.Helper()
	dir := t.TempDir()
	ran = filepath.Join(dir, "ran")
	for _, name := range []string{"env", "git", "bash"} {
		body := "#!/bin/sh\necho " + name + " >> " + ran + "\nexit 0\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("LENS_PLANTED", "from the caller")
	return ran
}

func assertNotRan(t *testing.T, ran string) {
	t.Helper()
	if raw, err := os.ReadFile(ran); err == nil {
		t.Fatalf("a tool from the caller's PATH ran as root: %s", raw)
	}
}

// TestRootToolsComeFromTheSystemPathWithAFixedEnvironment: what migration
// runs as root (systemctl, loginctl, restorecon, git, the clone's helpers)
// is found in systemPath and runs with systemEnv only, whatever PATH and
// environment it was started with.
func TestRootToolsComeFromTheSystemPathWithAFixedEnvironment(t *testing.T) {
	ran := plantTools(t)
	h := realHost{stderr: io.Discard}

	out, err := h.command("env")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(out); !slices.Equal(got, systemEnv()) {
		t.Errorf("a system tool's environment is %q, want %q", got, systemEnv())
	}

	if _, err := h.Git("", "--version"); err != nil {
		t.Fatal(err)
	}

	clone := t.TempDir()
	if err := os.MkdirAll(filepath.Join(clone, "scripts", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone, "scripts", "version.sh"), []byte("echo v2099.12.31.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := h.Describe(clone); err != nil || got != "v2099.12.31.1" {
		t.Errorf("Describe = %q, %v", got, err)
	}

	// The build helper sources the clone's deploy.sh: here, one that
	// records its environment and stops.
	envOut := filepath.Join(t.TempDir(), "build-env")
	if err := os.WriteFile(filepath.Join(clone, "scripts", "lib", "deploy.sh"), []byte("env > "+envOut+"\nexit 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h.Build(clone, filepath.Join(t.TempDir(), "tree"), strings.Repeat("a", 40), "v2099.12.31.1"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "LENS_PLANTED") || !strings.Contains(string(raw), "PATH="+systemPath+"\n") {
		t.Errorf("the build ran with the caller's environment:\n%s", raw)
	}
	assertNotRan(t, ran)
}

// TestRunRootRunsOnlyAVerifiedRelease: root runs a lens binary only as
// releases/<id>/bin/lens of a release that verifies, never a build tree or
// another program.
func TestRunRootRunsOnlyAVerifiedRelease(t *testing.T) {
	h := realHost{}
	if err := h.RunRoot(io.Discard, io.Discard, "/bin/true"); err == nil || !strings.Contains(err.Error(), "only a release's bin/lens") {
		t.Errorf("RunRoot(/bin/true) = %v", err)
	}
	tree := filepath.Join(t.TempDir(), "build", "tree", "bin", "lens")
	unsealed := filepath.Join(t.TempDir(), "releases", "v2099.12.31.1", "bin", "lens")
	for _, p := range []string{tree, unsealed} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.RunRoot(io.Discard, io.Discard, tree); err == nil || !strings.Contains(err.Error(), "only a release's bin/lens") {
		t.Errorf("RunRoot(build tree) = %v", err)
	}
	if err := h.RunRoot(io.Discard, io.Discard, unsealed); err == nil || !strings.Contains(err.Error(), "only a release that verifies") {
		t.Errorf("RunRoot(unsealed release) = %v", err)
	}
}

// TestRestoreconStopsWhenItCannotTellWhetherSELinuxToolsExist: only a box
// without restorecon in any system folder skips the relabel. A folder that
// cannot be read (here a file where a folder should be: ENOTDIR, root or
// not) or a restorecon that is not an executable file is an error, never
// "nothing to relabel".
func TestRestoreconStopsWhenItCannotTellWhetherSELinuxToolsExist(t *testing.T) {
	old := toolDirs
	t.Cleanup(func() { toolDirs = old })
	empty, notDir, plain := t.TempDir(), filepath.Join(t.TempDir(), "file"), t.TempDir()
	if err := os.WriteFile(notDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plain, "restorecon"), []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := realHost{}
	toolDirs = []string{empty}
	if err := h.Restorecon(false, "/nonexistent"); err != nil {
		t.Errorf("no restorecon anywhere: %v, want nothing to relabel", err)
	}
	for _, dirs := range [][]string{{empty, notDir}, {plain}} {
		toolDirs = dirs
		if err := h.Restorecon(false, "/nonexistent"); err == nil || !strings.Contains(err.Error(), "looking for restorecon") {
			t.Errorf("tool folders %q: %v, want an error", dirs, err)
		}
	}
}
