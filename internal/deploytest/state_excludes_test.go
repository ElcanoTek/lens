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

func gitRun(t *testing.T, home, dir string, args ...string) string {
	t.Helper()
	r := runCmd(t, append([]string{"git", "-C", dir}, args...), gitEnv(home))
	if r.code != 0 {
		t.Fatalf("git %v: %+v", args, r)
	}
	return r.stdout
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
	state := append([]string{".env.local", ".env.bak", "site_analysis.log", "input.csv", "output.csv"}, instanceState...)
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

// bootstrap.sh run from a checkout other than $INSTALL_SRC_DIR seeds that
// directory by copying the tree and its .git. The seeded checkout must be
// clean, or `lens update` refuses it for "local changes"; and the source
// checkout's own instance data (its .env, config.json, uploads) stays behind.
func TestBootstrapSeedsACleanCheckoutFromAnotherCheckout(t *testing.T) {
	requireTools(t, "git", "rsync")
	home, src, dst := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "lens-src")
	tree(t, src, map[string]string{
		".gitignore":           ".env\n.env.*\n!.env.example\nconfig.json\nmanaged-files/\n",
		".env.example":         "OPENROUTER_API_KEY=\n",
		"config.json.example":  "{}\n",
		"go.mod":               "module example\n",
		"scripts/bootstrap.sh": "#!/bin/sh\n",
	})
	gitRun(t, home, src, "init", "-q", "-b", "main")
	gitRun(t, home, src, "add", "-A")
	gitRun(t, home, src, "commit", "-q", "-m", "release")
	tree(t, src, map[string]string{
		".env": "OPENROUTER_API_KEY=sk-dev", ".env.local": "dev", "config.json": "{\"dev\": 1}",
		"managed-files/results.csv": "dev",
	})

	seed := between(t, read(t, "scripts/bootstrap.sh"), `if [[ "$NEW_LAYOUT" != 1 ]] && [[ ! -d "$INSTALL_SRC_DIR/.git"`, `step "3/7`)
	r := runCmd(t, []string{bashPath(t), "-euc", `source "$1"; die() { echo "DIE $*" >&2; exit 1; }
SRC_DIR="$2" INSTALL_SRC_DIR="$3" PINNED_SRC_CHECKOUT=0 FROM_SOURCE=0 NEW_LAYOUT=0
` + seed, "test", lib(t), src, dst}, gitEnv(home))
	if r.code != 0 {
		t.Fatalf("seed: %+v", r)
	}
	// update.sh's own guard: [[ -z "$(git status --porcelain)" ]].
	if st := gitRun(t, home, dst, "status", "--porcelain"); st != "" {
		t.Errorf("seeded checkout has local changes, so lens update would refuse it:\n%s", st)
	}
	for _, name := range []string{".env", ".env.local", "config.json", "managed-files"} {
		if exists(filepath.Join(dst, name)) {
			t.Errorf("seeding copied the source checkout's %s", name)
		}
	}
}
