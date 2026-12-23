// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/ElcanoTek/lens/internal/runner"
	"github.com/ElcanoTek/lens/internal/runner/runnertest"
)

// Release folders end to end (F-127 redesign, PR 4): bootstrap, update,
// rollback and the release helpers run as root against a scratch box whose
// every directory is root-trusted, with the real lens binary answering the
// trust, seal, verify, env and service-dir questions. Each release's bin/lens
// is l2Lens: it reports the commit it was built from and hands every other
// verb but migrate-access-db, podman and firecrawl (logged and skipped: they run as the
// service through the runner, which has its own tests) to the real binary.
// With LENS_TEST_REAL_PODMAN=1, podman and firecrawl run the real binary
// too, from a copy staged in /run/lens-runner: the runner starts a service
// half only from a release's own binary, the installed CLI or a staged copy
// (runner.StageDir), never from the test's scratch binary.
// Two test hooks act only in the release built from the commit they name:
// LENS_TEST_VERSION_FAILS makes --version print its line and exit 1, and
// LENS_TEST_DISTRUST makes check-trusted refuse.
// The source carries deploy/layout, the layout-2 marker; everything here
// runs only because of it.

const l2Lens = `#!/bin/sh
case "$1" in
  --version)
    echo "lens test (@COMMIT@)"
    [ "${LENS_TEST_VERSION_FAILS:-}" != "@COMMIT@" ] ;;
  internal)
    case "$2" in
      check-trusted)
        if [ "${LENS_TEST_DISTRUST:-}" = "@COMMIT@" ]; then echo "$3: not root-trusted (test)" >&2; exit 1; fi
        exec "@REAL@" "$@" ;;
      check-trusted-tree) [ -z "${TRUST_LOG:-}" ] || echo "$*" >> "$TRUST_LOG"; exec "@REAL@" "$@" ;;
      migrate-access-db) shift 2; echo "migrate $*" >> "$MIGRATE_LOG" ;;
      podman|firecrawl)
        if [ "${LENS_TEST_REAL_PODMAN:-}" = 1 ]; then
          s=/run/lens-runner/lens-deploytest-$$
          mkdir -p -m 0755 /run/lens-runner && cp "@REAL@" "$s" && chmod 0755 "$s" || exit 1
          "$s" "$@"; rc=$?; rm -f "$s"; exit "$rc"
        fi
        v="$2"; shift 2; [ -d "$APP_DIR/.local" ] && l=yes || l=no; echo "$v $* (.local: $l)" >> "$MIGRATE_LOG"
        # LENS_TEST_FIRECRAWL answers firecrawl as the real verb does when
        # it removed something, could not list, or could not remove all.
        if [ "$v" = firecrawl ]; then
          case "${LENS_TEST_FIRECRAWL:-}" in
            removed) echo "removed the retired Firecrawl stack's 1 container, 1 volume" ;;
            list-fails) echo "lens internal firecrawl-service: podman volume ls -q: exit status 125" >&2; exit 1 ;;
            remove-fails) echo "lens internal firecrawl-service: could not remove all of the retired Firecrawl stack's 1 image (an image another container uses is kept): podman rmi docker.io/library/redis:alpine: exit status 1" >&2; exit 1 ;;
          esac
        fi ;;
      *) exec "@REAL@" "$@" ;;
    esac ;;
  env) exec "@REAL@" "$@" ;;
esac
`

// l2Makefile builds l2Lens from the COMMIT lens_build passes, pointing it at
// the real binary (REAL_LENS, from the environment). SETUID_BUILD makes the
// build emit a setuid binary.
const l2Makefile = "build:\n" +
	"\tif [ -n \"$(FAIL_BUILD)\" ]; then echo 'build failed (FAIL_BUILD)' >&2; exit 1; fi\n" +
	"\tmkdir -p bin\n" +
	"\tsed -e 's/@COMMIT@/$(COMMIT)/' -e 's|@REAL@|$(REAL_LENS)|' l2-lens.sh > bin/lens\n" +
	"\tchmod 755 bin/lens\n" +
	"\tif [ -n \"$(SETUID_BUILD)\" ]; then chmod 4755 bin/lens; fi\n"

type l2Box struct {
	dir, origin, src, app, units, etcUnits, cli, motd, state, stubs, real string
	migrateLog, systemctlLog, healthFails, user, caddyLog                 string
	// r1 and sha1 are the release bootstrap installed (newL2CaddyBox).
	r1, sha1 string
	gid      int
	// seededEnv is .env as seedInstanceData found it.
	seededEnv string
}

// newL2Box is a scratch box with nothing installed: an origin repository
// carrying the real scripts and deploy files, marked layout 2, and stub
// system tools. Needs root (the layout is root's).
func newL2Box(t *testing.T) *l2Box {
	t.Helper()
	runnertest.RequireRoot(t)
	requireTools(t, "git", "rsync", "make", "sed", "flock", "curl")
	dir := trustedScratch(t)
	b := &l2Box{dir: dir, origin: filepath.Join(dir, "origin"), src: filepath.Join(dir, "lens-src"),
		app: filepath.Join(dir, "lens"), units: filepath.Join(dir, "units"), etcUnits: filepath.Join(dir, "etc-units"),
		cli: filepath.Join(dir, "bin", "lens"), motd: filepath.Join(dir, "motd"), state: filepath.Join(dir, "state"),
		stubs: filepath.Join(dir, "stubs"), migrateLog: filepath.Join(dir, "migrate.log"),
		systemctlLog: filepath.Join(dir, "systemctl.log"), healthFails: filepath.Join(dir, "health-fails"),
		caddyLog: filepath.Join(dir, "caddy.log"), user: serviceUser(t)}
	g, err := user.Lookup(b.user)
	if err != nil {
		t.Fatal(err)
	}
	b.gid, _ = strconv.Atoi(g.Gid)
	for _, d := range []string{b.units, b.etcUnits, filepath.Dir(b.cli)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// The real binary, in root's scratch: a copy of LENS_TEST_LENS_BIN when
	// set (CI builds it as the runner user; sudo's PATH has no go), else
	// built here.
	b.real = filepath.Join(dir, "real", "lens")
	if prebuilt := os.Getenv("LENS_TEST_LENS_BIN"); prebuilt != "" {
		raw, err := os.ReadFile(prebuilt)
		if err != nil {
			t.Fatal(err)
		}
		write(t, b.real, string(raw), 0o755)
	} else {
		build := exec.Command("go", "build", "-o", b.real, "./cmd/lens")
		build.Dir = repo(t)
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("go build: %v\n%s", err, out)
		}
	}

	// The origin: scripts/ and deploy/ as the repository has them, the
	// layout marker, a fake build, and what bootstrap checks for a checkout.
	for _, top := range []string{"scripts", "deploy"} {
		err := filepath.WalkDir(filepath.Join(repo(t), top), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(repo(t), p)
			mode := os.FileMode(0o644)
			if strings.HasSuffix(p, ".sh") {
				mode = 0o755
			}
			write(t, filepath.Join(b.origin, rel), read(t, rel), mode)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(b.origin, "deploy/layout"), "2\n", 0o644)
	write(t, filepath.Join(b.origin, "go.mod"), "module example.com/lens\n", 0o644)
	write(t, filepath.Join(b.origin, "cmd/lens/main.go"), "package main\n", 0o644)
	write(t, filepath.Join(b.origin, "Makefile"), l2Makefile, 0o644)
	write(t, filepath.Join(b.origin, "l2-lens.sh"), l2Lens, 0o755)
	b.git(t, b.origin, "init", "-q", "-b", "main")
	b.commit(t, "release 1")

	// As systemd does, stop fails for a unit that is not installed (a
	// fresh box), and show answers not-found for it; start marks the
	// service active and a stop that works marks it inactive. With
	// systemd-down present every lens.service call fails, as when systemctl
	// cannot reach systemd. With stop-fails-from holding N, the Nth stop
	// counted from then on (stop-count) and every later one fails and
	// leaves the service running. A masked unit (a link to /dev/null in
	// etc-units, or runtime-masked present, as a mask in /run) answers
	// LoadState=masked and refuses enable and start.
	unit, active := filepath.Join(b.units, "lens.service"), filepath.Join(dir, "lens-active")
	masked := `{ [ "$(readlink "` + filepath.Join(b.etcUnits, "lens.service") + `")" = /dev/null ] || [ -e "` +
		filepath.Join(dir, "runtime-masked") + `" ]; }`
	stopFrom, stopCount := filepath.Join(dir, "stop-fails-from"), filepath.Join(dir, "stop-count")
	//
	// Caddy (the update's Caddy step, caddy_update_test.go) is running
	// unless STUB_CADDY_INACTIVE, and restarts unless STUB_CADDY_RESTART_FAIL.
	// STUB_CADDY_DIES: a restart onto a Caddyfile holding `admin off` reports
	// success, then Caddy exits (it reports ready before its config loads); a
	// restart onto any other file runs. b.caddyState holds the state a restart
	// left. STUB_SYSTEMD_BUS_DOWN: systemctl cannot reach systemd to ask about
	// Caddy. STUB_KILL_ON_CADDY_RESTART: the update is killed (SIGTERM, as
	// from a dropped SSH session) right after its first Caddy restart.
	stub(t, b.stubs, "systemctl", `echo "$*" >> "`+b.systemctlLog+`"
case "$*" in
  *lens.service*) [ ! -e "`+filepath.Join(dir, "systemd-down")+`" ] || { echo "Failed to connect to bus: No such file or directory" >&2; exit 1; } ;;
  *caddy.service*) if [ -n "$STUB_SYSTEMD_BUS_DOWN" ]; then echo "Failed to connect to bus: No such file or directory" >&2; exit 1; fi ;;
esac
case "$*" in
  "show -p ActiveState --value caddy.service"|"is-active --quiet caddy.service")
    state=active
    [ -z "$STUB_CADDY_INACTIVE" ] || state=inactive
    [ ! -f "`+b.caddyState()+`" ] || state=$(cat "`+b.caddyState()+`")
    [ "$1" = show ] && echo "$state"
    [ "$1" = show ] || [ "$state" = active ] || exit 3 ;;
  "restart caddy.service")
    [ -z "$STUB_CADDY_RESTART_FAIL" ] || exit 1
    state=active
    if [ -n "$STUB_CADDY_DIES" ] && grep -q "admin off" "`+b.caddyfile()+`"; then state=failed; fi
    echo "$state" > "`+b.caddyState()+`"
    if [ -n "$STUB_KILL_ON_CADDY_RESTART" ] && [ ! -e "`+b.caddyState()+`.killed" ]; then
      : > "`+b.caddyState()+`.killed"; kill -TERM "$PPID"
    fi ;;
  "enable lens.service"|"start lens.service")
    if `+masked+`; then echo "Failed to $1 unit: Unit lens.service is masked." >&2; exit 1; fi
    [ "$1" = enable ] || : > "`+active+`" ;;
  "show -p LoadState lens.service")
    if `+masked+`; then echo LoadState=masked; elif [ -f "`+unit+`" ]; then echo LoadState=loaded; else echo LoadState=not-found; fi ;;
  "stop lens.service")
    [ -f "`+unit+`" ] || { echo "Unit lens.service not loaded." >&2; exit 5; }
    if [ -f "`+stopFrom+`" ]; then
      n=$(($(cat "`+stopCount+`" 2>/dev/null || echo 0) + 1)); echo "$n" > "`+stopCount+`"
      [ "$n" -lt "$(cat "`+stopFrom+`")" ] || { echo "Job for lens.service failed." >&2; exit 1; }
    fi
    rm -f "`+active+`" ;;
  "show -p LoadState -p ActiveState lens.service")
    if `+masked+`; then echo LoadState=masked; elif [ -f "`+unit+`" ]; then echo LoadState=loaded; else echo LoadState=not-found; fi
    if [ -f "`+active+`" ]; then echo ActiveState=active; else echo ActiveState=inactive; fi ;;
esac`)
	// The health check fails as many times as health-fails says, then
	// answers 200; every other curl call is the real one.
	realCurl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("needs curl")
	}
	stub(t, b.stubs, "curl", `case "$*" in
  *127.0.0.1:8808/health*)
    n=$(cat "`+b.healthFails+`" 2>/dev/null || echo 0)
    if [ "$n" -gt 0 ]; then echo $((n - 1)) > "`+b.healthFails+`"; printf 500; else printf 200; fi ;;
  *) exec "`+realCurl+`" "$@" ;;
esac`)
	for _, name := range []string{"dnf", "go", "usermod", "loginctl", "useradd"} {
		stub(t, b.stubs, name, "exit 0")
	}
	stub(t, b.stubs, "podman", "exit 1")
	// A minimal RHEL has no diffutils: cmp fails as a missing command does,
	// and says it ran (cmp.log, assertNoCmp).
	stub(t, b.stubs, "cmp", `echo "cmp $*" >> "`+filepath.Join(b.dir, "cmp.log")+`"; echo "cmp: command not found" >&2; exit 127`)
	// restorecon fails as SELinux would refuse a relabel of the Caddyfile
	// when STUB_RESTORECON_FAIL is set; every other relabel works.
	stub(t, b.stubs, "restorecon", `case "$*" in
  *`+b.caddyfile()+`*) [ -z "$STUB_RESTORECON_FAIL" ] || { echo "restorecon: Could not set context for $*: Operation not permitted" >&2; exit 1; } ;;
esac`)
	// sha256sum fails without output when STUB_SHA256_FAIL is set. Without
	// a real one there is nothing to wrap: the scripts' own lookup fails as
	// it would on such a box, and the tests that set STUB_SHA256_FAIL ask
	// for it themselves (requireTools).
	if realSHA, err := exec.LookPath("sha256sum"); err == nil {
		stub(t, b.stubs, "sha256sum", `[ -z "$STUB_SHA256_FAIL" ] || exit 1
exec "`+realSHA+`" "$@"`)
	}
	// caddy validate passes unless STUB_CADDY_INVALID. Installed, but the
	// update only reaches it on a box with a Caddyfile (b.withCaddyfile).
	stub(t, b.stubs, "caddy", `echo "$*" >> "`+b.caddyLog+`"
if [ "$1" = validate ] && grep -q "admin off" "$3"; then echo "(validated: admin off)" >> "`+b.caddyLog+`"; fi
if [ -n "$STUB_CADDY_INVALID" ]; then
  echo '{"level":"info","ts":1,"msg":"using config from file"}'
  echo '{"level":"error","ts":1,"msg":"adapting config using caddyfile: Caddyfile:3: unrecognized global option: bogus"}'
  exit 1
fi`)
	return b
}

// assertNoCmp: nothing ran cmp, which a minimal RHEL lacks (diffutils);
// the scripts compare with sha256sum (lens_same_bytes).
func (b *l2Box) assertNoCmp(t *testing.T, when string) {
	t.Helper()
	if p := filepath.Join(b.dir, "cmp.log"); exists(p) {
		t.Errorf("%s ran cmp:\n%s", when, readFile(t, p))
	}
}

func (b *l2Box) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit records a change to deploy/motd in the origin, so each commit is
// a release with something to tell it by, and returns its sha.
func (b *l2Box) commit(t *testing.T, msg string) string {
	t.Helper()
	write(t, filepath.Join(b.origin, "deploy/motd"), "Lens "+msg+"\n", 0o644)
	b.git(t, b.origin, "add", "-A")
	b.git(t, b.origin, "commit", "-q", "-m", msg)
	return b.git(t, b.origin, "rev-parse", "HEAD")
}

func (b *l2Box) env(kv ...string) []string {
	return append([]string{
		"PATH=" + b.stubs + ":" + os.Getenv("PATH"),
		"APP_DIR=" + b.app, "LENS_SRC_DIR=" + b.src, "APP_USER=" + b.user,
		"LENS_REPO_URL=file://" + b.origin, "LENS_GIT_TEST_FILE_PROTOCOL=1",
		"LENS_CLI_TARGET=" + b.cli, "LENS_L2_UNIT_DIR=" + b.units, "LENS_ETC_UNIT_DIR=" + b.etcUnits,
		"LENS_MOTD_FILE=" + b.motd, "LENS_STATE_DIR=" + b.state,
		"LENS_BUILD_CACHE=" + filepath.Join(b.dir, "cache"), "LENS_DEPLOY_TMP=" + filepath.Join(b.dir, "deploy-tmp"),
		"TMPDIR=" + filepath.Join(b.dir, "no-shared-tmp"), "LENS_HEALTH_ATTEMPTS=1", "LENS_CADDYFILE=" + filepath.Join(b.dir, "no-caddyfile"),
		"MIGRATE_LOG=" + b.migrateLog, "REAL_LENS=" + b.real, "TERM=dumb", "HOME=" + b.dir,
		"LENS_FROM_SOURCE=1", "LENS_UPDATE_YES=1", "LENS_UPDATE_SKIP_DEEP=1", "LENS_UPDATE_SKIP_CADDY=1",
		// bootstrap, non-interactive, with nothing that touches the host.
		"LENS_BOOTSTRAP_NON_INTERACTIVE=1", "AUTH_SIGNING_PUBKEY=pk-test", "OPENROUTER_API_KEY=sk-test",
		"LENS_SESSION_SECRET=session-test", "LENS_KEEP_COCKPIT=1", "LENS_KEEP_SSH_PASSWORDS=1",
		"LENS_BOOTSTRAP_SKIP_CHROME=1", "LENS_BOOTSTRAP_SKIP_DEEP=1",
	}, kv...)
}

func (b *l2Box) bootstrap(t *testing.T, from string, kv ...string) result {
	t.Helper()
	return runCmd(t, []string{bashPath(t), filepath.Join(from, "scripts/bootstrap.sh")}, env(b.env(kv...)...))
}

// update runs `lens update` as the operator CLI does on this layout: the
// current release's own update.sh, told the clone with --repo.
func (b *l2Box) update(t *testing.T, kv ...string) result {
	t.Helper()
	return runCmd(t, []string{bashPath(t), filepath.Join(b.app, "current/scripts/update.sh"), "--repo", b.src}, env(b.env(kv...)...))
}

func (b *l2Box) rollback(t *testing.T) result {
	t.Helper()
	return runCmd(t, []string{bashPath(t), filepath.Join(b.app, "current/scripts/rollback.sh")}, env(b.env()...))
}

func (b *l2Box) link(t *testing.T, name string) string {
	t.Helper()
	target, err := os.Readlink(filepath.Join(b.app, name))
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(target, "releases/")
}

func (b *l2Box) releases(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(b.app, "releases"))
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.Name())
	}
	sort.Strings(ids)
	return ids
}

func mustOK(t *testing.T, what string, r result) {
	t.Helper()
	if r.code != 0 {
		t.Fatalf("%s: exit %d\nstdout:\n%s\nstderr:\n%s", what, r.code, r.stdout, r.stderr)
	}
}

// assertOn checks the box runs release id built from commit: current names
// it, bin goes through current, the unit, CLI, motd and .deployed-revision
// are that release's, the home is root-trusted and the release verifies (the
// real binary's checks), .env is root:<service group> 0640, and the
// service's folders are the service's.
// seedInstanceData puts a job history in managed-files and an access
// database in the state folder, both the service's, as a box in use has,
// and notes the .env bootstrap wrote.
func (b *l2Box) seedInstanceData(t *testing.T) {
	t.Helper()
	b.seededEnv = readFile(t, filepath.Join(b.app, ".env"))
	if !strings.Contains(b.seededEnv, "AUTH_SIGNING_PUBKEY=") {
		t.Fatalf(".env has no AUTH_SIGNING_PUBKEY:\n%s", b.seededEnv)
	}
	u, err := user.Lookup(b.user)
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := strconv.Atoi(u.Uid)
	for path, data := range map[string]string{
		filepath.Join(b.app, "managed-files/outputs/_jobs.json"): instanceJobs,
		filepath.Join(b.state, "access.db"):                      instanceAccessDB,
	} {
		write(t, path, data, 0o600)
		for p := path; p != b.app && p != filepath.Dir(b.state); p = filepath.Dir(p) {
			if err := os.Lchown(p, uid, b.gid); err != nil {
				t.Fatal(err)
			}
		}
	}
}

const (
	instanceJobs     = `{"jobs":[{"id":"job-1","status":"done"}]}`
	instanceAccessDB = "access database contents"
)

// assertInstanceData fails unless the job history, the access database and
// .env are as seedInstanceData left them.
func (b *l2Box) assertInstanceData(t *testing.T, after string) {
	t.Helper()
	if got := readFile(t, filepath.Join(b.app, "managed-files/outputs/_jobs.json")); got != instanceJobs {
		t.Fatalf("after %s the job history is %q", after, got)
	}
	if got := readFile(t, filepath.Join(b.state, "access.db")); got != instanceAccessDB {
		t.Fatalf("after %s the access database is %q", after, got)
	}
	if got := readFile(t, filepath.Join(b.app, ".env")); got != b.seededEnv {
		t.Fatalf("after %s .env changed:\n%s\nwas:\n%s", after, got, b.seededEnv)
	}
}

// assertMigrateCalls fails unless the access database step ran, as the
// service, with exactly the release-folder arguments: the home, the state
// folder and the account, and never --legacy. A release home has no
// $APP_DIR/data to migrate from, and --legacy would make the migration read
// a path in root's home (or one a broken home plants) as the service.
func (b *l2Box) assertMigrateCalls(t *testing.T, after string) {
	t.Helper()
	want := "migrate --app-dir " + b.app + " --state-dir " + b.state + " --user " + b.user
	log := readFile(t, b.migrateLog)
	n := 0
	for _, line := range strings.Split(log, "\n") {
		if !strings.HasPrefix(line, "migrate ") {
			continue
		}
		n++
		if line != want || strings.Contains(line, "--legacy") {
			t.Errorf("after %s a migrate call was %q, want %q", after, line, want)
		}
	}
	if n == 0 {
		t.Errorf("after %s the access database step never ran:\n%s", after, log)
	}
}

// assertCLICopy checks the operator CLI is a copy of bin: a regular file
// with one link (never a symlink or a hard link into the release, which
// root would then execute from the home), 0755, with the same bytes.
func assertCLICopy(t *testing.T, cli, bin string) {
	t.Helper()
	st, err := os.Lstat(cli)
	if err != nil || !st.Mode().IsRegular() {
		t.Fatalf("CLI %s is not a regular file: %v %v", cli, st, err)
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); !ok || sys.Nlink != 1 {
		t.Fatalf("CLI %s is a hard link: %v", cli, st.Sys())
	}
	if st.Mode().Perm() != 0o755 {
		t.Fatalf("CLI %s mode %v, want 0755", cli, st.Mode().Perm())
	}
	if !bytes.Equal([]byte(readFile(t, cli)), []byte(readFile(t, bin))) {
		t.Fatalf("CLI %s differs from %s", cli, bin)
	}
}

func (b *l2Box) assertOn(t *testing.T, id, commit string) {
	t.Helper()
	if got := b.link(t, "current"); got != id {
		t.Fatalf("current is %q, want %q", got, id)
	}
	if got, _ := os.Readlink(filepath.Join(b.app, "bin")); got != "current/bin" {
		t.Errorf("bin -> %q", got)
	}
	rel := filepath.Join(b.app, "releases", id)
	if got := strings.TrimSpace(readFile(t, filepath.Join(rel, "REVISION"))); got != commit {
		t.Errorf("releases/%s/REVISION = %s, want %s", id, got, commit)
	}
	assertCLICopy(t, b.cli, filepath.Join(rel, "bin/lens"))
	for _, pair := range [][2]string{
		{filepath.Join(b.units, "lens.service"), filepath.Join(rel, "deploy/lens-layout2.service")},
		{b.motd, filepath.Join(rel, "deploy/motd")},
	} {
		if !bytes.Equal([]byte(readFile(t, pair[0])), []byte(readFile(t, pair[1]))) {
			t.Errorf("%s is not %s", pair[0], pair[1])
		}
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(b.app, ".deployed-revision"))); got != commit {
		t.Errorf(".deployed-revision = %s, want %s", got, commit)
	}
	mustOK(t, "check-trusted home", runCmd(t, []string{b.real, "internal", "check-trusted", b.app}))
	mustOK(t, "release-verify current", runCmd(t, []string{b.real, "internal", "release-verify", rel}))
	mustOK(t, "check-trusted-tree clone", runCmd(t, []string{b.real, "internal", "check-trusted-tree", b.src}))
	if fi, err := os.Stat(b.src); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the clone is not 0700: %v", err)
	}
	if fi, err := os.Stat(b.app); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("the home is not 0755: %v", err)
	}
	var st syscall.Stat_t
	if err := syscall.Lstat(filepath.Join(b.app, ".env"), &st); err != nil {
		t.Fatal(err)
	}
	if st.Uid != 0 || int(st.Gid) != b.gid || st.Mode&0o7777 != 0o640 {
		t.Errorf(".env is %d:%d %o, want 0:%d 0640", st.Uid, st.Gid, st.Mode&0o7777, b.gid)
	}
	if !strings.Contains(readFile(t, filepath.Join(b.app, ".env")), "AUTH_SIGNING_PUBKEY=") {
		t.Error(".env lacks AUTH_SIGNING_PUBKEY")
	}
	u, _ := user.Lookup(b.user)
	uid, _ := strconv.Atoi(u.Uid)
	for _, d := range []string{"managed-files", ".local", ".config", ".cache"} {
		if err := syscall.Lstat(filepath.Join(b.app, d), &st); err != nil || int(st.Uid) != uid || st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
			t.Errorf("%s is not the service's directory: %v", d, err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(b.app, "releases", ".*")); len(left) != 0 {
		t.Errorf("work folders left in releases/: %v", left)
	}
}

// rootDoctor runs the real binary's lens doctor as root against the box and
// returns its checks by name. Only the root half's checks of what root
// installed (rootHalfInstallChecks) say anything here: the rest ask the host
// (sshd, dnf, caddy) or the service half, which the runner starts only from
// an installed binary, never this scratch copy.
func (b *l2Box) rootDoctor(t *testing.T) map[string]string {
	t.Helper()
	r := runCmd(t, []string{b.real, "doctor", "--json"}, env(b.env("LENS_APP_DIR="+b.app)...))
	var report struct {
		Checks []struct{ Name, Status, Detail string } `json:"checks"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &report); err != nil {
		t.Fatalf("lens doctor --json (%d): %v\n%s\n%s", r.code, err, r.stdout, r.stderr)
	}
	checks := map[string]string{}
	for _, c := range report.Checks {
		checks[c.Name] = c.Status + ": " + c.Detail
	}
	return checks
}

// rootHalfInstallChecks are doctor's root-half checks of what a
// release-folder install puts in root's tree: the layout, the release
// binary and the assets it carries, and root's .env and config.json.
var rootHalfInstallChecks = []string{"layout", "binary", "assets", "env-permissions", "config-permissions"}

// assertDoctorRootHalf fails unless every root-half install check is ok.
func (b *l2Box) assertDoctorRootHalf(t *testing.T, after string) {
	t.Helper()
	checks := b.rootDoctor(t)
	for _, name := range rootHalfInstallChecks {
		if got, ok := checks[name]; !ok || !strings.HasPrefix(got, "ok: ") {
			t.Errorf("after %s doctor's %s check is %q, want ok", after, name, got)
		}
	}
}

// A fresh install from a checkout marked layout 2: bootstrap makes the
// root-only clone first (by git clone, as root), re-runs from it, and
// installs root's home with one sealed release current; the unit, CLI and
// motd come from that release, and the real binary's trust and seal checks
// pass on everything root left. A re-run finds the clone root-only and
// reuses it.
func TestBootstrapInstallsReleaseFolders(t *testing.T) {
	b := newL2Box(t)
	sha := b.git(t, b.origin, "rev-parse", "HEAD")
	r := b.bootstrap(t, b.origin)
	mustOK(t, "bootstrap", r)
	if !strings.Contains(r.stdout, "cloned "+b.src+" (root-only)") {
		t.Errorf("bootstrap did not clone first:\n%s", r.stdout)
	}
	id := b.link(t, "current")
	if !strings.HasPrefix(id, "src-"+sha[:12]+"-") {
		t.Fatalf("current is %q", id)
	}
	b.assertOn(t, id, sha)
	if b.link(t, "previous") != "" {
		t.Error("a fresh install has a previous release")
	}
	b.assertMigrateCalls(t, "bootstrap")
	// Doctor's root half passes what bootstrap installed, and is no
	// rubber stamp: a .env other accounts can read fails it.
	b.assertDoctorRootHalf(t, "bootstrap")
	envFile := filepath.Join(b.app, ".env")
	if err := os.Chmod(envFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := b.rootDoctor(t)["env-permissions"]; !strings.HasPrefix(got, "fail: ") {
		t.Errorf("doctor passed a world-readable .env: %q", got)
	}
	if err := os.Chmod(envFile, 0o640); err != nil {
		t.Fatal(err)
	}
	if log := readFile(t, b.systemctlLog); !strings.Contains(log, "enable lens.service\nstart lens.service") {
		t.Errorf("the service was not enabled and started:\n%s", log)
	}
	if exists(filepath.Join(b.etcUnits, "lens.service")) {
		t.Error("the unit went to the directory kept free for a mask")
	}

	// A re-run, from the clone itself, with the clone in place: reused, not
	// cloned again, and the release is reused too (same commit).
	marker := filepath.Join(b.src, ".git", "reuse-marker")
	write(t, marker, "x", 0o600)
	sha2 := b.commit(t, "release 2")
	r = b.bootstrap(t, b.src)
	mustOK(t, "bootstrap re-run", r)
	if !strings.Contains(r.stdout, "reusing the root-only clone") || !exists(marker) {
		t.Fatalf("the re-run did not reuse the clone:\n%s", r.stdout)
	}
	// A from-source re-run builds the tip of origin's default branch, as a
	// fresh clone would, never what the clone was left on.
	b.assertOn(t, b.link(t, "current"), sha2)

	b.assertDoctorRootHalf(t, "a bootstrap re-run")

	// A re-run from another checkout with a clone someone else can write
	// into: the clone is retired, never used, and a fresh one made.
	if err := os.Chmod(filepath.Join(b.src, "scripts"), 0o777); err != nil {
		t.Fatal(err)
	}
	r = b.bootstrap(t, b.origin)
	mustOK(t, "bootstrap with a loosened clone", r)
	if !strings.Contains(r.stdout, "cloned "+b.src) || exists(marker) {
		t.Fatalf("the loosened clone was reused:\n%s", r.stdout)
	}
	retired, _ := filepath.Glob(filepath.Join(b.dir, ".lens-retired", "*", "lens-src"))
	if len(retired) != 1 {
		t.Fatalf("the old clone was not retired: %v", retired)
	}
	b.assertOn(t, b.link(t, "current"), sha2)
}

// Two updates move current forward and previous with it; a third whose
// health check fails switches back, so the box ends on the release it was
// on, with the unit, CLI and bin matching it and previous as it was. lens
// rollback then switches to previous and clears it, and a second rollback
// refuses. A rebuild of the same commit keeps previous.
func TestUpdatesAndRollbackSwitchReleaseFolders(t *testing.T) {
	b := newL2Box(t)
	sha1 := b.git(t, b.origin, "rev-parse", "HEAD")
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	r1 := b.link(t, "current")
	b.assertOn(t, r1, sha1)
	// The instance's data lives outside the release folders: every update,
	// rebuild, switch back and rollback below leaves it as it was.
	b.seedInstanceData(t)

	sha2 := b.commit(t, "release 2")
	write(t, b.migrateLog, "", 0o644)
	mustOK(t, "update 2", b.update(t))
	r2 := b.link(t, "current")
	b.assertOn(t, r2, sha2)
	b.assertInstanceData(t, "update 2")
	b.assertMigrateCalls(t, "update 2")
	b.assertNoCmp(t, "bootstrap and update 2")
	if b.link(t, "previous") != r1 {
		t.Fatalf("previous is %q, want %q", b.link(t, "previous"), r1)
	}

	sha3 := b.commit(t, "release 3")
	mustOK(t, "update 3", b.update(t))
	r3 := b.link(t, "current")
	b.assertOn(t, r3, sha3)
	b.assertInstanceData(t, "update 3")
	if b.link(t, "previous") != r2 {
		t.Fatalf("previous is %q, want %q", b.link(t, "previous"), r2)
	}
	// Pruning keeps current and previous only.
	if got := b.releases(t); len(got) != 2 {
		t.Fatalf("releases after the second update: %v", got)
	}

	// A rebuild of what is current never moves previous.
	mustOK(t, "rebuild", b.update(t, "LENS_UPDATE_NO_PULL=1"))
	r3 = b.link(t, "current")
	b.assertOn(t, r3, sha3)
	if b.link(t, "previous") != r2 {
		t.Fatalf("a rebuild moved previous to %q", b.link(t, "previous"))
	}
	b.assertInstanceData(t, "the rebuild")

	// A forced health failure: back on r3, previous r2.
	sha4 := b.commit(t, "release 4")
	write(t, b.healthFails, "1", 0o600)
	r := b.update(t)
	if r.code == 0 || !strings.Contains(r.stderr, "switching back to releases/"+r3) {
		t.Fatalf("update 4: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout, "previous Lens release restored (releases/"+r3+")") {
		t.Errorf("rollback did not report the restore:\n%s", r.stdout)
	}
	b.assertOn(t, r3, sha3)
	if b.link(t, "previous") != r2 {
		t.Fatalf("after the failed update previous is %q, want %q", b.link(t, "previous"), r2)
	}
	b.assertInstanceData(t, "the switch back")
	if b.git(t, b.src, "rev-parse", "HEAD") != sha4 {
		t.Fatal("the failed update did not leave the clone on release 4 (the case below)")
	}

	// lens rebuild then rebuilds what is current, not the release 4 the
	// clone was left on.
	mustOK(t, "rebuild after the failed update", b.update(t, "LENS_UPDATE_NO_PULL=1"))
	r3 = b.link(t, "current")
	b.assertOn(t, r3, sha3)
	if b.link(t, "previous") != r2 {
		t.Fatalf("the rebuild moved previous to %q", b.link(t, "previous"))
	}

	// lens rollback: onto previous, which it clears.
	mustOK(t, "rollback", b.rollback(t))
	b.assertOn(t, r2, sha2)
	b.assertInstanceData(t, "the rollback")
	if b.link(t, "previous") != "" {
		t.Fatalf("rollback left previous at %q", b.link(t, "previous"))
	}
	r = b.rollback(t)
	if r.code == 0 || !strings.Contains(r.stderr, "no previous release") {
		t.Fatalf("a second rollback: exit %d %s", r.code, r.stderr)
	}
	b.assertOn(t, r2, sha2)

	// The rebuild left the clone detached at release 3; the next update
	// follows main again, to release 4 (whose health check now passes).
	mustOK(t, "update from a detached clone", b.update(t))
	b.assertOn(t, b.link(t, "current"), sha4)
	if b.link(t, "previous") != r2 {
		t.Fatalf("previous is %q, want %q", b.link(t, "previous"), r2)
	}
	b.assertInstanceData(t, "the update after the rollback")
}

// lens rollback checks previous with the current release's binary, never
// with previous's own: a previous whose bin/lens was changed does not run as
// root, and the box stays on current.
func TestRollbackVerifiesPreviousWithTheCurrentBinary(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	r1 := b.link(t, "current")
	sha2 := b.commit(t, "release 2")
	mustOK(t, "update 2", b.update(t))
	r2 := b.link(t, "current")
	ran := filepath.Join(b.dir, "previous-bin-ran")
	write(t, filepath.Join(b.app, "releases", r1, "bin/lens"), "#!/bin/sh\ntouch "+ran+"\nexit 0\n", 0o755)
	r := b.rollback(t)
	if r.code == 0 || !strings.Contains(r.stderr, "releases/"+r1+" does not verify") {
		t.Fatalf("rollback onto a changed release: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if exists(ran) {
		t.Fatal("rollback ran the previous release's binary before it verified")
	}
	b.assertOn(t, r2, sha2)
	if b.link(t, "previous") != r1 {
		t.Fatalf("previous is %q, want %q", b.link(t, "previous"), r1)
	}
}

// Podman runs as the service after the service's folders exist: on this
// layout its HOME is root's, so it could not make .local itself.
func TestUpdateMakesTheServiceFoldersBeforePodman(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	for _, d := range []string{".local", ".config", ".cache"} {
		if err := os.Remove(filepath.Join(b.app, d)); err != nil {
			t.Fatal(err)
		}
	}
	b.commit(t, "release 2")
	mustOK(t, "update with podman", b.update(t, "LENS_UPDATE_SKIP_DEEP=0"))
	var calls []string
	firecrawl := false
	for _, line := range strings.Split(readFile(t, b.migrateLog), "\n") {
		if strings.HasPrefix(line, "podman ") || strings.HasPrefix(line, "firecrawl ") {
			calls = append(calls, line)
		}
		// The retired Firecrawl stack's leftovers, which a migrated box
		// carries in .local, are removed as the service on every update.
		firecrawl = firecrawl || strings.HasPrefix(line, "firecrawl --app-dir "+b.app+" --user "+b.user+" ")
	}
	if len(calls) == 0 {
		t.Fatal("the update ran no podman step")
	}
	if !firecrawl {
		t.Errorf("the update did not remove the retired Firecrawl stack:\n%s", strings.Join(calls, "\n"))
	}
	for _, c := range calls {
		if !strings.HasSuffix(c, "(.local: yes)") {
			t.Errorf("podman ran before the service's folders existed: %s", c)
		}
	}
}

// Podman through the runner end to end, with the real podman and the real
// podman and firecrawl verbs (LENS_TEST_REAL_PODMAN): bootstrap and update run
// lens_l2_podman with deep scrapes on, and every podman call (lens internal
// podman, and lens internal firecrawl's service half) runs as the service,
// HOME the Lens home, in the service's own rootless storage. Bootstrap finds
// no deep-scrape image and cannot pull one (a local name no registry
// serves), and says so without failing; its Firecrawl cleanup finds nothing
// and says nothing. Once an image and a volume the retired Firecrawl stack
// made are in the service's storage, the update finds the image and pulls
// nothing, and removes the volume. Root's own podman storage never sees the
// image, and nothing root owns appears in the service's folders. Needs root and a rootless podman that works for the
// service account; CI sets LENS_TEST_REQUIRE_PODMAN=1, which makes a
// missing or broken podman a failure, never a skip.
func TestDeepScrapePodmanRunsAsTheServiceThroughTheRunner(t *testing.T) {
	b := newL2Box(t)
	b.realPodman(t)
	const image = "localhost/lens-deploytest:runner"
	const firecrawlVolume = "elcano-firecrawl_nuq-postgres-data"
	const firecrawlWarning = "could not remove all of the retired Firecrawl stack"
	kv := []string{"LENS_TEST_REAL_PODMAN=1", "LENS_DEEP_SCRAPE_IMAGE=" + image,
		"LENS_BOOTSTRAP_SKIP_DEEP=0", "LENS_UPDATE_SKIP_DEEP=0"}

	r := b.bootstrap(t, b.origin, kv...)
	mustOK(t, "bootstrap with deep scrapes", r)
	if !strings.Contains(r.stdout, "pre-pulling "+image) || !strings.Contains(r.stderr, "could not pre-pull "+image) {
		t.Fatalf("bootstrap did not look for the image as the service and warn it could not pull it:\n%s\n%s", r.stdout, r.stderr)
	}
	if strings.Contains(r.stderr, firecrawlWarning) || strings.Contains(r.stdout, "removed the retired Firecrawl stack") {
		t.Fatalf("bootstrap's Firecrawl cleanup, with nothing to remove, did not finish quietly:\n%s\n%s", r.stdout, r.stderr)
	}
	pod := func(args ...string) result {
		return runCmd(t, append([]string{b.real, "internal", "podman", "--app-dir", b.app, "--user", b.user, "--"}, args...), env(b.env()...))
	}

	// An image and a Firecrawl leftover in the service's storage, put there
	// through the runner.
	mustOK(t, "podman volume create as the service", pod("volume", "create", firecrawlVolume))
	rootfs := filepath.Join(b.dir, "image", "rootfs.tar")
	if err := os.MkdirAll(filepath.Dir(rootfs), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(b.dir, "image", "tree", "hello"), "hello\n", 0o644)
	if out, err := exec.Command("tar", "-C", filepath.Join(b.dir, "image", "tree"), "-cf", rootfs, ".").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v\n%s", err, out)
	}
	if err := os.Chmod(rootfs, 0o644); err != nil {
		t.Fatal(err)
	}
	mustOK(t, "podman import as the service", pod("import", rootfs, image))

	sha2 := b.commit(t, "release 2")
	r = b.update(t, kv...)
	mustOK(t, "update with deep scrapes", r)
	if strings.Contains(r.stdout, "pre-pulling") || strings.Contains(r.stderr, "pull") {
		t.Fatalf("the update did not find the image in the service's storage:\n%s\n%s", r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout, "removed the retired Firecrawl stack's 1 volume") || strings.Contains(r.stderr, firecrawlWarning) {
		t.Fatalf("the update did not remove the Firecrawl volume as the service:\n%s\n%s", r.stdout, r.stderr)
	}
	if v := pod("volume", "exists", firecrawlVolume); v.code == 0 {
		t.Fatalf("%s is still in the service's storage after the update", firecrawlVolume)
	}
	b.assertOn(t, b.link(t, "current"), sha2)

	// The image is the service's, not root's.
	if out, err := exec.Command(runner.PodmanPath, "image", "exists", image).CombinedOutput(); err == nil {
		t.Fatalf("root's podman storage holds %s: the import did not run as the service\n%s", image, out)
	}
	storage := filepath.Join(b.app, ".local", "share", "containers", "storage")
	if _, err := os.Stat(storage); err != nil {
		t.Fatalf("no rootless storage in the service's .local: %v", err)
	}
	for _, d := range []string{".local", ".config", ".cache"} {
		err := filepath.WalkDir(filepath.Join(b.app, d), func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			var st syscall.Stat_t
			if err := syscall.Lstat(p, &st); err != nil {
				return err
			}
			if st.Uid == 0 {
				t.Errorf("%s is root's, in the service's %s", p, d)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// realPodman readies the box for the real podman, as the host would be:
// the podman stub goes, the service account gets subordinate ids (as
// lens_l2_podman gives it when it has none), and /run/user/<uid>, which
// systemd-logind makes when the service's user manager starts (the
// systemctl stub does not), is made here. It skips, or with
// LENS_TEST_REQUIRE_PODMAN=1 fails, when /usr/bin/podman is missing or
// rootless podman does not work for the service on this host, which it asks
// podman directly (runuser), never through the runner: a runner that cannot
// start podman fails the test. Cleanup stops the service's pause process and
// puts the runtime folder and /etc/subuid and /etc/subgid back.
func (b *l2Box) realPodman(t *testing.T) {
	t.Helper()
	unavailable := func(format string, args ...any) {
		t.Helper()
		if os.Getenv("LENS_TEST_REQUIRE_PODMAN") == "1" {
			t.Fatalf(format, args...)
		}
		t.Skipf(format, args...)
	}
	if _, err := os.Stat(runner.PodmanPath); err != nil {
		unavailable("needs %s: %v", runner.PodmanPath, err)
	}
	requireTools(t, "tar", "usermod", "runuser")
	if err := os.Remove(filepath.Join(b.stubs, "podman")); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"/etc/subuid", "/etc/subgid"} {
		saved, err := os.ReadFile(f)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		missing := os.IsNotExist(err)
		t.Cleanup(func() {
			if missing {
				_ = os.Remove(f)
			} else {
				_ = os.WriteFile(f, saved, 0o644)
			}
		})
	}
	u, err := user.Lookup(b.user)
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := strconv.Atoi(u.Uid)
	runtime := "/run/user/" + u.Uid
	if _, err := os.Lstat(runtime); err == nil {
		unavailable("%s already exists; this test makes and removes its own", runtime)
	}
	if err := os.MkdirAll(filepath.Dir(runtime), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(runtime, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(runtime, uid, b.gid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Rootless podman leaves a pause process holding the service's
		// user namespace; it records its pid in the runtime folder.
		if raw, err := os.ReadFile(filepath.Join(runtime, "libpod", "tmp", "pause.pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 1 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		_ = os.RemoveAll(runtime)
	})
	if !strings.Contains(readFileOr("/etc/subuid"), b.user+":") {
		if out, err := exec.Command("usermod", "--add-subuids", "200000-265535", "--add-subgids", "200000-265535", b.user).CombinedOutput(); err != nil {
			unavailable("usermod --add-subuids for %s: %v\n%s", b.user, err, out)
		}
	}
	// Whether rootless podman works for the service here at all, asked
	// without the runner (the code under test): as the service, with a
	// home of its own, by runuser. Only this host check may skip.
	probe := filepath.Join(b.dir, "podman-probe")
	if err := os.Mkdir(probe, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(probe, uid, b.gid); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("runuser", "-u", b.user, "--", "env", "-i", "PATH=/usr/bin:/bin", "HOME="+probe,
		"XDG_RUNTIME_DIR="+runtime, runner.PodmanPath, "info")
	cmd.Dir = probe
	if out, err := cmd.CombinedOutput(); err != nil {
		unavailable("rootless podman does not work for %s on this host, run directly by runuser: %v\n%s", b.user, err, out)
	}
}

// The Firecrawl cleanup on update only ever warns: a cleanup that removed
// something is reported, and one that could not list the service's podman
// storage or could not remove all of it (an image another container still
// uses) warns, never reports success, and does not fail the update, which
// switches to the new release and starts it as usual.
func TestUpdateWarnsOnAFirecrawlCleanupItCouldNotFinish(t *testing.T) {
	const removed = "removed the retired Firecrawl stack's 1 container, 1 volume"
	const warned = "could not remove all of the retired Firecrawl stack as "
	for _, tc := range []struct{ result, wantOut, wantErr string }{
		{"removed", removed, ""},
		{"list-fails", "", "podman volume ls -q: exit status 125"},
		{"remove-fails", "", "could not remove all of the retired Firecrawl stack's 1 image"},
	} {
		t.Run(tc.result, func(t *testing.T) {
			b := newL2Box(t)
			mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
			sha2 := b.commit(t, "release 2")
			r := b.update(t, "LENS_UPDATE_SKIP_DEEP=0", "LENS_TEST_FIRECRAWL="+tc.result)
			mustOK(t, "update with a "+tc.result+" Firecrawl cleanup", r)
			out := r.stdout + r.stderr
			if !strings.Contains(readFile(t, b.migrateLog), "firecrawl --app-dir "+b.app+" --user "+b.user+" ") {
				t.Fatalf("the update did not run the Firecrawl cleanup:\n%s", out)
			}
			if tc.wantOut != "" {
				if !strings.Contains(out, tc.wantOut) || strings.Contains(out, warned) {
					t.Errorf("the cleanup's result was not reported as done:\n%s", out)
				}
			} else if !strings.Contains(out, tc.wantErr) || !strings.Contains(out, warned+b.user) || strings.Contains(out, removed) {
				t.Errorf("a cleanup that did not finish was not warned about, or was reported as done:\n%s", out)
			}
			b.assertOn(t, b.link(t, "current"), sha2)
		})
	}
}

// A bootstrap re-run never runs a clone's bootstrap.sh that predates the
// release folders (an older one would sync a tree over the home): a fresh
// clone without deploy/layout stops it, the home and the old clone stay.
func TestBootstrapRefusesACloneWithoutTheLayoutMarker(t *testing.T) {
	b := newL2Box(t)
	sha := b.git(t, b.origin, "rev-parse", "HEAD")
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	id := b.link(t, "current")
	checkout := filepath.Join(b.dir, "checkout")
	b.git(t, b.dir, "clone", "-q", b.origin, checkout)

	// origin now predates the marker; its bootstrap.sh would leave a trace.
	ran := filepath.Join(b.dir, "old-bootstrap-ran")
	if err := os.Remove(filepath.Join(b.origin, "deploy/layout")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(b.origin, "scripts/bootstrap.sh"), "#!/bin/sh\ntouch "+ran+"\n", 0o755)
	b.commit(t, "a release before the layout marker")
	// A clone someone else can write into is replaced by a fresh one.
	if err := os.Chmod(filepath.Join(b.src, "scripts"), 0o777); err != nil {
		t.Fatal(err)
	}
	r := b.bootstrap(t, checkout)
	if r.code == 0 || !strings.Contains(r.stderr, "does not say layout 2") {
		t.Fatalf("bootstrap: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if exists(ran) {
		t.Fatal("root ran a bootstrap.sh that predates the release folders")
	}
	if b.git(t, b.src, "rev-parse", "HEAD") != sha {
		t.Fatal("the refused clone replaced the old one")
	}
	if left, _ := filepath.Glob(filepath.Join(b.dir, ".lens-src-new-*")); len(left) != 0 {
		t.Fatalf("the refused clone was left: %v", left)
	}
	if err := os.Chmod(filepath.Join(b.src, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	b.assertOn(t, id, sha)
}

// A default bootstrap re-run installs the latest release, never the tag an
// earlier install or update left the clone detached on.
func TestBootstrapRerunTakesTheLatestReleaseNotTheClonesTag(t *testing.T) {
	b := newL2Box(t)
	requireTools(t, "sha256sum", "awk")
	const tag1, tag2 = "v2026.12.20.1", "v2026.12.20.2"
	f := newReleaseFixture(t, tag1, strings.Repeat("0", 40))
	write(t, filepath.Join(b.origin, "scripts/cosign.lock"), readFile(t, filepath.Join(f.root, "scripts/cosign.lock")), 0o644)
	b.commit(t, "release 1, with the fixture's cosign pinned")
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	serve := func(tag, sha string) {
		b.git(t, b.origin, "tag", tag)
		f.update(func(f *releaseFixture) {
			f.tag, f.commit, f.layout = tag, sha, 2
			f.binaryBody = []byte(strings.NewReplacer("@COMMIT@", sha, "@REAL@", b.real).Replace(l2Lens))
		})
	}
	kv := append(f.env(), "LENS_FROM_SOURCE=0", "LENS_DEPLOY_TMP="+filepath.Join(b.dir, "deploy-tmp"))
	sha1 := b.commit(t, "release 2")
	serve(tag1, sha1)
	mustOK(t, "update to "+tag1, b.update(t, kv...))
	b.assertOn(t, tag1, sha1)
	if b.git(t, b.src, "rev-parse", "HEAD") != sha1 {
		t.Fatal("the update did not leave the clone on " + tag1)
	}

	sha2 := b.commit(t, "release 3")
	serve(tag2, sha2)
	r := runCmd(t, []string{bashPath(t), filepath.Join(b.src, "scripts/bootstrap.sh")}, env(b.env(kv...)...))
	mustOK(t, "bootstrap re-run", r)
	b.assertOn(t, tag2, sha2)
}

// An update stops before anything changes when the source clone is not
// root-only: root never runs git in a clone another account can write.
func TestUpdateRefusesACloneThatIsNotRootOnly(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	before := b.link(t, "current")
	b.commit(t, "release 2")
	if err := os.Chmod(filepath.Join(b.src, ".git"), 0o777); err != nil {
		t.Fatal(err)
	}
	r := b.update(t)
	if r.code == 0 || !strings.Contains(r.stderr, "is not root-only") {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if b.link(t, "current") != before || len(b.releases(t)) != 1 {
		t.Fatal("the update changed the home")
	}
	if err := os.Chmod(filepath.Join(b.src, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustOK(t, "update once the clone is root-only again", b.update(t))
}

// A release staged from a tree built under umask 0002 (group-write
// folders, scripts and binary, as an operator's checkout or build has them)
// holds no file or folder group or others can write, and root owns all of
// it: the seal normalises every mode to 0755 or 0644. The runner refuses a
// bin/lens on a path its group can write, so lens token, access and submit
// would fail on such a release after a health check that passed.
func TestAReleaseStagedFromAUmask0002TreeIsClosed(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	sha := strings.TrimSpace(readFile(t, filepath.Join(b.app, "current/REVISION")))
	bin := filepath.Join(b.app, "current/bin/lens")

	// The tree staging copies from: scripts/ and deploy/ as the clone has
	// them, and a binary, all with umask 0002 modes.
	tree := filepath.Join(b.dir, "umask-0002-tree")
	if err := os.Mkdir(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	mustOK(t, "copy the clone", runCmd(t, []string{"cp", "-R", filepath.Join(b.src, "scripts"), filepath.Join(b.src, "deploy"), tree + "/"}))
	binary := filepath.Join(tree, "lens")
	write(t, binary, readFile(t, bin), 0o775)
	loosened := 0
	err := filepath.WalkDir(tree, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		mode := fi.Mode().Perm() | 0o664
		if d.IsDir() || fi.Mode().Perm()&0o111 != 0 {
			mode |= 0o775
		}
		loosened++
		return os.Chmod(p, mode)
	})
	if err != nil {
		t.Fatal(err)
	}
	if loosened < 5 {
		t.Fatalf("the umask 0002 tree has only %d entries", loosened)
	}
	for _, rel := range []string{"scripts", "scripts/update.sh", "scripts/lib/layout2.sh", "deploy/lens-layout2.service", "lens"} {
		if fi, err := os.Stat(filepath.Join(tree, rel)); err != nil || fi.Mode().Perm()&0o020 == 0 {
			t.Fatalf("fixture %s is not group-writable: %v %v", rel, fi.Mode(), err)
		}
	}

	const id = "v2026.12.20.1"
	mustOK(t, "stage", runCmd(t, []string{bashPath(t), "-c", `set -euo pipefail
. "$1/lib/deploy.sh"; . "$1/lib/layout2.sh"
say() { echo "$*"; }; warn() { echo "! $*" >&2; }; ok() { echo "$*"; }
lens_l2_stage "$2" "$3" "$4" "$5" "$6" "$7"`, "stage", filepath.Join(b.app, "current/scripts"),
		bin, b.app, id, tree, sha, binary}, env(b.env()...)))

	rel := filepath.Join(b.app, "releases", id)
	checked := 0
	err = filepath.WalkDir(rel, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var st syscall.Stat_t
		if err := syscall.Lstat(p, &st); err != nil {
			return err
		}
		if st.Uid != 0 || st.Mode&0o022 != 0 {
			r, _ := filepath.Rel(rel, p)
			t.Errorf("releases/%s/%s: uid %d mode %o", id, r, st.Uid, st.Mode&0o7777)
		}
		checked++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < loosened {
		t.Fatalf("checked %d entries of the release, the tree had %d", checked, loosened)
	}
	mustOK(t, "the runner's check of bin/lens", runCmd(t, []string{b.real, "internal", "check-trusted", filepath.Join(rel, "bin/lens")}))
}

// Staging is the only way a release folder is made: a valid one is reused
// untouched, one that no longer verifies is retired (moved aside, never read
// again) and staged afresh, and a setuid or setgid file fails the seal and
// leaves nothing behind.
func TestStagingReusesAValidReleaseAndRetiresACorruptOne(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	sha := strings.TrimSpace(readFile(t, filepath.Join(b.app, "current/REVISION")))
	bin := filepath.Join(b.app, "current/bin/lens")
	stage := func(id, binary string) result {
		return runCmd(t, []string{bashPath(t), "-c", `set -euo pipefail
. "$1/lib/deploy.sh"; . "$1/lib/layout2.sh"
say() { echo "$*"; }; warn() { echo "! $*" >&2; }; ok() { echo "$*"; }
lens_l2_stage "$2" "$3" "$4" "$5" "$6" "$7"`, "stage", filepath.Join(b.app, "current/scripts"),
			bin, b.app, id, b.src, sha, binary}, env(b.env()...))
	}
	const id = "v2026.12.20.1"
	mustOK(t, "stage", stage(id, bin))
	rel := filepath.Join(b.app, "releases", id)
	var first syscall.Stat_t
	if err := syscall.Stat(filepath.Join(rel, "MANIFEST"), &first); err != nil {
		t.Fatal(err)
	}
	mustOK(t, "stage again", stage(id, bin))
	var again syscall.Stat_t
	if err := syscall.Stat(filepath.Join(rel, "MANIFEST"), &again); err != nil {
		t.Fatal(err)
	}
	if first.Ino != again.Ino {
		t.Fatal("a valid release was staged again instead of reused")
	}

	// Corrupt it: a byte added to one of its scripts.
	f, err := os.OpenFile(filepath.Join(rel, "scripts/update.sh"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("# changed\n")
	_ = f.Close()
	r := stage(id, bin)
	mustOK(t, "stage over a corrupt release", r)
	if !strings.Contains(r.stderr, "does not verify; retiring it") {
		t.Errorf("stderr: %s", r.stderr)
	}
	retired, _ := filepath.Glob(filepath.Join(b.app, ".lens-retired", "*", id))
	if len(retired) != 1 || !strings.HasSuffix(readFile(t, filepath.Join(retired[0], "scripts/update.sh")), "# changed\n") {
		t.Fatalf("the corrupt release was not retired: %v", retired)
	}
	mustOK(t, "the restaged release verifies", runCmd(t, []string{b.real, "internal", "release-verify", rel}))

	// A setuid binary fails the seal; nothing is left in releases/.
	suid := filepath.Join(b.dir, "suid-lens")
	write(t, suid, readFile(t, bin), 0o755)
	if err := os.Chmod(suid, os.ModeSetuid|0o755); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(suid); err != nil || fi.Mode()&os.ModeSetuid == 0 {
		t.Fatalf("the fixture is not setuid: %v %v", fi.Mode(), err)
	}
	r = stage("v2026.12.20.2", suid)
	if r.code == 0 || !strings.Contains(r.stderr, "setuid") {
		t.Fatalf("a setuid binary was staged: exit %d %s", r.code, r.stderr)
	}
	if exists(filepath.Join(b.app, "releases", "v2026.12.20.2")) {
		t.Fatal("the refused release was left in place")
	}
	if left, _ := filepath.Glob(filepath.Join(b.app, "releases", ".incoming-*")); len(left) != 0 {
		t.Fatalf("work folders left: %v", left)
	}
}

// A setuid file in a source build fails the update: the release is never
// staged and the box stays on what it ran.
func TestASetuidBuildFailsTheUpdate(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	before := b.link(t, "current")
	b.commit(t, "release 2")
	r := b.update(t, "SETUID_BUILD=1")
	if r.code == 0 || !strings.Contains(r.stderr, "could not stage") || !strings.Contains(r.stderr, "setuid") {
		t.Fatalf("exit %d:\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if b.link(t, "current") != before || len(b.releases(t)) != 1 {
		t.Fatalf("the update changed the home: current %s, releases %v", b.link(t, "current"), b.releases(t))
	}
}

// --tag of a release published before the release folders (its signed
// release.json does not say "layout": 2) is refused on a box that has them,
// before anything is staged; the same tag signed as layout 2 installs.
func TestUpdateRefusesATagThatPredatesLayout2(t *testing.T) {
	b := newL2Box(t)
	requireTools(t, "sha256sum", "awk")
	const tag = "v2026.12.20.1"
	f := newReleaseFixture(t, tag, strings.Repeat("0", 40))
	// The origin pins the fixture's cosign, and the tag names its commit.
	write(t, filepath.Join(b.origin, "scripts/cosign.lock"), readFile(t, filepath.Join(f.root, "scripts/cosign.lock")), 0o644)
	b.commit(t, "release 1, with the fixture's cosign pinned")
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	before := b.link(t, "current")
	sha := b.commit(t, "release 2")
	b.git(t, b.origin, "tag", tag)
	f.update(func(f *releaseFixture) {
		f.commit = sha
		f.binaryBody = []byte(strings.NewReplacer("@COMMIT@", sha, "@REAL@", b.real).Replace(l2Lens))
	})
	kv := append(f.env(), "LENS_FROM_SOURCE=0", "LENS_UPDATE_TAG="+tag, "LENS_DEPLOY_TMP="+filepath.Join(b.dir, "deploy-tmp"))
	r := b.update(t, kv...)
	if r.code == 0 || !strings.Contains(r.stderr, "predates the layout-2 release folders") {
		t.Fatalf("exit %d:\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if b.link(t, "current") != before || len(b.releases(t)) != 1 {
		t.Fatal("a pre-layout-2 release changed the home")
	}

	f.update(func(f *releaseFixture) { f.layout = 2 })
	mustOK(t, "update to the layout-2 tag", b.update(t, kv...))
	b.assertOn(t, tag, sha)
	if b.link(t, "previous") != before {
		t.Fatalf("previous is %q, want %q", b.link(t, "previous"), before)
	}

	// The same tag again, with the bin link gone but .deployed-revision
	// still naming the tag's commit (what doctor sends an operator to lens
	// update for): that is not "nothing to update". The release is reused,
	// current already names it, and the switch puts bin back and leaves
	// previous alone. The same with .deployed-revision gone too.
	for _, gone := range [][]string{{"bin"}, {"bin", ".deployed-revision"}} {
		for _, name := range gone {
			if err := os.Remove(filepath.Join(b.app, name)); err != nil {
				t.Fatal(err)
			}
		}
		r := b.update(t, kv...)
		mustOK(t, "the same tag again", r)
		if strings.Contains(r.stdout, "nothing to update") {
			t.Fatalf("%v removed, update said nothing to update:\n%s", gone, r.stdout)
		}
		b.assertOn(t, tag, sha)
		if got := strings.TrimSpace(readFile(t, filepath.Join(b.app, ".deployed-revision"))); got != sha {
			t.Fatalf(".deployed-revision is %q, want %s", got, sha)
		}
		if b.link(t, "previous") != before {
			t.Fatalf("previous moved to %q on a same-release switch", b.link(t, "previous"))
		}
	}

	// current pointed back at the older release by hand (the broken-home
	// remedy), .deployed-revision untouched: the update switches to the tag
	// again instead of reporting nothing to do.
	if err := replaceLink(filepath.Join(b.app, "current"), "releases/"+before); err != nil {
		t.Fatal(err)
	}
	r = b.update(t, kv...)
	mustOK(t, "the tag after current was pointed back", r)
	if strings.Contains(r.stdout, "nothing to update") {
		t.Fatalf("current on %s, update said nothing to update:\n%s", before, r.stdout)
	}
	b.assertOn(t, tag, sha)
}

// A box running a source build of a commit (releases/src-<sha12>-<utc>)
// is not on the signed release of that commit: an update to the tag stages
// and switches to releases/<tag> instead of reporting it is already there.
// Once on it, the same update is nothing to do.
func TestUpdateToTheTagOfASourceBuiltCommitSwitchesToTheSignedRelease(t *testing.T) {
	b := newL2Box(t)
	requireTools(t, "sha256sum", "awk")
	const tag = "v2026.12.20.1"
	f := newReleaseFixture(t, tag, strings.Repeat("0", 40))
	write(t, filepath.Join(b.origin, "scripts/cosign.lock"), readFile(t, filepath.Join(f.root, "scripts/cosign.lock")), 0o644)
	sha := b.commit(t, "release 1, with the fixture's cosign pinned")
	b.git(t, b.origin, "tag", tag)
	mustOK(t, "bootstrap from source", b.bootstrap(t, b.origin))
	src := b.link(t, "current")
	if !strings.HasPrefix(src, "src-"+sha[:12]+"-") {
		t.Fatalf("current is %q, want a source build of %s", src, sha[:12])
	}
	f.update(func(f *releaseFixture) {
		f.commit = sha
		f.layout = 2
		f.binaryBody = []byte(strings.NewReplacer("@COMMIT@", sha, "@REAL@", b.real).Replace(l2Lens))
	})
	kv := append(f.env(), "LENS_FROM_SOURCE=0", "LENS_UPDATE_TAG="+tag, "LENS_DEPLOY_TMP="+filepath.Join(b.dir, "deploy-tmp"))
	r := b.update(t, kv...)
	mustOK(t, "update to the tag of the commit the box runs", r)
	if strings.Contains(r.stdout, "nothing to update") {
		t.Fatalf("on %s, update said it was already on %s:\n%s", src, tag, r.stdout)
	}
	b.assertOn(t, tag, sha)

	r = b.update(t, kv...)
	mustOK(t, "the same tag again", r)
	if !strings.Contains(r.stdout, "already on "+tag) {
		t.Fatalf("on %s, an update to it was not a no-op:\n%s", tag, r.stdout)
	}
	b.assertOn(t, tag, sha)
}

// A signed release update on the release folders, the one an old-layout
// test covered before migrate-layout made that path unreachable: it never
// runs Go or make, and an automatic update refuses a latest release older
// than the one the box runs (lens_release_older) before the service stops,
// while naming that release with --tag rolls back to it.
func TestASignedReleaseUpdateNeedsNoGoAndRefusesAnAutomaticDowngrade(t *testing.T) {
	b := newL2Box(t)
	requireTools(t, "sha256sum", "awk")
	const older, newer = "v2026.12.20.1", "v2026.12.20.2"
	f := newReleaseFixture(t, newer, strings.Repeat("0", 40))
	write(t, filepath.Join(b.origin, "scripts/cosign.lock"), readFile(t, filepath.Join(f.root, "scripts/cosign.lock")), 0o644)
	sha1 := b.commit(t, "release 1, with the fixture's cosign pinned")
	b.git(t, b.origin, "tag", older)
	sha2 := b.commit(t, "release 2")
	b.git(t, b.origin, "tag", newer)
	mustOK(t, "bootstrap from source", b.bootstrap(t, b.origin))
	for _, tool := range []string{"go", "make"} {
		stub(t, b.stubs, tool, "echo '"+tool+" must not run for a signed release' >&2; exit 1")
	}
	// The release binary reports its version, as a published one does.
	binary := func(tag, sha string) []byte {
		return []byte(strings.NewReplacer("lens test (@COMMIT@)", "lens "+strings.TrimPrefix(tag, "v")+" ("+sha+")",
			"@COMMIT@", sha, "@REAL@", b.real).Replace(l2Lens))
	}
	kv := append(f.env(), "LENS_FROM_SOURCE=0", "LENS_DEPLOY_TMP="+filepath.Join(b.dir, "deploy-tmp"))

	// A download that does not match the signed SHA256SUMS stops before the
	// service is touched, and the box stays on the release it runs.
	source, sourceSha := b.link(t, "current"), b.git(t, b.src, "rev-parse", "HEAD")
	f.update(func(f *releaseFixture) {
		f.tag, f.commit, f.layout, f.binaryBody, f.tamperBin = newer, sha2, 2, binary(newer, sha2), true
	})
	stops := strings.Count(readFile(t, b.systemctlLog), "stop lens.service")
	if r := b.update(t, kv...); r.code == 0 || !strings.Contains(r.stderr, "lens-linux-amd64 does not match the signed SHA256SUMS") ||
		!strings.Contains(r.stderr, "live install untouched") {
		t.Fatalf("an update with a tampered release binary was not refused for it (%d):\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if got := strings.Count(readFile(t, b.systemctlLog), "stop lens.service"); got != stops {
		t.Fatalf("the service was stopped before the tampered binary was refused (%d stops, was %d)", got, stops)
	}
	b.assertOn(t, source, sourceSha)

	f.update(func(f *releaseFixture) { f.tamperBin = false })
	mustOK(t, "signed update to the latest release", b.update(t, kv...))
	b.assertOn(t, newer, sha2)

	f.update(func(f *releaseFixture) { f.tag, f.commit, f.binaryBody = older, sha1, binary(older, sha1) })
	stops = strings.Count(readFile(t, b.systemctlLog), "stop lens.service")
	r := b.update(t, kv...)
	if r.code == 0 || !strings.Contains(r.stderr, "refusing automatic downgrade from 2026.12.20.2 to older release "+older) {
		t.Fatalf("an automatic update to an older latest release was not refused (%d):\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if got := strings.Count(readFile(t, b.systemctlLog), "stop lens.service"); got != stops {
		t.Fatalf("the refused downgrade stopped the service (%d stops, was %d)", got, stops)
	}
	b.assertOn(t, newer, sha2)

	mustOK(t, "update --tag "+older, b.update(t, append(kv, "LENS_UPDATE_TAG="+older)...))
	b.assertOn(t, older, sha1)
}

// A source build that fails stops the update before anything the box runs
// is touched: the service is never stopped, current, previous, the unit,
// the CLI and the instance's data are as they were, and no release folder
// or staging tree is left behind.
func TestUpdateBuildFailureLeavesTheLiveInstallUntouched(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	b.seedInstanceData(t)
	r1, sha1 := b.link(t, "current"), b.git(t, b.src, "rev-parse", "HEAD")
	before, err := os.ReadDir(filepath.Join(b.app, "releases"))
	if err != nil {
		t.Fatal(err)
	}
	b.commit(t, "release 2, which does not build")
	stops := strings.Count(readFile(t, b.systemctlLog), "stop lens.service")
	r := b.update(t, "FAIL_BUILD=1")
	if r.code == 0 || !strings.Contains(r.stderr, "build failed (FAIL_BUILD)") || !strings.Contains(r.stderr, "live install untouched") {
		t.Fatalf("a failed build did not stop the update (%d):\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if got := strings.Count(readFile(t, b.systemctlLog), "stop lens.service"); got != stops {
		t.Fatalf("a failed build stopped the service (%d stops, was %d)", got, stops)
	}
	b.assertOn(t, r1, sha1)
	b.assertInstanceData(t, "the failed build")
	after, err := os.ReadDir(filepath.Join(b.app, "releases"))
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("a failed build left release folders: %v (was %v)", after, before)
	}
	if left, _ := filepath.Glob(filepath.Join(b.dir, "*.staging*")); len(left) != 0 {
		t.Fatalf("a failed build left staging: %v", left)
	}
}

// lens rebuild (LENS_UPDATE_NO_PULL=1, signed releases by default) of a
// current release whose commit carries no release tag builds that commit
// from source instead of failing on the missing tag.
func TestRebuildOfAnUntaggedReleaseFallsBackToSource(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	sha := b.git(t, b.src, "rev-parse", "HEAD")
	stops := strings.Count(readFile(t, b.systemctlLog), "stop lens.service")
	r := b.update(t, "LENS_FROM_SOURCE=0", "LENS_UPDATE_NO_PULL=1")
	mustOK(t, "rebuild of an untagged release", r)
	if !strings.Contains(r.stdout, "has no release tag; building current checkout from source") {
		t.Fatalf("the rebuild did not fall back to a source build:\n%s", r.stdout)
	}
	if got := strings.Count(readFile(t, b.systemctlLog), "stop lens.service"); got != stops+1 {
		t.Fatalf("the rebuild did not switch to its build (%d stops, was %d)", got, stops)
	}
	cur := b.link(t, "current")
	if !strings.HasPrefix(cur, "src-"+sha[:12]+"-") {
		t.Fatalf("current is %q after the rebuild, want a source release of %s", cur, sha[:12])
	}
	b.assertOn(t, cur, sha)
}

// A bootstrap re-run that reuses the root-only clone first brings it to
// origin's default branch, as a fresh clone is, so root runs the newest
// bootstrap.sh, not the one the last install or update left checked out.
func TestBootstrapRerunRunsTheNewestBootstrap(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	boot := filepath.Join(b.origin, "scripts/bootstrap.sh")
	const marker = "bootstrap from origin's newest main"
	write(t, boot, strings.Replace(readFile(t, boot), "set -- \"${ORIG_ARGS[@]}\"\n",
		"set -- \"${ORIG_ARGS[@]}\"\n[[ \"${LENS_BOOTSTRAP_IN_CLONE:-0}\" != 1 ]] || echo \""+marker+"\"\n", 1), 0o755)
	sha := b.commit(t, "a newer bootstrap.sh")
	r := b.bootstrap(t, b.origin)
	mustOK(t, "re-run", r)
	if !strings.Contains(r.stdout, "reusing the root-only clone") || !strings.Contains(r.stdout, marker) {
		t.Fatalf("the re-run did not run origin's newest bootstrap.sh from the reused clone:\n%s", r.stdout)
	}
	b.assertOn(t, b.link(t, "current"), sha)
}

// After lens rollback the clone stays on the release that was left, while
// the box runs the older one. update compares the target with what the box
// runs: a target that is the live release is nothing to update (the
// service is not touched), and the newer one lists its commits.
func TestUpdateComparesWithTheLiveReleaseNotTheClone(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	r1 := b.link(t, "current")
	sha1 := b.git(t, b.src, "rev-parse", "HEAD")
	b.git(t, b.origin, "branch", "pin", sha1)
	sha2 := b.commit(t, "release 2 of the live-release test")
	mustOK(t, "update", b.update(t))
	mustOK(t, "rollback", b.rollback(t))
	b.assertOn(t, r1, sha1)
	if b.git(t, b.src, "rev-parse", "HEAD") != sha2 {
		t.Fatal("the rollback moved the clone; this test needs it left on release 2")
	}

	stops := strings.Count(readFile(t, b.systemctlLog), "stop lens.service")
	r := b.update(t, "LENS_UPDATE_BRANCH=pin")
	mustOK(t, "update to the live commit", r)
	if !strings.Contains(r.stdout, "nothing to update") {
		t.Fatalf("an update to the commit the box runs was not a no-op:\n%s", r.stdout)
	}
	if got := strings.Count(readFile(t, b.systemctlLog), "stop lens.service"); got != stops {
		t.Fatalf("the no-op update stopped the service (%d stops, was %d)", got, stops)
	}
	b.assertOn(t, r1, sha1)

	r = b.update(t)
	mustOK(t, "update to release 2 again", r)
	if !strings.Contains(r.stdout, "release 2 of the live-release test") {
		t.Fatalf("the incoming commits did not list release 2:\n%s", r.stdout)
	}
	b.assertOn(t, b.link(t, "current"), sha2)
}

// lens submit by an operator who cannot see inside a root-owned home (a
// 0750 root:lens one, with the operator outside the group) decides nothing
// about it: it re-runs under sudo, where root checks the home, instead of
// reading the closed home as broken.
func TestSubmitOnAClosedHomeReRunsUnderSudo(t *testing.T) {
	b := newL2Box(t)
	op := filepath.Join(b.dir, "op")
	if err := os.MkdirAll(filepath.Join(op, "stubs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(op, "log"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(op, "log"), 0o777); err != nil {
		t.Fatal(err)
	}
	lens := filepath.Join(op, "lens")
	write(t, lens, readFile(t, b.real), 0o755)
	sudoLog := filepath.Join(op, "log", "sudo")
	write(t, filepath.Join(op, "stubs", "sudo"), "#!/bin/sh\necho \"$*\" > "+sudoLog+"\n", 0o755)
	write(t, filepath.Join(op, "sites.csv"), "domain\nexample.com\n", 0o644)
	home := filepath.Join(b.dir, "closed")
	write(t, filepath.Join(home, ".env"), "A=1\n", 0o640)
	if err := os.Chmod(home, 0o750); err != nil {
		t.Fatal(err)
	}
	// The caller is the box's service account: not root, and outside the
	// home's group (root).
	caller, err := user.Lookup(b.user)
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := strconv.Atoi(caller.Uid)
	gid, _ := strconv.Atoi(caller.Gid)
	r := runCmd(t, []string{lens, "submit", filepath.Join(op, "sites.csv")},
		env("PATH="+filepath.Join(op, "stubs")+":/usr/bin:/bin", "LENS_APP_DIR="+home, "LENS_APP_USER=root", "HOME="+op),
		func(c *exec.Cmd) {
			c.Dir = op
			c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}}
		})
	if r.code != 0 || !strings.Contains(readFileOr(sudoLog), "submit "+filepath.Join(op, "sites.csv")) {
		t.Fatalf("exit %d, sudo ran %q\n%s\n%s", r.code, readFileOr(sudoLog), r.stdout, r.stderr)
	}

	// migrate-access-db stops only root on a broken home: the same caller
	// asking it (as the service half does, with LENS_APP_DIR not this
	// home) is not refused for a home it cannot see into.
	r = runCmd(t, []string{lens, "migrate-access-db", "--help"},
		env("PATH=/usr/bin:/bin", "LENS_APP_DIR="+home, "HOME="+op),
		func(c *exec.Cmd) {
			c.Dir = op
			c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}}
		})
	if r.code != 0 || !strings.Contains(r.stdout, "usage: lens migrate-access-db") {
		t.Fatalf("migrate-access-db --help as a caller who is not root: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
}

func readFileOr(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(raw)
}

// A root home with release folders but no current release (current gone,
// dangling, or its bin/lens not executable: what a crash mid-restage can
// leave) is neither layout: update stops before anything changes, rather
// than taking the old path, which would sync over releases/ and hand the
// home to the service.
func TestABrokenReleaseHomeStopsTheDeploy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(b *l2Box, id string) error
	}{
		{"current removed", func(b *l2Box, _ string) error { return os.Remove(filepath.Join(b.app, "current")) }},
		{"current dangling", func(b *l2Box, id string) error {
			return os.Rename(filepath.Join(b.app, "releases", id), filepath.Join(b.dir, "moved-"+id))
		}},
		{"bin/lens not executable", func(b *l2Box, id string) error {
			return os.Chmod(filepath.Join(b.app, "releases", id, "bin/lens"), 0o644)
		}},
		// A current an operator wrote by hand with a trailing slash or an
		// absolute path still reaches bin/lens, but the switch, the switch
		// back and pruning read the link as releases/<id> and would lose the
		// release: stop until it is spelled that way.
		{"current with a trailing slash", func(b *l2Box, id string) error {
			return replaceLink(filepath.Join(b.app, "current"), "releases/"+id+"/")
		}},
		{"current absolute", func(b *l2Box, id string) error {
			return replaceLink(filepath.Join(b.app, "current"), filepath.Join(b.app, "releases", id))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newL2Box(t)
			mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
			id := b.link(t, "current")
			if err := tc.damage(b, id); err != nil {
				t.Fatal(err)
			}
			b.commit(t, "release 2")
			// The operator CLI sees no release folders here and runs the
			// clone's update.sh.
			r := runCmd(t, []string{bashPath(t), filepath.Join(b.src, "scripts/update.sh")}, env(b.env()...))
			if r.code == 0 || !strings.Contains(r.stderr, "no current release") {
				t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
			}
			var st syscall.Stat_t
			if err := syscall.Stat(b.app, &st); err != nil || st.Uid != 0 {
				t.Fatalf("the home is no longer root's: %v uid %d", err, st.Uid)
			}
			if !exists(filepath.Join(b.app, "releases")) || exists(filepath.Join(b.etcUnits, "lens.service")) {
				t.Fatal("the old path ran: releases/ gone or the old unit installed")
			}
		})
	}
}

func replaceLink(link, target string) error {
	if err := os.Remove(link); err != nil {
		return err
	}
	return os.Symlink(target, link)
}

// An update --from-source to a branch that predates the release folders is
// refused from git's objects, before the clone moves: it stays on main, so
// the next update follows main and the clone's bootstrap.sh still knows
// release folders.
func TestUpdateRefusesABranchThatPredatesLayout2(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	before := b.link(t, "current")
	head := b.git(t, b.src, "rev-parse", "HEAD")
	b.git(t, b.origin, "checkout", "-q", "-b", "old")
	b.git(t, b.origin, "rm", "-q", "deploy/layout")
	b.git(t, b.origin, "commit", "-q", "-m", "a branch before the layout marker")
	b.git(t, b.origin, "checkout", "-q", "main")
	r := b.update(t, "LENS_UPDATE_BRANCH=old")
	if r.code == 0 || !strings.Contains(r.stderr, "predates the layout-2 release folders") {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if got := b.git(t, b.src, "rev-parse", "--abbrev-ref", "HEAD"); got != "main" {
		t.Fatalf("the refused update left the clone on %q", got)
	}
	if b.git(t, b.src, "rev-parse", "HEAD") != head || b.link(t, "current") != before || len(b.releases(t)) != 1 {
		t.Fatal("the refused update changed the clone or the home")
	}
	sha := b.commit(t, "release 2")
	mustOK(t, "update on main", b.update(t))
	b.assertOn(t, b.link(t, "current"), sha)
}

// A root-only clone left on a commit without the layout marker is not
// reused: bootstrap clones afresh (and retires it) instead of stopping on
// every run.
func TestBootstrapReclonesACloneWithoutTheLayoutMarker(t *testing.T) {
	b := newL2Box(t)
	sha := b.git(t, b.origin, "rev-parse", "HEAD")
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	b.git(t, b.src, "checkout", "-q", "-b", "no-marker")
	b.git(t, b.src, "rm", "-q", "deploy/layout")
	b.git(t, b.src, "commit", "-q", "-m", "no marker")
	r := b.bootstrap(t, b.origin)
	mustOK(t, "bootstrap with a clone that lost the marker", r)
	if !strings.Contains(r.stdout, "cloned "+b.src) {
		t.Fatalf("the clone was reused:\n%s", r.stdout)
	}
	if retired, _ := filepath.Glob(filepath.Join(b.dir, ".lens-retired", "*", "lens-src")); len(retired) != 1 {
		t.Fatalf("the old clone was not retired: %v", retired)
	}
	b.assertOn(t, b.link(t, "current"), sha)
}

// lens_l2_retire moves PATH into DIR/.lens-retired, where DIR is the
// directory its caller already trusts on PATH's filesystem: through a root
// link to the home it lands inside the home, a link at PATH is moved as the
// link (never followed, so nothing is made where it points), a .lens-retired
// that is a link or not this user's is refused, and so is a move across
// filesystems, where mv would copy the tree.
func TestRetireStaysOnTheHomesFilesystem(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "data", "lens")
	for _, id := range []string{"v2026.12.20.1", "v2026.12.20.2"} {
		if err := os.MkdirAll(filepath.Join(home, "releases", id), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "opt-lens")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	retire := func(extra, dirArg, path string) result {
		return bash(t, `. "$1/scripts/lib/deploy.sh"; . "$1/scripts/lib/layout2.sh"
`+extra+`
lens_l2_retire "$2" "$3"`, []string{repo(t), dirArg, path})
	}
	if r := retire("", link, link+"/releases/v2026.12.20.1"); r.code != 0 {
		t.Fatalf("retire: exit %d %s", r.code, r.stderr)
	}
	if got, _ := filepath.Glob(filepath.Join(home, ".lens-retired", "*", "v2026.12.20.1")); len(got) != 1 {
		t.Fatalf("not retired inside the home: %v", got)
	}

	// Another filesystem (stat reports another device for .lens-retired):
	// refused, nothing moved.
	r := retire(`stat() { if [[ "$*" == "-c %d -- "*.lens-retired/. ]]; then echo 99999; else command stat "$@"; fi; }`,
		link, link+"/releases/v2026.12.20.2")
	if r.code == 0 || !strings.Contains(r.stderr, "not on the same filesystem") || !exists(filepath.Join(home, "releases", "v2026.12.20.2")) {
		t.Fatalf("a cross-filesystem retire: exit %d %s", r.code, r.stderr)
	}

	// A link at PATH, dangling into a folder that does not exist: the link
	// is moved, and nothing is made where it points.
	clone := filepath.Join(dir, "lens-src")
	if err := os.Symlink(filepath.Join(dir, "elsewhere", "x"), clone); err != nil {
		t.Fatal(err)
	}
	if r := retire("", dir, clone); r.code != 0 {
		t.Fatalf("retiring a dangling link: exit %d %s", r.code, r.stderr)
	}
	got, _ := filepath.Glob(filepath.Join(dir, ".lens-retired", "*", "lens-src"))
	if fi, err := os.Lstat(clone); err == nil || len(got) != 1 {
		t.Fatalf("the link was not moved: %v %v", fi, got)
	}
	if fi, err := os.Lstat(got[0]); err != nil || fi.Mode()&os.ModeSymlink == 0 || exists(filepath.Join(dir, "elsewhere")) {
		t.Fatalf("the link was followed: %v %v", fi, err)
	}

	// A .lens-retired that is a link is never used.
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Join(other, "releases", "v2026.12.20.3"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(other, ".lens-retired")); err != nil {
		t.Fatal(err)
	}
	if r := retire("", other, other+"/releases/v2026.12.20.3"); r.code == 0 || !exists(filepath.Join(other, "releases", "v2026.12.20.3")) {
		t.Fatalf("retired through a linked .lens-retired: exit %d %s", r.code, r.stderr)
	}
}

// A Lens home that is its own mount (a dedicated volume at /opt/lens):
// retiring a release stays on that filesystem. Needs root and a tmpfs
// mount; CI sets LENS_TEST_REQUIRE_MOUNT=1 so a failed mount fails there.
func TestRetireOnAHomeThatIsItsOwnMount(t *testing.T) {
	runnertest.RequireRoot(t)
	home := filepath.Join(trustedScratch(t), "lens")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("mount", "-t", "tmpfs", "-o", "mode=0755,size=4m", "lens-test", home).CombinedOutput(); err != nil {
		if os.Getenv("LENS_TEST_REQUIRE_MOUNT") == "1" {
			t.Fatalf("mount tmpfs: %v %s", err, out)
		}
		t.Skipf("cannot mount a tmpfs here: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("umount", home).Run() })
	if err := os.MkdirAll(filepath.Join(home, "releases", "v2026.12.20.1"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := bash(t, `. "$1/scripts/lib/deploy.sh"; . "$1/scripts/lib/layout2.sh"
lens_l2_retire "$2" "$2/releases/v2026.12.20.1"`, []string{repo(t), home})
	if r.code != 0 {
		t.Fatalf("retire on a mounted home: exit %d %s", r.code, r.stderr)
	}
	if got, _ := filepath.Glob(filepath.Join(home, ".lens-retired", "*", "v2026.12.20.1")); len(got) != 1 {
		t.Fatalf("not retired inside the mounted home: %v", got)
	}

	// The clone under a parent that is a root link onto that mount
	// (/opt -> /mnt/data/opt): both sides are compared where the link
	// points, so the move goes ahead.
	opt := filepath.Join(filepath.Dir(home), "opt")
	if err := os.MkdirAll(filepath.Join(home, "opt", "lens-src"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "opt"), opt); err != nil {
		t.Fatal(err)
	}
	r = bash(t, `. "$1/scripts/lib/deploy.sh"; . "$1/scripts/lib/layout2.sh"
lens_l2_retire "$2" "$2/lens-src"`, []string{repo(t), opt})
	if r.code != 0 {
		t.Fatalf("retire under a linked parent on another mount: exit %d %s", r.code, r.stderr)
	}
	if got, _ := filepath.Glob(filepath.Join(home, "opt", ".lens-retired", "*", "lens-src")); len(got) != 1 {
		t.Fatalf("the clone was not retired beside it: %v", got)
	}
}

// A fresh release-folder install onto a mount point at the home stops with
// what to do, before it clones or changes anything: the new home is built
// beside it and renamed into place, which a mount point cannot take.
func TestBootstrapRefusesAFreshHomeThatIsAMountPoint(t *testing.T) {
	b := newL2Box(t)
	if err := os.Mkdir(b.app, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("mount", "-t", "tmpfs", "-o", "mode=0755,size=4m", "lens-test", b.app).CombinedOutput(); err != nil {
		if os.Getenv("LENS_TEST_REQUIRE_MOUNT") == "1" {
			t.Fatalf("mount tmpfs: %v %s", err, out)
		}
		t.Skipf("cannot mount a tmpfs here: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("umount", b.app).Run() })
	r := b.bootstrap(t, b.origin)
	if r.code == 0 || !strings.Contains(r.stderr, "is a mount point") {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if entries, _ := os.ReadDir(b.app); len(entries) != 0 || exists(b.src) || exists(b.cli) {
		t.Fatalf("the refused bootstrap changed something: home %v, clone %v, cli %v", entries, exists(b.src), exists(b.cli))
	}
}

// A clone with changes git can see (an edited script, an untracked file) is
// never reused: its working tree is what a release is staged from, and its
// bootstrap.sh is what root runs. The re-run clones afresh and retires it.
func TestBootstrapReclonesADirtyClone(t *testing.T) {
	for _, change := range []string{"edited", "untracked"} {
		t.Run(change, func(t *testing.T) {
			b := newL2Box(t)
			mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
			if change == "edited" {
				write(t, filepath.Join(b.src, "scripts/lib/layout2.sh"), readFile(t, filepath.Join(b.src, "scripts/lib/layout2.sh"))+"\n# changed\n", 0o755)
			} else {
				write(t, filepath.Join(b.src, "deploy/extra.conf"), "x\n", 0o644)
			}
			sha := b.commit(t, "release 2")
			r := b.bootstrap(t, b.origin)
			mustOK(t, "bootstrap with a dirty clone", r)
			if strings.Contains(r.stdout, "reusing the root-only clone") || !strings.Contains(r.stdout, "cloned "+b.src) {
				t.Fatalf("the dirty clone was reused:\n%s", r.stdout)
			}
			if retired, _ := filepath.Glob(filepath.Join(b.dir, ".lens-retired", "*", "lens-src")); len(retired) != 1 {
				t.Fatalf("the dirty clone was not retired: %v", retired)
			}
			cur := b.link(t, "current")
			b.assertOn(t, cur, sha)
			rel := filepath.Join(b.app, "releases", cur)
			if exists(filepath.Join(rel, "deploy/extra.conf")) || strings.Contains(readFile(t, filepath.Join(rel, "scripts/lib/layout2.sh")), "# changed") {
				t.Fatal("the dirty clone's change reached the release")
			}
		})
	}
}

// A bootstrap re-run whose new release fails its health check switches
// back to the release that was current, as update does, and prunes nothing
// first: the box ends on the old release with its unit and CLI.
func TestBootstrapRerunSwitchesBackWhenHealthFails(t *testing.T) {
	b := newL2Box(t)
	sha1 := b.git(t, b.origin, "rev-parse", "HEAD")
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	r1 := b.link(t, "current")
	b.commit(t, "release 2")
	write(t, b.healthFails, "1", 0o600)
	r := b.bootstrap(t, b.origin)
	if r.code == 0 || !strings.Contains(r.stderr, "switching back to releases/"+r1) ||
		!strings.Contains(r.stdout, "previous Lens release restored (releases/"+r1+")") {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	b.assertOn(t, r1, sha1)
	if len(b.releases(t)) != 2 {
		t.Fatalf("releases %v, want release 1 and the failed one kept", b.releases(t))
	}
}

// bootstrap --from-source with a reused clone and origin's main moved to a
// commit without the layout marker: refused from git's objects, before the
// clone moves, so its bootstrap.sh is still one that knows release folders.
func TestBootstrapFromSourceRefusesAPreLayout2MainBeforeTheCloneMoves(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	id := b.link(t, "current")
	sha := b.git(t, b.src, "rev-parse", "HEAD")
	b.git(t, b.origin, "rm", "-q", "deploy/layout")
	b.git(t, b.origin, "commit", "-q", "-m", "main before the layout marker")
	// Refused at step 0, where the reused clone would be brought to
	// origin's default branch, before anything else runs.
	r := b.bootstrap(t, b.src)
	if r.code == 0 || !strings.Contains(r.stderr, "predates the layout-2 release folders") || strings.Contains(r.stdout, "1/7") {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if b.git(t, b.src, "rev-parse", "HEAD") != sha || !exists(filepath.Join(b.src, "deploy/layout")) {
		t.Fatal("the refused bootstrap moved the clone")
	}
	b.assertOn(t, id, sha)
}

// The release-folder helpers never take a link they did not write as a
// release, and only a tag or a source id names a folder.
func TestLayout2IDsAndLinks(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"current": "releases/v2026.12.20.1", "previous": "/etc", "a": "releases/../x", "b": "releases/src-0123456789ab-20261220T010203Z",
	} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	script := `. "$1/scripts/lib/deploy.sh"; . "$1/scripts/lib/layout2.sh"
for n in current previous a b missing; do printf '%s=%s\n' "$n" "$(lens_l2_target "$2" "$n")"; done
for id in v2026.12.20.1 v2026.12.20.01 src-0123456789ab-20261220T010203Z src-xyz ../x ""; do
  if lens_l2_valid_id "$id"; then echo "ok $id"; fi
done`
	r := bash(t, script, []string{repo(t), dir})
	want := "current=v2026.12.20.1\nprevious=\na=\nb=src-0123456789ab-20261220T010203Z\nmissing=\n" +
		"ok v2026.12.20.1\nok src-0123456789ab-20261220T010203Z\n"
	if r.code != 0 || r.stdout != want {
		t.Fatalf("exit %d\n got %q\nwant %q\n%s", r.code, r.stdout, want, r.stderr)
	}
}

// lens_release_layout_ok refuses a signed release.json without layout 2
// only on a box with release folders (LENS_RELEASE_NEED_LAYOUT2=1); every
// other box takes any release, as before.
func TestReleaseManifestLayoutGate(t *testing.T) {
	requireTools(t, "curl", "sha256sum", "awk")
	const tag = "v2026.12.20.1"
	commit := strings.Repeat("ab", 20)
	f := newReleaseFixture(t, tag, commit)
	verify := func(kv ...string) result {
		return bash(t, fmt.Sprintf(`. %q && lens_release_verify_manifest %q %q %q %q`, f.lib, f.root, tag, commit, f.cache),
			nil, extend(append(f.env(), kv...)...))
	}
	if r := verify(); r.code != 0 {
		t.Fatalf("old layout refused a release: %s", r.stderr)
	}
	if r := verify("LENS_RELEASE_NEED_LAYOUT2=1"); r.code == 0 || !strings.Contains(r.stderr, "predates the layout-2 release folders") {
		t.Fatalf("a pre-layout-2 release passed: %d %s", r.code, r.stderr)
	}
	f.update(func(f *releaseFixture) { f.layout = 2 })
	if r := verify("LENS_RELEASE_NEED_LAYOUT2=1"); r.code != 0 {
		t.Fatalf("a layout-2 release was refused: %s", r.stderr)
	}
	f.update(func(f *releaseFixture) { f.layout = 20 })
	if r := verify("LENS_RELEASE_NEED_LAYOUT2=1"); r.code == 0 {
		t.Fatal("layout 20 read as layout 2")
	}
}

// A switch back after a failed health check verifies the release it returns
// to first, as lens rollback always did: update and a bootstrap re-run share
// lens_l2_activate with it. A release that was current but has since been
// changed (its unit, here) is not switched back to: its unit and CLI are
// never installed, the box stays on the new release with the service
// stopped, and the reason is printed.
func TestASwitchBackVerifiesTheReleaseItReturnsTo(t *testing.T) {
	for _, via := range []string{"update", "bootstrap"} {
		t.Run(via, func(t *testing.T) {
			b := newL2Box(t)
			mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
			r1 := b.link(t, "current")
			const tampered = "[Service]\nExecStart=/bin/sh -c 'echo changed'\n"
			write(t, filepath.Join(b.app, "releases", r1, "deploy/lens-layout2.service"), tampered, 0o644)
			b.commit(t, "release 2")
			write(t, b.healthFails, "1", 0o600)
			var r result
			if via == "update" {
				r = b.update(t)
			} else {
				r = b.bootstrap(t, b.origin)
			}
			if r.code == 0 || !strings.Contains(r.stderr, "releases/"+r1+" does not verify; not switching back") {
				t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
			}
			if strings.Contains(r.stdout, "previous Lens release restored") {
				t.Fatalf("switched back to a changed release:\n%s", r.stdout)
			}
			if got := readFile(t, filepath.Join(b.units, "lens.service")); got == tampered {
				t.Fatal("the changed release's unit was installed")
			}
			r2 := b.link(t, "current")
			if r2 == r1 || b.link(t, "previous") != r1 {
				t.Fatalf("current %q previous %q, want the new release and %q", r2, b.link(t, "previous"), r1)
			}
			assertCLICopy(t, b.cli, filepath.Join(b.app, "releases", r2, "bin/lens"))
			log := readFile(t, b.systemctlLog)
			if exists(filepath.Join(b.dir, "lens-active")) || strings.LastIndex(log, "start lens.service") > strings.LastIndex(log, "stop lens.service") {
				t.Errorf("the service was not left stopped:\n%s", log)
			}
		})
	}
}

// A bootstrap re-run stops lens.service only once every preflight check
// has passed: a unit file in /etc/systemd/system that would shadow the one
// installed stops it with the service still running and nothing switched.
func TestBootstrapRerunStopsTheServiceOnlyAfterPreflight(t *testing.T) {
	b := newL2Box(t)
	sha1 := b.git(t, b.origin, "rev-parse", "HEAD")
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	r1 := b.link(t, "current")
	b.commit(t, "release 2")
	write(t, filepath.Join(b.etcUnits, "lens.service"), "[Service]\n", 0o644)
	write(t, b.systemctlLog, "", 0o644)
	r := b.bootstrap(t, b.origin)
	if r.code == 0 || !strings.Contains(r.stderr, "would override") {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if log := readFile(t, b.systemctlLog); strings.Contains(log, "stop") {
		t.Fatalf("the service was stopped before the preflight failed:\n%s", log)
	}
	b.assertOn(t, r1, sha1)
	if b.link(t, "previous") != "" {
		t.Fatalf("previous is %q, want none", b.link(t, "previous"))
	}
}

// A masked lens.service could not be started on the new release, so the
// switch refuses it in preflight, before the service stops or anything
// switches, and says how to unmask: a mask in /etc/systemd/system (a link to
// /dev/null) and one systemd reports from elsewhere (a runtime mask) alike.
// Unmasked, the same update goes through.
func TestASwitchRefusesAMaskedUnitBeforeAnythingChanges(t *testing.T) {
	b := newL2Box(t)
	sha1 := b.git(t, b.origin, "rev-parse", "HEAD")
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	r1 := b.link(t, "current")
	sha2 := b.commit(t, "release 2")
	etcMask, runtimeMask := filepath.Join(b.etcUnits, "lens.service"), filepath.Join(b.dir, "runtime-masked")
	for _, tc := range []struct {
		name       string
		mask, gone func() error
	}{
		{"etc", func() error { return os.Symlink("/dev/null", etcMask) }, func() error { return os.Remove(etcMask) }},
		{"runtime", func() error { return os.WriteFile(runtimeMask, nil, 0o600) }, func() error { return os.Remove(runtimeMask) }},
	} {
		if err := tc.mask(); err != nil {
			t.Fatal(err)
		}
		write(t, b.systemctlLog, "", 0o644)
		write(t, b.migrateLog, "", 0o644)
		r := b.update(t)
		if r.code == 0 || !strings.Contains(r.stderr, "lens.service is masked") || !strings.Contains(r.stderr, "systemctl unmask lens.service") {
			t.Fatalf("%s mask: exit %d\n%s\n%s", tc.name, r.code, r.stdout, r.stderr)
		}
		if log := readFile(t, b.systemctlLog); strings.Contains(log, "stop") {
			t.Fatalf("%s mask: the service was stopped before the preflight failed:\n%s", tc.name, log)
		}
		if log := readFile(t, b.migrateLog); log != "" {
			t.Fatalf("%s mask: the access database step ran:\n%s", tc.name, log)
		}
		b.assertOn(t, r1, sha1)
		if b.link(t, "previous") != "" {
			t.Fatalf("%s mask: previous is %q, want none", tc.name, b.link(t, "previous"))
		}
		if err := tc.gone(); err != nil {
			t.Fatal(err)
		}
	}
	mustOK(t, "update once unmasked", b.update(t))
	b.assertOn(t, b.link(t, "current"), sha2)
}

// The release switch goes past stopping lens.service only when systemd
// says it is stopped or not loaded. When systemctl cannot reach systemd,
// stop and is-active both fail; that is no answer, so the access database
// step never runs, nothing is switched, and the reason is printed.
func TestActivationStopsWhenSystemdCannotSayTheServiceStopped(t *testing.T) {
	b := newL2Box(t)
	sha1 := b.git(t, b.origin, "rev-parse", "HEAD")
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	r1 := b.link(t, "current")
	b.commit(t, "release 2")
	write(t, b.migrateLog, "", 0o644)
	write(t, filepath.Join(b.dir, "systemd-down"), "", 0o644)
	r := b.update(t)
	if r.code == 0 || !strings.Contains(r.stderr, "could not confirm that lens.service stopped") {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if log := readFile(t, b.migrateLog); log != "" {
		t.Fatalf("the access database step ran without a stopped service:\n%s", log)
	}
	b.assertOn(t, r1, sha1)
	if b.link(t, "previous") != "" {
		t.Fatalf("previous is %q, want none", b.link(t, "previous"))
	}
}

// A staged release's binary must both exit 0 from --version and name the
// commit it was built from: one that prints the right commit and then fails
// is refused before anything stops, by update and by a bootstrap re-run.
func TestAStagedBinaryWhoseVersionFailsIsRefused(t *testing.T) {
	for _, via := range []string{"update", "bootstrap"} {
		t.Run(via, func(t *testing.T) {
			b := newL2Box(t)
			sha1 := b.git(t, b.origin, "rev-parse", "HEAD")
			mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
			r1 := b.link(t, "current")
			sha2 := b.commit(t, "release 2")
			write(t, b.systemctlLog, "", 0o644)
			var r result
			if via == "update" {
				r = b.update(t, "LENS_TEST_VERSION_FAILS="+sha2)
			} else {
				r = b.bootstrap(t, b.origin, "LENS_TEST_VERSION_FAILS="+sha2)
			}
			if r.code == 0 || !strings.Contains(r.stderr, "--version failed (printed: lens test ("+sha2+"))") {
				t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
			}
			if log := readFile(t, b.systemctlLog); strings.Contains(log, "stop") {
				t.Fatalf("the service was stopped:\n%s", log)
			}
			b.assertOn(t, r1, sha1)
		})
	}
}

// On the release-folder path the staged release's own binary confirms that
// the home is root-trusted before the switch; when it disagrees with the
// check that let the update this far, the update stops with the service
// running and nothing switched.
func TestUpdateStopsWhenTheStagedReleaseDistrustsTheHome(t *testing.T) {
	b := newL2Box(t)
	sha1 := b.git(t, b.origin, "rev-parse", "HEAD")
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	r1 := b.link(t, "current")
	sha2 := b.commit(t, "release 2")
	write(t, b.systemctlLog, "", 0o644)
	write(t, b.migrateLog, "", 0o644)
	r := b.update(t, "LENS_TEST_DISTRUST="+sha2)
	if r.code == 0 || !strings.Contains(r.stderr, "the layout checks disagree about "+b.app) {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if log := readFile(t, b.systemctlLog); strings.Contains(log, "stop") {
		t.Fatalf("the service was stopped:\n%s", log)
	}
	if log := readFile(t, b.migrateLog); log != "" {
		t.Fatalf("the access database step ran:\n%s", log)
	}
	b.assertOn(t, r1, sha1)
}

// A switch back after a failed health check moves current only once
// systemd says the service stopped: when the stop on the way back fails
// and the service is still running, current stays on the new release, the
// old one is not reinstalled under it, and the reason is printed.
func TestASwitchBackWaitsForTheServiceToStop(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	r1 := b.link(t, "current")
	b.commit(t, "release 2")
	write(t, b.healthFails, "1", 0o600)
	// The update's own stop works; the one on the way back fails.
	write(t, filepath.Join(b.dir, "stop-fails-from"), "2", 0o644)
	r := b.update(t)
	if r.code == 0 || !strings.Contains(r.stderr, "could not confirm that lens.service stopped; not switching back") {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if strings.Contains(r.stdout+r.stderr, "previous Lens release restored") {
		t.Fatalf("switched back under a running service:\n%s\n%s", r.stdout, r.stderr)
	}
	r2 := b.link(t, "current")
	if r2 == r1 || b.link(t, "previous") != r1 {
		t.Fatalf("current %q previous %q, want the new release and %q", r2, b.link(t, "previous"), r1)
	}
	if got, want := readFile(t, filepath.Join(b.units, "lens.service")), readFile(t, filepath.Join(b.app, "releases", r2, "deploy/lens-layout2.service")); got != want {
		t.Error("the unit is not the new release's")
	}
}

// A release-folder install stopped at any command while it stages and
// switches a release (a dropped SSH session, a full disk, a crash) leaves a
// home the next run reads as the new layout, or one it stops on with the
// reason: never the old layout, which would hand the tree and .env to the
// service and install the old unit. Each run is killed before the next
// command lens_l2_stage and lens_l2_switch run (the steps every update,
// bootstrap and rollback share), until one runs to the end. Both a new
// release and the re-stage of a corrupt current release, which retires it
// just before the rename, are covered.
func TestAnInterruptedReleaseSwitchNeverReadsAsTheOldLayout(t *testing.T) {
	b := newL2Box(t)
	sha := b.git(t, b.origin, "rev-parse", "HEAD")
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	r1 := b.link(t, "current")
	// The binary that seals and verifies lives outside the home, which each
	// run restores from a copy of the installed one.
	verifier := filepath.Join(b.dir, "verifier-lens")
	write(t, verifier, readFile(t, filepath.Join(b.app, "releases", r1, "bin/lens")), 0o755)
	tmpl := filepath.Join(b.dir, "home-template")
	if out, err := exec.Command("cp", "-a", b.app, tmpl).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	counter, stopped := filepath.Join(b.dir, "commands"), filepath.Join(b.dir, "stopped")
	// Every command counts, in subshells too (the count is a file); the one
	// numbered STOP_AT kills the whole run before it executes.
	prelude := `for c in mktemp mkdir cp mv rm ln chmod; do
  eval "$c() { local n; n=\$((\$(<\"\$COUNTER\") + 1)); echo \$n > \"\$COUNTER\"; if [[ \$n == \$STOP_AT ]]; then : > \"\$STOPPED\"; kill -9 \$\$; fi; command $c \"\$@\"; }"
done
warn() { echo "! $*" >&2; }
`
	for _, tc := range []struct{ name, id string }{{"a new release", "v2026.12.21.1"}, {"a corrupt current release", r1}} {
		t.Run(tc.name, func(t *testing.T) {
			for stop := 1; ; stop++ {
				if stop > 80 {
					t.Fatal("the switch never ran to the end")
				}
				for _, p := range []string{b.app, stopped} {
					if err := os.RemoveAll(p); err != nil {
						t.Fatal(err)
					}
				}
				if out, err := exec.Command("cp", "-a", tmpl, b.app).CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
				if tc.id == r1 {
					write(t, filepath.Join(b.app, "releases", r1, "deploy/motd"), "changed\n", 0o644)
				}
				write(t, counter, "0", 0o644)
				r := runCmd(t, []string{bashPath(t), "-uc", `. "$1"; . "$2"; ` + prelude +
					`lens_l2_stage "$3" "$4" "$5" "$6" "$7" "$3" && lens_l2_switch "$4" "$5"`, "test",
					lib(t), filepath.Join(repo(t), "scripts/lib/layout2.sh"), verifier, b.app, tc.id, b.src, sha},
					extend("COUNTER="+counter, "STOPPED="+stopped, fmt.Sprintf("STOP_AT=%d", stop)))
				killed := exists(stopped)
				if !killed && r.code != 0 {
					t.Fatalf("stop %d: the switch failed on its own (%d): %s", stop, r.code, r.stderr)
				}
				got, d := layoutDecision(t, "scripts/update.sh", b.app)
				switch {
				case got == "1":
				case got == "" && d.code == 3 && strings.Contains(d.stderr, "DIE"):
				default:
					t.Fatalf("killed before command %d: the next run reads NEW_LAYOUT=%q (%d: %s)", stop, got, d.code, d.stderr)
				}
				var st syscall.Stat_t
				if err := syscall.Lstat(filepath.Join(b.app, ".env"), &st); err != nil || st.Uid != 0 {
					t.Fatalf("killed before command %d: .env is not root's (%v, uid %d)", stop, err, st.Uid)
				}
				if killed {
					continue
				}
				if cur := b.link(t, "current"); cur != tc.id || got != "1" {
					t.Fatalf("after the whole switch current is %q (NEW_LAYOUT %q), want %q", cur, got, tc.id)
				}
				if out, err := exec.Command(verifier, "internal", "release-verify", filepath.Join(b.app, "releases", tc.id)).CombinedOutput(); err != nil {
					t.Fatalf("releases/%s does not verify after the switch: %v %s", tc.id, err, out)
				}
				t.Logf("killed at each of %d commands, then ran to the end", stop-1)
				return
			}
		})
	}
}

// lens rollback onto a previous release that then fails its health check
// switches back to the release it left, as a failed update does: current
// and previous end as they were, not on the failing release with previous
// cleared.
func TestAFailedRollbackSwitchesBack(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	r1 := b.link(t, "current")
	sha2 := b.commit(t, "release 2")
	mustOK(t, "update 2", b.update(t))
	r2 := b.link(t, "current")
	write(t, b.healthFails, "1", 0o600)
	r := b.rollback(t)
	if r.code == 0 || !strings.Contains(r.stderr, "switching back to releases/"+r2) ||
		!strings.Contains(r.stdout, "previous Lens release restored (releases/"+r2+")") {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	b.assertOn(t, r2, sha2)
	if b.link(t, "previous") != r1 {
		t.Fatalf("previous is %q, want %q", b.link(t, "previous"), r1)
	}
	// Healthy, the same rollback goes through and clears previous.
	mustOK(t, "rollback", b.rollback(t))
	if b.link(t, "current") != r1 || b.link(t, "previous") != "" {
		t.Fatalf("current %q previous %q after the rollback", b.link(t, "current"), b.link(t, "previous"))
	}
}
