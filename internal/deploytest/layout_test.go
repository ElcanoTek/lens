// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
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

// Both root scripts decide the layout once, from bash before a binary exists,
// confirm it with the verified binary, and keep every old-layout step as it
// was behind that answer.
func TestRootScriptsGateTheNewLayout(t *testing.T) {
	for script, wants := range map[string][]string{
		"scripts/update.sh": {
			`lens_layout2_home "$APP_DIR" || layout_rc=$?`,
			`if lens_new_layout "$PRIV_DIR/lens" "$APP_DIR"; then staged_new=1; fi`,
			`if [[ "$NEW_LAYOUT" != 1 ]]; then ensure_auth_pubkey; fi`,
			`AUTH_SIGNING_PUBKEY="$pubkey_in" LENS_APP_USER="$APP_USER" "$PRIV_DIR/lens" env set "$APP_DIR/.env" AUTH_SIGNING_PUBKEY`,
			`migrate=("$PRIV_DIR/lens" internal migrate-access-db --app-dir "$APP_DIR" --state-dir "$STATE_DIR" --user "$APP_USER")`,
			`install -m 0644 "$STAGING/deploy/lens-layout2.service" "$PRIV_DIR/deploy/"`,
		},
		"scripts/bootstrap.sh": {
			`lens_layout2_home "$APP_DIR" || layout_rc=$?`,
			`if lens_new_layout "$PRIV_DIR/lens" "$APP_DIR"; then built_new=1; fi`,
			`if [[ "$NEW_LAYOUT" != 1 ]]; then chown -R "$APP_USER:$APP_USER" "$APP_DIR"; fi`,
			`"$LENS_BIN" internal migrate-access-db --app-dir "$APP_DIR" --state-dir /var/lib/lens --user "$APP_USER"`,
			`LENS_APP_USER="$APP_USER" "$LENS_BIN" env set "$ENV_FILE"`,
			`install -m 0644 "$PRIV_DIR/tree/deploy/$UNIT_SRC" /etc/systemd/system/lens.service`,
		},
	} {
		src := read(t, script)
		for _, want := range wants {
			if !strings.Contains(src, want) {
				t.Errorf("%s lost %q", script, want)
			}
		}
	}
	// Bootstrap's .env chown is the old layout's only.
	src := read(t, "scripts/bootstrap.sh")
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

func ownerOf(t *testing.T, path string) uint32 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Lstat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st.Uid
}

// On a box whose Lens home is root's, update.sh keeps it root's: the release
// files stay root's, .env is not handed to the service, the access database
// step runs as the service (lens internal migrate-access-db), and the unit
// installed is the one without StateDirectory=. Needs root, as the layout
// does (CI's root step; the factory's container run).
func TestUpdateOnTheNewLayoutKeepsTheHomeRoots(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the new layout is root-owned; needs root")
	}
	b := newUpdateBoxIn(t, trustedScratch(t))
	if err := os.Chmod(b.app, 0o755); err != nil {
		t.Fatal(err)
	}
	installedRelease(t, b.app)
	r := b.run(t, "FAKE_TRUSTED=1")
	if r.code != 0 {
		t.Fatalf("update failed (%d):\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	for _, rel := range []string{".", "Makefile", "bin/lens", ".env", "scripts/update.sh"} {
		if uid := ownerOf(t, filepath.Join(b.app, rel)); uid != 0 {
			t.Errorf("%s is owned by uid %d on the new layout", rel, uid)
		}
	}
	unit := readFile(t, filepath.Join(b.unit, "lens.service"))
	if unit != read(t, "deploy/lens-layout2.service") || strings.Contains(unit, "\nStateDirectory") {
		t.Errorf("installed unit is not the layout-2 one:\n%s", unit)
	}
	calls := readFile(t, b.migrateLog)
	want := "internal --app-dir " + b.app + " --state-dir " + filepath.Join(b.dir, "state") + " --user " + serviceUser(t)
	if !strings.Contains(calls, want) || strings.Contains(calls, "--legacy") {
		t.Errorf("migration calls:\n%s\nwant %q", calls, want)
	}
	b.assertState(t)
}

// The verified binary and bash must agree about the layout; when they do not
// (here a binary that says the home is not root-trusted), update stops before
// touching the live tree.
func TestUpdateStopsWhenTheLayoutChecksDisagree(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the new layout is root-owned; needs root")
	}
	b := newUpdateBoxIn(t, trustedScratch(t))
	if err := os.Chmod(b.app, 0o755); err != nil {
		t.Fatal(err)
	}
	installedRelease(t, b.app)
	r := b.run(t, "FAKE_TRUSTED=0")
	if r.code == 0 || !strings.Contains(r.stderr, "the layout checks disagree") {
		t.Fatalf("exit %d:\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	// The live tree is as it was: the installed release's bin/lens included.
	if readFile(t, filepath.Join(b.app, "bin", "lens")) != installedLens || exists(filepath.Join(b.app, "Makefile")) ||
		readFile(t, filepath.Join(b.unit, "lens.service")) != "python unit" ||
		strings.TrimSpace(readFile(t, filepath.Join(b.app, ".deployed-revision"))) != "oldsha" {
		t.Fatal("the update changed the live tree before stopping")
	}
	b.assertState(t)
}

// installedRelease puts a release's bin/lens in app, as a completed install
// has: without one a root-owned home is not on the new layout.
func installedRelease(t *testing.T, app string) {
	t.Helper()
	write(t, filepath.Join(app, "bin", "lens"), installedLens, 0o755)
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

// Bootstrap's sync gives $APP_DIR the clone's own mode; on the new layout the
// home is root's, so it must be put back to 0755 or the service cannot enter
// its working directory (a root-only 0700 clone made it 0700).
func TestBootstrapKeepsANewLayoutHomeEnterable(t *testing.T) {
	requireTools(t, "rsync")
	src, app := t.TempDir(), filepath.Join(t.TempDir(), "lens")
	write(t, filepath.Join(src, "Makefile"), "all:\n", 0o644)
	if err := os.Chmod(src, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(app, 0o755); err != nil {
		t.Fatal(err)
	}
	r := runCmd(t, []string{bashPath(t), "-euc", `source "$1"; INSTALL_SRC_DIR="$2" APP_DIR="$3" NEW_LAYOUT=1
` + bootstrapSync(t), "test", lib(t), src, app})
	if r.code != 0 {
		t.Fatalf("sync: %+v", r)
	}
	if !exists(filepath.Join(app, "Makefile")) {
		t.Fatal("the sync did not copy the clone")
	}
	if fi, err := os.Stat(app); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("home mode after the sync: %v %v", fi.Mode().Perm(), err)
	}
}

// bootstrapSync is bootstrap's sync of the clone into $APP_DIR and the
// ownership and mode steps after it.
func bootstrapSync(t *testing.T) string {
	t.Helper()
	return between(t, read(t, "scripts/bootstrap.sh"), "SYNC_OPTS=()", "# bin/ is root:root")
}

// A bootstrap re-run with --from-source from an operator's own checkout
// copies that checkout's owner, and its group-write bits (umask 0002), into
// the clone. On the new layout the sync must still leave the home root's and
// closed, or the next root step refuses it as untrusted after the service
// has been stopped.
func TestBootstrapKeepsANewLayoutHomeRoots(t *testing.T) {
	runnertest.RequireRoot(t)
	requireTools(t, "rsync")
	src := t.TempDir()
	write(t, filepath.Join(src, "Makefile"), "all:\n", 0o664)
	write(t, filepath.Join(src, "scripts", "update.sh"), "#!/bin/sh\n", 0o775)
	for _, p := range []string{src, filepath.Join(src, "Makefile"), filepath.Join(src, "scripts"), filepath.Join(src, "scripts", "update.sh")} {
		if err := os.Chown(p, 65534, 65534); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(src, "scripts"), 0o775); err != nil {
		t.Fatal(err)
	}
	app := trustedScratch(t)
	if err := os.Chmod(app, 0o755); err != nil {
		t.Fatal(err)
	}
	installedRelease(t, app)
	r := runCmd(t, []string{bashPath(t), "-euc", `source "$1"; INSTALL_SRC_DIR="$2" APP_DIR="$3" NEW_LAYOUT=1
` + bootstrapSync(t), "test", lib(t), src, app})
	if r.code != 0 {
		t.Fatalf("sync: %+v", r)
	}
	for _, rel := range []string{".", "Makefile", "scripts", "scripts/update.sh"} {
		var st syscall.Stat_t
		if err := syscall.Lstat(filepath.Join(app, rel), &st); err != nil {
			t.Fatal(err)
		}
		if st.Uid != 0 || st.Gid != 0 || st.Mode&0o022 != 0 {
			t.Errorf("%s: uid %d gid %d mode %o after the sync", rel, st.Uid, st.Gid, st.Mode&0o7777)
		}
	}
	if err := trust.Check(app); err != nil {
		t.Errorf("the home is not root-trusted after the sync: %v", err)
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

// An operator's checkout built under umask 0002 has group-write directories
// and files (bin/ 0775 among them), and bootstrap seeds /opt/lens-src from it
// with rsync -a. On the new layout update.sh must still leave every release
// file it installs in the home closed to group and other write: the runner
// refuses a bin/lens on a path its group can write, so lens token, access and
// submit would fail after an update that passed its health check.
func TestUpdateOnTheNewLayoutClosesGroupWritableReleaseFiles(t *testing.T) {
	runnertest.RequireRoot(t)
	b := newUpdateBoxIn(t, trustedScratch(t))
	if err := os.Chmod(b.app, 0o755); err != nil {
		t.Fatal(err)
	}
	installedRelease(t, b.app)
	// umask 0002 modes; git tracks none of them (an empty bin/ is not
	// tracked either), so the checkout stays clean.
	if err := os.Mkdir(filepath.Join(b.src, "bin"), 0o775); err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]os.FileMode{
		"bin": 0o775, "deploy": 0o775, "scripts": 0o775, "scripts/lib": 0o775,
		"Makefile": 0o664, "deploy/motd": 0o775, "scripts/update.sh": 0o775,
	} {
		if err := os.Chmod(filepath.Join(b.src, path), mode); err != nil {
			t.Fatal(err)
		}
	}
	r := b.run(t, "FAKE_TRUSTED=1")
	if r.code != 0 {
		t.Fatalf("update failed (%d):\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	for _, rel := range []string{".", "bin", "bin/lens", "deploy", "deploy/motd", "scripts", "scripts/lib",
		"scripts/update.sh", "Makefile"} {
		var st syscall.Stat_t
		if err := syscall.Lstat(filepath.Join(b.app, rel), &st); err != nil {
			t.Fatal(err)
		}
		if st.Uid != 0 || st.Mode&0o022 != 0 {
			t.Errorf("%s: uid %d mode %o after the update", rel, st.Uid, st.Mode&0o7777)
		}
	}
	if err := trust.Check(filepath.Join(b.app, "bin", "lens")); err != nil {
		t.Errorf("the runner would refuse bin/lens: %v", err)
	}
	b.assertState(t)
}

// bootstrapInstall is bootstrap's step 3 from the sync of the clone into
// $APP_DIR through bin/lens's install.
func bootstrapInstall(t *testing.T) string {
	t.Helper()
	return between(t, read(t, "scripts/bootstrap.sh"), "SYNC_OPTS=()", `LENS_BIN="$PRIV_DIR/lens"`)
}

// A bootstrap re-run on a new-layout home that is stopped at any point of
// its install step (a dropped SSH session, a full disk) leaves a home the
// next run still reads as the new layout: bin/lens is never missing, so a
// retried bootstrap never takes the old path, which would hand the tree and
// .env to the service and install the old unit. Each run stops before the
// next command the step runs, until one runs to the end.
func TestAnInterruptedBootstrapLeavesTheNewLayoutRecognised(t *testing.T) {
	runnertest.RequireRoot(t)
	requireTools(t, "rsync")
	// Every command the step runs counts; the one numbered STOP_AT exits
	// the script (42) before it runs.
	prelude := `n=0
for c in rsync install mv rm chmod chown restorecon; do
  eval "$c() { n=\$((n + 1)); if [[ \$n == \$STOP_AT ]]; then exit 42; fi; command $c \"\$@\"; }"
done
die() { echo "DIE $*" >&2; exit 3; }
warn() { :; }
`
	for stop := 1; ; stop++ {
		if stop > 40 {
			t.Fatal("the install step never ran to the end")
		}
		src := t.TempDir()
		write(t, filepath.Join(src, "Makefile"), "all:\n", 0o644)
		app := trustedScratch(t)
		if err := os.Chmod(app, 0o755); err != nil {
			t.Fatal(err)
		}
		installedRelease(t, app)
		write(t, filepath.Join(app, ".env"), "AUTH_SIGNING_PUBKEY=abc\n", 0o640)
		priv := t.TempDir()
		write(t, filepath.Join(priv, "lens"), "#!/bin/sh\necho new\n", 0o755)
		r := runCmd(t, []string{bashPath(t), "-euc", `source "$1"; INSTALL_SRC_DIR="$2" APP_DIR="$3" PRIV_DIR="$4" NEW_LAYOUT=1 APP_USER=nobody
` + prelude + bootstrapInstall(t), "test", lib(t), src, app, priv}, extend(fmt.Sprintf("STOP_AT=%d", stop)))
		if r.code != 0 && r.code != 42 {
			t.Fatalf("stop %d: exit %d: %s", stop, r.code, r.stderr)
		}
		if got, d := layoutDecision(t, "scripts/bootstrap.sh", app); got != "1" {
			t.Fatalf("stopped before command %d: the next run reads NEW_LAYOUT=%q (%s)", stop, got, d.stderr)
		}
		if ownerOf(t, filepath.Join(app, ".env")) != 0 {
			t.Fatalf("stopped before command %d: .env was handed over", stop)
		}
		if r.code == 0 {
			if got := readFile(t, filepath.Join(app, "bin", "lens")); got != "#!/bin/sh\necho new\n" {
				t.Fatalf("bin/lens after the install: %q", got)
			}
			if !exists(filepath.Join(app, "Makefile")) {
				t.Fatal("the clone was not synced")
			}
			return
		}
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

// On the new layout bootstrap seeds the root-only clone closed to group and
// other write, whatever modes the operator's checkout has.
func TestBootstrapSeedsTheCloneClosedOnTheNewLayout(t *testing.T) {
	requireTools(t, "rsync")
	seed := between(t, read(t, "scripts/bootstrap.sh"), `  if [[ "$(cd "$SRC_DIR" && pwd -P)" != "$(cd "$INSTALL_SRC_DIR" && pwd -P)" ]]; then`,
		"\nfi\n")
	for _, layout := range []string{"0", "1"} {
		src, clone := t.TempDir(), filepath.Join(t.TempDir(), "lens-src")
		write(t, filepath.Join(src, "scripts", "update.sh"), "#!/bin/sh\n", 0o775)
		write(t, filepath.Join(src, ".git", "HEAD"), "ref: refs/heads/main\n", 0o664)
		for rel, mode := range map[string]os.FileMode{"scripts": 0o775, ".git": 0o775, "scripts/update.sh": 0o775, ".git/HEAD": 0o664} {
			if err := os.Chmod(filepath.Join(src, rel), mode); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Mkdir(clone, 0o755); err != nil {
			t.Fatal(err)
		}
		r := runCmd(t, []string{bashPath(t), "-euc", `source "$1"; SRC_DIR="$2" INSTALL_SRC_DIR="$3" NEW_LAYOUT="$4"
` + seed, "test", lib(t), src, clone, layout})
		if r.code != 0 {
			t.Fatalf("seed: %+v", r)
		}
		for _, rel := range []string{"scripts", "scripts/update.sh", ".git", ".git/HEAD"} {
			fi, err := os.Lstat(filepath.Join(clone, rel))
			if err != nil {
				t.Fatal(err)
			}
			closed := fi.Mode().Perm()&0o022 == 0
			if layout == "1" && !closed {
				t.Errorf("new layout: %s is %v in the clone", rel, fi.Mode().Perm())
			}
			if layout == "0" && closed {
				t.Errorf("old layout: %s is %v in the clone; the old layout's seed changed", rel, fi.Mode().Perm())
			}
		}
	}
}

// On the new layout bootstrap's seed of the clone is root's too, whoever
// owns the checkout it is seeded from (an operator's, for a --from-source
// run): root runs scripts/update.sh and git from that clone, so its owner
// must not be able to change them.
func TestBootstrapSeedsTheCloneAsRootsOnTheNewLayout(t *testing.T) {
	runnertest.RequireRoot(t)
	requireTools(t, "rsync")
	seed := between(t, read(t, "scripts/bootstrap.sh"), `  if [[ "$(cd "$SRC_DIR" && pwd -P)" != "$(cd "$INSTALL_SRC_DIR" && pwd -P)" ]]; then`,
		"\nfi\n")
	src, clone := t.TempDir(), filepath.Join(t.TempDir(), "lens-src")
	write(t, filepath.Join(src, "scripts", "update.sh"), "#!/bin/sh\n", 0o755)
	write(t, filepath.Join(src, ".git", "config"), "[core]\n", 0o644)
	rels := []string{".", "scripts", "scripts/update.sh", ".git", ".git/config"}
	for _, rel := range rels {
		if err := os.Chown(filepath.Join(src, rel), 65534, 65534); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	r := runCmd(t, []string{bashPath(t), "-euc", `source "$1"; SRC_DIR="$2" INSTALL_SRC_DIR="$3" NEW_LAYOUT=1
` + seed, "test", lib(t), src, clone})
	if r.code != 0 {
		t.Fatalf("seed: %+v", r)
	}
	for _, rel := range rels {
		var st syscall.Stat_t
		if err := syscall.Lstat(filepath.Join(clone, rel), &st); err != nil {
			t.Fatal(err)
		}
		if st.Uid != 0 || st.Gid != 0 || st.Mode&0o022 != 0 {
			t.Errorf("%s: uid %d gid %d mode %o in the clone", rel, st.Uid, st.Gid, st.Mode&0o7777)
		}
	}
}
