// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// plantedCheckout is a source checkout whose own config and .git directory
// name programs for git to run, as an account that could write the checkout
// would plant them. Every program appends its name to a canary file.
type plantedCheckout struct {
	dir, canary, oldSHA, newSHA, tag string
}

func newPlantedCheckout(t *testing.T) plantedCheckout {
	t.Helper()
	requireTools(t, "git")
	base := t.TempDir()
	c := plantedCheckout{dir: filepath.Join(base, "lens-src"), canary: filepath.Join(base, "canary"), tag: "v2026.12.17.1"}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", c.dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write(t, filepath.Join(c.dir, "scripts/version.sh"), read(t, "scripts/version.sh"), 0o755)
	write(t, filepath.Join(c.dir, "scripts/update.sh"), "old\n", 0o755)
	if r := runCmd(t, []string{"git", "init", "-q", c.dir}); r.code != 0 {
		t.Fatal(r.stderr)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "old")
	c.oldSHA = git("rev-parse", "HEAD")
	write(t, filepath.Join(c.dir, "scripts/update.sh"), "new\n", 0o755)
	git("commit", "-q", "-am", "new")
	c.newSHA = git("rev-parse", "HEAD")
	git("tag", "-a", c.tag, "-m", "release")
	git("checkout", "-q", "--detach", c.oldSHA)

	prog := func(name string) string {
		p := filepath.Join(base, "bin", name)
		write(t, p, "#!/bin/sh\necho "+name+" >> '"+c.canary+"'\ncat \"$1\" 2>/dev/null\nexit 1\n", 0o755)
		return p
	}
	// The file-system monitor git asks before status, describe --dirty, ...
	git("config", "core.fsmonitor", prog("fsmonitor"))
	// Hooks git runs on checkout and on every ref update.
	for _, hook := range []string{"post-checkout", "reference-transaction"} {
		write(t, filepath.Join(c.dir, ".git/hooks", hook), "#!/bin/sh\necho hook >> '"+c.canary+"'\n", 0o755)
	}
	// A diff driver: git diff --quiet runs its textconv to compare contents.
	write(t, filepath.Join(c.dir, ".git/info/attributes"), "* diff=planted\n", 0o644)
	git("config", "diff.planted.textconv", prog("textconv"))
	// origin as an ext:: remote, which runs a command, with the protocol
	// allowed in the checkout's own config.
	git("config", "protocol.ext.allow", "always")
	git("remote", "add", "origin", "ext::"+prog("ext"))
	// A local-path remote whose upload-pack is a planted program.
	git("remote", "add", "local", c.dir)
	git("config", "remote.local.uploadpack", prog("uploadpack"))
	return c
}

// ran returns the sorted, de-duplicated names of the planted programs that
// ran, and resets the canary.
func (c plantedCheckout) ran(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(c.canary)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(c.canary); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	var names []string
	for _, n := range strings.Fields(string(raw)) {
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

// gitSteps is every git call update.sh and bootstrap.sh make in the source
// checkout, in the form they make it. $1 is the checkout; $2 and $3 the old
// and new commits; $4 a release tag. GIT is the lens_git to use, DIFF the
// flags update.sh's diff and log calls carry, MERGE its merge's, and
// VERSION how version.sh is asked.
const gitSteps = `
R="$1" A="$2" B="$3" T="$4"
git() { $GIT "$R" "$@"; }
git rev-parse HEAD >/dev/null || true
git status --porcelain >/dev/null || true
git fetch --quiet --tags --force origin 2>/dev/null || true
git fetch --quiet --tags --force local 2>/dev/null || true
git diff $DIFF --quiet "$A" "$B" -- scripts/update.sh || true
git --no-pager log $DIFF --oneline --no-decorate "$A..$B" >/dev/null || true
git rev-list --count "$A..$B" >/dev/null || true
git merge-base --is-ancestor "$A" "$B" || true
git show-ref --quiet --verify refs/heads/main || true
git checkout --quiet -B lens-update "$A" || true
git merge $MERGE --ff-only "$B" >/dev/null || true
git checkout --quiet --detach "refs/tags/$T" || true
$VERSION describe >/dev/null 2>&1 || true
$VERSION released-at HEAD >/dev/null 2>&1 || true
`

// Root runs git in the source checkout during update and bootstrap. Nothing
// the checkout names (an fsmonitor, a hook, an ext:: remote, a textconv
// driver, an upload-pack) may run as root.
func TestDeployGitRunsNoProgramTheCheckoutNames(t *testing.T) {
	c := newPlantedCheckout(t)
	args := make([]string, 0, 5)
	args = append(args, c.dir, c.oldSHA, c.newSHA, c.tag)
	// Only the checkout's config: a developer's global core.hooksPath would
	// hide the planted hook from the unhardened run.
	isolated := extend("GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "LENS_GIT_TEST_FILE_PROTOCOL=")

	// main's deploy: lens_git without the hardening, the diff without
	// --no-textconv, version.sh found from the working directory. Every
	// planted program runs, which shows each one is live.
	mainGit := `mainGit() { command git -c "safe.directory=$1" -C "$1" "${@:2}"; }; GIT=mainGit DIFF= MERGE= VERSION="eval cd $1 && bash $1/scripts/version.sh"` + gitSteps
	if r := bash(t, mainGit, args, isolated); r.code != 0 {
		t.Fatalf("unhardened run: %+v", r)
	}
	want := []string{"ext", "fsmonitor", "hook", "textconv", "uploadpack"}
	if got := c.ran(t); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("fixture: unhardened git ran %v, want all of %v", got, want)
	}

	// Reset the checkout so the hardened run takes the same steps.
	if r := runCmd(t, []string{"git", "-C", c.dir, "-c", "core.hooksPath=/dev/null", "checkout", "-q", "--detach", c.oldSHA}); r.code != 0 {
		t.Fatal(r.stderr)
	}
	_ = c.ran(t)

	hardened := `. "$5"; cd /; GIT=lens_git DIFF="--no-ext-diff --no-textconv" MERGE=--no-stat VERSION="bash $1/scripts/version.sh --repo $1"` + gitSteps
	if r := bash(t, hardened, append(args, lib(t)), isolated); r.code != 0 {
		t.Fatalf("hardened run: %+v", r)
	}
	if got := c.ran(t); len(got) != 0 {
		t.Fatalf("root's git ran programs the checkout names: %v", got)
	}
	// The steps still did their work: HEAD moved to the tag.
	if r := runCmd(t, []string{"git", "-C", c.dir, "rev-parse", "HEAD"}); strings.TrimSpace(r.stdout) != c.newSHA {
		t.Fatalf("checkout did not happen: %+v", r)
	}
}

// update.sh's diff and log calls carry --no-ext-diff --no-textconv: git
// diff --quiet runs a textconv driver to compare contents.
func TestUpdateDiffAndLogCallsRunNoDriver(t *testing.T) {
	for _, script := range []string{"scripts/update.sh", "scripts/bootstrap.sh"} {
		for i, line := range strings.Split(read(t, script), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") {
				continue
			}
			for _, sub := range []string{"git diff ", "git log ", "git --no-pager log ", "git show ", "lens_git \"$SRC_DIR\" diff", "lens_git \"$SRC_DIR\" log"} {
				if strings.Contains(code, sub) && !strings.Contains(code, "--no-ext-diff --no-textconv") {
					t.Errorf("%s:%d runs %q without --no-ext-diff --no-textconv: %s", script, i+1, sub, code)
				}
			}
			// A merge prints a diffstat unless told not to; pull would
			// merge too, so root never pulls.
			if strings.Contains(code, "git merge ") && !strings.Contains(code, "git merge --no-stat ") {
				t.Errorf("%s:%d merges without --no-stat: %s", script, i+1, code)
			}
			if strings.Contains(code, "git pull") {
				t.Errorf("%s:%d pulls: %s", script, i+1, code)
			}
		}
	}
}

// The protocol rule holds even when the checkout's config allows a protocol
// by name: GIT_ALLOW_PROTOCOL overrides protocol.<name>.allow.
func TestDeployGitAllowsOnlyHTTPS(t *testing.T) {
	r := bash(t, `. "$1"; printf '%s|' "$GIT_ALLOW_PROTOCOL"; git config --get protocol.allow; git config --get protocol.https.allow`, []string{lib(t)},
		extend("LENS_GIT_TEST_FILE_PROTOCOL="))
	if r.code != 0 || r.stdout != "https|never\nalways\n" {
		t.Fatalf("%+v", r)
	}
	r = bash(t, `. "$1"; printf '%s|' "$GIT_ALLOW_PROTOCOL"; git config --get protocol.file.allow`, []string{lib(t)},
		extend("LENS_GIT_TEST_FILE_PROTOCOL=1"))
	if r.code != 0 || r.stdout != "https:file|always\n" {
		t.Fatalf("test override: %+v", r)
	}
}
