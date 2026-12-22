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
	giveOldHomeToService(t, b.app)
	return b
}

// giveOldHomeToService makes app an old-layout home when the tests run as
// root: as on a real box, the live tree is the service's (bootstrap chowns
// it in its first step), as it already is when the tests run as that user.
// A root-owned home with files but no bin/lens is a new-layout home whose
// release went missing, and the scripts stop on it.
func giveOldHomeToService(t *testing.T, app string) {
	t.Helper()
	if os.Geteuid() != 0 {
		return
	}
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
	if err := filepath.Walk(app, func(path string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(path, uid, gid)
	}); err != nil {
		t.Fatal(err)
	}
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
	// sha256sum fails without output when STUB_SHA256_FAIL is set; the tests
	// that set it ask for a real one themselves (requireTools).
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

// assertRefused checks an update stopped on an old-layout box (a home the
// service owns) before any step: it printed the out-of-band migration, ran
// no systemctl, git fetch, build, chown or database step, and left the home,
// unit and CLI as they were.
func (b updateBox) assertRefused(t *testing.T, r result) {
	t.Helper()
	if r.code == 0 {
		t.Fatalf("update ran on the old layout:\n%s\n%s", r.stdout, r.stderr)
	}
	for _, want := range []string{"This box is on the old layout", "migrate-layout --tag <that tag>",
		"is on the old layout; nothing changed"} {
		if !strings.Contains(r.stderr, want) {
			t.Fatalf("stderr lacks %q:\n%s", want, r.stderr)
		}
	}
	for _, log := range []string{b.systemctlLog, b.migrateLog, b.caddyLog} {
		if exists(log) {
			t.Fatalf("%s was called:\n%s", filepath.Base(log), readFile(t, log))
		}
	}
	for _, pattern := range []string{b.app + ".rollback.*", b.app + ".staging.*", b.app + ".deploybin.*"} {
		if left, _ := filepath.Glob(pattern); len(left) != 0 {
			t.Fatalf("update made %v", left)
		}
	}
}

// Releases from this one on install only on the new layout: on a box whose
// home the service owns, update.sh stops before every step, the up-to-date
// check included, and prints the out-of-band migration. A Python-era home,
// a Go one, one that is already up to date, and the home spelled with a
// trailing slash all stop the same way.
func TestUpdateRefusesAnOldLayoutBeforeAnythingElse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, b updateBox) []string
	}{
		{"Python release", func(*testing.T, updateBox) []string { return nil }},
		{"Go release", func(t *testing.T, b updateBox) []string {
			write(t, filepath.Join(b.app, "bin/lens"), "#!/bin/sh\necho planted >> "+filepath.Join(b.dir, "ran")+"\n", 0o755)
			return nil
		}},
		{"already up to date", func(t *testing.T, b updateBox) []string {
			write(t, filepath.Join(b.app, ".deployed-revision"), b.sha+"\n", 0o644)
			return []string{"LENS_UPDATE_BASE_SHA="}
		}},
		{"trailing slash", func(_ *testing.T, b updateBox) []string {
			return []string{"APP_DIR=" + b.app + "/", "SRC_DIR=" + b.src + "/."}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newUpdateBox(t)
			kv := tc.setup(t, b)
			r := b.run(t, kv...)
			b.assertRefused(t, r)
			if strings.Contains(r.stdout, "▸") {
				t.Fatalf("update started a step:\n%s", r.stdout)
			}
			if exists(filepath.Join(b.dir, "ran")) {
				t.Fatal("a binary in the old home ran")
			}
			if readFile(t, filepath.Join(b.app, "web_service.py")) != "python" || readFile(t, filepath.Join(b.unit, "lens.service")) != "python unit" ||
				readFile(t, b.cli) != "bash cli" {
				t.Fatal("the old install changed")
			}
			b.assertState(t)
		})
	}
}

// A box still on the Python release runs ITS update.sh (testdata/
// python-release is that release's update.sh + lib/deploy.sh, verbatim),
// which fetches the latest release, notices update.sh changed and re-execs
// the new script with LENS_UPDATE_NO_PULL=1 LENS_UPDATE_YES=1
// LENS_UPDATE_BASE_SHA=<old HEAD>. The new script finds the old layout and
// stops before any step, printing the out-of-band migration: the Python
// release keeps running untouched. The old script refuses to run as anyone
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
	if !strings.Contains(r.stderr, "update.sh changed in this update — re-executing the new version") {
		t.Fatalf("old script did not re-exec:\n%s", r.stderr)
	}
	b.assertRefused(t, r)
	if got := strings.TrimSpace(readFile(t, filepath.Join(b.app, ".deployed-revision"))); got != pyRev {
		t.Fatalf(".deployed-revision moved to %s", got)
	}
	if readFile(t, filepath.Join(b.app, "web_service.py")) != "python" || !exists(filepath.Join(b.app, ".venv/bin/python")) ||
		exists(filepath.Join(b.app, "bin")) {
		t.Fatal("the Python release changed")
	}
	if got := gitIn(b.src, "rev-parse", "HEAD"); got != goHead {
		t.Fatalf("the clone is at %s, want the fetched %s", got, goHead)
	}
	b.assertState(t)
}

func TestUpdateScriptNeverPrunesVolumes(t *testing.T) {
	if strings.Contains(read(t, "scripts/update.sh"), "volume prune") {
		t.Fatal("update.sh prunes every unused volume; remove only Firecrawl's own")
	}
}

// caddyfile is where the update would look for /etc/caddy/Caddyfile.
func (b updateBox) caddyfile() string { return filepath.Join(b.dir, "caddy", "Caddyfile") }

// caddyState is where the systemctl stub keeps the state Caddy's last
// restart left it in (outside the Caddyfile's directory).
func (b updateBox) caddyState() string { return filepath.Join(b.dir, "caddy-state") }

// Every box in production runs a Go release on the old layout, and its next
// `lens update` runs THAT release's update.sh (testdata/go-release is
// v2026.12.22.2's update.sh, version.sh and lib/, verbatim: the last release
// before migrate-layout). By default it resolves the latest release, verifies
// its signed manifest, checks the tag out and, seeing update.sh changed,
// re-execs the new script (LENS_UPDATE_REEXEC=1); with --from-source it
// fast-forwards the default branch and re-execs it in rebuild-only mode.
// Either way the new script finds the old layout and stops before any step
// with the out-of-band migration: the live release, its service, unit, CLI
// and data stay untouched. The old script runs here as the test's user
// through its own LENS_UPDATE_TEST_NONROOT hook, so this needs no root.
func TestGoEraUpdateReexecsIntoTheOldLayoutRefusal(t *testing.T) {
	requireTools(t, "curl", "sha256sum", "awk")
	const oldTag, newTag = "v2026.12.22.2", "v2026.12.22.3"
	for _, tc := range []struct {
		name, reexec string
		kv           []string
	}{
		{"signed release", "update.sh changed in this release — re-executing the verified release script", []string{"LENS_FROM_SOURCE=0"}},
		{"from source", "update.sh changed in this update — re-executing the new version", []string{"LENS_FROM_SOURCE=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newUpdateBox(t)
			f := newReleaseFixture(t, newTag, strings.Repeat("0", 40))
			cosignLock := readFile(t, filepath.Join(f.root, "scripts/cosign.lock"))
			gitIn := func(dir string, args ...string) string {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			// The checkout's history: the Go release the box runs (its
			// scripts from testdata/go-release), then this release on top.
			// Both pin the fixture's cosign, as both pin the real one.
			work := filepath.Join(b.dir, "work")
			if err := os.Rename(b.src, work); err != nil {
				t.Fatal(err)
			}
			newTree := gitIn(work, "rev-parse", "HEAD")
			for rel, from := range map[string]string{
				"scripts/update.sh": "update.sh", "scripts/version.sh": "version.sh", "scripts/lib/deploy.sh": "lib/deploy.sh",
				"scripts/lib/release.sh": "lib/release.sh", "scripts/lib/layout2.sh": "lib/layout2.sh",
				"scripts/lib/caddy-site.sh": "lib/caddy-site.sh",
			} {
				write(t, filepath.Join(work, rel), readFile(t, filepath.Join(repo(t), "internal/deploytest/testdata/go-release", from)), 0o755)
			}
			write(t, filepath.Join(work, "scripts/cosign.lock"), cosignLock, 0o644)
			gitIn(work, "add", "-A")
			gitIn(work, "commit", "-q", "--amend", "-m", "go release "+oldTag)
			oldRev := gitIn(work, "rev-parse", "HEAD")
			gitIn(work, "tag", oldTag)
			gitIn(work, "read-tree", "-u", "--reset", newTree)
			write(t, filepath.Join(work, "scripts/cosign.lock"), cosignLock, 0o644)
			gitIn(work, "add", "-A")
			gitIn(work, "commit", "-q", "-m", "this release "+newTag)
			newRev := gitIn(work, "rev-parse", "HEAD")
			gitIn(work, "tag", newTag)
			origin := filepath.Join(b.dir, "origin.git")
			if out, err := exec.Command("git", "clone", "-q", "--bare", work, origin).CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			if out, err := exec.Command("git", "clone", "-q", origin, b.src).CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			// As its last signed update left it: the clone detached at the
			// tag the box runs, and the live tree that release's.
			gitIn(b.src, "checkout", "-q", "--detach", oldTag)
			if _, err := os.Stat(filepath.Join(b.src, "deploy/layout")); err == nil {
				t.Fatal("the Go release in the fixture carries the layout-2 marker")
			}
			bin := "#!/bin/sh\n[ \"$1\" = --version ] && { echo 'lens " + strings.TrimPrefix(oldTag, "v") + " (" + oldRev + ")'; exit 0; }\n" +
				"echo \"$*\" >> " + filepath.Join(b.dir, "ran") + "\n"
			write(t, filepath.Join(b.app, "bin/lens"), bin, 0o755)
			write(t, filepath.Join(b.app, ".deployed-revision"), oldRev+"\n", 0o644)
			giveOldHomeToService(t, b.app)
			f.update(func(f *releaseFixture) { f.commit, f.layout = newRev, 2 })
			// The real curl, for the release fixture; nothing reaches /health.
			realCurl, err := exec.LookPath("curl")
			if err != nil {
				t.Skip("needs curl")
			}
			stub(t, b.stubs, "curl", `case "$*" in *127.0.0.1:8808/health*) echo "health checked" >&2; exit 1 ;; esac
exec "`+realCurl+`" "$@"`)

			// As `sudo lens update` starts it: no re-exec variables, no lock
			// held, the old script's own deploy lock and fetch.
			kv := append(f.env(), "LENS_UPDATE_NO_PULL=", "LENS_UPDATE_BASE_SHA=", "LENS_DEPLOY_LOCKED=",
				"LENS_DEPLOY_TMP="+filepath.Join(b.dir, "deploy-tmp"))
			r := b.run(t, append(kv, tc.kv...)...)
			if !strings.Contains(r.stderr, tc.reexec) {
				t.Fatalf("the Go-era script did not re-exec the new one (%d):\n%s\n%s", r.code, r.stdout, r.stderr)
			}
			b.assertRefused(t, r)
			if exists(filepath.Join(b.dir, "ran")) {
				t.Fatalf("the live bin/lens ran: %s", readFile(t, filepath.Join(b.dir, "ran")))
			}
			if got := readFile(t, filepath.Join(b.app, "bin/lens")); got != bin {
				t.Fatal("the live bin/lens changed")
			}
			if got := strings.TrimSpace(readFile(t, filepath.Join(b.app, ".deployed-revision"))); got != oldRev {
				t.Fatalf(".deployed-revision moved to %s", got)
			}
			if got := gitIn(b.src, "rev-parse", "HEAD"); got != newRev {
				t.Fatalf("the clone is at %s, want this release's %s", got, newRev)
			}
			b.assertState(t)
		})
	}
}
