// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ElcanoTek/lens/internal/runner/runnertest"
	"github.com/ElcanoTek/lens/internal/trust"
)

// The new layout's unit is lens.service without the *Directory= directives:
// systemd's StateDirectory= chowns /var/lib/lens recursively as root on every
// start, following whatever the service planted there. Every other line is
// lens.service's own.
func TestLayout2UnitIsLensServiceWithoutStateDirectory(t *testing.T) {
	old, unit := read(t, "deploy/lens.service"), read(t, "deploy/lens-layout2.service")
	directive := func(line string) string {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			return ""
		}
		return line
	}
	var want, got []string
	for _, line := range strings.Split(old, "\n") {
		if d := directive(line); d != "" && !strings.HasPrefix(d, "StateDirectory") {
			want = append(want, d)
		}
	}
	for _, line := range strings.Split(unit, "\n") {
		d := directive(line)
		for _, bad := range []string{"StateDirectory", "CacheDirectory", "LogsDirectory", "ConfigurationDirectory", "RuntimeDirectory"} {
			if strings.HasPrefix(d, bad) {
				t.Errorf("lens-layout2.service has %s", d)
			}
		}
		if d != "" {
			got = append(got, d)
		}
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("lens-layout2.service drifted from lens.service:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Both root scripts decide the layout once, from bash before a binary exists;
// on the new layout they take the release-folder path (scripts/lib/layout2.sh)
// and leave before every old-layout step, which keeps main's code and only
// asks the verified binary to confirm the old answer.
func TestRootScriptsGateTheNewLayout(t *testing.T) {
	for script, wants := range map[string][]string{
		"scripts/update.sh": {
			`lens_layout2_home "$APP_DIR" || layout_rc=$?`,
			`export LENS_RELEASE_NEED_LAYOUT2=1`,
			`"$CUR_BIN" internal check-trusted-tree "$SRC_DIR"`,
			`if [[ "$NEW_LAYOUT" != 1 ]]; then ensure_auth_pubkey; fi`,
			`if [[ "$NEW_LAYOUT" != 1 ]]; then ensure_rootless_podman; fi`,
			`lens_l2_stage "$staged_bin" "$APP_DIR" "$release_id" "$SRC_DIR" "$after_sha" "$staged_bin"`,
			`bash "$APP_DIR/releases/$release_id/scripts/update.sh" --repo "$SRC_DIR"`,
			`ensure_auth_pubkey_root "$NEW_BIN"`,
			`"$NEW_BIN" internal migrate-access-db --app-dir "$APP_DIR" --state-dir "$STATE_DIR" --user "$APP_USER"`,
			`if lens_new_layout "$PRIV_DIR/lens" "$APP_DIR"; then` + "\n  die",
		},
		"scripts/bootstrap.sh": {
			`lens_layout2_home "$APP_DIR" || layout_rc=$?`,
			`exec env -u SRC_DIR LENS_BOOTSTRAP_IN_CLONE=1 bash "$INSTALL_SRC_DIR/scripts/bootstrap.sh" "$@"`,
			`export LENS_RELEASE_NEED_LAYOUT2=1`,
			`lens_l2_stage "$staged_bin" "$HOME_DIR" "$release_id" "$INSTALL_SRC_DIR" "$deploy_sha" "$staged_bin"`,
			`"$LENS_BIN" internal migrate-access-db --app-dir "$APP_DIR" --state-dir "$STATE_DIR" --user "$APP_USER"`,
			`LENS_APP_USER="$APP_USER" "$LENS_BIN" env set "$ENV_FILE"`,
			`install -m 0644 "$PRIV_DIR/tree/deploy/lens.service" /etc/systemd/system/lens.service`,
			`if lens_new_layout "$PRIV_DIR/lens" "$APP_DIR"; then` + "\n  die",
		},
	} {
		src := read(t, script)
		for _, want := range wants {
			if !strings.Contains(src, want) {
				t.Errorf("%s lost %q", script, want)
			}
		}
	}
	// The new layout leaves update.sh before the old path's first step.
	src := read(t, "scripts/update.sh")
	if exit, old := strings.Index(src, "  exit 0\nfi\n\nstep \"2/4  Building staging release\""), strings.Index(src, `STAGING="$(mktemp -d`); exit < 0 || old < exit {
		t.Error("update.sh's new-layout path does not end before the old one starts")
	}
	// Bootstrap's .env chown is the old layout's only.
	src = read(t, "scripts/bootstrap.sh")
	if !strings.Contains(src, "if [[ \"$NEW_LAYOUT\" != 1 ]]; then\n  chown \"$APP_USER:$APP_USER\" \"$ENV_FILE\"") {
		t.Error("bootstrap.sh chowns .env to the service on the new layout")
	}
}

func TestLensPrebinaryTrusted(t *testing.T) {
	check := func(path string) bool {
		return bash(t, `. "$1"; lens_prebinary_trusted "$2"`, []string{lib(t), path}).code == 0
	}
	if !check("/") || !check("/usr/") {
		t.Fatal("/ or /usr is not root-trusted")
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink("/usr", link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, link, filepath.Join(dir, "missing"), "usr", "/tmp", ""} {
		if check(path) {
			t.Errorf("%q passed", path)
		}
	}
}

// The deploy lock is in root's own 0700 deploy directory, never in a
// directory another account can write; a deploy directory that is a symlink
// stops the script before it locks.
func TestLensLockLivesInTheDeployDirectory(t *testing.T) {
	requireTools(t, "flock")
	dir := t.TempDir()
	script := filepath.Join(dir, "locked.sh")
	write(t, script, `. "$LIB"; lens_lock "$@"; echo "locked $LENS_DEPLOY_LOCKED"`+"\n", 0o755)
	deploy := filepath.Join(dir, "deploy")
	r := runCmd(t, []string{bashPath(t), script}, extend("LIB="+lib(t), "LENS_DEPLOY_TMP="+deploy, "LENS_DEPLOY_LOCKED="))
	if r.code != 0 || strings.TrimSpace(r.stdout) != "locked "+filepath.Join(deploy, "deploy.lock") {
		t.Fatalf("exit %d: %s %s", r.code, r.stdout, r.stderr)
	}
	if fi, err := os.Stat(filepath.Join(deploy, "deploy.lock")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("no lock file in the deploy directory: %v", err)
	}
	if fi, _ := os.Stat(deploy); fi.Mode().Perm() != 0o700 {
		t.Fatalf("deploy directory mode %o", fi.Mode().Perm())
	}

	target := filepath.Join(dir, "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(dir, "linked")
	if err := os.Symlink(target, linked); err != nil {
		t.Fatal(err)
	}
	r = runCmd(t, []string{bashPath(t), script}, extend("LIB="+lib(t), "LENS_DEPLOY_TMP="+linked, "LENS_DEPLOY_LOCKED="))
	if r.code == 0 || strings.Contains(r.stdout, "locked") {
		t.Fatalf("locked through a symlinked deploy directory: %s", r.stdout)
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Fatalf("the symlink's target changed: %v", entries)
	}
	if strings.Contains(read(t, "scripts/lib/deploy.sh"), "/run/lock/") {
		t.Error("deploy.sh still locks in /run/lock")
	}
}

// trustedScratch is a temp dir every component of which is root's and
// closed (outside the sticky /tmp), as the new layout's /opt/lens is. The
// check under test, lens_prebinary_trusted, must accept it.
func trustedScratch(t *testing.T) string {
	t.Helper()
	return runnertest.TrustedScratch(t, "lens-deploytest-", func(dir string) error {
		if r := bash(t, `. "$1"; lens_prebinary_trusted "$2"`, []string{lib(t), dir}); r.code != 0 {
			return fmt.Errorf("lens_prebinary_trusted exit %d: %s", r.code, r.stderr)
		}
		return nil
	})
}

// The verified binary and bash must agree about the layout. On the old
// path (bash: a home the service owns) a staged binary that reads the home
// as release folders stops the update before anything in the live tree, the
// unit or the CLI changes, and before the service stops.
func TestUpdateStopsWhenTheLayoutChecksDisagree(t *testing.T) {
	b := newUpdateBox(t)
	installedRelease(t, b.app)
	r := b.run(t, "FAKE_TRUSTED=1")
	if r.code == 0 || !strings.Contains(r.stderr, "the layout checks disagree about "+b.app+" (bash: old layout") {
		t.Fatalf("exit %d:\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if exists(b.systemctlLog) && strings.Contains(readFile(t, b.systemctlLog), "stop") {
		t.Fatalf("the service was stopped:\n%s", readFile(t, b.systemctlLog))
	}
	if readFile(t, filepath.Join(b.app, "releases", "v2026.12.20.1", "bin", "lens")) != installedLens {
		t.Fatal("the installed release changed")
	}
	b.assertPythonRelease(t)
	// The same box, with a binary that agrees (FAKE_TRUSTED unset: not
	// root-trusted), is not stopped by this check.
	if r := b.run(t); strings.Contains(r.stderr, "the layout checks disagree") {
		t.Fatalf("stopped without a disagreement:\n%s", r.stderr)
	}
}

// Bootstrap's old path asks the verified binary the same question before
// its sync: a binary that reads the home as release folders stops it before
// rsync --delete runs over the home.
func TestBootstrapStopsWhenTheLayoutChecksDisagree(t *testing.T) {
	block := between(t, read(t, "scripts/bootstrap.sh"), "# The verified binary confirms step 2's answer", "rsync -a --delete")
	app, priv := t.TempDir(), t.TempDir()
	installedRelease(t, app)
	for trusted, want := range map[string]bool{"0": false, "1": true} {
		write(t, filepath.Join(priv, "lens"), "#!/bin/sh\n[ \"$1 $2\" = \"internal check-trusted\" ] && [ "+trusted+" = 1 ]\n", 0o755)
		r := runCmd(t, []string{bashPath(t), "-euc", `. "$1"; die() { echo "DIE $*" >&2; exit 3; }; APP_DIR="$2" PRIV_DIR="$3"
` + block + `echo synced`, "test", lib(t), app, priv})
		stopped := r.code == 3 && strings.Contains(r.stderr, "DIE the layout checks disagree about "+app)
		if stopped != want || (!want && (r.code != 0 || !strings.Contains(r.stdout, "synced"))) {
			t.Fatalf("binary trusts the home: %s: exit %d\n%s\n%s", trusted, r.code, r.stdout, r.stderr)
		}
	}
}

// installedRelease puts a release folder in app, current pointing at it, as
// a completed release-folder install has: without one a root-owned home is
// not on the new layout.
func installedRelease(t *testing.T, app string) {
	t.Helper()
	write(t, filepath.Join(app, "releases", "v2026.12.20.1", "bin", "lens"), installedLens, 0o755)
	if err := os.Symlink("releases/v2026.12.20.1", filepath.Join(app, "current")); err != nil {
		t.Fatal(err)
	}
}

const installedLens = "#!/bin/sh\nexit 0\n"

// A root-owned /opt/lens that nothing has been installed in (someone ran
// mkdir, or a volume is mounted there) takes the old path, as a missing one
// does: on the new layout nothing would make the service's folders in it, so
// the service could not start. Each script's own decision line is run.
func TestAnEmptyRootOwnedHomeTakesTheOldPath(t *testing.T) {
	runnertest.RequireRoot(t)
	for _, script := range []string{"scripts/update.sh", "scripts/bootstrap.sh"} {
		app := trustedScratch(t)
		if got, r := layoutDecision(t, script, app); got != "0" {
			t.Errorf("%s: an empty root-owned home is NEW_LAYOUT=%s (%s)", script, got, r.stderr)
		}
		if err := os.Mkdir(filepath.Join(app, "lost+found"), 0o700); err != nil {
			t.Fatal(err)
		}
		if got, r := layoutDecision(t, script, app); got != "0" {
			t.Errorf("%s: a root-owned volume with only lost+found is NEW_LAYOUT=%s (%s)", script, got, r.stderr)
		}
		installedRelease(t, app)
		if got, r := layoutDecision(t, script, app); got != "1" {
			t.Errorf("%s: an installed root-owned home is NEW_LAYOUT=%s (%s)", script, got, r.stderr)
		}
	}
}

// layoutDecision runs script's own NEW_LAYOUT decision for APP_DIR=app and
// returns the answer ("" when the script stopped).
func layoutDecision(t *testing.T, script, app string) (string, result) {
	t.Helper()
	block := regexp.MustCompile(`(?ms)^NEW_LAYOUT=0\nlayout_rc=0\n.*?^esac\n`).FindString(read(t, script))
	if block == "" {
		t.Fatalf("%s has no NEW_LAYOUT decision block", script)
	}
	r := bash(t, `. "$1"; die() { echo "DIE $*" >&2; exit 3; }; APP_DIR="$2"; `+block+`printf %s "$NEW_LAYOUT"`,
		[]string{lib(t), app})
	if r.code != 0 {
		return "", r
	}
	return r.stdout, r
}

// An installed home reached through a symlink root owns is the new layout to
// bash, as it is to the Go check, so bootstrap never hands it to the service
// before the verified binary is asked.
func TestAHomeBehindARootSymlinkIsTheNewLayout(t *testing.T) {
	runnertest.RequireRoot(t)
	base := trustedScratch(t)
	home := filepath.Join(base, "data", "lens")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	installedRelease(t, home)
	if err := os.Mkdir(filepath.Join(base, "opt"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"abs": home, "rel": "../data/lens"} {
		app := filepath.Join(base, "opt", name)
		if err := os.Symlink(target, app); err != nil {
			t.Fatal(err)
		}
		if err := trust.Check(app); err != nil {
			t.Fatalf("the Go check refuses %s: %v", app, err)
		}
		for _, script := range []string{"scripts/update.sh", "scripts/bootstrap.sh"} {
			if got, r := layoutDecision(t, script, app); got != "1" {
				t.Errorf("%s: a home behind a root symlink (%s) is NEW_LAYOUT=%q (%s)", script, target, got, r.stderr)
			}
		}
	}
	// A symlink another account owns is followed by neither check.
	theirs := filepath.Join(base, "opt", "theirs")
	if err := os.Symlink(home, theirs); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(theirs, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	if trust.Check(theirs) == nil {
		t.Fatal("the Go check follows a symlink another account owns")
	}
	if r := bash(t, `. "$1"; lens_prebinary_trusted "$2"`, []string{lib(t), theirs}); r.code == 0 {
		t.Error("lens_prebinary_trusted follows a symlink another account owns")
	}
}

// A root-owned home with a release installed whose path is not root-trusted
// (here a directory on the way that its group can write) is neither layout:
// the old path would chown it to the service, so both scripts stop first.
func TestAnInstalledRootHomeOnAnUntrustedPathStopsTheDeploy(t *testing.T) {
	runnertest.RequireRoot(t)
	base := trustedScratch(t)
	loose := filepath.Join(base, "loose")
	if err := os.Mkdir(loose, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o775); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(loose, "lens")
	if err := os.Mkdir(app, 0o755); err != nil {
		t.Fatal(err)
	}
	installedRelease(t, app)
	for _, script := range []string{"scripts/update.sh", "scripts/bootstrap.sh"} {
		got, r := layoutDecision(t, script, app)
		if r.code != 3 || got != "" || !strings.Contains(r.stderr, "is root's and has a release installed") {
			t.Errorf("%s: exit %d, NEW_LAYOUT=%q, stderr %s", script, r.code, got, r.stderr)
		}
	}
	// The same home handed to the service is the old layout, as on every
	// existing box.
	if err := os.Chown(app, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{"scripts/update.sh", "scripts/bootstrap.sh"} {
		if got, r := layoutDecision(t, script, app); got != "0" {
			t.Errorf("%s: a service-owned home is NEW_LAYOUT=%q (%s)", script, got, r.stderr)
		}
	}
}

// An update begun by an older update.sh holds the old lock
// (/run/lock/lens-deploy.lock) and re-execs this one with
// LENS_DEPLOY_LOCKED=1. That flag is not this lock: the script still takes
// its own, so it cannot run alongside an update this script started.
func TestLensLockIgnoresAnOlderUpdatersFlag(t *testing.T) {
	requireTools(t, "flock")
	dir := t.TempDir()
	script := filepath.Join(dir, "locked.sh")
	write(t, script, `. "$LIB"; lens_lock "$@"; echo "ran"`+"\n", 0o755)
	deploy := filepath.Join(dir, "deploy")
	if err := os.Mkdir(deploy, 0o700); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(deploy, "deploy.lock")
	// Another update holds this script's lock.
	r := runCmd(t, []string{bashPath(t), "-c", `exec 9>"$1"; flock -n 9 || exit 9; LENS_DEPLOY_LOCKED=1 bash "$2"`, "hold", lock, script},
		extend("LIB="+lib(t), "LENS_DEPLOY_TMP="+deploy))
	if r.code != 75 || strings.Contains(r.stdout, "ran") {
		t.Fatalf("ran under an older updater's flag while the lock was held: exit %d: %s %s", r.code, r.stdout, r.stderr)
	}
	// The flag this script's own re-exec sets is the lock it holds.
	r = runCmd(t, []string{bashPath(t), "-c", `exec 9>"$1"; flock -n 9 || exit 9; LENS_DEPLOY_LOCKED="$1" bash "$2"`, "hold", lock, script},
		extend("LIB="+lib(t), "LENS_DEPLOY_TMP="+deploy))
	if r.code != 0 || strings.TrimSpace(r.stdout) != "ran" {
		t.Fatalf("the re-exec'd script did not run: exit %d: %s %s", r.code, r.stdout, r.stderr)
	}
}

// The verified binary's answer needs an installed release too, so it agrees
// with bash about an empty home instead of stopping the deploy.
func TestLensNewLayoutNeedsAnInstalledRelease(t *testing.T) {
	dir := t.TempDir()
	yes := filepath.Join(dir, "yes")
	write(t, yes, "#!/bin/sh\nexit 0\n", 0o755)
	app := filepath.Join(dir, "app")
	check := func() int { return bash(t, `. "$1"; lens_new_layout "$2" "$3"`, []string{lib(t), yes, app}).code }
	if err := os.Mkdir(app, 0o755); err != nil {
		t.Fatal(err)
	}
	if check() == 0 {
		t.Error("an empty home is the new layout to a binary that trusts it")
	}
	installedRelease(t, app)
	if check() != 0 {
		t.Error("an installed home the binary trusts is not the new layout")
	}
}

// A root-trusted home that holds files but no bin/lens is a new-layout home
// whose release went missing, not an empty directory made by hand: both
// scripts stop instead of taking the old path. An empty home, or one with
// only lost+found, still takes the old path
// (TestAnEmptyRootOwnedHomeTakesTheOldPath).
func TestARootHomeWithFilesButNoReleaseStopsTheDeploy(t *testing.T) {
	runnertest.RequireRoot(t)
	for _, script := range []string{"scripts/update.sh", "scripts/bootstrap.sh"} {
		app := trustedScratch(t)
		write(t, filepath.Join(app, "Makefile"), "all:\n", 0o644)
		write(t, filepath.Join(app, ".env"), "AUTH_SIGNING_PUBKEY=abc\n", 0o640)
		got, r := layoutDecision(t, script, app)
		if r.code != 3 || got != "" || !strings.Contains(r.stderr, "holds files but no bin/lens") {
			t.Errorf("%s: exit %d, NEW_LAYOUT=%q, stderr %s", script, r.code, got, r.stderr)
		}
	}
	// The same home reached through a root-owned symlink (/opt/lens ->
	// /srv/lens), which the layout check follows: its files are the
	// target's, not the link's.
	base := trustedScratch(t)
	home := filepath.Join(base, "srv", "lens")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, ".env"), "AUTH_SIGNING_PUBKEY=abc\n", 0o640)
	app := filepath.Join(base, "lens")
	if err := os.Symlink(home, app); err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{"scripts/update.sh", "scripts/bootstrap.sh"} {
		got, r := layoutDecision(t, script, app)
		if r.code != 3 || got != "" || !strings.Contains(r.stderr, "holds files but no bin/lens") {
			t.Errorf("%s, behind a root symlink: exit %d, NEW_LAYOUT=%q, stderr %s", script, r.code, got, r.stderr)
		}
	}
	// The same home on a path that is not root-trusted (a directory on the
	// way its group can write): still root's, so still not the old layout,
	// as with a release installed (TestAnInstalledRootHomeOnAnUntrustedPathStopsTheDeploy).
	loose := filepath.Join(trustedScratch(t), "loose")
	if err := os.Mkdir(loose, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o775); err != nil {
		t.Fatal(err)
	}
	app = filepath.Join(loose, "lens")
	write(t, filepath.Join(app, ".env"), "AUTH_SIGNING_PUBKEY=abc\n", 0o640)
	if err := os.Chmod(app, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{"scripts/update.sh", "scripts/bootstrap.sh"} {
		got, r := layoutDecision(t, script, app)
		if r.code != 3 || got != "" || !strings.Contains(r.stderr, "holds files but no bin/lens") {
			t.Errorf("%s, on an untrusted path: exit %d, NEW_LAYOUT=%q, stderr %s", script, r.code, got, r.stderr)
		}
	}
	// The service's own home without a release (an old-layout install that
	// stopped part way) is the old layout, as on main.
	if err := os.Chown(app, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{"scripts/update.sh", "scripts/bootstrap.sh"} {
		if got, r := layoutDecision(t, script, app); got != "0" {
			t.Errorf("%s: a service-owned home without a release is NEW_LAYOUT=%q (%s)", script, got, r.stderr)
		}
	}
}
