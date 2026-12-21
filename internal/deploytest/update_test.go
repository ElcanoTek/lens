// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeLens stands in for bin/lens: it reports the revision the Makefile
// stamped, records migrate-access-db and env set calls, and answers the
// root-trusted check as FAKE_TRUSTED says (a box under the test's temp dir is
// never root-trusted, so the default is the old layout).
const fakeLens = `#!/bin/sh
case "$1" in
  --version) echo "lens test (@COMMIT@)" ;;
  migrate-access-db) shift; echo "$*" >> "$MIGRATE_LOG" ;;
  internal) shift
    case "$1" in
      check-trusted) [ "${FAKE_TRUSTED:-0}" = 1 ] ;;
      migrate-access-db) shift; echo "internal $*" >> "$MIGRATE_LOG" ;;
      *) exit 2 ;;
    esac ;;
  env) shift
    case "$1" in
      dump0) ;;
      set) shift; echo "env set $* $AUTH_SIGNING_PUBKEY" >> "$MIGRATE_LOG" ;;
    esac ;;
esac
`

// fakeMakefile builds fakeLens the way the real Makefile builds bin/lens:
// from the COMMIT update.sh passes, failing on demand.
const fakeMakefile = "build:\n" +
	"\ttest -z \"$(FAIL_BUILD)\"\n" +
	"\tmkdir -p bin\n" +
	"\tsed 's/@COMMIT@/$(COMMIT)/' fake-lens.sh > bin/lens\n" +
	"\tchmod 755 bin/lens\n"

type updateBox struct {
	dir, src, app, unit, cli, stubs, sha string
	systemctlLog, migrateLog, caddyLog   string
}

// newUpdateBox lays out a box mid-migration: /opt/lens holds a Python
// release (code, .venv, the copied bash CLI, its unit) and /opt/lens-src is
// already fast-forwarded to a Go release — the state the OLD update.sh leaves
// when it re-execs the new one.
func newUpdateBox(t *testing.T) updateBox {
	t.Helper()
	b := newUpdateBoxIn(t, scratchDir(t))
	if os.Geteuid() == 0 {
		// As on a real box on the old layout, the live tree is the
		// service's (bootstrap chowns it in its first step), as it already
		// is when the tests run as that user. A root-owned home with files
		// but no bin/lens is a new-layout home whose release went missing,
		// and the scripts stop on it.
		u, err := user.Lookup(serviceUser(t))
		if err != nil {
			t.Fatal(err)
		}
		uid, err := strconv.Atoi(u.Uid)
		if err != nil {
			t.Fatal(err)
		}
		gid, err := strconv.Atoi(u.Gid)
		if err != nil {
			t.Fatal(err)
		}
		if err := filepath.Walk(b.app, func(path string, _ os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			return os.Lchown(path, uid, gid)
		}); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

// scratchDir is a fresh temp dir. As root it and its parent are made 0755,
// so the non-root service account root's cases run as (serviceUser) can
// enter it, as it can enter /opt/lens.
func scratchDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if os.Geteuid() == 0 {
		for _, d := range []string{dir, filepath.Dir(dir)} {
			if err := os.Chmod(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	return dir
}

// serviceUser is the service account update.sh is given: the test user, or
// under root a non-root system account, so a root run never makes root its
// own service account (on the new layout every service-side step refuses a
// uid-0 account). The scripts chown to "$APP_USER:$APP_USER", as bootstrap's
// useradd makes lens:lens, so the account needs a group of its own name:
// nobody on Fedora and RHEL, daemon on Ubuntu (whose nobody is in nogroup).
func serviceUser(t *testing.T) string {
	t.Helper()
	if os.Geteuid() == 0 {
		name, err := pickServiceUser(user.Lookup, user.LookupGroup)
		if err != nil {
			t.Fatal(err)
		}
		if name == "" {
			t.Skip("no non-root account with a group of its own name")
		}
		return name
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	return u.Username
}

// pickServiceUser returns the first of nobody, daemon and bin that is not
// root and has a group of its own name, or "" when none does. A candidate is
// passed over only when its account or group does not exist; any other
// lookup error is returned.
func pickServiceUser(lookup func(string) (*user.User, error), lookupGroup func(string) (*user.Group, error)) (string, error) {
	for _, name := range []string{"nobody", "daemon", "bin"} {
		u, err := lookup(name)
		var noUser user.UnknownUserError
		if errors.As(err, &noUser) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("looking up account %s: %w", name, err)
		}
		if u.Uid == "0" {
			continue
		}
		g, err := lookupGroup(name)
		var noGroup user.UnknownGroupError
		if errors.As(err, &noGroup) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("looking up group %s: %w", name, err)
		}
		if g.Gid == u.Gid {
			return name, nil
		}
	}
	return "", nil
}

func TestPickServiceUserSkipsOnlyAbsentAccounts(t *testing.T) {
	users := map[string]*user.User{"nobody": {Uid: "65534", Gid: "65534"}, "daemon": {Uid: "1", Gid: "1"}}
	groups := map[string]*user.Group{"nogroup": {Gid: "65534"}, "daemon": {Gid: "1"}}
	lookup := func(n string) (*user.User, error) {
		if u, ok := users[n]; ok {
			return u, nil
		}
		return nil, user.UnknownUserError(n)
	}
	lookupGroup := func(n string) (*user.Group, error) {
		if g, ok := groups[n]; ok {
			return g, nil
		}
		return nil, user.UnknownGroupError(n)
	}
	// Ubuntu: nobody is in nogroup, so daemon.
	if name, err := pickServiceUser(lookup, lookupGroup); err != nil || name != "daemon" {
		t.Fatalf("got %q, %v; want daemon", name, err)
	}
	// None suitable: "" without an error, which serviceUser turns into a skip.
	if name, err := pickServiceUser(func(n string) (*user.User, error) { return nil, user.UnknownUserError(n) }, lookupGroup); err != nil || name != "" {
		t.Fatalf("got %q, %v; want none", name, err)
	}
	// Any other failure is an error, never a skip.
	broken := errors.New("nss: connection refused")
	if _, err := pickServiceUser(func(string) (*user.User, error) { return nil, broken }, lookupGroup); !errors.Is(err, broken) {
		t.Fatalf("account lookup failure: err = %v", err)
	}
	if _, err := pickServiceUser(lookup, func(string) (*user.Group, error) { return nil, broken }); !errors.Is(err, broken) {
		t.Fatalf("group lookup failure: err = %v", err)
	}
}

func newUpdateBoxIn(t *testing.T, dir string) updateBox {
	t.Helper()
	requireTools(t, "git", "rsync", "make", "sed")
	b := updateBox{dir: dir, src: filepath.Join(dir, "lens-src"), app: filepath.Join(dir, "lens"),
		unit: filepath.Join(dir, "units"), cli: filepath.Join(dir, "cli"), stubs: filepath.Join(dir, "stubs"),
		systemctlLog: filepath.Join(dir, "systemctl.log"), migrateLog: filepath.Join(dir, "migrate.log"),
		caddyLog: filepath.Join(dir, "caddy.log")}

	// Source checkout: the real deploy scripts + unit, a fake build.
	for _, rel := range []string{
		"scripts/update.sh", "scripts/lib/deploy.sh", "scripts/lib/release.sh", "scripts/lib/layout2.sh", "scripts/lib/caddy-site.sh",
		"scripts/version.sh", "scripts/cosign.lock", "deploy/lens.service", "deploy/lens-layout2.service", "deploy/motd",
	} {
		write(t, filepath.Join(b.src, rel), read(t, rel), 0o755)
	}
	write(t, filepath.Join(b.src, "Makefile"), fakeMakefile, 0o644)
	write(t, filepath.Join(b.src, "fake-lens.sh"), fakeLens, 0o755)
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", b.src, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("add", "-A")
	git("commit", "-q", "-m", "go release")
	b.sha = git("rev-parse", "HEAD")

	// The live Python release and its instance state.
	tree(t, b.app, map[string]string{
		"web_service.py": "python", ".venv/bin/python": "python", "deploy/lens-cli": "bash cli",
		".env": "AUTH_SIGNING_PUBKEY=abc\n", "managed-files/outputs/_jobs.json": `{"jobs":[]}`,
		"data/access.db": "legacy", ".deployed-revision": "oldsha\n",
	})
	write(t, filepath.Join(b.unit, "lens.service"), "python unit", 0o644)
	write(t, b.cli, "bash cli", 0o755)

	// Caddy is running unless STUB_CADDY_INACTIVE, and restarts unless
	// STUB_CADDY_RESTART_FAIL. STUB_CADDY_DIES: a restart onto a Caddyfile
	// holding `admin off` reports success, then Caddy exits (it reports
	// ready before its config loads); a restart onto any other file runs.
	// b.caddyState holds the state a restart left. STUB_SYSTEMD_BUS_DOWN:
	// systemctl cannot reach systemd to ask about Caddy.
	// STUB_KILL_ON_CADDY_RESTART: the update is killed (SIGTERM, as from a
	// dropped SSH session) right after its first Caddy restart.
	stub(t, b.stubs, "systemctl", `echo "$*" >> "`+b.systemctlLog+`"
case "$*" in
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
esac`)
	// sha256sum fails without output when STUB_SHA256_FAIL is set.
	realSHA, err := exec.LookPath("sha256sum")
	if err != nil {
		t.Skip("needs sha256sum")
	}
	stub(t, b.stubs, "sha256sum", `[ -z "$STUB_SHA256_FAIL" ] || exit 1
exec "`+realSHA+`" "$@"`)
	// caddy validate passes unless STUB_CADDY_INVALID. Installed, but the
	// update only reaches it on a box with a Caddyfile (b.withCaddyfile).
	stub(t, b.stubs, "caddy", `echo "$*" >> "`+b.caddyLog+`"
if [ "$1" = validate ] && grep -q "admin off" "$3"; then echo "(validated: admin off)" >> "`+b.caddyLog+`"; fi
if [ -n "$STUB_CADDY_INVALID" ]; then
  echo '{"level":"info","ts":1,"msg":"using config from file"}'
  echo '{"level":"error","ts":1,"msg":"adapting config using caddyfile: Caddyfile:3: unrecognized global option: bogus"}'
  exit 1
fi`)
	stub(t, b.stubs, "curl", `printf '%s' "${STUB_HEALTH:-200}"`)
	// restorecon fails as SELinux would refuse a relabel when
	// STUB_RESTORECON_FAIL is set.
	stub(t, b.stubs, "restorecon", `[ -z "$STUB_RESTORECON_FAIL" ] || { echo "restorecon: Could not set context for $*: Operation not permitted" >&2; exit 1; }`)
	for _, name := range []string{"dnf", "go", "usermod", "loginctl"} {
		stub(t, b.stubs, name, "exit 0")
	}
	stub(t, b.stubs, "podman", "exit 1")
	stub(t, b.stubs, "runuser", `shift 3; exec "$@"`)
	return b
}

func (b updateBox) run(t *testing.T, kv ...string) result {
	t.Helper()
	return runCmd(t, []string{bashPath(t), filepath.Join(b.src, "scripts/update.sh")}, extend(b.env(t, kv...)...))
}

// env is the environment b.run gives update.sh, plus kv (a later value for a
// key wins).
func (b updateBox) env(t *testing.T, kv ...string) []string {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	return append([]string{
		"PATH=" + b.stubs + ":" + os.Getenv("PATH"),
		// What the Python-era update.sh passes when it re-execs this one,
		// inside the deploy lock it holds (its own, in /run/lock: this script
		// still takes its lock in LENS_DEPLOY_TMP). Existing source-build tests run with
		// LENS_FROM_SOURCE=1; signed-release tests override with LENS_FROM_SOURCE=0.
		"LENS_UPDATE_NO_PULL=1", "LENS_UPDATE_YES=1", "LENS_UPDATE_BASE_SHA=0123456789ab", "LENS_DEPLOY_LOCKED=1",
		"LENS_FROM_SOURCE=1",
		"SRC_DIR=" + b.src, "APP_DIR=" + b.app, "APP_USER=" + serviceUser(t), "LENS_BIN_OWNER=" + u.Username,
		"LENS_UNIT_DIR=" + b.unit, "LENS_CLI_TARGET=" + b.cli, "LENS_STATE_DIR=" + filepath.Join(b.dir, "state"),
		"LENS_MOTD_FILE=" + filepath.Join(b.dir, "motd"), "LENS_BUILD_CACHE=" + filepath.Join(b.dir, "cache"),
		"LENS_CADDYFILE=" + b.caddyfile(), "LENS_CADDY_SETTLE_SECONDS=0",
		"LENS_UPDATE_SKIP_DEEP=1", "LENS_UPDATE_TEST_NONROOT=1", "LENS_HEALTH_ATTEMPTS=1",
		"MIGRATE_LOG=" + b.migrateLog, "TERM=dumb",
		// Root's deploy temp dir, and git's file protocol for the local origin.
		"LENS_DEPLOY_TMP=" + filepath.Join(b.dir, "deploy-tmp"), "LENS_GIT_TEST_FILE_PROTOCOL=1",
		// Root's temp files go to LENS_DEPLOY_TMP: one in the shared temp
		// dir would fail here.
		"TMPDIR=" + filepath.Join(b.dir, "no-shared-tmp"),
	}, kv...)
}

func (b updateBox) assertPythonRelease(t *testing.T) {
	t.Helper()
	if readFile(t, filepath.Join(b.app, "web_service.py")) != "python" || readFile(t, filepath.Join(b.app, ".venv/bin/python")) != "python" {
		t.Fatal("Python release not in place")
	}
	if exists(filepath.Join(b.app, "bin")) || exists(filepath.Join(b.app, "Makefile")) {
		t.Fatal("Go release files in the live tree")
	}
	if readFile(t, filepath.Join(b.unit, "lens.service")) != "python unit" {
		t.Fatal("unit is not the Python one")
	}
	if fi, err := os.Lstat(b.cli); err != nil || fi.Mode()&os.ModeSymlink != 0 || readFile(t, b.cli) != "bash cli" {
		t.Fatal("CLI is not the bash script")
	}
	if strings.TrimSpace(readFile(t, filepath.Join(b.app, ".deployed-revision"))) != "oldsha" {
		t.Fatal(".deployed-revision moved")
	}
	b.assertState(t)
}

func (b updateBox) assertState(t *testing.T) {
	t.Helper()
	if readFile(t, filepath.Join(b.app, "managed-files/outputs/_jobs.json")) != `{"jobs":[]}` ||
		readFile(t, filepath.Join(b.app, "data/access.db")) != "legacy" ||
		!strings.Contains(readFile(t, filepath.Join(b.app, ".env")), "AUTH_SIGNING_PUBKEY=abc") {
		t.Fatal("instance state was touched")
	}
}

func TestUpdateMigratesAPythonReleaseToGo(t *testing.T) {
	b := newUpdateBox(t)
	r := b.run(t)
	if r.code != 0 {
		t.Fatalf("update failed (%d):\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout, "Updated 0123456789ab → "+b.sha[:12]) {
		t.Fatalf("summary lost the base sha:\n%s", r.stdout)
	}
	if got := readFile(t, filepath.Join(b.app, "bin/lens")); !strings.Contains(got, b.sha) {
		t.Fatal("bin/lens not stamped with the deployed revision")
	}
	if exists(filepath.Join(b.app, ".venv")) || exists(filepath.Join(b.app, "web_service.py")) {
		t.Fatal("Python release not retired after a healthy start")
	}
	if strings.TrimSpace(readFile(t, filepath.Join(b.app, ".deployed-revision"))) != b.sha {
		t.Fatal(".deployed-revision not written")
	}
	assertCLICopy(t, b.cli, filepath.Join(b.app, "bin/lens"))
	if readFile(t, filepath.Join(b.unit, "lens.service")) != read(t, "deploy/lens.service") {
		t.Fatal("unit not installed")
	}
	migrate := readFile(t, b.migrateLog)
	if !strings.Contains(migrate, "--legacy "+b.app+"/data/access.db --target "+filepath.Join(b.dir, "state/access.db")) {
		t.Fatalf("migrate-access-db args: %s", migrate)
	}
	calls := readFile(t, b.systemctlLog)
	if strings.Index(calls, "stop lens.service") > strings.Index(calls, "start lens.service") {
		t.Fatalf("systemctl order: %s", calls)
	}
	// The snapshot keeps the Python release (venv included) for a manual
	// rollback until it is pruned.
	snaps, _ := filepath.Glob(b.app + ".rollback.*")
	if len(snaps) != 1 || readFile(t, filepath.Join(snaps[0], ".venv/bin/python")) != "python" ||
		readFile(t, filepath.Join(snaps[0], "lens-cli.previous")) != "bash cli" {
		t.Fatalf("snapshot %v incomplete", snaps)
	}
	if left, _ := filepath.Glob(b.app + ".staging.*"); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
	b.assertState(t)
}

func TestUpdateFailedHealthCheckRestoresThePythonRelease(t *testing.T) {
	b := newUpdateBox(t)
	r := b.run(t, "STUB_HEALTH=503")
	if r.code == 0 {
		t.Fatal("an unhealthy release must fail the update")
	}
	if !strings.Contains(r.stderr, "restoring") {
		t.Fatalf("no rollback message:\n%s", r.stderr)
	}
	b.assertPythonRelease(t)
}

func TestUpdateBuildFailureLeavesTheLiveInstallUntouched(t *testing.T) {
	b := newUpdateBox(t)
	r := b.run(t, "FAIL_BUILD=1")
	if r.code == 0 || !strings.Contains(r.stderr, "live install untouched") {
		t.Fatalf("code=%d stderr=%s", r.code, r.stderr)
	}
	if exists(b.systemctlLog) && strings.Contains(readFile(t, b.systemctlLog), "stop") {
		t.Fatal("a failed build stopped the service")
	}
	if snaps, _ := filepath.Glob(b.app + ".rollback.*"); len(snaps) != 0 {
		t.Fatal("a failed build took a snapshot")
	}
	b.assertPythonRelease(t)
}

// A second update, Go to Go, whose health check fails, comes back on the
// previous Go release with the CLI still a symlink.
func TestUpdateFailedGoToGoRestoresThePreviousGoRelease(t *testing.T) {
	b := newUpdateBox(t)
	if r := b.run(t); r.code != 0 {
		t.Fatalf("first update: %s", r.stderr)
	}
	first := readFile(t, filepath.Join(b.app, "bin/lens"))
	write(t, filepath.Join(b.src, "fake-lens.sh"), fakeLens+"# v2\n", 0o755)
	cmd := exec.Command("git", "-C", b.src, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qam", "v2")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if r := b.run(t, "STUB_HEALTH=503"); r.code == 0 {
		t.Fatal("unhealthy second update succeeded")
	}
	if readFile(t, filepath.Join(b.app, "bin/lens")) != first {
		t.Fatal("previous Go binary not restored")
	}
	assertCLICopy(t, b.cli, filepath.Join(b.app, "bin/lens"))
	if exists(filepath.Join(b.app, ".venv")) {
		t.Fatal("a venv reappeared")
	}
	b.assertState(t)
}

// The real first migration: a box on the Python release runs ITS update.sh
// (testdata/python-release is that release's update.sh + lib/deploy.sh,
// verbatim), which fetches the Go release, notices update.sh changed and
// re-execs the new script with LENS_UPDATE_NO_PULL=1 LENS_UPDATE_YES=1
// LENS_UPDATE_BASE_SHA=<old HEAD>. The old script refuses to run as anyone
// but root and has no override, so this needs root (CI runs it under sudo).
func TestPythonEraUpdateReexecsIntoTheGoUpdate(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the Python-era update.sh only runs as root")
	}
	b := newUpdateBox(t)
	gitIn := func(dir string, args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// Rebuild the checkout's history: the Python release, then the Go one.
	work := filepath.Join(b.dir, "work")
	if err := os.Rename(b.src, work); err != nil {
		t.Fatal(err)
	}
	goRev := gitIn(work, "rev-parse", "HEAD")
	gitIn(work, "checkout", "-q", "--orphan", "python")
	gitIn(work, "rm", "-rq", "--cached", ".")
	pyTree := filepath.Join(b.dir, "pytree")
	write(t, filepath.Join(pyTree, "scripts/update.sh"), readFile(t, filepath.Join(repo(t), "internal/deploytest/testdata/python-release/update.sh")), 0o755)
	write(t, filepath.Join(pyTree, "scripts/lib/deploy.sh"), readFile(t, filepath.Join(repo(t), "internal/deploytest/testdata/python-release/deploy.sh")), 0o644)
	write(t, filepath.Join(pyTree, "web_service.py"), "python", 0o644)
	cmd := exec.Command("git", "--git-dir="+filepath.Join(work, ".git"), "--work-tree="+pyTree,
		"-c", "user.name=t", "-c", "user.email=t@example.com", "add", "-A")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	gitIn(work, "commit", "-q", "-m", "python release")
	pyRev := gitIn(work, "rev-parse", "HEAD")
	// main = python release + the Go release's tree on top.
	gitIn(work, "checkout", "-q", "-B", "main")
	gitIn(work, "read-tree", "-u", "--reset", goRev)
	gitIn(work, "commit", "-q", "-m", "go release")
	goHead := gitIn(work, "rev-parse", "HEAD")

	origin := filepath.Join(b.dir, "origin.git")
	if out, err := exec.Command("git", "clone", "-q", "--bare", work, origin).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if out, err := exec.Command("git", "clone", "-q", "--branch", "main", origin, b.src).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	gitIn(b.src, "reset", "-q", "--hard", pyRev) // the box is on the Python release
	write(t, filepath.Join(b.app, ".deployed-revision"), pyRev+"\n", 0o644)

	r := b.run(t, "LENS_UPDATE_NO_PULL=0", "LENS_UPDATE_BASE_SHA=")
	if r.code != 0 {
		t.Fatalf("migration failed (%d):\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if !strings.Contains(r.stderr, "update.sh changed in this update — re-executing the new version") {
		t.Fatalf("old script did not re-exec:\n%s", r.stderr)
	}
	if !strings.Contains(r.stdout, "Updated "+pyRev[:12]+" → "+goHead[:12]) {
		t.Fatalf("summary:\n%s", r.stdout)
	}
	if strings.TrimSpace(readFile(t, filepath.Join(b.app, ".deployed-revision"))) != goHead ||
		!strings.Contains(readFile(t, filepath.Join(b.app, "bin/lens")), goHead) || exists(filepath.Join(b.app, ".venv")) {
		t.Fatal("Go release not deployed")
	}
	b.assertState(t)
}

// firecrawlPodman fakes the lens user's podman storage on a box from before
// Firecrawl's removal, next to things that are not Firecrawl's: a labelled
// container with a foreign name, a lookalike volume, an unrelated named and
// anonymous volume, the Chrome image and podman's own network. FAIL_RMI makes
// one image removal fail, as for an image another container still uses.
const firecrawlPodman = `echo "$*" >> "$PODMAN_LOG"
case "$*" in
  "ps -a --filter label=io.podman.compose.project=elcano-firecrawl --format {{.ID}} {{.Names}}")
    printf 'c0ffee elcano-firecrawl_api_1\nbad1 imposter\n' ;;
  "ps -a --filter label=com.docker.compose.project=elcano-firecrawl --format {{.ID}} {{.Names}}")
    echo 'c0ffee elcano-firecrawl_api_1' ;;
  "images --format {{.Repository}}:{{.Tag}}")
    printf 'ghcr.io/firecrawl/firecrawl:latest\ndocker.io/library/redis:alpine\nselenium/standalone-chrome:latest\n' ;;
  "volume ls -q") [ -z "$FAIL_LIST" ] || exit 125
    printf 'elcano-firecrawl_nuq-postgres-data\nelcano-firecrawl_extra\nlens-jobs-archive\n3f9a1b2c4d5e\n' ;;
  "network ls --format {{.Name}}") printf 'elcano-firecrawl_backend\npodman\n' ;;
  "rmi docker.io/library/redis:alpine") [ -z "$FAIL_RMI" ] || exit 1 ;;
esac
exit 0`

// Only what the retired compose project made is removed, and nothing is
// forced past another container's use of it.
func TestUpdateRemovesOnlyFirecrawlsOwnContainersAndVolumes(t *testing.T) {
	b := newUpdateBox(t)
	podmanLog := filepath.Join(b.dir, "podman.log")
	stub(t, b.stubs, "podman", firecrawlPodman)
	r := b.run(t, "PODMAN_LOG="+podmanLog)
	if r.code != 0 {
		t.Fatalf("update failed (%d):\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	calls := readFile(t, podmanLog)
	for _, want := range []string{"rm -f -v c0ffee", "volume rm elcano-firecrawl_nuq-postgres-data",
		"network rm elcano-firecrawl_backend", "rmi ghcr.io/firecrawl/firecrawl:latest", "rmi docker.io/library/redis:alpine",
		"image prune -f"} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing podman %q in:\n%s", want, calls)
		}
	}
	if strings.Count(calls, "rm -f -v c0ffee") != 1 {
		t.Errorf("container removed more than once:\n%s", calls)
	}
	// Only arguments are logged, so any of these here means it was acted on.
	for _, never := range []string{"bad1", "volume prune", "elcano-firecrawl_extra", "lens-jobs-archive", "3f9a1b2c4d5e",
		"selenium", "rmi -f", "network rm podman"} {
		if strings.Contains(calls, never) {
			t.Errorf("podman touched %q:\n%s", never, calls)
		}
	}
	if !strings.Contains(r.stdout, "removed the retired Firecrawl stack") {
		t.Fatalf("no removal reported:\n%s", r.stdout)
	}
}

func TestUpdateReportsAFirecrawlCleanupThatCouldNotFinish(t *testing.T) {
	b := newUpdateBox(t)
	stub(t, b.stubs, "podman", firecrawlPodman)
	r := b.run(t, "PODMAN_LOG="+filepath.Join(b.dir, "podman.log"), "FAIL_RMI=1")
	if r.code != 0 {
		t.Fatalf("update failed (%d):\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	out := r.stdout + r.stderr
	if !strings.Contains(out, "could not remove every Firecrawl container, volume, network or image") ||
		strings.Contains(out, "removed the retired Firecrawl stack") {
		t.Fatalf("a partial cleanup was reported as complete:\n%s", out)
	}
}

func TestUpdateNeverCallsACleanupItCouldNotCheckComplete(t *testing.T) {
	b := newUpdateBox(t)
	stub(t, b.stubs, "podman", firecrawlPodman)
	r := b.run(t, "PODMAN_LOG="+filepath.Join(b.dir, "podman.log"), "FAIL_LIST=1")
	out := r.stdout + r.stderr
	if r.code != 0 || !strings.Contains(out, "could not remove every Firecrawl") || strings.Contains(out, "removed the retired Firecrawl stack") {
		t.Fatalf("a failed listing was read as nothing left (%d):\n%s", r.code, out)
	}
}

func TestUpdateScriptNeverPrunesVolumes(t *testing.T) {
	if strings.Contains(read(t, "scripts/update.sh"), "volume prune") {
		t.Fatal("update.sh prunes every unused volume; remove only Firecrawl's own")
	}
}

// sites is the rest of a bootstrapped Caddyfile: Fedora's stock site and the
// import of Lens's site file.
const sites = "http:// {\n\troot * /usr/share/caddy\n\tfile_server\n}\n\nimport Caddyfile.d/*.caddyfile\n"

// preAdminCaddyfile is what bootstrap wrote before lens#111: a global block
// with the ACME email and HTTP/3 off, but Caddy's admin API still on.
const preAdminCaddyfile = "{\n\temail ops@example.org\n\tservers {\n\t\tprotocols h1 h2\n\t}\n}\n\n" + sites

// adminOffCaddyfile is preAdminCaddyfile after the update's one edit.
const adminOffCaddyfile = "{\n\temail ops@example.org\n\tservers {\n\t\tprotocols h1 h2\n\t}\n\tadmin off\n}\n\n" + sites

// caddyfile is where the update looks for /etc/caddy/Caddyfile.
func (b updateBox) caddyfile() string { return filepath.Join(b.dir, "caddy", "Caddyfile") }

// caddyState is where the systemctl stub keeps the state Caddy's last
// restart left it in (outside the Caddyfile's directory).
func (b updateBox) caddyState() string { return filepath.Join(b.dir, "caddy-state") }

// withCaddyfile gives the box a Caddyfile (root:caddy 0640 on a real box).
func (b updateBox) withCaddyfile(t *testing.T, body string) {
	t.Helper()
	write(t, b.caddyfile(), body, 0o640)
}

// assertCaddyfile checks the Caddyfile reads want, kept its 0640 mode, and
// left no copy of itself behind.
func (b updateBox) assertCaddyfile(t *testing.T, want string) {
	t.Helper()
	if got := readFile(t, b.caddyfile()); got != want {
		t.Fatalf("Caddyfile:\n%s\nwant:\n%s", got, want)
	}
	if fi, err := os.Stat(b.caddyfile()); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("Caddyfile mode changed: %v %v", fi.Mode(), err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(b.caddyfile()), ".Caddyfile*")); len(left) != 0 {
		t.Fatalf("temporary Caddyfile copies left behind: %v", left)
	}
}

// logOf returns what a stub logged, or "" when it was never called.
func logOf(t *testing.T, path string) string {
	t.Helper()
	if !exists(path) {
		return ""
	}
	return readFile(t, path)
}

// A box bootstrapped before lens#111 has no `admin off`; its first update
// adds it (with bootstrap's HTTP/3 setting) once, validates the file and
// restarts Caddy before Lens is stopped. A second update finds nothing to
// change and neither validates nor restarts.
func TestUpdateTurnsCaddysAdminAPIOffOnce(t *testing.T) {
	b := newUpdateBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	r := b.run(t)
	if r.code != 0 {
		t.Fatalf("update failed (%d):\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	want := adminOffCaddyfile
	b.assertCaddyfile(t, want)
	if c := strings.Count(readFile(t, b.caddyfile()), "admin off"); c != 1 {
		t.Fatalf("admin off written %d times", c)
	}
	// Caddy validated the edited copy beside the Caddyfile, before it was
	// renamed in.
	got := logOf(t, b.caddyLog)
	if !strings.HasPrefix(got, "validate --config "+filepath.Join(filepath.Dir(b.caddyfile()), ".Caddyfile.lens-update.")) ||
		!strings.HasSuffix(got, " --adapter caddyfile\n(validated: admin off)\n") || strings.Count(got, "validate") != 2 {
		t.Fatalf("caddy calls: %q", got)
	}
	calls := logOf(t, b.systemctlLog)
	restart := strings.Index(calls, "restart caddy.service")
	if restart < 0 || strings.Count(calls, "restart caddy.service") != 1 || restart > strings.Index(calls, "stop lens.service") {
		t.Fatalf("Caddy must be restarted once, before Lens is stopped:\n%s", calls)
	}

	for _, log := range []string{b.caddyLog, b.systemctlLog} {
		if err := os.Remove(log); err != nil {
			t.Fatal(err)
		}
	}
	if r := b.run(t); r.code != 0 {
		t.Fatalf("second update failed (%d):\n%s", r.code, r.stderr)
	}
	b.assertCaddyfile(t, want)
	if got := logOf(t, b.caddyLog); got != "" {
		t.Fatalf("an unchanged Caddyfile was validated again: %q", got)
	}
	if calls := logOf(t, b.systemctlLog); strings.Contains(calls, "caddy") {
		t.Fatalf("an unchanged Caddyfile restarted Caddy:\n%s", calls)
	}
}

// An admin option the operator wrote is theirs: the update never adds
// `admin off` beside it.
func TestUpdateKeepsAnAdminOptionAlreadyInTheCaddyfile(t *testing.T) {
	const handAdmin = "{\n\tadmin localhost:2020\n"
	for _, tc := range []struct {
		name, before, after string
		restarted           bool
	}{
		{"everything already set", handAdmin + "\tservers {\n\t\tprotocols h1 h2\n\t}\n}\n\n" + sites,
			handAdmin + "\tservers {\n\t\tprotocols h1 h2\n\t}\n}\n\n" + sites, false},
		{"HTTP/3 still on", handAdmin + "}\n\n" + sites,
			handAdmin + "\tservers {\n\t\tprotocols h1 h2\n\t}\n}\n\n" + sites, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newUpdateBox(t)
			b.withCaddyfile(t, tc.before)
			if r := b.run(t); r.code != 0 {
				t.Fatalf("update failed (%d):\n%s", r.code, r.stderr)
			}
			b.assertCaddyfile(t, tc.after)
			if got := strings.Contains(logOf(t, b.systemctlLog), "restart caddy.service"); got != tc.restarted {
				t.Fatalf("Caddy restarted = %v, want %v", got, tc.restarted)
			}
		})
	}
}

// A Caddyfile that does not validate once the options are added is put back
// byte for byte, Caddy keeps running on it, and the update stops before
// anything of Lens is touched.
func TestUpdateRestoresACaddyfileThatDoesNotValidate(t *testing.T) {
	b := newUpdateBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	r := b.run(t, "STUB_CADDY_INVALID=1")
	if r.code == 0 {
		t.Fatal("an invalid Caddyfile must stop the update")
	}
	for _, want := range []string{"does not validate", "it is unchanged", "live install untouched",
		"    adapting config using caddyfile: Caddyfile:3: unrecognized global option: bogus\n", "LENS_UPDATE_SKIP_CADDY=1"} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, r.stderr)
		}
	}
	b.assertCaddyfile(t, preAdminCaddyfile)
	if calls := logOf(t, b.systemctlLog); strings.Contains(calls, "restart caddy") || strings.Contains(calls, "stop") {
		t.Fatalf("a failed Caddy step restarted or stopped something:\n%s", calls)
	}
	b.assertPythonRelease(t)
}

// A Caddy that will not restart on the new file, or that reports a start
// and then exits, gets the previous file back (and a restart on it), and
// the update stops with Lens untouched.
func TestUpdateRestoresTheCaddyfileWhenCaddyWillNotRestart(t *testing.T) {
	for _, failure := range []string{"STUB_CADDY_RESTART_FAIL=1", "STUB_CADDY_DIES=1"} {
		t.Run(failure, func(t *testing.T) {
			b := newUpdateBox(t)
			b.withCaddyfile(t, preAdminCaddyfile)
			r := b.run(t, failure)
			if r.code == 0 || !strings.Contains(r.stderr, "Caddy did not restart") || !strings.Contains(r.stderr, "live install untouched") {
				t.Fatalf("code=%d stderr=%s", r.code, r.stderr)
			}
			b.assertCaddyfile(t, preAdminCaddyfile)
			calls := logOf(t, b.systemctlLog)
			if strings.Count(calls, "restart caddy.service") != 2 || strings.Contains(calls, "stop lens.service") {
				t.Fatalf("want a restart on the new file and one on the restored file, and Lens left running:\n%s", calls)
			}
			b.assertPythonRelease(t)
		})
	}
}

// A stopped Caddy gets the file but is not started by an update.
func TestUpdateLeavesAStoppedCaddyStopped(t *testing.T) {
	b := newUpdateBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	if r := b.run(t, "STUB_CADDY_INACTIVE=1"); r.code != 0 {
		t.Fatalf("update failed (%d):\n%s", r.code, r.stderr)
	}
	b.assertCaddyfile(t, adminOffCaddyfile)
	if calls := logOf(t, b.systemctlLog); strings.Contains(calls, "restart caddy") {
		t.Fatalf("a stopped Caddy was started:\n%s", calls)
	}
}

// A box without Caddy (no hostname at bootstrap, or nginx in front) and an
// operator who skips the step: Caddy is never called.
func TestUpdateWithoutACaddyfileOrSkippedLeavesCaddyAlone(t *testing.T) {
	for _, tc := range []struct {
		name      string
		caddyfile bool
		env       []string
	}{
		{"no Caddyfile", false, nil},
		{"LENS_UPDATE_SKIP_CADDY=1", true, []string{"LENS_UPDATE_SKIP_CADDY=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newUpdateBox(t)
			if tc.caddyfile {
				b.withCaddyfile(t, preAdminCaddyfile)
			}
			if r := b.run(t, tc.env...); r.code != 0 {
				t.Fatalf("update failed (%d):\n%s", r.code, r.stderr)
			}
			if tc.caddyfile {
				b.assertCaddyfile(t, preAdminCaddyfile)
			}
			if got := logOf(t, b.caddyLog); got != "" {
				t.Fatalf("caddy called: %q", got)
			}
			if strings.Contains(logOf(t, b.systemctlLog), "caddy") {
				t.Fatal("Caddy restarted")
			}
		})
	}
}

// An update killed while Caddy restarts (Ctrl-C, SIGTERM, a dropped SSH
// session) puts the previous Caddyfile back, so the retry sees the change
// again, validates it and restarts Caddy instead of finding identical bytes
// and leaving an unvalidated file for Caddy's next start.
func TestUpdateInterruptedInTheCaddyStepPutsTheCaddyfileBack(t *testing.T) {
	b := newUpdateBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	if r := b.run(t, "STUB_KILL_ON_CADDY_RESTART=1"); r.code == 0 {
		t.Fatal("a killed update reported success")
	}
	b.assertCaddyfile(t, preAdminCaddyfile)
	b.assertPythonRelease(t)

	for _, log := range []string{b.caddyLog, b.systemctlLog} {
		if err := os.Remove(log); err != nil {
			t.Fatal(err)
		}
	}
	if r := b.run(t); r.code != 0 {
		t.Fatalf("retry failed (%d):\n%s", r.code, r.stderr)
	}
	b.assertCaddyfile(t, adminOffCaddyfile)
	if !strings.Contains(logOf(t, b.caddyLog), "validate") || !strings.Contains(logOf(t, b.systemctlLog), "restart caddy.service") {
		t.Fatalf("the retry did not validate and restart:\n%s\n%s", logOf(t, b.caddyLog), logOf(t, b.systemctlLog))
	}
}

// When systemctl cannot say whether Caddy runs (systemd's bus drops during
// a dnf upgrade), that is not "Caddy is stopped": the update stops with the
// Caddyfile unchanged, rather than editing it, skipping the restart and
// leaving every later update to find nothing to do.
func TestUpdateStopsWhenItCannotAskWhetherCaddyRuns(t *testing.T) {
	b := newUpdateBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	r := b.run(t, "STUB_SYSTEMD_BUS_DOWN=1")
	if r.code == 0 || !strings.Contains(r.stderr, "could not tell whether Caddy is running") || !strings.Contains(r.stderr, "live install untouched") {
		t.Fatalf("code=%d stderr=%s", r.code, r.stderr)
	}
	b.assertCaddyfile(t, preAdminCaddyfile)
	if strings.Contains(logOf(t, b.systemctlLog), "restart caddy") {
		t.Fatal("Caddy restarted")
	}
	b.assertPythonRelease(t)
}

// A checksum that cannot be taken is not "the file did not change": the
// update stops with the Caddyfile unchanged instead of skipping validation.
func TestUpdateStopsWhenItCannotChecksumTheCaddyfile(t *testing.T) {
	b := newUpdateBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	r := b.run(t, "STUB_SHA256_FAIL=1")
	if r.code == 0 || !strings.Contains(r.stderr, "could not compare") {
		t.Fatalf("code=%d stderr=%s", r.code, r.stderr)
	}
	b.assertCaddyfile(t, preAdminCaddyfile)
	b.assertPythonRelease(t)
}

// A Caddyfile whose SELinux label cannot be restored after the swap is not
// left in place for Caddy (running or stopped) to fail to read: the previous
// file goes back, the update stops, and a label that cannot be restored on
// the previous file either is reported with the command that fixes it.
func TestUpdateStopsWhenTheCaddyfilesLabelCannotBeRestored(t *testing.T) {
	for _, tc := range []struct{ name, env string }{
		{"Caddy running", ""},
		{"Caddy stopped", "STUB_CADDY_INACTIVE=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newUpdateBox(t)
			b.withCaddyfile(t, preAdminCaddyfile)
			r := b.run(t, "STUB_RESTORECON_FAIL=1", tc.env)
			if r.code == 0 {
				t.Fatal("an unlabelled Caddyfile must stop the update")
			}
			for _, want := range []string{"SELinux label", "live install untouched", "restorecon -v " + b.caddyfile()} {
				if !strings.Contains(r.stderr, want) {
					t.Errorf("stderr lacks %q:\n%s", want, r.stderr)
				}
			}
			b.assertCaddyfile(t, preAdminCaddyfile)
			if strings.Contains(logOf(t, b.systemctlLog), "restart caddy") {
				t.Fatal("Caddy restarted on an unlabelled file")
			}
			b.assertPythonRelease(t)
		})
	}
}

// Caddy fails to come up on the new file and the update is killed before
// its failure path runs: the exit handler puts the previous Caddyfile back
// and, because Caddy was running before the update, restarts it on that
// file, so the box is not left without a web server.
func TestUpdateInterruptedAfterAFailedCaddyRestartBringsCaddyBack(t *testing.T) {
	b := newUpdateBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	r := b.run(t, "STUB_CADDY_DIES=1", "STUB_KILL_ON_CADDY_RESTART=1")
	if r.code == 0 {
		t.Fatal("a killed update reported success")
	}
	b.assertCaddyfile(t, preAdminCaddyfile)
	if got := strings.TrimSpace(readFile(t, b.caddyState())); got != "active" {
		t.Fatalf("Caddy ended %s, want active on the previous file:\n%s", got, r.stderr)
	}
	if calls := logOf(t, b.systemctlLog); strings.Count(calls, "restart caddy.service") != 2 {
		t.Fatalf("want a restart on the new file and one on the restored file:\n%s", calls)
	}
	b.assertPythonRelease(t)
}
