// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// LENS_APP_DIR=/opt/lens/ is the same home as /opt/lens: everything the
// update makes lands in the home's releases/, never beside or above it under
// a name spelled from the slash.
func TestUpdateWithATrailingSlashStagesInTheHome(t *testing.T) {
	for _, suffix := range []string{"/", "/.", "/./", "//."} {
		t.Run(suffix, func(t *testing.T) {
			b := newL2Box(t)
			mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
			sha2 := b.commit(t, "release 2")
			// The clone is told by --repo as lens update tells it, spelled
			// with the suffix too (an unsuffixed --repo would override
			// LENS_SRC_DIR and leave its spelling untested).
			trustLog := filepath.Join(t.TempDir(), "trust.log")
			mustOK(t, "update", runCmd(t, []string{bashPath(t), filepath.Join(b.app, "current/scripts/update.sh"), "--repo", b.src + suffix},
				env(b.env("APP_DIR="+b.app+suffix, "LENS_SRC_DIR="+b.src+suffix, "TRUST_LOG="+trustLog)...)))
			b.assertOn(t, b.link(t, "current"), sha2)
			// Root checks the clone, and names it, as filepath.Clean spells
			// it (lens_clean_dir), not as it was given.
			if got := readFile(t, trustLog); !strings.Contains(got, "check-trusted-tree "+b.src+"\n") || strings.Contains(got, b.src+suffix) {
				t.Errorf("root's check of the clone:\n%s", got)
			}
			if got := b.git(t, b.src, "rev-parse", "HEAD"); got != sha2 {
				t.Errorf("the clone is at %s, want %s", got, sha2)
			}
			// Nothing named from the home's or the clone's spelling beside
			// them (lens.*, .lens*, lens-src.*: staging, snapshots,
			// binaries) or inside their parent.
			ents, err := os.ReadDir(b.dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range ents {
				if strings.HasPrefix(e.Name(), "lens.") || strings.HasPrefix(e.Name(), ".lens") ||
					strings.HasPrefix(e.Name(), filepath.Base(b.src)+".") {
					t.Errorf("beside the home: %s", e.Name())
				}
			}
		})
	}
}

// The operator CLI names the service account LENS_APP_USER and carries that
// across sudo (APP_USER does not cross it), so update.sh must run the
// service's steps as that account, not as "lens".
func TestUpdateHonoursLensAppUser(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	b.commit(t, "release 2")
	if err := os.Remove(b.migrateLog); err != nil {
		t.Fatal(err)
	}
	mustOK(t, "update", b.update(t, "APP_USER=", "LENS_APP_USER="+b.user))
	if calls := readFile(t, b.migrateLog); !strings.Contains(calls, "--user "+b.user) || strings.Contains(calls, "--user lens ") {
		t.Fatalf("service steps:\n%s", calls)
	}
}

// Root's update starts from umask 022 whatever its caller's was: under
// Fedora's 0002 the release it stages would be group-writable.
func TestUpdateUnderAGroupWritableUmaskInstallsNoGroupWritableRelease(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	b.commit(t, "release 2")
	mustOK(t, "update", runCmd(t, []string{bashPath(t), "-c", `umask 0002; exec bash "$@"`, "test",
		filepath.Join(b.app, "current/scripts/update.sh"), "--repo", b.src}, env(b.env()...)))
	rel := filepath.Join(b.app, "releases", b.link(t, "current"))
	err := filepath.Walk(b.app, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rp, _ := filepath.Rel(b.app, p)
		top := strings.SplitN(rp, "/", 2)[0]
		if top == "managed-files" || top == ".local" || top == ".config" || top == ".cache" {
			return filepath.SkipDir // the service's
		}
		if fi.Mode()&os.ModeSymlink == 0 && fi.Mode().Perm()&0o022 != 0 {
			t.Errorf("%s is %v: writable by group or others", p, fi.Mode())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !exists(rel) {
		t.Fatal("no release")
	}
}

// Every script root runs starts from umask 022, before it creates anything.
func TestRootScriptsSetUmask022First(t *testing.T) {
	for _, script := range []string{"install.sh", "scripts/bootstrap.sh", "scripts/update.sh", "scripts/host.sh"} {
		src := read(t, script)
		set := strings.Index(src, "\nset -euo pipefail\n")
		umask := strings.Index(src, "\numask 022\n")
		if set < 0 || umask < 0 {
			t.Errorf("%s: no set -euo pipefail / umask 022", script)
			continue
		}
		// Only comments between the two.
		for _, line := range strings.Split(strings.TrimSpace(src[set+len("\nset -euo pipefail\n"):umask]), "\n") {
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
				t.Errorf("%s runs %q before umask 022", script, line)
			}
		}
	}
}

// bootstrap.sh takes the same service account and the same path spelling as
// update.sh, and asks version.sh about the checkout it names.
func TestBootstrapSharesUpdatesRootPathRules(t *testing.T) {
	src := read(t, "scripts/bootstrap.sh")
	for _, want := range []string{
		`APP_USER="${APP_USER:-${LENS_APP_USER:-lens}}"`,
		`APP_DIR="$(lens_clean_dir "$APP_DIR")"`,
		`INSTALL_SRC_DIR="$(lens_clean_dir "$INSTALL_SRC_DIR")"`,
		`scripts/version.sh" --repo "$INSTALL_SRC_DIR" describe`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("bootstrap.sh lost %q", want)
		}
	}
	if regexp.MustCompile(`version\.sh"? (released-at|describe|current)`).MatchString(src) {
		t.Error("bootstrap.sh asks version.sh without --repo")
	}
}

// A bootstrap re-run takes back from .env only the keys it writes there
// (LENS_ENV_KEYS). .env is the service's file, and root's own settings share
// its LENS_ prefix: a .env naming LENS_DEPLOY_TMP once made root chmod 0700
// whatever directory it named, and LENS_HOSTS_FILE or LENS_RELEASE_IDENTITY
// would steer the hosts file root edits or the signer it trusts.
func TestBootstrapReadsBackOnlyTheKeysItWrites(t *testing.T) {
	requireTools(t, "mkdir", "chmod", "mktemp", "stat")
	src := read(t, "scripts/bootstrap.sh")
	if !strings.Contains(src, `"$LENS_BIN" env set "$ENV_FILE" "${LENS_ENV_KEYS[@]}"`) {
		t.Fatal("bootstrap.sh writes back a key list other than LENS_ENV_KEYS")
	}
	block := between(t, src, `if [[ -f "$ENV_FILE" ]]; then`, "\n# Unified auth")

	dir := t.TempDir()
	ownTmp := filepath.Join(dir, "deploy-tmp")
	standIn := filepath.Join(dir, "etc") // what .env's LENS_DEPLOY_TMP names
	if err := os.Mkdir(standIn, 0o755); err != nil {
		t.Fatal(err)
	}
	pairs := [][2]string{
		{"AUTH_SIGNING_PUBKEY", "pk"},
		{"OPENROUTER_API_KEY", "sk-test"},
		{"LENS_AUTH_MODE", "central"},
		{"AUTH_LOGIN_URL", "https://login.example"},
		{"LENS_DEPLOY_TMP", standIn},
		{"LENS_HOSTS_FILE", filepath.Join(dir, "hosts")},
		{"LENS_RELEASE_IDENTITY", "https://github.com/attacker/x"},
		{"LENS_ENV_KEYS", "LENS_HOSTS_FILE"},
	}
	var dump strings.Builder
	for _, kv := range pairs {
		dump.WriteString("printf '%s\\000%s\\000' '" + kv[0] + "' '" + kv[1] + "'\n")
	}
	stub(t, dir, "lens", `[ "$1 $2" = "env dump0" ] || exit 2`+"\n"+dump.String())
	write(t, filepath.Join(dir, ".env"), "# read through the stub\n", 0o600)

	script := `. "$1"
info() { :; }
ENV_FILE="$2/.env" LENS_BIN="$2/lens"
` + block + `
f="$(lens_mktemp)"
printf 'tmp=%s\n' "$f"
printf 'standin=%s\n' "$(stat -c %a "$3")"
for k in AUTH_SIGNING_PUBKEY OPENROUTER_API_KEY LENS_AUTH_MODE AUTH_LOGIN_URL LENS_DEPLOY_TMP LENS_HOSTS_FILE LENS_RELEASE_IDENTITY; do
  printf '%s=%s\n' "$k" "$(printenv "$k" || true)"
done
printf 'signin=%s\n' "${SIGNIN_LOGIN_URL-}"
`
	r := bash(t, script, []string{lib(t), dir, standIn},
		env("PATH="+os.Getenv("PATH"), "HOME="+dir, "LENS_DEPLOY_TMP="+ownTmp))
	if r.code != 0 {
		t.Fatalf("import failed (%d): %s", r.code, r.stderr)
	}
	for _, want := range []string{
		"tmp=" + ownTmp + "/",
		"standin=755",
		"AUTH_SIGNING_PUBKEY=pk",
		"OPENROUTER_API_KEY=sk-test",
		"LENS_AUTH_MODE=central",
		"AUTH_LOGIN_URL=\n",
		"LENS_DEPLOY_TMP=" + ownTmp + "\n",
		"LENS_HOSTS_FILE=\n",
		"LENS_RELEASE_IDENTITY=\n",
		"signin=https://login.example",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("after the import, want %q in:\n%s", want, r.stdout)
		}
	}
}

// No root script makes a temp file in the shared temp dir: every bare mktemp
// goes through lens_mktemp, and the rest name a directory beside $APP_DIR.
func TestRootScriptsMakeNoSharedTempFiles(t *testing.T) {
	bare := regexp.MustCompile(`(^|[^_])mktemp( -d)?\)`)
	for _, script := range []string{"install.sh", "scripts/bootstrap.sh", "scripts/update.sh", "scripts/host.sh",
		"scripts/lib/deploy.sh", "scripts/lib/release.sh", "scripts/lib/layout2.sh", "scripts/rollback.sh", "scripts/lib/caddy-site.sh", "scripts/lib/hostname.sh", "scripts/lib/dnscheck.sh"} {
		for i, line := range strings.Split(read(t, script), "\n") {
			if bare.MatchString(line) {
				t.Errorf("%s:%d makes a temp file in the shared temp dir: %s", script, i+1, strings.TrimSpace(line))
			}
		}
	}
}

// lens_clean_dir spells a path exactly as filepath.Clean does, so the
// scripts and the Go operator commands (opscli, doctor) agree on it, and
// ${APP_DIR}.staging.* lands beside the home however LENS_APP_DIR is
// written.
func TestLensCleanDir(t *testing.T) {
	inputs := []string{
		"/opt/lens", "/opt/lens/", "/opt/lens///", "/", "//", "/opt/lens/.", "/opt/lens/./",
		"/opt/./lens", "/opt//lens", "/opt/lens/..", "/opt/x/../lens", "/..", "/../opt", "/opt/lens/.../",
		"/opt/lens/..staging", "opt/lens/", "./opt", "../opt/../..", ".", "", "a/b/../../..", "/opt/lens name/",
	}
	for _, in := range inputs {
		want := filepath.Clean(in)
		r := bash(t, `. "$1"; lens_clean_dir "$2"`, []string{lib(t), in})
		if r.code != 0 || r.stdout != want {
			t.Errorf("lens_clean_dir %q = %q (%d), want %q as filepath.Clean", in, r.stdout, r.code, want)
		}
	}
}

// lens_mktemp makes root's temp files in a 0700 directory of its own and
// refuses one that is a symlink or not a directory.
func TestLensMktemp(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, "deploy-tmp")
	r := bash(t, `. "$1"; f="$(lens_mktemp)"; d="$(lens_mktemp -d)"; printf '%s\n%s\n' "$f" "$d"`, []string{lib(t)},
		extend("LENS_DEPLOY_TMP="+tmp))
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	paths := strings.Fields(r.stdout)
	if len(paths) != 2 || filepath.Dir(paths[0]) != tmp || filepath.Dir(paths[1]) != tmp {
		t.Fatalf("temp paths %v, want both in %s", paths, tmp)
	}
	if fi, err := os.Stat(tmp); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("%s: %v %v", tmp, fi.Mode(), err)
	}
	// An existing directory is narrowed to 0700.
	if err := os.Chmod(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	if r := bash(t, `. "$1"; lens_mktemp >/dev/null`, []string{lib(t)}, extend("LENS_DEPLOY_TMP="+tmp)); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if fi, _ := os.Stat(tmp); fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v", fi.Mode())
	}
	// A symlink (to a directory this user owns) or a file is refused.
	link := filepath.Join(dir, "link")
	if err := os.Symlink(tmp, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	write(t, file, "", 0o600)
	for _, bad := range []string{link, file} {
		r := bash(t, `. "$1"; lens_mktemp`, []string{lib(t)}, extend("LENS_DEPLOY_TMP="+bad))
		if r.code == 0 || !strings.Contains(r.stderr, "refusing") {
			t.Errorf("%s: %+v", bad, r)
		}
	}
}

// version.sh --repo DIR answers for DIR's repository wherever it runs from;
// without it, from a directory outside the repository, it knows nothing.
func TestVersionScriptRepoOption(t *testing.T) {
	requireTools(t, "git")
	dir := filepath.Join(t.TempDir(), "lens-src")
	script := filepath.Join(dir, "scripts/version.sh")
	write(t, script, read(t, "scripts/version.sh"), 0o755)
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "x"}, {"tag", "-a", "v2026.12.17.2", "-m", "r"}} {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	elsewhere := t.TempDir()
	at := func(args ...string) result {
		return runCmd(t, append([]string{bashPath(t), script}, args...), func(c *exec.Cmd) { c.Dir = elsewhere })
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--repo", dir, "released-at", "HEAD"}, "v2026.12.17.2"},
		{[]string{"--repo=" + dir, "current"}, "2026.12.17.2"},
		{[]string{"--repo", dir, "describe"}, "2026.12.17.2"},
		{[]string{"current"}, "dev"},
		{[]string{"released-at", "HEAD"}, ""},
	} {
		if r := at(tc.args...); r.code != 0 || strings.TrimSpace(r.stdout) != tc.want {
			t.Errorf("version.sh %v = (%d, %q, %q), want %q", tc.args, r.code, r.stdout, r.stderr, tc.want)
		}
	}

	// Root reads a checkout another account owns (a legacy service-owned
	// /opt/lens-src, an operator's clone under sudo) as lens_git does, with
	// safe.directory scoped to it, instead of taking git's refusal for "no
	// tag" and building from source. GIT_TEST_ASSUME_DIFFERENT_OWNER makes
	// git treat the test's own repository as someone else's.
	otherOwner := func(cwd string, args ...string) result {
		return runCmd(t, append([]string{bashPath(t), script}, args...), func(c *exec.Cmd) {
			c.Dir = cwd
			c.Env = append(os.Environ(), "GIT_TEST_ASSUME_DIFFERENT_OWNER=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		})
	}
	// git's ownership check compares safe.directory with the checkout's
	// real path (older git literally), so a relative --repo or one through
	// a symlink must reach git resolved.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Dir(dir), link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--repo", dir, "released-at", "HEAD"}, "v2026.12.17.2"},
		{[]string{"--repo", dir, "describe"}, "2026.12.17.2"},
		{[]string{"--repo", filepath.Join(link, "lens-src"), "released-at", "HEAD"}, "v2026.12.17.2"},
		{[]string{"--repo", "../" + filepath.Base(filepath.Dir(dir)) + "/lens-src", "released-at", "HEAD"}, "v2026.12.17.2"},
	} {
		if r := otherOwner(filepath.Dir(dir), tc.args...); r.code != 0 || strings.TrimSpace(r.stdout) != tc.want {
			t.Errorf("another owner's checkout: version.sh %v = (%d, %q, %q), want %q", tc.args, r.code, r.stdout, r.stderr, tc.want)
		}
	}
	// lens_git, which the deploy runs root's own git through, the same way.
	for _, src := range []string{dir, filepath.Join(link, "lens-src"), "lens-src"} {
		r := bash(t, `. "$1"; cd "$2" && lens_git "$3" rev-parse --show-toplevel`, []string{lib(t), filepath.Dir(dir), src},
			extend("GIT_TEST_ASSUME_DIFFERENT_OWNER=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"))
		if r.code != 0 {
			t.Errorf("another owner's checkout: lens_git %q = (%d, %q)", src, r.code, r.stderr)
		}
	}

	// With --repo the caller names the checkout, so one git cannot read
	// as a lens checkout is an error, not "dev" or "no tag". DIR must be
	// the repository's top level.
	for _, args := range [][]string{
		{"--repo", filepath.Join(dir, "scripts"), "current"},
		{"--repo", filepath.Join(dir, "scripts"), "released-at", "HEAD"},
		{"--repo", filepath.Join(dir, "scripts"), "describe"},
		{"--repo", elsewhere, "released-at", "HEAD"},
	} {
		if r := at(args...); r.code == 0 || !strings.Contains(r.stderr, "not a lens checkout") {
			t.Errorf("version.sh %v = (%d, %q, %q), want an error", args, r.code, r.stdout, r.stderr)
		}
	}
	for _, bad := range [][]string{{"--repo"}, {"--repo", ""}, {"--repo="}} {
		if r := at(bad...); r.code == 0 {
			t.Errorf("version.sh %v succeeded", bad)
		}
	}
}

// update.sh and bootstrap.sh decide between the signed release and a source
// build on version.sh's released-at, which already answers "no tag" with
// success and an empty line. Any failure of it must stop the deploy, never
// read as "no tag": that would build from source and skip the release's
// signature check.
func TestReleasedAtFailuresStopTheDeploy(t *testing.T) {
	// bootstrap.sh no longer reads it: its target is --tag, the latest
	// release, or with --from-source origin's default branch, never what the
	// root-only clone's HEAD happens to be.
	if strings.Contains(read(t, "scripts/bootstrap.sh"), "released-at") {
		t.Error("bootstrap.sh reads released-at again: check it stops on failure, as update.sh does")
	}
	for _, script := range []string{"scripts/update.sh"} {
		n := 0
		for i, line := range strings.Split(read(t, script), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") || !strings.Contains(code, "released-at") {
				continue
			}
			n++
			if strings.Contains(code, "|| true") || strings.Contains(code, "2>/dev/null") || !strings.Contains(code, "|| die ") {
				t.Errorf("%s:%d swallows a released-at failure: %s", script, i+1, code)
			}
		}
		if n == 0 {
			t.Errorf("%s: no released-at call found", script)
		}
	}
}

// Bootstrap clones before its dnf step, so on a host without git it installs
// git first rather than failing there.
func TestLensEnsureGit(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := exec.LookPath("ln")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		hasGit   bool
		dnfOK    bool
		wantCode int
		wantDnf  string
	}{
		{"git present: nothing installed", true, true, 0, ""},
		{"git missing: dnf installs it", false, true, 0, "install -y git\n"},
		{"git missing and dnf fails", false, false, 1, "install -y git\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubs := t.TempDir()
			log := filepath.Join(stubs, "dnf.log")
			if tc.hasGit {
				if err := os.Symlink(realGit, filepath.Join(stubs, "git")); err != nil {
					t.Fatal(err)
				}
			}
			dnf := "#!" + bashPath(t) + "\necho \"$*\" >> " + log + "\n"
			if tc.dnfOK {
				dnf += ln + " -s " + realGit + " " + filepath.Join(stubs, "git") + "\n"
			} else {
				dnf += "exit 1\n"
			}
			write(t, filepath.Join(stubs, "dnf"), dnf, 0o755)
			r := bash(t, `. "$1"; PATH="$2"; rc=0; lens_ensure_git || rc=$?; echo "rc=$rc"`, []string{lib(t), stubs})
			if r.stdout != "rc="+strconv.Itoa(tc.wantCode)+"\n" {
				t.Fatalf("%+v", r)
			}
			got, _ := os.ReadFile(log)
			if string(got) != tc.wantDnf {
				t.Fatalf("dnf calls %q, want %q", got, tc.wantDnf)
			}
		})
	}
	src := read(t, "scripts/bootstrap.sh")
	ensure, clone := strings.Index(src, "lens_ensure_git || die"), strings.Index(src, "command git clone")
	if ensure < 0 || clone < 0 || ensure > clone {
		t.Fatal("bootstrap.sh must run lens_ensure_git before it clones")
	}
}

// version.sh --repo reads a checkout another account may own (it sets
// safe.directory), so it turns off the checkout's programs itself instead
// of relying on the caller's lens_git_harden: run on its own, as root, its
// `git status` must not run a core.fsmonitor the checkout names.
func TestVersionScriptRepoRunsNoCheckoutPrograms(t *testing.T) {
	requireTools(t, "git")
	dir := filepath.Join(t.TempDir(), "lens-src")
	write(t, filepath.Join(dir, "scripts/version.sh"), read(t, "scripts/version.sh"), 0o755)
	marker := filepath.Join(t.TempDir(), "ran")
	monitor := filepath.Join(t.TempDir(), "monitor")
	write(t, monitor, "#!"+bashPath(t)+"\necho \"$0 $*\" >> "+marker+"\n", 0o755)
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "x"}, {"tag", "-a", "v2026.12.17.2", "-m", "r"}, {"config", "core.fsmonitor", monitor}} {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	// No GIT_CONFIG_COUNT from a caller, and git treats the checkout as
	// another account's, as root on a service-owned checkout does.
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_CONFIG_") {
			env = append(env, kv)
		}
	}
	env = append(env, "GIT_TEST_ASSUME_DIFFERENT_OWNER=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	for _, args := range [][]string{{"--repo", dir, "describe"}, {"--repo", dir, "current"}, {"--repo", dir, "released-at", "HEAD"}} {
		r := runCmd(t, append([]string{bashPath(t), filepath.Join(dir, "scripts/version.sh")}, args...), func(c *exec.Cmd) {
			c.Dir = t.TempDir()
			c.Env = env
		})
		if r.code != 0 || !strings.Contains(r.stdout, "2026.12.17.2") {
			t.Fatalf("version.sh %v = %+v", args, r)
		}
	}
	if got, err := os.ReadFile(marker); err == nil {
		t.Fatalf("version.sh --repo ran the checkout's core.fsmonitor: %s", got)
	}
	// Control: the planted monitor is live for a plain git status.
	cmd := exec.Command("git", "-C", dir, "status", "--porcelain")
	control := append([]string{}, env...)
	control = append(control, "GIT_TEST_ASSUME_DIFFERENT_OWNER=0")
	cmd.Env = control
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("control git status: %v %s", err, out)
	}
	if _, err := os.ReadFile(marker); err != nil {
		t.Fatal("control: a plain git status did not run the planted core.fsmonitor, so this test proves nothing")
	}
}
