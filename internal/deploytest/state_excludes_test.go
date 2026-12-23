// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gitEnv runs git with no global or system config and a fixed identity.
func gitEnv(home string) opt {
	return env("PATH="+os.Getenv("PATH"), "HOME="+home, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
}

// LENS_STATE_EXCLUDES names instance data, never release files: every file
// git tracks at the repository root must survive a copy through it, while the
// instance data the deploy scripts protect stays out.
func TestStateExclusionsKeepEveryTrackedFile(t *testing.T) {
	requireTools(t, "git", "rsync")
	// Only a tree with no git metadata at all (an exported source tarball)
	// skips; in a checkout (where .git is a directory, or a file in a
	// worktree) any git failure fails the test instead of hiding it.
	if !exists(filepath.Join(repo(t), ".git")) {
		t.Skip("not a git checkout: no .git at the repository root")
	}
	home := t.TempDir()
	r := runCmd(t, []string{"git", "-C", repo(t), "ls-files", "-z"}, gitEnv(home))
	if r.code != 0 {
		t.Fatalf("git ls-files failed in a checkout: %+v", r)
	}
	if strings.TrimRight(r.stdout, "\x00") == "" {
		t.Fatal("git ls-files listed no tracked files")
	}
	src, dst := t.TempDir(), t.TempDir()
	tracked := strings.Split(strings.TrimRight(r.stdout, "\x00"), "\x00")
	for _, name := range tracked {
		write(t, filepath.Join(src, name), "release", 0o644)
	}
	state := []string{".env.local", ".env.bak", "site_analysis.log", "input.csv", "output.csv",
		".env", ".env.shared", "config.json", "managed-files/results.csv", "data/access.db",
		".local/podman", ".config/containers", "progress.json"}
	for _, name := range state {
		write(t, filepath.Join(src, name), "operator-owned", 0o644)
	}
	if r := bash(t, `source "$1"; rsync -a "${LENS_STATE_EXCLUDES[@]}" "$2/" "$3/"`,
		[]string{lib(t), src, dst}); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	for _, name := range tracked {
		if !exists(filepath.Join(dst, name)) {
			t.Errorf("LENS_STATE_EXCLUDES drops tracked file %s", name)
		}
	}
	for _, name := range state {
		if exists(filepath.Join(dst, name)) {
			t.Errorf("LENS_STATE_EXCLUDES copies instance data %s", name)
		}
	}
}
