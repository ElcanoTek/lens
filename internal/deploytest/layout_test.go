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
			`if lens_layout2_home "$APP_DIR"; then NEW_LAYOUT=1; fi`,
			`if lens_new_layout "$PRIV_DIR/lens" "$APP_DIR"; then staged_new=1; fi`,
			`if [[ "$NEW_LAYOUT" != 1 ]]; then ensure_auth_pubkey; fi`,
			`AUTH_SIGNING_PUBKEY="$pubkey_in" LENS_APP_USER="$APP_USER" "$PRIV_DIR/lens" env set "$APP_DIR/.env" AUTH_SIGNING_PUBKEY`,
			`migrate=("$PRIV_DIR/lens" internal migrate-access-db --app-dir "$APP_DIR" --state-dir "$STATE_DIR" --user "$APP_USER")`,
			`install -m 0644 "$STAGING/deploy/lens-layout2.service" "$PRIV_DIR/deploy/"`,
		},
		"scripts/bootstrap.sh": {
			`if lens_layout2_home "$APP_DIR"; then NEW_LAYOUT=1; fi`,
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
	if r.code != 0 || strings.TrimSpace(r.stdout) != "locked 1" {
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
	decision := regexp.MustCompile(`(?m)^if .*; then NEW_LAYOUT=1; fi$`)
	for _, script := range []string{"scripts/update.sh", "scripts/bootstrap.sh"} {
		line := decision.FindString(read(t, script))
		if line == "" {
			t.Fatalf("%s has no NEW_LAYOUT decision line", script)
		}
		layout := func(app string) string {
			r := bash(t, `. "$1"; APP_DIR="$2"; NEW_LAYOUT=0; `+line+`; printf %s "$NEW_LAYOUT"`,
				[]string{lib(t), app})
			if r.code != 0 {
				t.Fatalf("%s: exit %d: %s", script, r.code, r.stderr)
			}
			return r.stdout
		}
		app := trustedScratch(t)
		if got := layout(app); got != "0" {
			t.Errorf("%s: an empty root-owned home is NEW_LAYOUT=%s", script, got)
		}
		if err := os.Mkdir(filepath.Join(app, "lost+found"), 0o700); err != nil {
			t.Fatal(err)
		}
		if got := layout(app); got != "0" {
			t.Errorf("%s: a root-owned volume with only lost+found is NEW_LAYOUT=%s", script, got)
		}
		installedRelease(t, app)
		if got := layout(app); got != "1" {
			t.Errorf("%s: an installed root-owned home is NEW_LAYOUT=%s", script, got)
		}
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
