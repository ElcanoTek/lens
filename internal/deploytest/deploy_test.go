// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestBootstrapOptionalSecretPrompt(t *testing.T) {
	src := read(t, "scripts/bootstrap.sh")
	fn := between(t, src, "prompt_secret() {", "genbase64()")
	cases := []struct {
		nonInteractive, key, optional, input string
		success                              bool
		want                                 string
	}{
		{"1", "", "optional", "", true, ""},
		{"1", "preset-secret", "optional", "", true, "preset-secret"},
		{"0", "", "optional", "\n", true, ""},
		{"0", "", "optional", "typed-secret\n", true, "typed-secret"},
		{"1", "", "", "", false, ""},
		{"0", "", "", "\n", false, ""},
	}
	for _, tc := range cases {
		r := bash(t, `die() { echo "$*" >&2; exit 1; }; ask() { echo "$*" >&2; }; `+fn+
			"\nNON_INTERACTIVE=\"$1\"; TEST_KEY=\"$2\"; prompt_secret TEST_KEY \"Test key\" \"$3\"",
			[]string{tc.nonInteractive, tc.key, tc.optional}, stdin(tc.input))
		if (r.code == 0) != tc.success {
			t.Fatalf("%+v: code %d stderr %s", tc, r.code, r.stderr)
		}
		if tc.success && r.stdout != tc.want {
			t.Fatalf("%+v: stdout %q", tc, r.stdout)
		}
		if strings.Contains(r.stderr, "preset-secret") || strings.Contains(r.stderr, "typed-secret") {
			t.Fatalf("%+v: secret echoed to stderr", tc)
		}
	}
}

// The summary names the auth host this box signs in through, not Elcano's.
func TestBootstrapSummaryNamesTheConfiguredAuthHost(t *testing.T) {
	src := read(t, "scripts/bootstrap.sh")
	fn := between(t, src, "signin_target() {", "\n}\n") + "\n}\n"
	cases := []struct{ mode, issuer, login, want string }{
		{"central", "https://auth.basisvic.com", "", "central Auth at https://auth.basisvic.com"},
		{"central", "", "", "central Auth at (AUTH_ISSUER_URL unset)"},
		{"elcano", "", "", "the auth service at https://auth.elcanotek.com"},
		{"elcano", "", "https://auth.example.com", "the auth service at https://auth.example.com"},
	}
	for _, tc := range cases {
		r := bash(t, fn+`LENS_AUTH_MODE="$1" AUTH_ISSUER_URL="$2" AUTH_LOGIN_URL="$3" signin_target`,
			[]string{tc.mode, tc.issuer, tc.login})
		if r.code != 0 || r.stdout != tc.want {
			t.Fatalf("%+v: code %d stdout %q stderr %s", tc, r.code, r.stdout, r.stderr)
		}
	}
	if strings.Contains(between(t, src, "✓ Lens installed", "AUTH_SIGNING_PUBKEY is unset"), "auth.elcanotek.com") {
		t.Fatal("the install summary names a fixed auth host")
	}
}

// runuser keeps the cwd; from root's unreadable home, podman fails.
func TestServiceUserCommandsNeverRunFromTheCallersCwd(t *testing.T) {
	for _, script := range []string{"scripts/bootstrap.sh", "scripts/update.sh"} {
		src := read(t, script)
		cd, ru := strings.Index(src, `cd "$SRC_DIR"`), strings.Index(src, "runuser -u")
		if cd < 0 || ru < 0 || cd > ru {
			t.Errorf("%s: cd \"$SRC_DIR\" (%d) must precede the first runuser (%d)", script, cd, ru)
		}
	}
}

// /usr/local/bin/lens links to bin/lens and root runs it for every operator
// command, so bin/ must never belong to the service account (a compromised
// service could otherwise rewrite the binary root runs next).
func TestReleaseBinaryIsNeverOwnedByTheServiceUser(t *testing.T) {
	for _, script := range []string{"scripts/bootstrap.sh", "scripts/update.sh"} {
		src := read(t, script)
		for _, line := range strings.Split(src, "\n") {
			if strings.Contains(line, "chown") && strings.Contains(line, "/bin") && strings.Contains(line, "APP_USER") {
				t.Errorf("%s hands bin/ to the service user: %s", script, strings.TrimSpace(line))
			}
		}
		if !strings.Contains(src, `install -d -o root -g root -m 0755 "$PRIV_DIR/bin"`) && !strings.Contains(src, `chown -R "$BIN_OWNER" "$APP_DIR/bin"`) {
			t.Errorf("%s does not give bin/ to root", script)
		}
	}
	if !strings.Contains(read(t, "scripts/update.sh"), `BIN_OWNER="${LENS_BIN_OWNER:-root:root}"`) {
		t.Error("update.sh's bin/ owner no longer defaults to root:root")
	}
}

// Bootstrap must never compile in, or copy root's binary out of, the
// service-owned $APP_DIR: a bootstrap re-run happens with the service up.
func TestBootstrapBuildsOutsideTheServiceTree(t *testing.T) {
	src := read(t, "scripts/bootstrap.sh")
	for _, want := range []string{
		`lens_build "$PRIV_DIR/tree"`,
		`install -o root -g root -m 0755 "$PRIV_DIR/tree/bin/lens" "$PRIV_DIR/lens"`,
		`mv -T "$PRIV_DIR/bin" "$APP_DIR/bin"`,
		`LENS_BIN="$PRIV_DIR/lens"`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("bootstrap.sh lost %q", want)
		}
	}
	if strings.Contains(src, `lens_build "$APP_DIR"`) || strings.Contains(src, `"$APP_DIR/bin/lens" "$PRIV_DIR`) ||
		strings.Contains(src, `"$APP_DIR/deploy/`) {
		t.Error("bootstrap.sh builds in, or copies root's binary from, the service-owned tree")
	}
}

// $APP_DIR is root's. Handing it (or anything root later runs, writes or
// chowns by name in it) to the service user lets a compromised service plant
// a link root follows: .env to /etc/shadow, bin/ to its own binary.
func TestDeployNeverHandsTheAppDirToTheServiceUser(t *testing.T) {
	for _, script := range []string{"scripts/bootstrap.sh", "scripts/update.sh", "scripts/lib/deploy.sh"} {
		for i, line := range strings.Split(read(t, script), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") {
				continue
			}
			if strings.Contains(code, "chown") && strings.Contains(code, "APP_USER") {
				t.Errorf("%s:%d chowns to the service user: %s", script, i+1, code)
			}
		}
	}
	boot, update := read(t, "scripts/bootstrap.sh"), read(t, "scripts/update.sh")
	secure := `lens_secure_app_dir "$APP_DIR" "$APP_USER" root:root`
	if i := strings.Index(boot, secure); i < 0 || i > strings.Index(boot, `lens_build "$PRIV_DIR/tree"`) {
		t.Error("bootstrap.sh must make $APP_DIR root's before it builds")
	}
	if strings.Count(boot, secure) != 2 {
		t.Error("bootstrap.sh must restate $APP_DIR's owner after syncing the release into it")
	}
	// update.sh: first thing after the lock, before root runs bin/lens or git.
	lock, sec := strings.Index(update, `lens_lock "$@"`), strings.Index(update, `lens_secure_app_dir "$APP_DIR" "$APP_USER" "$BIN_OWNER"`)
	if lock < 0 || sec < lock || sec > strings.Index(update, `"$APP_DIR/bin/lens" --version`) || sec > strings.Index(update, "git rev-parse") {
		t.Error("update.sh must make $APP_DIR root's right after taking the lock")
	}
	if !strings.Contains(update, `lens_claim_source_tree "$SRC_DIR" "$APP_USER"`) || !strings.Contains(boot, `lens_claim_source_tree "$INSTALL_SRC_DIR" "$APP_USER"`) {
		t.Error("the deploy scripts must refuse a source checkout root does not own")
	}
	// Before root rsyncs into the checkout: --delete into a .git link the
	// service planted would delete and write wherever it points.
	claim, sync := strings.Index(boot, `lens_claim_source_tree "$INSTALL_SRC_DIR" "$APP_USER"`), strings.Index(boot, `"$SRC_DIR/.git/" "$INSTALL_SRC_DIR/.git/"`)
	if claim < 0 || sync < 0 || claim > sync {
		t.Error("bootstrap.sh must claim $INSTALL_SRC_DIR before syncing into it")
	}
}

// Releases before lens_secure_app_dir gave the service user every release
// file. Root snapshots them for rollback and rollback installs the
// snapshot's bin/lens as root's CLI, so they become root's (here: the
// runner's) and lose group and world write first; the service's directories,
// the instance state and anything a link points at are left as they are.
func TestSecureAppDirTakesTheReleaseFilesButNotTheState(t *testing.T) {
	requireTools(t, "find")
	app := t.TempDir()
	tree(t, app, map[string]string{"bin/lens": "v1", "static/main.js": "js", "managed-files/run.csv": "x",
		"data/access.db": "db", "config.json": "{}", "lens.log": "log"})
	for _, rel := range []string{"bin/lens", "static", "managed-files/run.csv", "data/access.db", "config.json", "lens.log"} {
		if err := os.Chmod(filepath.Join(app, rel), 0o777); err != nil {
			t.Fatal(err)
		}
	}
	r := bash(t, `source "$1"; me="$(id -un):$(id -gn)"; lens_secure_app_dir "$2" "$(id -un)" "$me"`, []string{lib(t), app})
	if r.code != 0 {
		t.Fatal(r.stderr)
	}
	for rel, want := range map[string]os.FileMode{"bin/lens": 0o755, "static": 0o755,
		"managed-files/run.csv": 0o777, "data/access.db": 0o777, "config.json": 0o777, "lens.log": 0o777} {
		if got := modeOf(t, filepath.Join(app, rel)); got != want {
			t.Errorf("%s mode = %v, want %v", rel, got, want)
		}
	}
}

// No release ships a link directly in /opt/lens. One there was planted:
// bin -> a directory the service filled would become root's CLI on rollback,
// .venv -> /root would be copied into the snapshot. Refused, nothing taken
// and nothing followed.
func TestSecureAppDirRefusesALinkedReleaseEntry(t *testing.T) {
	for _, name := range []string{"bin", ".venv", "static"} {
		app := t.TempDir()
		outside := t.TempDir()
		write(t, filepath.Join(outside, "lens"), "#!/bin/sh\necho payload\n", 0o777)
		write(t, filepath.Join(app, "web/main.js"), "js", 0o666)
		if err := os.Chmod(filepath.Join(outside, "lens"), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(app, "web/main.js"), 0o666); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(app, name)); err != nil {
			t.Fatal(err)
		}
		r := bash(t, `source "$1"; lens_secure_app_dir "$2" "$(id -un)" "$(id -un):$(id -gn)"`, []string{lib(t), app})
		if r.code == 0 || !strings.Contains(r.stderr, filepath.Join(app, name)+" is a symlink") {
			t.Fatalf("%s: %d %s", name, r.code, r.stderr)
		}
		if modeOf(t, filepath.Join(app, "web/main.js")) != 0o666 || modeOf(t, filepath.Join(outside, "lens")) != 0o777 {
			t.Fatalf("%s: changed files before refusing", name)
		}
		if exists(filepath.Join(outside, ".service-owned")) {
			t.Fatalf("%s: wrote through the link", name)
		}
	}
}

// Rollback installs a snapshot's unit and binary as root, so it restores
// only a snapshot nobody else could have changed: one another account can
// write (as every snapshot taken before update.sh made them root's) is
// refused with the live install untouched.
func TestRestoreRefusesASnapshotOthersCouldChange(t *testing.T) {
	requireTools(t, "rsync")
	dir := t.TempDir()
	live, backup := filepath.Join(dir, "live"), filepath.Join(dir, "backup")
	unit, cli := filepath.Join(dir, "unit"), filepath.Join(dir, "cli")
	tree(t, live, map[string]string{"bin/lens": "v2"})
	tree(t, backup, map[string]string{"bin/lens": "v1", "static/main.js": "js", "lens.service.previous": "unit", "lens-cli.previous": "cli"})
	if err := os.Chmod(filepath.Join(backup, "static"), 0o777); err != nil {
		t.Fatal(err)
	}
	restore := func() result {
		return bash(t, `source "$1"; export LENS_BIN_OWNER="$(id -un):$(id -gn)"; lens_restore_release "$2" "$3" "$4" "$5"`, []string{lib(t), live, backup, unit, cli})
	}
	if r := restore(); r.code == 0 || !strings.Contains(r.stderr, "refusing to restore "+backup) {
		t.Fatalf("restored a snapshot others can write: %d %s", r.code, r.stderr)
	}
	if readFile(t, filepath.Join(live, "bin/lens")) != "v2" || exists(unit) {
		t.Fatal("a refused restore changed the live install")
	}
	if err := os.Chmod(filepath.Join(backup, "static"), 0o755); err != nil {
		t.Fatal(err)
	}
	if r := restore(); r.code != 0 || readFile(t, filepath.Join(live, "bin/lens")) != "v1" {
		t.Fatalf("root's snapshot not restored: %d %s", r.code, r.stderr)
	}
	for _, rel := range []string{"bin/lens", "static"} {
		if got := modeOf(t, filepath.Join(live, rel)); got&0o022 != 0 {
			t.Errorf("%s restored as %v", rel, got)
		}
	}
}

// tree populates dir with files (name → content).
func tree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		write(t, filepath.Join(dir, name), body, 0o644)
	}
}

var instanceState = []string{
	".env", ".env.shared", "config.json", "managed-files/results.csv", "data/access.db",
	".local/podman", ".config/containers", "progress.json",
}

// snapshot is update.sh's step 3 before the stop: code, venv when present,
// unit, and the CLI as it is.
const snapshot = `
source "$1"; live="$2"; backup="$3"; unit="$4"; cli="$5"
rsync -a "${LENS_STATE_EXCLUDES[@]}" "$live/" "$backup/"
if [[ -d "$live/.venv" ]]; then cp -a "$live/.venv" "$backup/.venv"; fi
install -m 0644 "$unit" "$backup/lens.service.previous"
if [[ -e "$cli" || -L "$cli" ]]; then cp -a "$cli" "$backup/lens-cli.previous"; fi
`

// swapAndRestore is update.sh's swap followed by a failed health check.
const swapAndRestore = `
source "$1"; live="$2"; stage="$3"; backup="$4"; unit="$5"; cli="$6"
export LENS_BIN_OWNER="$(id -un):$(id -gn)"
rsync -a --delete "${LENS_STATE_EXCLUDES[@]}" "$stage/" "$live/"
echo 'new unit' > "$unit"
lens_install_cli "$live/bin/lens" "$cli" "$LENS_BIN_OWNER"
lens_restore_release "$live" "$backup" "$unit" "$cli"
`

func setupState(t *testing.T, live, stage string) {
	t.Helper()
	for _, name := range instanceState {
		write(t, filepath.Join(live, name), "operator-owned", 0o644)
		write(t, filepath.Join(stage, name), "must not overwrite", 0o644)
	}
}

func checkState(t *testing.T, live, backup string) {
	t.Helper()
	for _, name := range instanceState {
		if got := readFile(t, filepath.Join(live, name)); got != "operator-owned" {
			t.Errorf("%s = %q after restore", name, got)
		}
		if exists(filepath.Join(backup, name)) {
			t.Errorf("snapshot captured instance state %s", name)
		}
	}
}

// A failed FIRST migration must bring the Python release back: its code,
// its venv (which the swap never deleted), its unit and its bash CLI.
func TestFailedFirstGoMigrationRestoresThePythonRelease(t *testing.T) {
	requireTools(t, "rsync")
	dir := t.TempDir()
	live, stage, backup := filepath.Join(dir, "live"), filepath.Join(dir, "stage"), filepath.Join(dir, "backup")
	unit, cli := filepath.Join(dir, "unit"), filepath.Join(dir, "cli")
	setupState(t, live, stage)
	tree(t, live, map[string]string{"web_service.py": "old", ".venv/bin/python": "old", "deploy/lens-cli": "old cli"})
	tree(t, stage, map[string]string{"bin/lens": "new", "deploy/lens.service": "new", "go.mod": "new"})
	write(t, unit, "old unit", 0o644)
	write(t, cli, "old cli", 0o755)
	if err := os.MkdirAll(backup, 0o755); err != nil {
		t.Fatal(err)
	}
	if r := bash(t, snapshot, []string{lib(t), live, backup, unit, cli}); r.code != 0 {
		t.Fatal(r.stderr)
	}
	if r := bash(t, swapAndRestore, []string{lib(t), live, stage, backup, unit, cli}); r.code != 0 {
		t.Fatal(r.stderr)
	}
	if readFile(t, filepath.Join(live, "web_service.py")) != "old" || readFile(t, filepath.Join(live, ".venv/bin/python")) != "old" {
		t.Fatal("Python code or venv not restored")
	}
	if exists(filepath.Join(live, "bin")) || exists(filepath.Join(live, "go.mod")) {
		t.Fatal("Go release files survived the restore")
	}
	if readFile(t, unit) != "old unit" {
		t.Fatal("unit not restored")
	}
	if fi, err := os.Lstat(cli); err != nil || fi.Mode()&os.ModeSymlink != 0 || readFile(t, cli) != "old cli" {
		t.Fatalf("CLI not restored to the bash script: %v %v", fi, err)
	}
	checkState(t, live, backup)
}

func TestFailedGoUpdateRestoresThePreviousGoRelease(t *testing.T) {
	requireTools(t, "rsync")
	dir := t.TempDir()
	live, stage, backup := filepath.Join(dir, "live"), filepath.Join(dir, "stage"), filepath.Join(dir, "backup")
	unit, cli := filepath.Join(dir, "unit"), filepath.Join(dir, "cli")
	setupState(t, live, stage)
	tree(t, live, map[string]string{"bin/lens": "v1", "old-only.txt": "v1"})
	tree(t, stage, map[string]string{"bin/lens": "v2", "new-only.txt": "v2"})
	write(t, unit, "old unit", 0o644)
	if err := os.Symlink(filepath.Join(live, "bin/lens"), cli); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(backup, 0o755); err != nil {
		t.Fatal(err)
	}
	if r := bash(t, snapshot, []string{lib(t), live, backup, unit, cli}); r.code != 0 {
		t.Fatal(r.stderr)
	}
	if r := bash(t, swapAndRestore, []string{lib(t), live, stage, backup, unit, cli}); r.code != 0 {
		t.Fatal(r.stderr)
	}
	if readFile(t, filepath.Join(live, "bin/lens")) != "v1" || exists(filepath.Join(live, "new-only.txt")) ||
		!exists(filepath.Join(live, "old-only.txt")) || exists(filepath.Join(live, ".venv")) {
		t.Fatal("previous Go release not restored exactly")
	}
	assertCLICopy(t, cli, filepath.Join(live, "bin/lens"))
	if readFile(t, cli) != "v1" {
		t.Fatal("CLI is not the restored binary")
	}
	checkState(t, live, backup)
}

// Snapshots written by the Python-era update.sh have no lens-cli.previous;
// the restored tree's deploy/lens-cli is the CLI then.
func TestRestoreOfALegacySnapshotInstallsItsBashCLI(t *testing.T) {
	requireTools(t, "rsync")
	dir := t.TempDir()
	live, backup := filepath.Join(dir, "live"), filepath.Join(dir, "backup")
	unit, cli := filepath.Join(dir, "unit"), filepath.Join(dir, "cli")
	tree(t, live, map[string]string{"bin/lens": "new", ".venv/python": "stale", ".env": "operator-owned"})
	tree(t, backup, map[string]string{"app.py": "old", ".venv/python": "old", "deploy/lens-cli": "old",
		"lens.service.previous": "old unit"})
	if err := os.Symlink(filepath.Join(live, "bin/lens"), cli); err != nil {
		t.Fatal(err)
	}
	r := bash(t, `source "$1"; export LENS_BIN_OWNER="$(id -un):$(id -gn)"; lens_restore_release "$2" "$3" "$4" "$5"`, []string{lib(t), live, backup, unit, cli})
	if r.code != 0 {
		t.Fatal(r.stderr)
	}
	if readFile(t, cli) != "old" || readFile(t, filepath.Join(live, ".venv/python")) != "old" || readFile(t, unit) != "old unit" {
		t.Fatal("legacy snapshot not restored")
	}
	if fi, _ := os.Lstat(cli); fi.Mode()&os.ModeSymlink != 0 || fi.Mode().Perm() != 0o755 {
		t.Fatalf("CLI mode = %v", fi.Mode())
	}
	if exists(filepath.Join(live, "bin")) || readFile(t, filepath.Join(live, ".env")) != "operator-owned" {
		t.Fatal("restore touched the wrong files")
	}
}

func TestLensBuildUsesRootOwnedCachesAndStampsTheRevision(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	log := filepath.Join(dir, "make.log")
	stub(t, bin, "make", `{
  printf 'args=%s\n' "$*"
  for v in GOTOOLCHAIN GOENV GOPATH GOMODCACHE GOCACHE HOME; do eval "printf '%s=%s\n' $v \"\$$v\""; done
} > "`+log+`"
[ "${STUB_FAIL:-0}" = 1 ] && exit 2
mkdir -p "$2/bin" && printf '#!/bin/sh\n' > "$2/bin/lens" && chmod 755 "$2/bin/lens"`)
	stage := filepath.Join(dir, "stage")
	if err := os.MkdirAll(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(dir, "cache")
	script := `source "$1"; lens_build "$2" 0123abc v1.2.3`
	r := bash(t, script, []string{lib(t), stage}, extend("PATH="+bin+":"+os.Getenv("PATH"), "LENS_BUILD_CACHE="+cache, "GOTOOLCHAIN="))
	if r.code != 0 {
		t.Fatalf("lens_build: %s", r.stderr)
	}
	got := readFile(t, log)
	for _, want := range []string{
		"args=-C " + stage + " --no-print-directory build COMMIT=0123abc VERSION=v1.2.3",
		"GOTOOLCHAIN=auto", "GOENV=off", "GOPATH=" + cache + "/gopath", "GOMODCACHE=" + cache + "/gomod",
		"GOCACHE=" + cache + "/gocache", "HOME=" + cache,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("make saw:\n%s\nmissing %q", got, want)
		}
	}
	if fi, err := os.Stat(cache); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("cache dir: %v %v", fi, err)
	}
	r = bash(t, script, []string{lib(t), filepath.Join(dir, "stage2")},
		extend("PATH="+bin+":"+os.Getenv("PATH"), "LENS_BUILD_CACHE="+cache, "STUB_FAIL=1"))
	if r.code == 0 {
		t.Fatal("a failed make must fail lens_build")
	}
}

func TestFedoraLatestExcludesBetaRawhideAndFailsClosed(t *testing.T) {
	requireTools(t, "jq")
	feed, _ := json.Marshal([]map[string]string{{"version": "43"}, {"version": "44"}, {"version": "45 Beta"}, {"version": "rawhide"}})
	r := bash(t, `source "$1"; lens_latest_fedora`, []string{lib(t)}, stdin(string(feed)))
	if r.code != 0 || strings.TrimSpace(r.stdout) != "44" {
		t.Fatalf("got %d %q %s", r.code, r.stdout, r.stderr)
	}
	r = bash(t, `source "$1"; lens_latest_fedora`, []string{lib(t)}, stdin(`[{"version":"45 Beta"}]`))
	if r.code == 0 {
		t.Fatal("no stable release must fail")
	}
}

func TestHostDryRunNeverInvokesPackageManager(t *testing.T) {
	bin := t.TempDir()
	stub(t, bin, "dnf", "echo MUTATED >&2\nexit 99")
	for _, cmd := range []string{"update", "tools"} {
		r := runCmd(t, []string{bashPath(t), filepath.Join(repo(t), "scripts/host.sh"), cmd, "--dry-run", "--yes"},
			extend("PATH="+bin+":"+os.Getenv("PATH")))
		if r.code != 0 || strings.Contains(r.stderr, "MUTATED") || !strings.Contains(r.stdout, "dnf --refresh") {
			t.Fatalf("%s: %+v", cmd, r)
		}
	}
}

func TestHostCheckDistinguishesUpdatesFromDNFFailure(t *testing.T) {
	for code, want := range map[int]int{0: 0, 100: 0, 1: 1} {
		bin := t.TempDir()
		stub(t, bin, "dnf", fmt.Sprintf("exit %d", code))
		r := runCmd(t, []string{bashPath(t), filepath.Join(repo(t), "scripts/host.sh"), "check"},
			extend("PATH="+bin+":"+os.Getenv("PATH")))
		if r.code != want {
			t.Fatalf("dnf exit %d: host check exit %d", code, r.code)
		}
	}
}

func TestDeployGitNeedsNoHomeOrGlobalTrustConfig(t *testing.T) {
	requireTools(t, "git")
	src := filepath.Join(t.TempDir(), "source")
	if r := runCmd(t, []string{"git", "init", "-q", src}); r.code != 0 {
		t.Fatal(r.stderr)
	}
	var base []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			base = append(base, kv)
		}
	}
	base = append(base, "GIT_TEST_ASSUME_DIFFERENT_OWNER=1", "GIT_CONFIG_NOSYSTEM=1")
	if r := runCmd(t, []string{"git", "-C", src, "status", "--porcelain"}, env(base...)); r.code == 0 {
		t.Skip("this git does not honour GIT_TEST_ASSUME_DIFFERENT_OWNER")
	}
	if r := bash(t, `source "$1"; lens_git "$2" status --porcelain`, []string{lib(t), src}, env(base...)); r.code != 0 {
		t.Fatal(r.stderr)
	}
	if exists(filepath.Join(src, ".gitconfig")) {
		t.Fatal("lens_git wrote a config file")
	}
}

func TestPruneRollbacksKeepsTheNewest(t *testing.T) {
	for keep, survivors := range map[string]int{"": 2, "1": 1, "3": 3, "junk": 2, "0": 2} {
		dir := t.TempDir()
		app := filepath.Join(dir, "lens")
		if err := os.MkdirAll(app, 0o755); err != nil {
			t.Fatal(err)
		}
		snaps := make([]string, 0, 5)
		for n := range 5 {
			snap := filepath.Join(dir, fmt.Sprintf("lens.rollback.%06d", n))
			if err := os.MkdirAll(filepath.Join(snap, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			ts := time.Unix(int64(1_000_000+n), 0)
			if err := os.Chtimes(snap, ts, ts); err != nil {
				t.Fatal(err)
			}
			snaps = append(snaps, filepath.Base(snap))
		}
		if err := os.MkdirAll(filepath.Join(dir, "lens-other"), 0o755); err != nil {
			t.Fatal(err)
		}
		r := bash(t, `. "$1"; lens_prune_rollbacks "$2" "$3"`, []string{lib(t), app, keep})
		if r.code != 0 {
			t.Fatal(r.stderr)
		}
		left, _ := filepath.Glob(filepath.Join(dir, "lens.rollback.*"))
		names := make([]string, 0, len(left))
		for _, l := range left {
			names = append(names, filepath.Base(l))
		}
		sort.Strings(names)
		if strings.Join(names, ",") != strings.Join(snaps[len(snaps)-survivors:], ",") {
			t.Fatalf("keep=%q: left %v", keep, names)
		}
		if !exists(app) || !exists(filepath.Join(dir, "lens-other")) {
			t.Fatal("pruned something that is not a snapshot")
		}
	}
	r := bash(t, `. "$1"; lens_prune_rollbacks "$2" 2`, []string{lib(t), filepath.Join(t.TempDir(), "lens")})
	if r.code != 0 || r.stdout != "" {
		t.Fatalf("empty prune: %+v", r)
	}
}

// cockpitUninstall runs lens_cockpit_uninstall with stub rpm/dnf.
func cockpitUninstall(t *testing.T, withRPM bool, kv ...string) (out, calls string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	log := filepath.Join(dir, "calls.log")
	if withRPM {
		stub(t, bin, "rpm", `echo "rpm $*" >> "$STUB_LOG"; [ "${STUB_INSTALLED:-0}" = 1 ]`)
	}
	stub(t, bin, "dnf", `echo "dnf $*" >> "$STUB_LOG"; [ "${STUB_FAIL:-0}" != 1 ]`)
	r := runCmd(t, []string{bashPath(t), "-c", `set -euo pipefail; . "$1"; info() { echo "INFO $*"; }; ok() { echo "OK $*"; }; ` +
		`warn() { echo "WARN $*"; }; lens_cockpit_uninstall; echo "RC=$?"`, "test", lib(t)},
		env(append([]string{"PATH=" + bin, "STUB_LOG=" + log}, kv...)...))
	if r.code != 0 || !strings.Contains(r.stdout, "RC=0") {
		t.Fatalf("%+v", r)
	}
	if exists(log) {
		calls = readFile(t, log)
	}
	return r.stdout, calls
}

func TestCockpitUninstall(t *testing.T) {
	out, calls := cockpitUninstall(t, true, "STUB_INSTALLED=1")
	if !strings.Contains(calls, "dnf -y remove cockpit*") || !strings.Contains(out, "OK removed Cockpit") {
		t.Fatalf("out=%q calls=%q", out, calls)
	}
	for _, tc := range []struct {
		rpm bool
		kv  []string
	}{
		{true, nil},
		{false, []string{"STUB_INSTALLED=1"}},
		{true, []string{"STUB_INSTALLED=1", "LENS_KEEP_COCKPIT=1"}},
		{true, []string{"STUB_INSTALLED=1", "DRY_RUN=1"}},
	} {
		out, calls := cockpitUninstall(t, tc.rpm, tc.kv...)
		if strings.Contains(calls, "dnf") {
			t.Fatalf("%+v: dnf ran: %s", tc, out)
		}
		if strings.Contains(strings.Join(tc.kv, " "), "DRY_RUN") && !strings.Contains(out, "[dry-run] dnf -y remove 'cockpit*'") {
			t.Fatalf("dry run output %q", out)
		}
	}
	out, _ = cockpitUninstall(t, true, "STUB_INSTALLED=1", "STUB_FAIL=1")
	if !strings.Contains(out, "WARN could not remove Cockpit") {
		t.Fatalf("out = %q", out)
	}
}

func TestBootstrapOnlyHostMutations(t *testing.T) {
	boot, update := read(t, "scripts/bootstrap.sh"), read(t, "scripts/update.sh")
	for _, fn := range []string{"\nlens_cockpit_uninstall\n", "\nlens_ssh_key_only\n"} {
		if !strings.Contains(boot, fn) {
			t.Errorf("bootstrap no longer calls %q", strings.TrimSpace(fn))
		}
	}
	if !strings.Contains(boot, "lens_set_hostname") {
		t.Error("bootstrap no longer names the box")
	}
	for _, forbidden := range []string{"set_hostname", "cockpit", "ssh_key_only"} {
		if strings.Contains(update, forbidden) {
			t.Errorf("update.sh mentions %q; only bootstrap may", forbidden)
		}
	}
}

const keyOnlyConf = "# Key-only SSH: no passwords, root by key only. Sorts before cloud-init's\n" +
	"# 50-cloud-init.conf so it wins (sshd keeps the first value it reads).\n" +
	"PasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin prohibit-password\n"

type sshBox struct {
	root, bin, log, conf string
}

func newSSHBox(t *testing.T, keys int) sshBox {
	t.Helper()
	dir := t.TempDir()
	b := sshBox{root: filepath.Join(dir, "root"), bin: filepath.Join(dir, "bin"), log: filepath.Join(dir, "calls.log")}
	if err := os.MkdirAll(filepath.Join(b.root, "etc/ssh/sshd_config.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(b.root, "home/ops/.ssh/authorized_keys"), strings.Repeat("ssh-ed25519 AAAA ops\n", keys), 0o600)
	stub(t, b.bin, "sshd", `echo "sshd $*" >> "$STUB_LOG"
case "$1" in -t) [ "${STUB_T_FAIL:-0}" != 1 ];; -T) echo "authorizedkeysfile .ssh/authorized_keys"; `+
		`echo "passwordauthentication ${STUB_PA:-no}"; echo "pubkeyauthentication ${STUB_PK:-yes}";; esac`)
	stub(t, b.bin, "systemctl", `echo "systemctl $*" >> "$STUB_LOG"; true`)
	b.conf = filepath.Join(b.root, "etc/ssh/sshd_config.d/01-no-password-login.conf")
	return b
}

func (b sshBox) run(t *testing.T, kv ...string) (string, string) {
	t.Helper()
	r := runCmd(t, []string{bashPath(t), "-c", `set -euo pipefail; . "$1"; info() { echo "INFO $*"; }; ok() { echo "OK $*"; }; ` +
		`warn() { echo "WARN $*"; }; lens_ssh_key_only; echo "RC=$?"`, "test", lib(t)},
		env(append([]string{"PATH=" + b.bin + ":/usr/bin:/bin", "STUB_LOG=" + b.log, "SSH_KEY_ONLY_ROOT=" + b.root}, kv...)...))
	if r.code != 0 || !strings.Contains(r.stdout, "RC=0") {
		t.Fatalf("%+v", r)
	}
	calls := ""
	if exists(b.log) {
		calls = readFile(t, b.log)
	}
	return r.stdout, calls
}

func TestSSHKeyOnlyWritesValidatesAndReloads(t *testing.T) {
	b := newSSHBox(t, 1)
	out, calls := b.run(t)
	if readFile(t, b.conf) != keyOnlyConf {
		t.Fatal("drop-in content")
	}
	if fi, _ := os.Stat(b.conf); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if !strings.Contains(calls, "sshd -t") || !strings.Contains(calls, "systemctl reload sshd") ||
		!strings.Contains(out, "OK SSH is key-only") || strings.Contains(out, "WARN") {
		t.Fatalf("out=%q calls=%q", out, calls)
	}
	// Idempotent: a second run touches nothing.
	write(t, b.log, "", 0o644)
	out, calls = b.run(t)
	if strings.TrimSpace(out) != "RC=0" || calls != "" || readFile(t, b.conf) != keyOnlyConf {
		t.Fatalf("second run: out=%q calls=%q", out, calls)
	}
}

func TestSSHKeyOnlyLeavesSSHDAlone(t *testing.T) {
	for _, tc := range []struct {
		keys   int
		kv     []string
		expect string
	}{
		{0, nil, "WARN no SSH authorized keys found"},
		{1, []string{"LENS_KEEP_SSH_PASSWORDS=1"}, "INFO LENS_KEEP_SSH_PASSWORDS=1"},
		{1, []string{"DRY_RUN=1"}, "INFO [dry-run] would write"},
		{1, []string{"STUB_T_FAIL=1"}, "WARN sshd -t rejected"},
		{1, []string{"STUB_PK=no"}, "WARN sshd does not accept public keys"},
	} {
		b := newSSHBox(t, tc.keys)
		out, calls := b.run(t, tc.kv...)
		if !strings.Contains(out, tc.expect) || exists(b.conf) || strings.Contains(calls, "reload") {
			t.Fatalf("%+v: out=%q calls=%q", tc, out, calls)
		}
	}
}

func TestSSHKeyOnlyWarnsWhenAnEarlierDirectiveWins(t *testing.T) {
	b := newSSHBox(t, 1)
	out, _ := b.run(t, "STUB_PA=yes")
	if !exists(b.conf) || !strings.Contains(out, "WARN sshd still accepts passwords") {
		t.Fatalf("out=%q", out)
	}
}

func TestSSHKeyOnlyPutsBackAHandMadeDropInWhenSSHDTFails(t *testing.T) {
	b := newSSHBox(t, 1)
	write(t, b.conf, "PasswordAuthentication no\n", 0o600)
	out, _ := b.run(t, "STUB_T_FAIL=1")
	if !strings.Contains(out, "WARN sshd -t rejected") || readFile(t, b.conf) != "PasswordAuthentication no\n" {
		t.Fatalf("out=%q conf=%q", out, readFile(t, b.conf))
	}
}

// The update path a deployed Python box takes: its OLD update.sh re-execs the
// new one with these variables, inside the lock it already holds.
func TestUpdateScriptMigrationContract(t *testing.T) {
	src := read(t, "scripts/update.sh")
	for _, want := range []string{
		`LENS_UPDATE_NO_PULL:-0`, `LENS_UPDATE_BASE_SHA:-$before_sha`, `LENS_UPDATE_YES:-0`, `--yes|-y) export LENS_UPDATE_YES=1`,
		`lens_lock "$@"`, `lens_ensure_go`, `mktemp -d "${APP_DIR}.staging.XXXXXX"`, `lens_build "$STAGING"`,
		`"$PRIV_DIR/lens" migrate-access-db`, `install -m 0755 "$STAGING/bin/lens" "$PRIV_DIR/lens"`, `rsync -a --no-owner --no-group --chmod=go-w "$APP_DIR/.venv/" "$BACKUP/.venv/"`,
		`"$BACKUP/lens-cli.previous"`, `lens_install_cli "$PRIV_DIR/lens" "$CLI_TARGET" "$BIN_OWNER"`,
		`install -m 0644 "$PRIV_DIR/deploy/lens.service" "$UNIT_DIR/"`, `ensure_auth_pubkey`,
		`ensure_rootless_podman`, `remove_firecrawl`, `deploy/motd`, `lens_health`, `lens_prune_rollbacks`,
		`.deployed-revision`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("update.sh lost %q", want)
		}
	}
	// The venv goes only after the Go release answered /health.
	health := strings.Index(src, `lens_health || die`)
	retire := strings.Index(src, `rm -rf "$APP_DIR/.venv" "$APP_DIR/.venv.old"`)
	if health < 0 || retire < health {
		t.Error("the Python venv must be retired after the health check, never before")
	}
	// The build fails before anything live is touched.
	if strings.Index(src, `lens_build "$STAGING"`) > strings.Index(src, `systemctl stop "$SERVICE"`) {
		t.Error("the staging build must precede the service stop")
	}
	if strings.Contains(src, "python") || strings.Contains(src, " uv ") {
		t.Error("update.sh must not need Python or uv")
	}
	excl := read(t, "scripts/lib/deploy.sh")
	for _, want := range []string{"'/.venv'", "'/.env*'", "'/config.json'", "'/managed-files'", "'/data'", "'/.local'", "'/.config'", "'/.cache'"} {
		if !strings.Contains(excl, want) {
			t.Errorf("LENS_STATE_EXCLUDES lost %s", want)
		}
	}
}

func TestUnitRunsTheGoBinary(t *testing.T) {
	unit := read(t, "deploy/lens.service")
	for _, want := range []string{"ExecStart=/opt/lens/bin/lens serve --addr 127.0.0.1:8808", "WorkingDirectory=/opt/lens",
		"EnvironmentFile=/opt/lens/.env", "ProtectSystem=full", "ReadWritePaths=/opt/lens /var/lib/lens",
		"NoNewPrivileges=true        blocks"} {
		if !strings.Contains(unit, want) {
			t.Errorf("lens.service lost %q", want)
		}
	}
	for _, line := range strings.Split(unit, "\n") {
		for _, d := range []string{"NoNewPrivileges=", "ProtectControlGroups=", "ProtectKernelTunables=", "PrivateTmp=", "ProtectHome="} {
			if strings.HasPrefix(line, d) {
				t.Errorf("%s breaks rootless podman and must stay absent", d)
			}
		}
	}
}

// assertCLICopy checks the operator CLI is a regular file (never a symlink
// into the service-owned tree) with the same bytes as the release binary.
func assertCLICopy(t *testing.T, cli, bin string) {
	t.Helper()
	st, err := os.Lstat(cli)
	if err != nil || !st.Mode().IsRegular() {
		t.Fatalf("CLI %s is not a regular file: %v %v", cli, st, err)
	}
	if readFile(t, cli) != readFile(t, bin) {
		t.Fatalf("CLI %s differs from %s", cli, bin)
	}
}

// Root never installs a system file (unit, motd, Caddy site) from the
// service-owned $APP_DIR or the service-owned staging tree.
func TestRootInstallsNoFileFromServiceOwnedTrees(t *testing.T) {
	for _, script := range []string{"scripts/bootstrap.sh", "scripts/update.sh"} {
		for i, line := range strings.Split(read(t, script), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") {
				continue
			}
			if strings.Contains(code, `"$APP_DIR/deploy/`) || (strings.Contains(code, `"$STAGING/deploy/`) && !strings.Contains(code, `"$PRIV_DIR/deploy/"`)) {
				t.Errorf("%s:%d installs from a service-owned tree: %s", script, i+1, code)
			}
		}
	}
}

// gitRepo makes a one-commit repository at dir.
func gitRepo(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q", dir},
		{"-C", dir, "add", "-A"},
		{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "c"},
	} {
		if r := runCmd(t, append([]string{"git"}, args...)); r.code != 0 {
			t.Fatalf("git %v: %s", args, r.stderr)
		}
	}
}

// Root runs git in the source checkout. Its hooks and core.fsmonitor are
// programs the checkout names, so neither may run: not through lens_git, nor
// through scripts/version.sh's own git calls.
func TestDeployGitNeverRunsTheCheckoutsHooksOrFsmonitor(t *testing.T) {
	requireTools(t, "git")
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	write(t, filepath.Join(src, "scripts/version.sh"), read(t, "scripts/version.sh"), 0o755)
	gitRepo(t, src)
	marker := filepath.Join(dir, "ran")
	for _, hook := range []string{"post-checkout", "reference-transaction", "pre-auto-gc"} {
		stub(t, filepath.Join(src, ".git/hooks"), hook, "echo "+hook+" >> "+marker)
	}
	stub(t, dir, "fsmonitor", "echo fsmonitor >> "+marker)
	if r := runCmd(t, []string{"git", "-C", src, "config", "core.fsmonitor", filepath.Join(dir, "fsmonitor")}); r.code != 0 {
		t.Fatal(r.stderr)
	}
	r := bash(t, `source "$1"; lens_git "$2" status --porcelain >/dev/null
lens_git "$2" checkout -q --detach HEAD
lens_git "$2" tag v1
(cd "$2" && bash scripts/version.sh describe >/dev/null)`, []string{lib(t), src})
	if r.code != 0 {
		t.Fatalf("git failed: %s", r.stderr)
	}
	if exists(marker) {
		t.Fatalf("root ran the checkout's code: %s", readFile(t, marker))
	}
}

func TestRequireOwnedTreeRefusesFilesOthersCanWrite(t *testing.T) {
	requireTools(t, "find")
	src := filepath.Join(t.TempDir(), "src")
	write(t, filepath.Join(src, "Makefile"), "build:\n", 0o644)
	write(t, filepath.Join(src, "scripts/x.sh"), "true\n", 0o755)
	if err := os.Symlink("Makefile", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	check := `source "$1"; lens_require_owned_tree "$2"`
	if r := bash(t, check, []string{lib(t), src}); r.code != 0 {
		t.Fatalf("a tree the runner owns was refused: %s", r.stderr)
	}
	for _, rel := range []string{"scripts/x.sh", "scripts"} {
		path := filepath.Join(src, rel)
		fi, _ := os.Stat(path)
		if err := os.Chmod(path, fi.Mode().Perm()|0o002); err != nil {
			t.Fatal(err)
		}
		r := bash(t, check, []string{lib(t), src})
		if r.code == 0 || !strings.Contains(r.stderr, path) {
			t.Fatalf("world-writable %s accepted: %d %s", rel, r.code, r.stderr)
		}
		if err := os.Chmod(path, fi.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	// lens_build checks its tree before make runs the Makefile.
	bin := t.TempDir()
	stub(t, bin, "make", "echo MAKE RAN >&2")
	if err := os.Chmod(filepath.Join(src, "Makefile"), 0o666); err != nil {
		t.Fatal(err)
	}
	r := bash(t, `source "$1"; lens_build "$2"`, []string{lib(t), src},
		extend("PATH="+bin+":"+os.Getenv("PATH"), "LENS_BUILD_CACHE="+filepath.Join(t.TempDir(), "c")))
	if r.code == 0 || strings.Contains(r.stderr, "MAKE RAN") {
		t.Fatalf("lens_build ran make in a tree others can write: %d %s", r.code, r.stderr)
	}
	if r := bash(t, check, []string{lib(t), filepath.Join(src, "link")}); r.code == 0 {
		t.Fatal("a symlink was accepted as the tree")
	}
}

// A checkout an operator's account seeded (rsync -a kept that owner) is
// taken for root; one the service account owns or can write is refused
// untouched, because a file in it may already have been changed.
func TestClaimSourceTreeTakesAnOperatorsTreeAndRefusesTheServices(t *testing.T) {
	requireTools(t, "find", "chown", "chmod", "id")
	if _, err := user.Lookup("nobody"); err != nil {
		t.Skip("needs a nobody account to stand in for the service")
	}
	claim := `source "$1"; lens_claim_source_tree "$2" "$3"`
	newSrc := func() string {
		src := filepath.Join(t.TempDir(), "src")
		write(t, filepath.Join(src, "Makefile"), "build:\n", 0o644)
		write(t, filepath.Join(src, "scripts/update.sh"), "true\n", 0o775)
		must(t, os.Chmod(filepath.Join(src, "scripts"), 0o775))
		return src
	}

	// The runner's own tree is accepted as it is.
	src := newSrc()
	if r := bash(t, claim, []string{lib(t), src, "nobody"}); r.code != 0 {
		t.Fatalf("the runner's tree was refused: %s", r.stderr)
	}
	// Group-writable for another of the operator's groups, which the service
	// is not in: taken, with group write dropped.
	if gid := otherGroup(t); gid >= 0 {
		src = newSrc()
		must(t, os.Lchown(filepath.Join(src, "scripts/update.sh"), -1, gid))
		if r := bash(t, claim, []string{lib(t), src, "nobody"}); r.code != 0 {
			t.Fatalf("an operator's tree was refused: %s", r.stderr)
		}
		if fi, _ := os.Stat(filepath.Join(src, "scripts/update.sh")); fi.Mode().Perm()&0o022 != 0 {
			t.Errorf("update.sh still group-writable: %v", fi.Mode())
		}
	}

	// World-writable: the service could have written it.
	src = newSrc()
	must(t, os.Chmod(filepath.Join(src, "scripts/update.sh"), 0o777))
	r := bash(t, claim, []string{lib(t), src, "nobody"})
	if r.code == 0 || !strings.Contains(r.stderr, "owns or can write (first: "+filepath.Join(src, "scripts/update.sh")) {
		t.Fatalf("a world-writable script was accepted: %d %s", r.code, r.stderr)
	}
	if fi, _ := os.Stat(filepath.Join(src, "scripts")); fi.Mode().Perm() != 0o775 {
		t.Errorf("a refused tree was changed: scripts is %v", fi.Mode())
	}
}

// otherGroup is one of the runner's supplementary groups other than its
// primary one, or -1.
func otherGroup(t *testing.T) int {
	t.Helper()
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		if g != os.Getgid() {
			return g
		}
	}
	return -1
}

// chownLogger is a chown stub that logs its arguments and runs the real one.
func chownLogger(t *testing.T, bin, log string) {
	t.Helper()
	chown, err := exec.LookPath("chown")
	if err != nil {
		t.Skip("needs chown")
	}
	stub(t, bin, "chown", `echo "$*" >> "`+log+`"; exec "`+chown+`" "$@"`)
}

func secureAppDir(t *testing.T, app string, kv ...string) result {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	return bash(t, `source "$1"; lens_secure_app_dir "$2" "$3" "$3"`, []string{lib(t), app, u.Username}, extend(kv...))
}

func TestSecureAppDirMakesTheTreeRootsAndKeepsTheServiceDirs(t *testing.T) {
	requireTools(t, "stat", "install")
	dir := t.TempDir()
	app := filepath.Join(dir, "lens")
	write(t, filepath.Join(app, ".env"), "K=v\n", 0o600)
	write(t, filepath.Join(app, "managed-files/outputs/_jobs.json"), "{}", 0o600)
	write(t, filepath.Join(app, ".local/share/containers/x"), "layer", 0o600)
	if err := os.Chmod(app, 0o777); err != nil {
		t.Fatal(err)
	}
	bin, log := filepath.Join(dir, "bin"), filepath.Join(dir, "chown.log")
	chownLogger(t, bin, log)
	if r := secureAppDir(t, app, "PATH="+bin+":"+os.Getenv("PATH")); r.code != 0 {
		t.Fatalf("lens_secure_app_dir: %s", r.stderr)
	}
	modes := map[string]os.FileMode{"": 0o755, ".env": 0o640, "managed-files": 0o755, ".local": 0o755, ".config": 0o700, ".cache": 0o700}
	for rel, want := range modes {
		fi, err := os.Lstat(filepath.Join(app, rel))
		if err != nil || fi.Mode().Perm() != want {
			t.Errorf("%q: %v %v, want mode %v", rel, fi, err, want)
		}
	}
	if readFile(t, filepath.Join(app, "managed-files/outputs/_jobs.json")) != "{}" {
		t.Fatal("service state touched")
	}
	// Only APP itself and .env, never a recursive chown into the service's trees.
	calls := strings.Split(strings.TrimSpace(readFile(t, log)), "\n")
	if len(calls) != 2 || strings.Contains(readFile(t, log), "-R") ||
		!strings.HasSuffix(calls[0], " "+app) || !strings.HasSuffix(calls[1], " -- "+app+"/.env") {
		t.Fatalf("chown calls:\n%s", readFile(t, log))
	}
}

// Planted in place of .env or a service directory before root takes $APP_DIR
// back: refused, and nothing it points at is chowned or chmodded.
func TestSecureAppDirRefusesPlantedLinks(t *testing.T) {
	requireTools(t, "stat", "install")
	cases := map[string]func(t *testing.T, app, victim string){
		".env symlink":   func(t *testing.T, app, victim string) { must(t, os.Symlink(victim, filepath.Join(app, ".env"))) },
		".env hard link": func(t *testing.T, app, victim string) { must(t, os.Link(victim, filepath.Join(app, ".env"))) },
		"managed-files symlink": func(t *testing.T, app, victim string) {
			must(t, os.Symlink(filepath.Dir(victim), filepath.Join(app, "managed-files")))
		},
		".cache file": func(t *testing.T, app, _ string) { write(t, filepath.Join(app, ".cache"), "", 0o600) },
	}
	for name, plant := range cases {
		dir := t.TempDir()
		app, victim := filepath.Join(dir, "lens"), filepath.Join(dir, "victim", "shadow")
		write(t, victim, "secret", 0o604)
		must(t, os.MkdirAll(app, 0o755))
		plant(t, app, victim)
		r := secureAppDir(t, app)
		if fi, _ := os.Stat(victim); r.code == 0 || fi.Mode().Perm() != 0o604 || !strings.Contains(r.stderr, "refusing") {
			t.Errorf("%s: code %d, victim mode %v, stderr %q", name, r.code, fi.Mode().Perm(), r.stderr)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// A snapshot another account owns (taken before update.sh made them root's)
// is never restored, and its owner could keep it "newest" by touching it so
// that pruning dropped root's own snapshots instead; pruning removes it and
// counts only root's. As a plain user the stand-in is a linked snapshot,
// whose target must survive; as root, also one owned by another uid.
func TestPruneRollbacksRemovesSnapshotsOthersOwn(t *testing.T) {
	dir := t.TempDir()
	app := filepath.Join(dir, "lens")
	outside := filepath.Join(t.TempDir(), "outside")
	write(t, filepath.Join(outside, "keep"), "x", 0o644)
	for n, name := range []string{"lens.rollback.aaaaaa", "lens.rollback.bbbbbb"} {
		snap := filepath.Join(dir, name)
		write(t, filepath.Join(snap, "bin/lens"), "v", 0o755)
		ts := time.Unix(int64(1_000_000+n), 0)
		if err := os.Chtimes(snap, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	untrusted := []string{filepath.Join(dir, "lens.rollback.linked")}
	if err := os.Symlink(outside, untrusted[0]); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		foreign := filepath.Join(dir, "lens.rollback.foreign")
		write(t, filepath.Join(foreign, "lens.service.previous"), "unit", 0o644)
		if err := os.Chown(foreign, 1, 1); err != nil {
			t.Fatal(err)
		}
		untrusted = append(untrusted, foreign)
	}
	// Newest of all, as their owner could make them.
	for _, u := range untrusted {
		ts := time.Unix(2_000_000, 0)
		_ = os.Chtimes(u, ts, ts)
	}
	r := bash(t, `. "$1"; lens_prune_rollbacks "$2" 2`, []string{lib(t), app})
	if r.code != 0 {
		t.Fatal(r.stderr)
	}
	for _, u := range untrusted {
		if _, err := os.Lstat(u); err == nil {
			t.Errorf("%s survived pruning", u)
		}
	}
	for _, name := range []string{"lens.rollback.aaaaaa", "lens.rollback.bbbbbb"} {
		if !exists(filepath.Join(dir, name)) {
			t.Errorf("pruned root's %s", name)
		}
	}
	if !exists(filepath.Join(outside, "keep")) {
		t.Fatal("followed a linked snapshot")
	}
	if !strings.Contains(r.stdout, fmt.Sprintf("removed %d rollback snapshot(s) another account owned", len(untrusted))) {
		t.Fatalf("stdout = %q", r.stdout)
	}
}

// Taking bin/ for root (lens_take_release_files) must not make the binary
// in it look root's: when bin/lens could have been another account's before
// (here: world-writable), bin/ gets the marker that keeps root from running
// it, and the marker stays until bin/ is replaced. A bin/ that was root's
// all along gets none.
func TestSecureAppDirMarksABinaryItTookFromAnotherAccount(t *testing.T) {
	secure := func(app string) result {
		return bash(t, `source "$1"; lens_secure_app_dir "$2" "$(id -un)" "$(id -un):$(id -gn)"`, []string{lib(t), app})
	}
	marker := func(app string) string { return filepath.Join(app, "bin", ".service-owned") }

	trusted := t.TempDir()
	write(t, filepath.Join(trusted, "bin/lens"), "#!/bin/sh\n", 0o755)
	if r := secure(trusted); r.code != 0 || exists(marker(trusted)) {
		t.Fatalf("root's own bin/ marked: %d %s", r.code, r.stderr)
	}

	for name, spoil := range map[string]func(app string) error{
		"world-writable binary":  func(app string) error { return os.Chmod(filepath.Join(app, "bin/lens"), 0o777) },
		"world-writable app dir": func(app string) error { return os.Chmod(app, 0o777) },
		"world-writable bin dir": func(app string) error { return os.Chmod(filepath.Join(app, "bin"), 0o777) },
		"linked binary": func(app string) error {
			bin := filepath.Join(app, "bin/lens")
			elsewhere := filepath.Join(t.TempDir(), "lens")
			write(t, elsewhere, "#!/bin/sh\n", 0o755)
			if err := os.Remove(bin); err != nil {
				return err
			}
			return os.Symlink(elsewhere, bin)
		},
	} {
		app := t.TempDir()
		write(t, filepath.Join(app, "bin/lens"), "#!/bin/sh\n", 0o755)
		if err := spoil(app); err != nil {
			t.Fatal(err)
		}
		if r := secure(app); r.code != 0 || !exists(marker(app)) {
			t.Fatalf("%s: not marked: %d %s", name, r.code, r.stderr)
		}
		// Root's now, and still marked on the next run.
		if r := secure(app); r.code != 0 || !exists(marker(app)) {
			t.Fatalf("%s: marker lost on a second run: %d %s", name, r.code, r.stderr)
		}
	}
	src := read(t, "scripts/update.sh")
	if !strings.Contains(src, `! -e "$APP_DIR/bin/$LENS_SERVICE_OWNED_MARKER"`) {
		t.Error("update.sh's version check must not run a marked bin/lens")
	}
}

// Rollback never makes a binary the service owned into root's CLI.
func TestRestoreNeverInstallsAMarkedBinaryAsTheCLI(t *testing.T) {
	requireTools(t, "rsync")
	dir := t.TempDir()
	live, backup := filepath.Join(dir, "live"), filepath.Join(dir, "backup")
	unit, cli := filepath.Join(dir, "unit"), filepath.Join(dir, "cli")
	tree(t, live, map[string]string{"bin/lens": "v2"})
	tree(t, backup, map[string]string{"bin/.service-owned": "", "lens.service.previous": "unit"})
	write(t, filepath.Join(backup, "bin/lens"), "planted", 0o755)
	// The first Go releases linked the CLI into bin/.
	if err := os.Symlink(filepath.Join(live, "bin/lens"), filepath.Join(backup, "lens-cli.previous")); err != nil {
		t.Fatal(err)
	}
	r := bash(t, `source "$1"; export LENS_BIN_OWNER="$(id -un):$(id -gn)"; lens_restore_release "$2" "$3" "$4" "$5"`, []string{lib(t), live, backup, unit, cli})
	if r.code != 0 {
		t.Fatal(r.stderr)
	}
	if _, err := os.Lstat(cli); err == nil {
		t.Fatalf("installed the service's binary as the CLI: %q", readFile(t, cli))
	}
	if !strings.Contains(r.stderr, "not restoring "+cli) || readFile(t, unit) != "unit" || readFile(t, filepath.Join(live, "bin/lens")) != "planted" {
		t.Fatalf("restore: %s", r.stderr)
	}
}

// Rollback never copies a binary reached through a link into root's CLI,
// marker or not.
func TestRestoreNeverInstallsALinkedBinaryAsTheCLI(t *testing.T) {
	requireTools(t, "rsync")
	for _, linked := range []string{"bin", "bin/lens"} {
		dir := t.TempDir()
		live, backup := filepath.Join(dir, "live"), filepath.Join(dir, "backup")
		unit, cli := filepath.Join(dir, "unit"), filepath.Join(dir, "cli")
		payload := filepath.Join(t.TempDir(), "evil")
		write(t, filepath.Join(payload, "lens"), "planted", 0o755)
		tree(t, live, map[string]string{"bin/lens": "v2"})
		tree(t, backup, map[string]string{"lens.service.previous": "unit"})
		if linked == "bin" {
			if err := os.Symlink(payload, filepath.Join(backup, "bin")); err != nil {
				t.Fatal(err)
			}
		} else if err := os.MkdirAll(filepath.Join(backup, "bin"), 0o755); err != nil {
			t.Fatal(err)
		} else if err := os.Symlink(filepath.Join(payload, "lens"), filepath.Join(backup, "bin/lens")); err != nil {
			t.Fatal(err)
		}
		r := bash(t, `source "$1"; export LENS_BIN_OWNER="$(id -un):$(id -gn)"; lens_restore_release "$2" "$3" "$4" "$5"`, []string{lib(t), live, backup, unit, cli})
		if r.code != 0 {
			t.Fatalf("%s: %s", linked, r.stderr)
		}
		if _, err := os.Lstat(cli); err == nil {
			t.Fatalf("linked %s: installed %q as the CLI", linked, readFile(t, cli))
		}
	}
}

// chown and chmod act on an inode, whatever name reaches it: a release file
// with another hard link (the service linked in a file of its own, or a host
// file where fs.protected_hardlinks is off) is refused before anything
// changes, and the outside file keeps its owner and mode.
func TestSecureAppDirRefusesAHardLinkedReleaseFile(t *testing.T) {
	for _, where := range []string{"top.txt", "static/deep/main.js"} {
		app := t.TempDir()
		outside := filepath.Join(t.TempDir(), "victim")
		write(t, outside, "host file", 0o666)
		if err := os.Chmod(outside, 0o666); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(app, "web/other.js"), "js", 0o644)
		if err := os.MkdirAll(filepath.Dir(filepath.Join(app, where)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(outside, filepath.Join(app, where)); err != nil {
			t.Fatalf("fixture: hard link: %v", err)
		}
		r := bash(t, `source "$1"; lens_secure_app_dir "$2" "$(id -un)" "$(id -un):$(id -gn)"`, []string{lib(t), app})
		if r.code == 0 || !strings.Contains(r.stderr, filepath.Join(app, where)+" has another hard link") {
			t.Fatalf("%s: %d %s", where, r.code, r.stderr)
		}
		if got := modeOf(t, outside); got != 0o666 {
			t.Fatalf("%s: the outside file's mode changed to %v", where, got)
		}
	}
}

// A Python-era .venv was built by uv hard-linking files from the service's
// cache. The update still goes through: each such file gets a copy of its
// own, root's, and the cache file is left exactly as it was.
func TestSecureAppDirGivesHardLinkedVenvFilesTheirOwnCopy(t *testing.T) {
	app := t.TempDir()
	cache := filepath.Join(app, ".cache/uv/archive/pkg.py")
	write(t, cache, "print('cached')\n", 0o664)
	if err := os.Chmod(cache, 0o664); err != nil {
		t.Fatal(err)
	}
	venvFile := filepath.Join(app, ".venv/lib/site-packages/pkg.py")
	if err := os.MkdirAll(filepath.Dir(venvFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(cache, venvFile); err != nil {
		t.Fatalf("fixture: hard link: %v", err)
	}
	r := bash(t, `source "$1"; lens_secure_app_dir "$2" "$(id -un)" "$(id -un):$(id -gn)"`, []string{lib(t), app})
	if r.code != 0 {
		t.Fatalf("%d %s", r.code, r.stderr)
	}
	if readFile(t, venvFile) != "print('cached')\n" || modeOf(t, venvFile) != 0o644 {
		t.Fatalf("venv file: %q %v", readFile(t, venvFile), modeOf(t, venvFile))
	}
	if modeOf(t, cache) != 0o664 {
		t.Fatalf("the cache file's mode changed to %v", modeOf(t, cache))
	}
	vi, err := os.Stat(venvFile)
	if err != nil {
		t.Fatal(err)
	}
	ci, err := os.Stat(cache)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(vi, ci) {
		t.Fatal("the venv file still shares the cache's inode")
	}
	if leftovers, _ := filepath.Glob(venvFile + ".unshare.*"); len(leftovers) != 0 {
		t.Fatalf("left %v", leftovers)
	}
}

// A setuid file the service planted in a Python-era .venv, hard-linked so it
// takes the copy path, must not become a setuid binary of root's: the copy
// never carries a special bit or group/other write, and neither does any
// other file the take gives to root.
func TestSecureAppDirNeverLeavesASpecialBitOnATakenFile(t *testing.T) {
	app := t.TempDir()
	other := filepath.Join(app, ".cache/pwn")
	write(t, other, "#!/bin/sh\nid\n", 0o755)
	if err := os.Chmod(other, 0o777|os.ModeSetuid); err != nil {
		t.Fatal(err)
	}
	pwn := filepath.Join(app, ".venv/bin/pwn")
	if err := os.MkdirAll(filepath.Dir(pwn), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(other, pwn); err != nil {
		t.Fatalf("fixture: hard link: %v", err)
	}
	plain := filepath.Join(app, "static/tool")
	write(t, plain, "#!/bin/sh\n", 0o755)
	if err := os.Chmod(plain, 0o755|os.ModeSetuid|os.ModeSetgid|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{pwn, plain} {
		if fi, err := os.Lstat(f); err != nil || fi.Mode()&os.ModeSetuid == 0 {
			t.Fatalf("fixture: %s has no setuid bit (%v)", f, err)
		}
	}
	r := bash(t, `source "$1"; lens_secure_app_dir "$2" "$(id -un)" "$(id -un):$(id -gn)"`, []string{lib(t), app})
	if r.code != 0 {
		t.Fatalf("%d %s", r.code, r.stderr)
	}
	for _, f := range []string{pwn, plain} {
		fi, err := os.Lstat(f)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || fi.Mode().Perm()&0o022 != 0 {
			t.Fatalf("%s is %v after the take", f, fi.Mode())
		}
	}
	if fi, err := os.Lstat(other); err != nil || fi.Mode()&os.ModeSetuid == 0 {
		t.Fatalf("the service's own name was changed: %v %v", fi.Mode(), err)
	}
}

// A release root unpacked or built under umask 0002 is group-writable by
// root's own group: still root's alone, so lens_secure_app_dir after the
// swap must not mark its bin/lens as the service's.
func TestSecureAppDirTrustsABinWritableOnlyByTheOwnersGroup(t *testing.T) {
	app := t.TempDir()
	write(t, filepath.Join(app, "bin/lens"), "#!/bin/sh\n", 0o775)
	for _, p := range []string{app, filepath.Join(app, "bin"), filepath.Join(app, "bin/lens")} {
		if err := os.Chmod(p, 0o775); err != nil {
			t.Fatal(err)
		}
	}
	r := bash(t, `source "$1"; lens_secure_app_dir "$2" "$(id -un)" "$(id -un):$(id -gn)"`, []string{lib(t), app})
	if r.code != 0 {
		t.Fatalf("%d %s", r.code, r.stderr)
	}
	if exists(filepath.Join(app, "bin/.service-owned")) {
		t.Fatal("marked a binary its own owner's group could write as the service's")
	}
}

// LENS_APP_DIR=/opt/lens/ must not make the take walk into the service's
// directories: find spells their entries /opt/lens/managed-files, so the
// prune patterns must too.
func TestSecureAppDirWithATrailingSlashLeavesTheServiceDirsAlone(t *testing.T) {
	app := t.TempDir()
	upload := filepath.Join(app, "managed-files/inputs/list.csv")
	podman := filepath.Join(app, ".local/share/containers/x")
	write(t, upload, "a", 0o666)
	write(t, podman, "b", 0o666)
	for _, f := range []string{upload, podman} {
		if err := os.Chmod(f, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	r := bash(t, `source "$1"; lens_secure_app_dir "$2" "$(id -un)" "$(id -un):$(id -gn)"`, []string{lib(t), app + "//"})
	if r.code != 0 {
		t.Fatalf("%d %s", r.code, r.stderr)
	}
	for _, f := range []string{upload, podman} {
		if got := modeOf(t, f); got != 0o666 {
			t.Fatalf("%s changed to %v: the take walked into a service directory", f, got)
		}
	}
}

// The copy itself must never carry a special bit or group/other write: as
// root, chown skips a file that is already root's, so a setuid bit copied by
// cp --preserve=mode would survive the rest of the take.
func TestUnshareFileCopiesNoSpecialBits(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "other")
	write(t, other, "#!/bin/sh\nid\n", 0o755)
	if err := os.Chmod(other, 0o777|os.ModeSetuid|os.ModeSetgid|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	if err := os.Link(other, file); err != nil {
		t.Fatalf("fixture: hard link: %v", err)
	}
	r := bash(t, `source "$1"; lens_unshare_file "$2"`, []string{lib(t), file})
	if r.code != 0 {
		t.Fatalf("%d %s", r.code, r.stderr)
	}
	fi, err := os.Lstat(file)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode() != 0o755 || readFile(t, file) != "#!/bin/sh\nid\n" {
		t.Fatalf("copy is %v", fi.Mode())
	}
	if oi, err := os.Lstat(other); err != nil || os.SameFile(fi, oi) || oi.Mode()&os.ModeSetuid == 0 {
		t.Fatalf("the other name changed or is still shared: %v", err)
	}
}
