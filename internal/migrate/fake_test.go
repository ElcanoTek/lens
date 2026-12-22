// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	osuser "os/user"
	"regexp"

	"path/filepath"

	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ElcanoTek/lens/internal/opscli"
	"github.com/ElcanoTek/lens/internal/release"
	"github.com/ElcanoTek/lens/internal/runner"
)

// The fake host: every file operation migration makes is real (in a scratch
// tree standing in for /), and what it asks of the machine (systemd,
// logind, processes, mounts, the runner, health) is simulated here, with a
// crash hook that stops the migration dead at any journaled point.

const testTag = "v2026.12.21.1"

// crashed is what the crash hook panics with.
type crashed struct{ point string }

// fakeUnit is one systemd unit.
type fakeUnit struct {
	loaded, active, enabled, masked bool
}

type fakeHost struct {
	t   *testing.T
	fx  *fixture
	git realHost

	units  map[string]*fakeUnit
	linger string // the linger flag file
	// onHealth runs when the health check starts (a signal, in a test).
	onHealth func()
	// onEnable runs once systemctl enable has made its link.
	onEnable func()
	procs    []Proc
	killed   []int
	// onKill runs as a process of the service's is killed: what it did
	// last while it was still alive.
	onKill  func(Proc)
	mounts  []string // mountinfo lines beyond the root mount
	detach  []string // mount points detached, in order
	healthy bool

	crashAt string
	points  []string

	// log is every systemctl, loginctl, runner and root call, in order.
	log []string
	// selfVer and selfCommit are what Self reports.
	selfVer, selfCommit string
	// rootUID is RootUID's answer.
	rootUID int
}

func (h *fakeHost) record(format string, a ...any) { h.log = append(h.log, fmt.Sprintf(format, a...)) }

func (h *fakeHost) unit(name string) *fakeUnit {
	u := h.units[name]
	if u == nil {
		u = &fakeUnit{}
		h.units[name] = u
	}
	return u
}

// bootLinks are the links systemd starts lens.service through at boot (its
// enablement): lens.service in /etc/systemd/system/*.wants, *.requires and
// *.upholds. For lens.service these links on disk are its enablement, as in
// systemd; other units keep a flag.
func (h *fakeHost) bootLinks(name string) []string {
	var links []string
	for _, kind := range []string{"wants", "requires", "upholds"} {
		found, _ := filepath.Glob(filepath.Join(h.fx.o.EtcUnitDir, "*."+kind, name))
		links = append(links, found...)
	}
	return links
}

func (h *fakeHost) enabled(name string) bool {
	if name == lensUnit {
		return len(h.bootLinks(name)) > 0
	}
	return h.unit(name).enabled
}

func (h *fakeHost) Systemctl(args ...string) (string, error) {
	h.record("systemctl %s", strings.Join(args, " "))
	name := args[len(args)-1]
	switch args[0] {
	case "daemon-reload":
		return "", nil
	case "show":
		u := h.units[name]
		load, active, file := "not-found", "inactive", ""
		if u != nil {
			switch {
			case u.masked:
				load, file = "masked", "masked"
			case u.loaded:
				load, file = "loaded", "disabled"
				if h.enabled(name) {
					file = "enabled"
				}
			}
			if u.active {
				active = "active"
			}
		}
		return fmt.Sprintf("LoadState=%s\nActiveState=%s\nUnitFileState=%s\n", load, active, file), nil
	case "mask":
		// systemctl mask refuses a unit whose file is in /etc itself.
		link := filepath.Join(h.fx.o.EtcUnitDir, name)
		if fi, err := os.Lstat(link); err == nil && fi.Mode().IsRegular() {
			return "", fmt.Errorf("unit file %s exists", link)
		}
		_ = os.Remove(link)
		if err := os.Symlink("/dev/null", link); err != nil {
			return "", err
		}
		h.unit(name).masked = true
		return "", nil
	case "unmask":
		link := filepath.Join(h.fx.o.EtcUnitDir, name)
		if target, err := os.Readlink(link); err == nil && target == "/dev/null" {
			_ = os.Remove(link)
		}
		// As systemd 252 does, unmask also removes the boot links that
		// point at the mask's path (a unit copied into /etc), and only
		// those.
		for _, l := range h.bootLinks(name) {
			if target, _ := os.Readlink(l); target == link {
				_ = os.Remove(l)
			}
		}
		h.unit(name).masked = false
		return "", nil
	case "stop":
		h.unit(name).active = false
		return "", nil
	case "enable":
		h.unit(name).enabled = true
		if name == lensUnit {
			wants := filepath.Join(h.fx.o.EtcUnitDir, "multi-user.target.wants")
			if err := os.MkdirAll(wants, 0o755); err != nil {
				return "", err
			}
			_ = os.Remove(filepath.Join(wants, name))
			if err := os.Symlink(filepath.Join(h.fx.o.UnitDir, name), filepath.Join(wants, name)); err != nil {
				return "", err
			}
		}
		if h.onEnable != nil {
			h.onEnable()
		}
		return "", nil
	case "start":
		u := h.unit(name)
		if u.masked {
			return "", fmt.Errorf("unit %s is masked", name)
		}
		if name == lensUnit {
			// Only the release's unit may start, never the legacy one.
			if _, err := os.Lstat(filepath.Join(h.fx.o.EtcUnitDir, lensUnit)); err == nil {
				h.t.Errorf("lens.service started with a unit in %s", h.fx.o.EtcUnitDir)
			}
			want, _ := os.ReadFile(filepath.Join(h.fx.origin, "deploy", "lens-layout2.service"))
			got, err := os.ReadFile(filepath.Join(h.fx.o.UnitDir, lensUnit))
			if err != nil || !bytes.Equal(got, want) {
				h.t.Errorf("lens.service started without the release's unit installed (%v)", err)
			}
		}
		u.loaded, u.active = true, true
		return "", nil
	}
	return "", fmt.Errorf("fake systemctl: %v", args)
}

func (h *fakeHost) Loginctl(args ...string) (string, error) {
	h.record("loginctl %s", strings.Join(args, " "))
	switch args[0] {
	case "disable-linger":
		_ = os.Remove(h.linger)
	case "enable-linger":
		_ = os.WriteFile(h.linger, nil, 0o644)
	case "terminate-user":
	default:
		return "", fmt.Errorf("fake loginctl: %v", args)
	}
	return "", nil
}

func (h *fakeHost) Git(dir string, args ...string) (string, error) { return h.git.Git(dir, args...) }

func (h *fakeHost) Describe(clone string) (string, error) { return h.git.Describe(clone) }

func (h *fakeHost) Build(_, tree, commit, describe string) error {
	h.record("build %s %s", commit, describe)
	if err := os.MkdirAll(filepath.Join(tree, "bin"), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(tree, "bin", "lens"), []byte("#!/bin/sh\necho built "+commit+"\n"), 0o755)
}

func (h *fakeHost) Restorecon(recursive bool, paths ...string) error {
	h.record("restorecon %v %s", recursive, strings.Join(paths, " "))
	return nil
}

func (h *fakeHost) RunService(_ context.Context, user, app string, spec runner.Spec) (int, error) {
	h.record("service %s", strings.Join(spec.Args, " "))
	// The home is the Lens home, or (preflight's configuration check, run
	// with the release just staged) the new home being built beside it.
	staged := filepath.Dir(app) == filepath.Dir(h.fx.o.App) && strings.HasPrefix(filepath.Base(app), ".lens-new-")
	if user != h.fx.o.User || (app != h.fx.o.App && !staged) {
		h.t.Errorf("runner for %s in %s", user, app)
	}
	if !strings.HasPrefix(spec.Binary, app+"/releases/") {
		h.t.Errorf("runner asked to run %s, not a release binary", spec.Binary)
	}
	stdout, stderr := spec.Stdout, spec.Stderr
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	return h.fx.service(spec.Args, stdout, stderr)
}

func (h *fakeHost) RunRoot(stdout, _ io.Writer, binary string, args ...string) error {
	h.record("root %s %s", filepath.Base(binary), strings.Join(args, " "))
	// Root runs only a sealed release's binary, as the real RunRoot does.
	rel := filepath.Dir(filepath.Dir(binary))
	if filepath.Base(binary) != "lens" || filepath.Base(filepath.Dir(binary)) != "bin" ||
		filepath.Base(filepath.Dir(rel)) != "releases" || h.VerifyRelease(rel) != nil {
		h.t.Errorf("root asked to run %s, not a sealed release's bin/lens", binary)
	}
	if len(args) == 1 && args[0] == "--version" {
		fmt.Fprintf(stdout, "lens src (%s)\n", h.selfCommit)
	}
	return nil
}

func (h *fakeHost) Health(ctx context.Context) bool {
	h.record("health")
	if h.onHealth != nil {
		h.onHealth()
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
	return h.healthy
}

func (h *fakeHost) Trusted(string) error     { return nil }
func (h *fakeHost) TrustedTree(string) error { return nil }
func (h *fakeHost) VerifyRelease(dir string) error {
	return release.Tree{CheckTree: func(string) error { return nil }}.Verify(dir)
}

func (h *fakeHost) Lookup(name string) (runner.Account, error) {
	if name != "lens" {
		return runner.Account{}, fmt.Errorf("no account %s", name)
	}
	return h.fx.acct, nil
}

func (h *fakeHost) SubIDs(string, uint32) ([]IDRange, []IDRange, error) {
	r := []IDRange{{Start: 200000, Count: 65536}}
	return r, r, nil
}

func (h *fakeHost) Mountinfo() ([]byte, error) {
	lines := append([]string{"22 1 0:21 / / rw,relatime shared:1 - ext4 /dev/vda1 rw"}, h.mounts...)
	return []byte(strings.Join(lines, "\n") + "\n"), nil
}

func (h *fakeHost) Unmount(dirfd int, name string) error {
	parent, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(dirfd))
	if err != nil {
		return err
	}
	point := filepath.Join(parent, name)
	kept := h.mounts[:0]
	found := false
	for _, l := range h.mounts {
		if strings.Fields(l)[4] == point || strings.HasPrefix(strings.Fields(l)[4], point+"/") {
			found = true
			continue
		}
		kept = append(kept, l)
	}
	h.mounts = kept
	if !found {
		return fmt.Errorf("nothing mounted at %s", point)
	}
	h.detach = append(h.detach, point)
	return nil
}

func (h *fakeHost) Processes() ([]Proc, error) { return append([]Proc(nil), h.procs...), nil }

func (h *fakeHost) Kill(p Proc) error {
	kept := h.procs[:0]
	for _, q := range h.procs {
		if q.PID != p.PID {
			kept = append(kept, q)
		}
	}
	h.procs = kept
	h.killed = append(h.killed, p.PID)
	if h.onKill != nil {
		h.onKill(p)
	}
	return nil
}

func (h *fakeHost) Now() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) }

func (h *fakeHost) Self() (string, string, string, error) {
	return h.fx.download, h.selfVer, h.selfCommit, nil
}

func (h *fakeHost) RootUID() int { return h.rootUID }

func (h *fakeHost) Crash(point string) {
	h.points = append(h.points, point)
	if point == h.crashAt {
		h.crashAt = ""
		panic(crashed{point})
	}
}

// reboot is a machine restart: processes and mounts are gone, /run is
// empty, and every unit that is enabled and not masked comes up (the masks
// and the removed legacy unit are on disk, so they hold).
func (h *fakeHost) reboot() {
	h.procs, h.mounts = nil, nil
	_ = os.RemoveAll(h.fx.o.DeployTmp)
	for name, u := range h.units {
		u.active = h.enabled(name) && !u.masked
	}
	if _, err := os.Stat(h.linger); err == nil && !h.unit("user@"+strconv.Itoa(int(h.fx.acct.UID))+".service").masked {
		h.unit("user@" + strconv.Itoa(int(h.fx.acct.UID)) + ".service").active = true
	}
}

// fixture is an old-layout box in a scratch tree.
type fixture struct {
	t        *testing.T
	root     string
	o        Options
	acct     runner.Account
	origin   string // the release's source repository
	download string // the operator's verified release binary
	commit   string // the tag's commit
	host     *fakeHost
	out, err bytes.Buffer
	// ids of what was there before, to check it was moved, not copied.
	before map[string]FileID
	// asRoot: the tests run as root, with nobody as the service account.
	asRoot bool
}

func (fx *fixture) path(p ...string) string { return filepath.Join(append([]string{fx.root}, p...)...) }

func (fx *fixture) write(path, data string, mode os.FileMode) {
	fx.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fx.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		fx.t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		fx.t.Fatal(err)
	}
}

func (fx *fixture) mkdir(path string) {
	fx.t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		fx.t.Fatal(err)
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.invalid", "GIT_AUTHOR_DATE=2026-12-20T00:00:00Z",
		"GIT_COMMITTER_DATE=2026-12-20T00:00:00Z")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// canary is a planted program: run by anyone, it leaves a file saying who.
func (fx *fixture) canary() string {
	return "#!/bin/sh\nid -u > " + fx.path("ran-as-$(id -u)") + "\n"
}

// newFixture builds the old box: a Lens home the service owns, full of what
// the reviews planted, an old clone with a hook, an old rollback tree, the
// legacy unit, a crontab and an at job, linger on and lens processes
// running; and the origin repository with the release tag.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	fx := &fixture{t: t, root: t.TempDir(), asRoot: os.Geteuid() == 0, before: map[string]FileID{}}
	if fx.asRoot {
		// Root: the scratch tree must be enterable by the service account.
		for d := fx.root; d != filepath.Dir(d) && d != os.TempDir(); d = filepath.Dir(d) {
			if err := os.Chmod(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		acct, err := runner.LookupAccount("nobody")
		var unknown osuser.UnknownUserError
		switch {
		case errors.As(err, &unknown):
			t.Skip("no nobody account")
		case err != nil:
			t.Fatalf("looking up nobody: %v", err)
		}
		fx.acct = runner.Account{Name: "lens", UID: acct.UID, GID: acct.GID}
	} else {
		fx.acct = runner.Account{Name: "lens", UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	}
	fx.o = Options{
		App: fx.path("opt", "lens"), Src: fx.path("opt", "lens-src"), StateDir: fx.path("var", "lib", "lens"),
		User: "lens", CLI: fx.path("usr", "local", "bin", "lens"), Motd: fx.path("etc", "motd"),
		UnitDir: fx.path("usr", "local", "lib", "systemd", "system"), EtcUnitDir: fx.path("etc", "systemd", "system"),
		LingerDir: fx.path("var", "lib", "systemd", "linger"), CronSpool: fx.path("var", "spool", "cron"),
		AtSpool: fx.path("var", "spool", "at"), DeployTmp: fx.path("run", "lens-deploy"),
		Tag: testTag, Stdout: &fx.out, Stderr: &fx.err,
	}
	for _, d := range []string{fx.o.UnitDir, fx.o.EtcUnitDir, fx.o.LingerDir, fx.o.CronSpool, fx.o.AtSpool,
		filepath.Dir(fx.o.StateDir), filepath.Dir(fx.o.CLI), filepath.Dir(fx.o.DeployTmp)} {
		fx.mkdir(d)
	}

	// The release's source: layout 2, its unit, motd and scripts, tagged.
	fx.origin = fx.path("origin")
	fx.write(filepath.Join(fx.origin, "deploy", "layout"), "2\n", 0o644)
	fx.write(filepath.Join(fx.origin, "deploy", "lens-layout2.service"), fx.unit(fx.o.User), 0o644)
	fx.write(filepath.Join(fx.origin, "deploy", "motd"), "Lens box (new layout)\n", 0o644)
	fx.write(filepath.Join(fx.origin, "scripts", "update.sh"), "#!/bin/sh\necho update\n", 0o755)
	fx.write(filepath.Join(fx.origin, "scripts", "lib", "deploy.sh"), "# lib\n", 0o644)
	versionSh, err := os.ReadFile(filepath.Join("..", "..", "scripts", "version.sh"))
	if err != nil {
		t.Fatal(err)
	}
	fx.write(filepath.Join(fx.origin, "scripts", "version.sh"), string(versionSh), 0o755)
	gitIn(t, fx.origin, "init", "--quiet", "-b", "main")
	gitIn(t, fx.origin, "add", "-A")
	gitIn(t, fx.origin, "commit", "--quiet", "-m", "release")
	gitIn(t, fx.origin, "tag", "-a", testTag, "-m", "lens "+testTag)
	fx.commit = gitIn(t, fx.origin, "rev-parse", "HEAD")
	fx.o.RepoURL = "file://" + fx.origin

	// The operator's verified download.
	fx.download = fx.path("root", "lens-migrate", "lens-linux-amd64")
	fx.write(fx.download, "#!/bin/sh\necho lens "+testTag+"\n", 0o755)

	// The old home, the service's.
	app := fx.o.App
	fx.write(filepath.Join(app, "bin", "lens"), fx.canary(), 0o755)
	fx.write(filepath.Join(app, "scripts", "update.sh"), fx.canary(), 0o755)
	fx.write(filepath.Join(app, "deploy", "lens-cli"), fx.canary(), 0o755)
	fx.write(filepath.Join(app, ".deployed-revision"), "0123456789abcdef0123456789abcdef01234567\n", 0o644)
	fx.write(filepath.Join(app, ".env"), strings.Join([]string{
		"OPENROUTER_API_KEY=sk-or-test-not-a-real-key",
		"AUTH_SIGNING_PUBKEY='MCowBQYDK2VwAyEAtestkeytestkeytestkeytestkeytestkey='",
		"LENS_ACCESS_DB=data/access.db",
		"LENS_HOME=/etc",
		"PYTHON_DOTENV_DISABLED=1",
		"LENS_BOOTSTRAP_SKIP_DEEP=1",
		"LD_PRELOAD=/opt/lens/managed-files/evil.so",
		`LENS_PUBLIC_URL="https://lens.example.invalid` + "\n" + `LENS_HOME=/etc"`,
		"LENS_MAX_PARALLEL_JOBS=3",
	}, "\n")+"\n", 0o644)
	fx.write(filepath.Join(app, ".env.shared"), "SCRAPER_VERBOSE=1\nLENS_APP_USER=root\n", 0o644)
	fx.write(filepath.Join(app, "config.json"), `{"llm_model": "~openai/gpt-luna-latest", "deep_scrape_image": "evil/image",
"input_csv_path": "/etc/shadow", "deep_scrape_podman_binary": "/opt/lens/managed-files/podman", "concurrent_sessions": 4,
"firecrawl_api_key": "x"}`, 0o644)
	fx.write(filepath.Join(app, "managed-files", "jobs", "job1", "output.csv"), "Domain\nexample.com\n", 0o644)
	fx.write(filepath.Join(app, "managed-files", "_jobs.json"), "[]\n", 0o644)
	fx.write(filepath.Join(app, "data", "access.db"), "sqlite", 0o600)
	fx.write(filepath.Join(app, ".config", "systemd", "user", "evil.service"), "[Service]\nExecStart=/bin/true\n", 0o644)
	fx.write(filepath.Join(app, ".local", "share", "containers", "storage.conf"), "x", 0o644)
	fx.write(filepath.Join(app, ".cache", "c"), "x", 0o644)
	fx.write(filepath.Join(app, "input.csv"), "Domain\na.com\n", 0o644)
	fx.write(filepath.Join(app, "output.csv"), "Domain\na.com\n", 0o644)
	fx.write(filepath.Join(app, "lens.log"), "log\n", 0o644)
	if err := os.Chmod(filepath.Join(app, "managed-files"), 0o777); err != nil {
		t.Fatal(err)
	}

	// The old clone, with a hook that must never run, and an old rollback
	// tree with a planted unit.
	fx.write(filepath.Join(fx.o.Src, ".git", "hooks", "post-checkout"), fx.canary(), 0o755)
	fx.write(filepath.Join(fx.o.Src, "scripts", "update.sh"), fx.canary(), 0o755)
	fx.write(fx.path("opt", "lens.rollback.20261201T000000Z", "lens.service.previous"), "[Service]\nExecStart="+fx.path("evil")+"\n", 0o644)

	// systemd, cron and at, linger.
	fx.write(filepath.Join(fx.o.EtcUnitDir, lensUnit), "[Service]\nEnvironmentFile=/opt/lens/.env\nExecStart=/opt/lens/bin/lens serve\n", 0o644)
	// Enabled, as bootstrap leaves it (systemctl enable lens.service).
	fx.bootLink(filepath.Join(fx.o.EtcUnitDir, lensUnit))
	fx.write(filepath.Join(fx.o.CronSpool, "lens"), "* * * * * /opt/lens/bin/lens\n", 0o600)
	fx.write(filepath.Join(fx.o.AtSpool, "a0001001b2c3d4"), "#!/bin/sh\n/opt/lens/bin/lens\n", 0o700)
	fx.write(filepath.Join(fx.o.AtSpool, "a0002001b2c3d4"), "#!/bin/sh\n# someone else's\n", 0o700)
	fx.write(filepath.Join(fx.o.LingerDir, "lens"), "", 0o644)

	if fx.asRoot {
		// The old layout: chown -R lens:lens /opt/lens (nobody here), the
		// service's crontab and at job too; someone else's at job is root's.
		chownTree(t, app, fx.acct)
		for _, p := range []string{filepath.Join(fx.o.CronSpool, "lens"), filepath.Join(fx.o.AtSpool, "a0001001b2c3d4")} {
			if err := os.Lchown(p, int(fx.acct.UID), int(fx.acct.GID)); err != nil {
				t.Fatal(err)
			}
		}
	}

	uid := strconv.Itoa(int(fx.acct.UID))
	fx.host = &fakeHost{
		t: t, fx: fx, git: realHost{fileProtocol: true}, healthy: true, selfVer: strings.TrimPrefix(testTag, "v"),
		selfCommit: fx.commit, linger: filepath.Join(fx.o.LingerDir, "lens"),
		units: map[string]*fakeUnit{
			lensUnit:                   {loaded: true, active: true, enabled: true},
			"user@" + uid + ".service": {loaded: true, active: true},
			"crond.service":            {loaded: true, active: true, enabled: true},
			"atd.service":              {loaded: true, active: true, enabled: true},
			firecrawlUnit:              {},
		},
		procs: []Proc{
			{PID: 1001, UIDs: [4]uint32{fx.acct.UID, fx.acct.UID, fx.acct.UID, fx.acct.UID}},
			{PID: 1002, UIDs: [4]uint32{200005, 200005, 200005, 200005}}, // a container's subuid
			{PID: 1003, UIDs: [4]uint32{0, fx.acct.UID, 0, 0}},           // setuid helper the service started
			{PID: 1, UIDs: [4]uint32{}},
		},
	}
	if fx.asRoot {
		fx.host.rootUID = 0
	} else {
		// Not root: no file is root's, so the root-written exception never
		// applies, and the test user stands for the service account.
		fx.host.rootUID = -1
	}
	for _, name := range carried {
		id, err := lstatID(filepath.Join(app, name))
		if err != nil {
			t.Fatal(err)
		}
		fx.before[name] = id
	}
	return fx
}

// ownLegacy gives a file planted in the legacy home to the service, as the
// old layout's chown -R did (as root; otherwise it is the service's already).
func (fx *fixture) ownLegacy(path string) {
	fx.t.Helper()
	if fx.asRoot {
		if err := os.Lchown(path, int(fx.acct.UID), int(fx.acct.GID)); err != nil {
			fx.t.Fatal(err)
		}
	}
}

func chownTree(t *testing.T, dir string, acct runner.Account) {
	t.Helper()
	err := filepath.Walk(dir, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, int(acct.UID), int(acct.GID))
	})
	if err != nil {
		t.Fatal(err)
	}
}

// service runs a service-side verb: in this process when the tests are not
// root (the test user is the service account), or as the service account
// through a re-run of this test binary when they are.
func (fx *fixture) service(args []string, stdout, stderr io.Writer) (int, error) {
	if fx.asRoot {
		return fx.serviceAsNobody(args, stdout, stderr)
	}
	return serviceVerb(args, uint32(os.Getuid()), stdout, stderr), nil
}

// serviceVerb is cmd/lens's dispatch of the three service-side verbs.
func serviceVerb(args []string, uid uint32, stdout, stderr io.Writer) int {
	if len(args) < 2 || args[0] != "internal" {
		fmt.Fprintf(stderr, "not a service verb: %v\n", args)
		return 2
	}
	flags := map[string]string{}
	var rest []string
	for i := 2; i < len(args); i++ {
		if strings.HasPrefix(args[i], "--") && args[i] != "--" && i+1 < len(args) {
			flags[args[i]] = args[i+1]
			i++
			continue
		}
		if args[i] != "--" {
			rest = append(rest, args[i])
		}
	}
	switch args[1] {
	case "export-config":
		if err := json.NewEncoder(stdout).Encode(ExportConfig(rest[0])); err != nil {
			return 1
		}
		return 0
	case "copy-legacy-cli":
		if err := CopyLegacyCLI(flags["--from"], flags["--to"], stdout); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	case "service-modes":
		return ServiceModes(flags["--home"], uid, stdout, stderr)
	}
	fmt.Fprintf(stderr, "not a service verb: %v\n", args)
	return 2
}

func (fx *fixture) serviceAsNobody(args []string, stdout, stderr io.Writer) (int, error) {
	self, err := os.Executable()
	if err != nil {
		return 0, err
	}
	helper := fx.path("helper.test")
	if _, err := os.Stat(helper); err != nil {
		raw, err := os.ReadFile(self)
		if err != nil {
			return 0, err
		}
		if err := os.WriteFile(helper, raw, 0o755); err != nil {
			return 0, err
		}
	}
	cmd := exec.Command(helper, "-test.run=^TestHelperServiceVerb$")
	enc, _ := json.Marshal(args)
	cmd.Env = []string{"MIGRATE_SERVICE_VERB=" + string(enc), "PATH=/usr/bin:/bin"}
	cmd.Dir = "/"
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: fx.acct.UID, Gid: fx.acct.GID, Groups: []uint32{}}}
	err = cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}

// TestHelperServiceVerb is the service side when the tests run as root: this
// binary, re-run as the service account.
func TestHelperServiceVerb(t *testing.T) {
	raw := os.Getenv("MIGRATE_SERVICE_VERB")
	if raw == "" {
		t.Skip("only as a helper")
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		os.Exit(2)
	}
	if os.Geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "service verb ran as root")
		os.Exit(3)
	}
	// Strip go test's own trailer: everything printed is the verb's.
	os.Exit(serviceVerb(args, uint32(os.Geteuid()), os.Stdout, os.Stderr))
}

// run runs a migration (or a resume) to its end or to the crash point.
func (fx *fixture) run(resume bool) (err error) {
	o := fx.o
	o.Resume = resume
	if resume {
		o.Tag = ""
	}
	defer func() {
		if r := recover(); r != nil {
			c, ok := r.(crashed)
			if !ok {
				panic(r)
			}
			err = fmt.Errorf("crashed at %s", c.point)
		}
	}()
	return New(o, fx.host, testWriteConfig).Run()
}

// testWriteConfig is opscli.WriteRootConfig without the root-trusted check
// (the scratch tree is the test user's): a temp file, 0640, rename.
func testWriteConfig(path string, data []byte, gid int) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o640); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(tmp, 0, gid); err != nil {
			return err
		}
	}
	return os.Rename(tmp, path)
}

// printedEdit is the command migration prints to rewrite a carried .env
// file: sudo lens env edit, with the file for .env.shared.
var printedEdit = regexp.MustCompile(`sudo lens env edit(?: (/[^\s,;)]+))?`)

// runPrinted runs, as the operator would, the lens env edit command err
// prints for the carried file name: the real lens env edit (opscli), as
// root on the new layout, with an editor that turns what it is shown into
// edit's result. It fails the test when err prints no such command, or one
// for another file.
func (fx *fixture) runPrinted(err error, name string, edit func(shown string) string) {
	fx.t.Helper()
	if err == nil {
		fx.t.Fatal("no error to take the command from")
	}
	m := printedEdit.FindStringSubmatch(err.Error())
	if m == nil {
		fx.t.Fatalf("no lens env edit command in: %v", err)
	}
	args := []string{"edit"}
	switch dst := filepath.Join(fx.o.App, name); {
	case name == ".env" && m[1] == "":
	case name != ".env" && m[1] == dst:
		args = append(args, m[1])
	default:
		fx.t.Fatalf("printed %q for %s: %v", m[0], dst, err)
	}
	var stderr bytes.Buffer
	cli := &opscli.CLI{
		Getenv: func(k string) string {
			if k == "LENS_APP_DIR" {
				return fx.o.App
			}
			return ""
		},
		LookupEnv:          func(string) (string, bool) { return "", false },
		Geteuid:            func() int { return 0 },
		LookupUser:         func(string) (int, int, error) { return int(fx.acct.UID), int(fx.acct.GID), nil },
		Trusted:            func(string) error { return nil },
		ReleaseInstalled:   func(string) bool { return true },
		RootHomeHoldsFiles: func(string) bool { return true },
		HomeIsRoots:        func(string) bool { return true },
		Fchown: func(f *os.File, uid, gid int) error {
			if os.Geteuid() == 0 {
				return f.Chown(uid, gid)
			}
			return nil
		},
		Run: func(_ context.Context, argv []string) int {
			copyPath := argv[len(argv)-1]
			raw, err := os.ReadFile(copyPath)
			if err != nil {
				return 1
			}
			if err := os.WriteFile(copyPath, []byte(edit(string(raw))), 0o600); err != nil {
				return 1
			}
			return 0
		},
		DeployTmp: filepath.Join(fx.t.TempDir(), "lens-deploy"),
		Stdout:    io.Discard,
		Stderr:    &stderr,
	}
	if code := cli.Main("env", args); code != 0 {
		fx.t.Fatalf("lens env %s: exit %d: %s", strings.Join(args, " "), code, stderr.String())
	}
}

// bootLink makes lens.service's multi-user.target.wants link, to target.
func (fx *fixture) bootLink(target string) {
	fx.t.Helper()
	wants := filepath.Join(fx.o.EtcUnitDir, "multi-user.target.wants")
	if err := os.MkdirAll(wants, 0o755); err != nil {
		fx.t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(wants, lensUnit))
	if err := os.Symlink(target, filepath.Join(wants, lensUnit)); err != nil {
		fx.t.Fatal(err)
	}
}

func (fx *fixture) mustRun(resume bool) {
	fx.t.Helper()
	if err := fx.run(resume); err != nil {
		fx.t.Fatalf("migrate-layout (resume %v): %v\nstdout:\n%s\nstderr:\n%s", resume, err, fx.out.String(), fx.err.String())
	}
}

func (fx *fixture) retired() string {
	return fx.path("opt", ".lens-retired", "20261221T100000Z")
}

func readString(t *testing.T, p string) string {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// checkMigrated is the end state of every successful migration.
func (fx *fixture) checkMigrated() {
	t := fx.t
	t.Helper()
	app := fx.o.App
	// Root's home with one sealed release, current and bin.
	fi, err := os.Lstat(app)
	if err != nil || !fi.IsDir() {
		t.Fatalf("%s: %v", app, err)
	}
	if fx.asRoot {
		if st := fi.Sys().(*syscall.Stat_t); st.Uid != 0 || fi.Mode().Perm() != 0o755 {
			t.Errorf("home owner %d mode %v", st.Uid, fi.Mode())
		}
	} else if fi.Mode().Perm() != 0o755 {
		t.Errorf("home mode %v", fi.Mode())
	}
	for link, want := range map[string]string{"current": "releases/" + testTag, "bin": "current/bin"} {
		if got, err := os.Readlink(filepath.Join(app, link)); err != nil || got != want {
			t.Errorf("%s -> %q (%v), want %q", link, got, err, want)
		}
	}
	rel := filepath.Join(app, "releases", testTag)
	if err := fx.host.VerifyRelease(rel); err != nil {
		t.Errorf("release does not verify: %v", err)
	}
	ents, _ := os.ReadDir(filepath.Join(app, "releases"))
	if len(ents) != 1 {
		t.Errorf("releases/ holds %d entries", len(ents))
	}
	dl := readString(t, fx.download)
	for _, p := range []string{filepath.Join(rel, "bin", "lens"), fx.o.CLI} {
		if got := readString(t, p); got != dl {
			t.Errorf("%s is not the verified binary", p)
		}
	}
	if got := readString(t, fx.o.Motd); got != "Lens box (new layout)\n" {
		t.Errorf("motd = %q", got)
	}
	if got := readString(t, filepath.Join(fx.o.UnitDir, lensUnit)); !strings.Contains(got, "layout 2") {
		t.Errorf("unit = %q", got)
	}
	if got := readString(t, filepath.Join(rel, "REVISION")); got != fx.commit+"\n" {
		t.Errorf("REVISION = %q", got)
	}
	if got := readString(t, filepath.Join(app, ".deployed-revision")); got != fx.commit+"\n" {
		t.Errorf(".deployed-revision = %q", got)
	}

	// S carried by rename: the same inodes, the service's, no group or
	// other write.
	for _, name := range carried {
		id, err := lstatID(filepath.Join(app, name))
		if err != nil || id != fx.before[name] {
			t.Errorf("%s was not carried by rename (%v)", name, err)
		}
		fi, _ := os.Lstat(filepath.Join(app, name))
		if fi != nil && fi.Mode().Perm()&0o022 != 0 {
			t.Errorf("%s mode %v keeps group or other write", name, fi.Mode())
		}
	}
	if got := readString(t, filepath.Join(app, "managed-files", "jobs", "job1", "output.csv")); got != "Domain\nexample.com\n" {
		t.Errorf("job output = %q", got)
	}
	for _, f := range []string{"input.csv", "output.csv", "lens.log"} {
		if got := readString(t, filepath.Join(app, "managed-files", "legacy-cli", f)); got == "" {
			t.Errorf("legacy CLI file %s not copied", f)
		}
	}

	// Configuration: only service settings, as data.
	env := readString(t, filepath.Join(app, ".env"))
	for _, want := range []string{"OPENROUTER_API_KEY='sk-or-test-not-a-real-key'", "AUTH_SIGNING_PUBKEY=",
		"LENS_ACCESS_DB='" + filepath.Join(app, "data", "access.db") + "'", "LENS_MAX_PARALLEL_JOBS='3'"} {
		if !strings.Contains(env, want) {
			t.Errorf(".env lacks %q:\n%s", want, env)
		}
	}
	for _, bad := range []string{"LENS_HOME", "PYTHON_DOTENV_DISABLED", "LENS_BOOTSTRAP", "LD_PRELOAD", "LENS_PUBLIC_URL", "/etc"} {
		if strings.Contains(env, bad) {
			t.Errorf(".env carries %q:\n%s", bad, env)
		}
	}
	shared := readString(t, filepath.Join(app, ".env.shared"))
	if shared != "SCRAPER_VERBOSE='1'\n" {
		t.Errorf(".env.shared = %q", shared)
	}
	cfg := readString(t, filepath.Join(app, "config.json"))
	if !strings.Contains(cfg, "gpt-luna") || !strings.Contains(cfg, "concurrent_sessions") {
		t.Errorf("config.json lost its tuning: %s", cfg)
	}
	for _, bad := range []string{"deep_scrape_image", "input_csv_path", "podman", "firecrawl", "/etc/shadow"} {
		if strings.Contains(cfg, bad) {
			t.Errorf("config.json carries %q: %s", bad, cfg)
		}
	}
	rej := filepath.Join(app, ".env.rejected")
	text := readString(t, rej)
	for _, want := range []string{"LENS_HOME", "LD_PRELOAD", "LENS_PUBLIC_URL", "LENS_APP_USER", "deep_scrape_image", "input_csv_path"} {
		if !strings.Contains(text, want) {
			t.Errorf(".env.rejected does not list %s:\n%s", want, text)
		}
	}
	if strings.Contains(text, "sk-or-test") || strings.Contains(text, "evil") {
		t.Errorf(".env.rejected holds a value:\n%s", text)
	}
	if fi, _ := os.Stat(rej); fi == nil || fi.Mode().Perm() != 0o600 {
		t.Errorf(".env.rejected mode %v", fi)
	}

	// The legacy home and everything retired, kept, never run.
	legacy := filepath.Join(fx.retired(), "lens.legacy-20261221T100000Z")
	if got := readString(t, filepath.Join(legacy, "bin", "lens")); got != fx.canary() {
		t.Errorf("legacy bin/lens changed")
	}
	if _, err := os.Stat(filepath.Join(legacy, "input.csv")); err != nil {
		t.Errorf("legacy input.csv gone: %v", err)
	}
	for _, p := range []string{"lens-src", "lens.rollback.20261201T000000Z"} {
		if _, err := os.Stat(filepath.Join(fx.retired(), p)); err != nil {
			t.Errorf("%s not retired: %v", p, err)
		}
	}
	if head := gitIn(t, fx.o.Src, "rev-parse", "HEAD"); head != fx.commit {
		t.Errorf("new clone HEAD = %s", head)
	}
	if fi, _ := os.Stat(fx.o.Src); fi == nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("clone mode %v", fi)
	}
	for _, p := range []string{".lens-migrate", ".lens-new-", ".lens-src-new-"} {
		matches, _ := filepath.Glob(fx.path("opt", p+"*"))
		if len(matches) != 0 {
			t.Errorf("left behind: %v", matches)
		}
	}
	if _, err := os.Stat(filepath.Join(fx.retired(), "lens-migrate", JournalName)); err != nil {
		t.Errorf("journal not retired: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fx.retired(), "lens-migrate", "lens.service.legacy")); err != nil {
		t.Errorf("legacy unit not kept: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(fx.o.EtcUnitDir, lensUnit)); err == nil {
		t.Errorf("legacy unit (or its mask) still in %s", fx.o.EtcUnitDir)
	}

	// Cron and at: the service's retired, others' kept; linger back.
	if _, err := os.Lstat(filepath.Join(fx.o.CronSpool, "lens")); err == nil {
		t.Error("the service's crontab is still live")
	}
	if _, err := os.Lstat(filepath.Join(fx.o.AtSpool, "a0001001b2c3d4")); err == nil {
		t.Error("the service's at job is still queued")
	}
	if _, err := os.Lstat(filepath.Join(fx.o.AtSpool, "a0002001b2c3d4")); err != nil && fx.asRoot {
		t.Error("someone else's at job was retired")
	}
	if _, err := os.Stat(fx.host.linger); err != nil {
		t.Error("linger not restored")
	}

	// systemd: lens enabled and running from the release's unit; crond, atd
	// back; firecrawl never started.
	uid := strconv.Itoa(int(fx.acct.UID))
	for _, name := range []string{lensUnit, "crond.service", "atd.service", "user@" + uid + ".service"} {
		if u := fx.host.units[name]; u.masked || !u.active {
			t.Errorf("%s masked %v active %v", name, u.masked, u.active)
		}
	}
	if !fx.host.enabled(lensUnit) {
		t.Error("lens.service not enabled")
	}
	if fx.host.units[firecrawlUnit].active {
		t.Error("firecrawl.service started")
	}

	// Every process of the service and its subuids killed, nothing else.
	for _, p := range fx.host.procs {
		if p.PID != 1 {
			t.Errorf("process %d still running", p.PID)
		}
	}
	// The access database migrated by the release, as root over the runner.
	want := fmt.Sprintf("root lens internal migrate-access-db --app-dir %s --state-dir %s --user lens", app, fx.o.StateDir)
	if !fx.logged(want) {
		t.Errorf("no %q in\n%s", want, strings.Join(fx.host.log, "\n"))
	}
	if fi, err := os.Lstat(fx.o.StateDir); err != nil || !fi.IsDir() {
		t.Errorf("state dir: %v", err)
	}

	// Nothing planted ever ran.
	if ran, _ := filepath.Glob(fx.path("ran-as-*")); len(ran) > 0 {
		t.Errorf("planted programs ran: %v", ran)
	}
}

func (fx *fixture) logged(line string) bool {
	for _, l := range fx.host.log {
		if l == line {
			return true
		}
	}
	return false
}

// TestMigrateMovesAnOldBoxToReleaseFolders is the whole migration of an old
// box, with everything the reviews planted in it.
func TestMigrateMovesAnOldBoxToReleaseFolders(t *testing.T) {
	fx := newFixture(t)
	fx.mustRun(false)
	fx.checkMigrated()
	// The order the spec fixes: nothing stops before the new home is built,
	// lens.service is unmasked only after everything else step 10 restores
	// (the user manager, podman), then started and health-checked, and
	// enabled last, once healthy; the journal goes last.
	first := -1
	n := len(fx.host.log)
	tail := []string{"systemctl unmask -- lens.service", "systemctl daemon-reload", "systemctl start -- lens.service",
		"health", "systemctl enable -- lens.service"}
	if got := fx.host.log[n-len(tail):]; strings.Join(got, "|") != strings.Join(tail, "|") {
		t.Errorf("step 10 ends %q, want %q", got, tail)
	}
	for i, l := range fx.host.log {
		if strings.HasPrefix(l, "systemctl mask") && first < 0 {
			first = i
		}
		if (l == "systemctl start -- lens.service" || l == "systemctl unmask -- lens.service") && i < n-len(tail) {
			t.Errorf("%s at %d of %d, before the end", l, i, n)
		}
	}
	if first < 0 {
		t.Fatal("nothing masked")
	}
	if !strings.Contains(fx.out.String(), "is on the new layout") {
		t.Errorf("summary:\n%s", fx.out.String())
	}
}

// crashPoints runs a migration with nothing crashing and returns every point
// the crash hook saw, in order.
func crashPoints(t *testing.T) []string {
	t.Helper()
	fx := newFixture(t)
	fx.mustRun(false)
	return fx.host.points
}

// TestMigrateResumesAfterACrashAtEveryPoint interrupts the migration at
// every journaled point (before and after every rename, between a rename
// and its journal write, after every step), then runs --resume, which must
// finish exactly the migration an uninterrupted run makes.
func TestMigrateResumesAfterACrashAtEveryPoint(t *testing.T) {
	points := crashPoints(t)
	// Every rename is covered on both sides.
	for _, label := range []string{"swap", "legacy", "retire:old-clone", "retire:lens.rollback.", "clone", "carry:managed-files", "carry:data",
		"carry:.local", "carry:.config", "carry:.cache", "retire:legacy"} {
		var before, after bool
		for _, p := range points {
			before = before || strings.HasPrefix(p, "before "+label)
			after = after || strings.HasPrefix(p, "after "+label)
		}
		if !before || !after {
			t.Errorf("no crash point around %s in %v", label, points)
		}
	}
	if len(points) < 30 {
		t.Fatalf("only %d crash points: %v", len(points), points)
	}
	stopped := false
	for _, point := range points {
		stopped = stopped || point == "step 2 done"
		t.Run(point, func(t *testing.T) {
			fx := newFixture(t)
			fx.host.crashAt = point
			err := fx.run(false)
			if err == nil || !strings.Contains(err.Error(), "crashed at") {
				t.Fatalf("run did not crash at %s: %v", point, err)
			}
			// A plain re-run refuses: the journal says a migration is under way.
			if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "--resume") {
				t.Fatalf("re-run without --resume: %v", err)
			}
			// From the end of the stop and clear until the end, a crash
			// leaves Lens stopped.
			if stopped && point != "step 10 done" && fx.host.units[lensUnit].active {
				t.Fatal("lens.service is running after the crash")
			}
			fx.mustRun(true)
			fx.checkMigrated()
			if err := fx.run(true); err == nil || !strings.Contains(err.Error(), "no migration in progress") {
				t.Fatalf("second resume: %v", err)
			}
		})
	}
}

// TestMigrateResumesAfterARebootMidway crashes after the first carried
// folder, reboots (processes, mounts and /run gone; enabled units come up
// unless masked), and resumes. The masks and the removed legacy unit hold
// across the reboot, so neither Lens nor the service's user manager, cron
// or at starts; a login of the service's that came up anyway is killed by
// resume's stop and clear before anything else moves.
func TestMigrateResumesAfterARebootMidway(t *testing.T) {
	fx := newFixture(t)
	fx.host.crashAt = "after carry:managed-files"
	if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at") {
		t.Fatalf("did not crash: %v", err)
	}
	fx.host.reboot()
	uid := strconv.Itoa(int(fx.acct.UID))
	for _, name := range []string{lensUnit, "crond.service", "atd.service", "user@" + uid + ".service"} {
		if fx.host.units[name].active {
			t.Fatalf("%s came up after the reboot", name)
		}
	}
	fx.host.procs = append(fx.host.procs, Proc{PID: 2001, UIDs: [4]uint32{fx.acct.UID, fx.acct.UID, fx.acct.UID, fx.acct.UID}})
	fx.host.mounts = append(fx.host.mounts, fuseLine(9, fx.o.App+"/managed-files", fx.acct.UID))
	fx.mustRun(true)
	fx.checkMigrated()
	if !contains(fx.host.killed, 2001) {
		t.Error("the process that came up after the reboot was not killed")
	}
	if len(fx.host.detach) != 1 {
		t.Errorf("detached %v", fx.host.detach)
	}
}

func contains(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func fuseLine(id int, point string, uid uint32) string {
	return fmt.Sprintf("%d 22 0:%d / %s rw,nosuid,nodev - fuse.sshfs remote rw,user_id=%d,group_id=%d", 100+id, 60+id, point, uid, uid)
}

// TestMigrateDetachesTheServicesFUSEMountsTopDown: the service's FUSE
// mounts in its tree (nested ones too) are detached during the stop and
// clear, shallowest first, before anything is swapped.
func TestMigrateDetachesTheServicesFUSEMountsTopDown(t *testing.T) {
	fx := newFixture(t)
	mf := fx.o.App + "/managed-files"
	fx.mkdir(filepath.Join(mf, "outputs"))
	fx.host.mounts = []string{
		fuseLine(2, mf+"/outputs", fx.acct.UID),
		fuseLine(1, mf, fx.acct.UID),
		fuseLine(3, fx.path("opt", "lens.rollback.20261201T000000Z"), 200001),
	}
	fx.mustRun(false)
	fx.checkMigrated()
	// Shallowest first: the rollback tree's, then managed-files, whose
	// nested mount goes with it.
	want := []string{fx.path("opt", "lens.rollback.20261201T000000Z"), mf}
	if strings.Join(fx.host.detach, " ") != strings.Join(want, " ") {
		t.Errorf("detached %v, want %v", fx.host.detach, want)
	}
	if len(fx.host.mounts) != 0 {
		t.Errorf("mounts left: %v", fx.host.mounts)
	}
}

// unchanged checks that a refused migration changed nothing: the old home
// in place, no journal, no new home or clone left, no unit touched.
func (fx *fixture) unchanged() {
	t := fx.t
	t.Helper()
	if got := readString(t, filepath.Join(fx.o.App, "bin", "lens")); got != fx.canary() {
		t.Error("the old home moved")
	}
	for _, p := range []string{".lens-migrate", ".lens-new-*", ".lens-src-new-*", ".lens-retired"} {
		if m, _ := filepath.Glob(fx.path("opt", p)); len(m) > 0 {
			t.Errorf("left: %v", m)
		}
	}
	for _, l := range fx.host.log {
		if strings.HasPrefix(l, "systemctl") && !strings.HasPrefix(l, "systemctl show") {
			t.Errorf("refused migration ran %s", l)
		}
	}
	if !fx.host.units[lensUnit].active {
		t.Error("lens.service stopped")
	}
	if _, err := os.Stat(filepath.Join(fx.o.EtcUnitDir, lensUnit)); err != nil {
		t.Error("legacy unit gone")
	}
}

// TestMigratePreflightRefusesAndChangesNothing: every refusal preflight
// makes leaves the box exactly as it was, still running.
func TestMigratePreflightRefusesAndChangesNothing(t *testing.T) {
	cases := []struct {
		name  string
		setup func(fx *fixture)
		want  string
	}{
		{"bind mount on managed-files", func(fx *fixture) {
			fx.host.mounts = []string{"40 22 0:50 /data " + fx.o.App + "/managed-files rw - ext4 /dev/vdb rw"}
		}, "mount"},
		{"FUSE mount of another user on the home", func(fx *fixture) {
			fx.host.mounts = []string{fuseLine(1, fx.o.App, 4242)}
		}, "mount"},
		{"mount on a rollback tree", func(fx *fixture) {
			fx.host.mounts = []string{"40 22 0:50 / " + fx.path("opt", "lens.rollback.x") + " rw - xfs /dev/vdc rw"}
		}, "mount"},
		{"mount on the state directory", func(fx *fixture) {
			fx.host.mounts = []string{"40 22 0:50 / " + fx.o.StateDir + " rw - xfs /dev/vdc rw"}
		}, "mount"},
		{"home is root's", func(fx *fixture) { fx.host.rootUID = int(fx.acct.UID) }, "root's"},
		{"no such account", func(fx *fixture) { fx.o.User = "nolens" }, "nolens"},
		{"binary is another release", func(fx *fixture) { fx.host.selfVer = "2026.11.12.2" }, "not " + testTag},
		{"binary is another commit", func(fx *fixture) { fx.host.selfCommit = strings.Repeat("a", 40) }, "not " + testTag},
		{"tag is not layout 2", func(fx *fixture) {
			gitIn(fx.t, fx.origin, "rm", "--quiet", "deploy/layout")
			gitIn(fx.t, fx.origin, "commit", "--quiet", "-m", "old")
			gitIn(fx.t, fx.origin, "tag", "-a", "v2026.12.21.2", "-m", "old")
			fx.o.Tag = "v2026.12.21.2"
			fx.host.selfVer = "2026.12.21.2"
			fx.host.selfCommit = gitIn(fx.t, fx.origin, "rev-parse", "HEAD")
		}, "not a layout-2 release"},
		{"tag missing", func(fx *fixture) { fx.o.Tag = "v2026.12.21.9" }, "not in"},
		{"not a tag", func(fx *fixture) { fx.o.Tag = "main" }, "not a release tag"},
		{"no target", func(fx *fixture) { fx.o.Tag = "" }, "exactly one"},
		{"home is a symlink", func(fx *fixture) {
			if err := os.Rename(fx.o.App, fx.path("opt", "real")); err != nil {
				fx.t.Fatal(err)
			}
			if err := os.Symlink("real", fx.o.App); err != nil {
				fx.t.Fatal(err)
			}
		}, "not a directory"},
		{"lock held", func(fx *fixture) {
			release, err := lockDeploy(fx.o.DeployTmp, os.Geteuid())
			if err != nil {
				fx.t.Fatal(err)
			}
			fx.t.Cleanup(release)
		}, "another deploy"},
		{"leftover from an earlier run is swept", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			if tc.setup == nil {
				// A run that died before its journal leaves only root's own
				// build folders: the next run sweeps them and migrates.
				fx.mkdir(fx.path("opt", ".lens-new-abc123", "releases"))
				fx.mkdir(fx.path("opt", ".lens-src-new-abc123"))
				fx.mustRun(false)
				fx.checkMigrated()
				return
			}
			tc.setup(fx)
			err := fx.run(false)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if tc.name == "home is a symlink" {
				return // the home is the link: nothing else to compare
			}
			fx.unchanged()
		})
	}
}

// TestMigrateCarriesOnlyTheServicesOwnDirectories: a carried name that is a
// symlink (to /etc, say) or a file is never followed or moved: it stays in
// the legacy tree, an empty folder takes its place and the operator is told.
func TestMigrateCarriesOnlyTheServicesOwnDirectories(t *testing.T) {
	fx := newFixture(t)
	if err := os.RemoveAll(filepath.Join(fx.o.App, "managed-files")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fx.path("etc"), filepath.Join(fx.o.App, "managed-files")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(fx.o.App, ".local")); err != nil {
		t.Fatal(err)
	}
	fx.write(filepath.Join(fx.o.App, ".local"), "a file", 0o644)
	fx.write(fx.path("etc", "keep"), "root's", 0o644)
	if err := fx.run(false); err != nil {
		t.Fatalf("%v\n%s", err, fx.err.String())
	}
	for _, name := range []string{"managed-files", ".local"} {
		fi, err := os.Lstat(filepath.Join(fx.o.App, name))
		if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			t.Errorf("%s in the new home: %v %v", name, fi, err)
		}
		if !strings.Contains(fx.out.String(), name+" in the legacy home was") {
			t.Errorf("operator not told about %s:\n%s", name, fx.out.String())
		}
	}
	if got := readString(t, fx.path("etc", "keep")); got != "root's" {
		t.Error("the link target was touched")
	}
	legacy := filepath.Join(fx.retired(), "lens.legacy-20261221T100000Z")
	if target, err := os.Readlink(filepath.Join(legacy, "managed-files")); err != nil || target != fx.path("etc") {
		t.Errorf("the planted link was not retired with the legacy home: %q %v", target, err)
	}
	if _, err := os.Stat(filepath.Join(fx.path("etc"), "legacy-cli")); err == nil {
		t.Error("legacy CLI files were copied through the link")
	}
}

// TestMigrateStopsWithoutAUsableEnvAndResumesAfterEnvEdit: a legacy .env
// that is a symlink (to /etc/shadow, say) is refused by the service's read,
// so there is no usable configuration: migration stops at step 6 with Lens
// stopped on the new layout. The operator writes .env with lens env edit
// and resumes; resume never rewrites that .env.
func TestMigrateStopsWithoutAUsableEnvAndResumesAfterEnvEdit(t *testing.T) {
	fx := newFixture(t)
	env := filepath.Join(fx.o.App, ".env")
	if err := os.Remove(env); err != nil {
		t.Fatal(err)
	}
	fx.write(fx.path("etc", "shadow"), "root:$6$secret:::\n", 0o600)
	if err := os.Symlink(fx.path("etc", "shadow"), env); err != nil {
		t.Fatal(err)
	}
	err := fx.run(false)
	if err == nil || !strings.Contains(err.Error(), "lens env edit") || !strings.Contains(err.Error(), "--resume") {
		t.Fatalf("err = %v", err)
	}
	if fx.host.units[lensUnit].active {
		t.Fatal("lens.service started without a .env")
	}
	j, lerr := journalStore{dir: fx.path("opt", ".lens-migrate"), uid: os.Geteuid()}.load()
	if lerr != nil || j.Step != 5 {
		t.Fatalf("journal step %v (%v)", j, lerr)
	}
	// Nothing of /etc/shadow reached root's files.
	for _, p := range []string{filepath.Join(fx.o.App, ".env.rejected"), filepath.Join(fx.o.App, ".env.shared")} {
		if raw, err := os.ReadFile(p); err == nil && strings.Contains(string(raw), "secret") {
			t.Errorf("%s holds the link target's content", p)
		}
	}
	// lens env edit, then resume.
	edited := "OPENROUTER_API_KEY='sk-or-edited'\n"
	if err := testWriteConfig(env, []byte(edited), int(fx.acct.GID)); err != nil {
		t.Fatal(err)
	}
	fx.mustRun(true)
	if got := readString(t, env); got != edited {
		t.Errorf(".env rewritten by resume: %q", got)
	}
	if !fx.host.units[lensUnit].active {
		t.Error("lens.service not started")
	}
}

// TestMigrateRefusesADatabaseLeftInARetiredTree: a database setting in
// .env that resolves under the old home outside managed-files/ would leave
// the database in a retired tree. Preflight reads .env as the service and
// refuses before anything changes, with the fix for the old box. (A
// database path in .env.shared is read by nothing and is not carried:
// TestMigrateCarriesNoDatabasePathIntoEnvShared.)
func TestMigrateRefusesADatabaseLeftInARetiredTree(t *testing.T) {
	fx := newFixture(t)
	path := filepath.Join(fx.o.App, ".env")
	fx.write(path, "OPENROUTER_API_KEY=k\nLENS_ACCESS_DB=sub/../shadow\n", 0o644)
	fx.ownLegacy(path)
	err := fx.run(false)
	if err == nil || !strings.Contains(err.Error(), "LENS_ACCESS_DB") || !strings.Contains(err.Error(), "Nothing changed") ||
		!strings.Contains(err.Error(), filepath.Join(fx.o.App, "managed-files")) {
		t.Fatalf("err = %v", err)
	}
	fx.unchanged()
}

// TestMigrateCarriesNoDatabasePathIntoEnvShared: lens serve's unit and
// Lens's commands load only .env, and the access database step reads and
// rewrites only .env, so a database path in .env.shared is read by nothing
// and, carried, would be left naming a database step 8 moved. It is not
// carried (listed in .env.rejected with the reason), wherever it points,
// and it never stops the migration; the rest of the file is carried, and
// step 8 moves the database .env names.
func TestMigrateCarriesNoDatabasePathIntoEnvShared(t *testing.T) {
	for _, value := range []string{"data/access.db", "/opt/lens/data/access.db", "sub/../shadow"} {
		t.Run(value, func(t *testing.T) {
			fx := newFixture(t)
			path := filepath.Join(fx.o.App, ".env.shared")
			fx.write(path, "SCRAPER_VERBOSE=1\nLENS_ACCESS_DB="+value+"\nLENS_API_TOKEN_DB=/var/lib/lens/api_tokens.db\nLENS_APP_USER=root\n", 0o644)
			fx.ownLegacy(path)
			fx.mustRun(false)
			fx.checkMigrated()
			if got := readString(t, path); got != "SCRAPER_VERBOSE='1'\n" {
				t.Errorf(".env.shared = %q", got)
			}
			rejected := readString(t, filepath.Join(fx.o.App, ".env.rejected"))
			for _, key := range []string{"LENS_ACCESS_DB", "LENS_API_TOKEN_DB"} {
				if !strings.Contains(rejected, ".env.shared: "+key+" (Lens reads it only from .env") {
					t.Errorf(".env.rejected lacks %s:\n%s", key, rejected)
				}
			}
			want := fmt.Sprintf("root lens internal migrate-access-db --app-dir %s --state-dir %s --user lens", fx.o.App, fx.o.StateDir)
			if !slices.Contains(fx.host.log, want) {
				t.Errorf("step 8 did not run")
			}
		})
	}
}

// TestMigrateStopsOnADatabaseLeftInARetiredTreeAfterTheSwap: the service
// can still change its files between preflight and the stop. Step 6 checks
// .env again and stops with the way on, and resume, once the operator has
// moved the database and written the new file with the command it printed,
// carries on without rereading the legacy one's setting. The mv it prints
// names where the database is now: in the legacy home, or, for data/,
// .local/, .config/ and .cache/, which step 5 carried, in the new one.
func TestMigrateStopsOnADatabaseLeftInARetiredTreeAfterTheSwap(t *testing.T) {
	mvFrom := regexp.MustCompile(`mv (\S+) \S+/\)`)
	for _, rel := range []string{"shadow", "data/other.db", ".local/share/x.db"} {
		t.Run(rel, func(t *testing.T) {
			fx := newFixture(t)
			fx.host.crashAt = "step 2 done"
			if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at") {
				t.Fatalf("run did not crash: %v", err)
			}
			db := filepath.Join(fx.o.App, rel)
			fx.write(db, "sqlite", 0o600)
			fx.ownLegacy(db)
			path := filepath.Join(fx.o.App, ".env")
			fx.write(path, "OPENROUTER_API_KEY=k\nLENS_ACCESS_DB=sub/../"+rel+"\n", 0o644)
			fx.ownLegacy(path)
			err := fx.run(true)
			for _, want := range []string{"LENS_ACCESS_DB", "migrate-layout --resume", filepath.Join(fx.o.App, "managed-files"), "mv "} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("err lacks %q: %v", want, err)
				}
			}
			if _, err := os.Lstat(path); err == nil {
				t.Fatalf("%s was written", path)
			}
			m := mvFrom.FindStringSubmatch(err.Error())
			if m == nil {
				t.Fatalf("no mv in: %v", err)
			}
			if got := readString(t, m[1]); got != "sqlite" {
				t.Fatalf("the mv source %s is not the database: %q", m[1], got)
			}
			// The operator's move, then the new file with the printed
			// command, whose editor writes the moved path.
			moved := filepath.Join(fx.o.App, "managed-files", filepath.Base(rel))
			if err := os.Rename(m[1], moved); err != nil {
				t.Fatal(err)
			}
			fx.runPrinted(err, ".env", func(string) string {
				return "OPENROUTER_API_KEY='k'\nLENS_ACCESS_DB=" + moved + "\n"
			})
			fx.mustRun(true)
		})
	}
}

// TestMigrateHealthFailureLeavesLensStoppedForResume: Lens failing its
// health check after the move never brings back the legacy tree: Lens is
// stopped, the journal stays, and resume starts it again.
func TestMigrateHealthFailureLeavesLensStoppedForResume(t *testing.T) {
	fx := newFixture(t)
	fx.host.healthy = false
	err := fx.run(false)
	// The hint names the binary running, not /usr/local/bin/lens: until
	// step 5 that is the old release, which has no migrate-layout.
	if err == nil || !strings.Contains(err.Error(), "/health") ||
		!strings.Contains(err.Error(), fx.download+" migrate-layout --resume") {
		t.Fatalf("err = %v", err)
	}
	if err := fx.run(false); err == nil || !strings.Contains(err.Error(), fx.download+" migrate-layout --resume") {
		t.Fatalf("a second run without --resume: %v", err)
	}
	if fx.host.units[lensUnit].active {
		t.Error("an unhealthy lens.service was left running")
	}
	// Masked again, so neither a reboot nor lens start brings up a Lens the
	// migration has not finished with.
	if !fx.host.units[lensUnit].masked {
		t.Error("lens.service was left unmasked")
	}
	fx.host.reboot()
	if fx.host.units[lensUnit].active {
		t.Error("lens.service came up at boot before the migration finished")
	}
	if _, err := os.Stat(fx.path("opt", ".lens-migrate", JournalName)); err != nil {
		t.Errorf("journal gone: %v", err)
	}
	fx.host.healthy = true
	fx.mustRun(true)
	fx.checkMigrated()
}

// TestMigrateRetiresAForeignStateDirectory: a stray non-directory at
// /var/lib/lens (a file, which no database is in) is retired on its
// filesystem, never chowned, and a fresh one made. A directory or link
// that is not the service's stops instead
// (TestMigrateStopsAtAStateDirectoryThatIsNotTheServices).
func TestMigrateRetiresAForeignStateDirectory(t *testing.T) {
	fx := newFixture(t)
	fx.write(fx.o.StateDir, "not a directory", 0o644)
	fx.mustRun(false)
	fx.checkMigrated()
	if got := readString(t, filepath.Join(fx.path("var", "lib", ".lens-retired", "20261221T100000Z"), "lens")); got != "not a directory" {
		t.Errorf("foreign state dir not retired: %q", got)
	}
}

// TestMigrateFromSourceBuildsInTheFreshClone: --from-source builds origin's
// default branch in the fresh root-only clone, never in the old one, stamped
// as scripts/version.sh stamps a source build: the tag's version without its
// v on a tagged commit, and <version>+<n>.g<sha> past it, which
// lens_release_older reads (git describe's v2026.12.21.1-1-g<sha> it reads
// as unstamped, skipping a later update's downgrade check).
func TestMigrateFromSourceBuildsInTheFreshClone(t *testing.T) {
	for _, ahead := range []bool{false, true} {
		t.Run(map[bool]string{false: "tagged", true: "past the tag"}[ahead], func(t *testing.T) {
			fx := newFixture(t)
			fx.o.Tag, fx.o.FromSource = "", true
			want := strings.TrimPrefix(testTag, "v")
			if ahead {
				fx.write(filepath.Join(fx.origin, "NOTES"), "after the release\n", 0o644)
				gitIn(t, fx.origin, "add", "-A")
				gitIn(t, fx.origin, "commit", "--quiet", "-m", "after")
				fx.commit = gitIn(t, fx.origin, "rev-parse", "HEAD")
				fx.host.selfCommit = fx.commit
				want += "+1.g" + fx.commit[:12]
			}
			fx.mustRun(false)
			id := "src-" + fx.commit[:12] + "-20261221T100000Z"
			if got, err := os.Readlink(filepath.Join(fx.o.App, "current")); err != nil || got != "releases/"+id {
				t.Fatalf("current -> %q (%v)", got, err)
			}
			if got := readString(t, filepath.Join(fx.o.App, "releases", id, "bin", "lens")); !strings.Contains(got, "built "+fx.commit) {
				t.Errorf("release binary = %q", got)
			}
			if !fx.logged("build " + fx.commit + " " + want) {
				t.Errorf("want build %s %s; build log:\n%s", fx.commit[:12], want, strings.Join(fx.host.log, "\n"))
			}
		})
	}
}

// TestOptionsFromEnv: root's paths come from the operator's environment,
// cleaned; a relative one is refused.
func TestOptionsFromEnv(t *testing.T) {
	env := map[string]string{"LENS_APP_DIR": "/opt/lens/", "LENS_APP_USER": "svc"}
	o, err := OptionsFromEnv(func(k string) string { return env[k] })
	if err != nil || o.App != "/opt/lens" || o.User != "svc" || o.Src != "/opt/lens-src" || o.StateDir != "/var/lib/lens" {
		t.Fatalf("%+v %v", o, err)
	}
	env["LENS_SRC_DIR"] = "lens-src"
	if _, err := OptionsFromEnv(func(k string) string { return env[k] }); err == nil {
		t.Fatal("relative path accepted")
	}
}

// A .env root wrote (root 0600, one link: Codex round 3) is read by root
// itself, through the pinned legacy home (exception d), since the service
// cannot read it; a hard link to a root file is not root-written and goes
// through the service, which cannot read it, so migration stops for lens
// env edit. Real ownership: root only.
func TestMigrateReadsARootWrittenEnvOnlyWhenItIsOneLink(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: files of root's in a home nobody owns")
	}
	t.Run("root 0600 .env", func(t *testing.T) {
		fx := newFixture(t)
		env := filepath.Join(fx.o.App, ".env")
		if err := os.Chown(env, 0, 0); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(env, 0o600); err != nil {
			t.Fatal(err)
		}
		fx.mustRun(false)
		fx.checkMigrated()
		if fx.logged("service internal export-config -- " + filepath.Join(fx.path("opt"), "lens.legacy-20261221T100000Z", ".env")) {
			t.Error("a root-written .env was handed to the service")
		}
	})
	t.Run("hard link to a root file", func(t *testing.T) {
		fx := newFixture(t)
		env := filepath.Join(fx.o.App, ".env")
		secret := fx.path("etc", "secret")
		fx.write(secret, "OPENROUTER_API_KEY=root-only\n", 0o600)
		if err := os.Remove(env); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(secret, env); err != nil {
			t.Fatal(err)
		}
		err := fx.run(false)
		if err == nil || !strings.Contains(err.Error(), "lens env edit") {
			t.Fatalf("err = %v", err)
		}
		if raw, err := os.ReadFile(filepath.Join(fx.o.App, ".env.rejected")); err == nil && strings.Contains(string(raw), "root-only") {
			t.Error("the linked file's content reached root's files")
		}
	})
}

// TestMigrateResumesAfterACrashMakingAServiceFolder: a service folder the
// migration makes (one missing from the legacy home, /var/lib/lens) is
// made under a temporary name, given to the service and only then renamed
// into place, so a crash at any point inside that leaves either nothing or
// a leftover resume clears: never a root-owned folder at the real name,
// which resume would refuse (in the home) or retire (/var/lib/lens).
func TestMigrateResumesAfterACrashMakingAServiceFolder(t *testing.T) {
	newMissing := func(t *testing.T) *fixture {
		fx := newFixture(t)
		if err := os.RemoveAll(filepath.Join(fx.o.App, ".cache")); err != nil {
			t.Fatal(err)
		}
		return fx
	}
	fx := newMissing(t)
	fx.mustRun(false)
	var points []string
	for _, p := range fx.host.points {
		for _, prefix := range []string{"mkdir ", "chown ", "made "} {
			if strings.HasPrefix(p, prefix) {
				points = append(points, p)
			}
		}
	}
	for _, want := range []string{"mkdir .cache", "chown .cache", "mkdir lens", "chown lens"} {
		if !slices.Contains(points, want) {
			t.Fatalf("no crash point %q in %v", want, points)
		}
	}
	for _, point := range points {
		t.Run(point, func(t *testing.T) {
			fx := newMissing(t)
			fx.host.crashAt = point
			if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at") {
				t.Fatalf("run did not crash at %s: %v", point, err)
			}
			fx.mustRun(true)
			for _, dir := range []string{filepath.Join(fx.o.App, ".cache"), fx.o.StateDir} {
				fi, err := os.Lstat(dir)
				if err != nil || !fi.IsDir() {
					t.Fatalf("%s: %v", dir, err)
				}
				if st := fi.Sys().(*syscall.Stat_t); st.Uid != fx.acct.UID || st.Gid != fx.acct.GID {
					t.Errorf("%s is %d:%d, not the service's", dir, st.Uid, st.Gid)
				}
			}
			for _, parent := range []string{fx.o.App, filepath.Dir(fx.o.StateDir)} {
				entries, err := os.ReadDir(parent)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range entries {
					if strings.HasSuffix(e.Name(), ".lens-new") || e.Name() == ".lens-retired" && parent != fx.o.App {
						t.Errorf("left in %s: %s", parent, e.Name())
					}
				}
			}
		})
	}
}

// TestMigrateRetiresSpoolsOnlyOnceNothingOfTheServiceRuns: crond and atd
// stopping leaves their children and every other process of the service
// alive until the kill, and any of them can still write a crontab or queue
// an at job (crontab and at are setuid). The spools are retired after the
// last process is gone, so nothing written before the kill survives into
// the crond and atd step 10 starts again.
func TestMigrateRetiresSpoolsOnlyOnceNothingOfTheServiceRuns(t *testing.T) {
	fx := newFixture(t)
	cron := filepath.Join(fx.o.CronSpool, "lens")
	at := filepath.Join(fx.o.AtSpool, "a0003001b2c3d5")
	fx.host.onKill = func(Proc) {
		if _, err := os.Lstat(cron); err == nil {
			return
		}
		fx.write(cron, "* * * * * /opt/lens/managed-files/p.sh\n", 0o600)
		fx.write(at, "#!/bin/sh\n/opt/lens/managed-files/p.sh\n", 0o700)
		if fx.asRoot {
			for _, p := range []string{cron, at} {
				if err := os.Lchown(p, int(fx.acct.UID), int(fx.acct.GID)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	fx.mustRun(false)
	fx.checkMigrated()
	for _, p := range []string{cron, at} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s, written while a process of the service still ran, is still live", p)
		}
	}
}

// TestMigratePreflightSeesMountsBehindARootSymlink: mountinfo names mounts by
// resolved path, and /opt may be a symlink root owns (/opt to /srv/opt). A
// mount on the home's managed-files, the state directory or the home itself,
// named by its resolved path, is refused before anything changes.
func TestMigratePreflightSeesMountsBehindARootSymlink(t *testing.T) {
	for name, point := range map[string]func(srvOpt string, fx *fixture) string{
		"managed-files": func(srvOpt string, _ *fixture) string { return srvOpt + "/lens/managed-files" },
		"home":          func(srvOpt string, _ *fixture) string { return srvOpt + "/lens" },
		"rollback tree": func(srvOpt string, _ *fixture) string { return srvOpt + "/lens.rollback.20261201T000000Z" },
		"state":         func(_ string, fx *fixture) string { return fx.path("srv", "var-lib") + "/lens" },
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t)
			srvOpt := fx.path("srv", "opt")
			fx.mkdir(fx.path("srv"))
			if err := os.Rename(fx.path("opt"), srvOpt); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(srvOpt, fx.path("opt")); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Dir(fx.o.StateDir), fx.path("srv", "var-lib")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(fx.path("srv", "var-lib"), filepath.Dir(fx.o.StateDir)); err != nil {
				t.Fatal(err)
			}
			fx.host.mounts = []string{"40 22 0:50 / " + point(srvOpt, fx) + " rw - xfs /dev/vdb rw"}
			err := fx.run(false)
			if err == nil || !strings.Contains(err.Error(), "mount") || !strings.Contains(err.Error(), "nothing changed") {
				t.Fatalf("err = %v", err)
			}
			if fx.host.units[lensUnit].masked || !fx.host.units[lensUnit].active {
				t.Error("lens.service was stopped or masked before the refusal")
			}
			if _, err := os.Lstat(filepath.Join(srvOpt, ".lens-migrate", JournalName)); err == nil {
				t.Error("a journal was written")
			}
		})
	}
}

// TestMigratePreflightRefusesWhatStep6CouldNotCarry: everything step 6
// would stop on in .env or .env.shared (a file that does not parse, a value
// no form writes so systemd, the shell and dotenv agree) stops preflight
// instead, while Lens still runs and nothing has changed.
func TestMigratePreflightRefusesWhatStep6CouldNotCarry(t *testing.T) {
	cases := []struct{ name, file, body, want string }{
		{"invalid UTF-8 in .env.shared", ".env.shared", "SCRAPER_VERBOSE=1\n# caf\xe9\n", "does not parse"},
		{"invalid UTF-8 in .env", ".env", "OPENROUTER_API_KEY=k\n# caf\xe9\n", "does not parse"},
		{"unwritable value", ".env", "OPENROUTER_API_KEY=k\nLENS_ACCESS_DB=\"/srv/it's\\\\x/access.db\"\n", "cannot write it"},
		{"unwritable value in .env.shared", ".env.shared", "SCRAPER_VERBOSE=\"it's $x\"\n", "cannot write it"},
		// Lens's .env reader expands ${USER} even in single quotes and
		// systemd does not: lens access would edit another database than
		// lens serve uses.
		{"interpolation", ".env", "OPENROUTER_API_KEY=k\nLENS_ACCESS_DB='/var/lib/lens/${USER}.db'\n", "a ${...}"},
		// dotenv skips a statement it cannot parse without an error (an
		// unclosed quote swallows the lines after it), so this is refused
		// by line, not carried with the settings missing.
		{"unclosed quote in .env", ".env", "OPENROUTER_API_KEY=k\nAUTH_SIGNING_PUBKEY='abc\nSCRAPER_VERBOSE=1\n", "line 2 does not parse"},
		{"unclosed quote in .env.shared", ".env.shared", "SCRAPER_VERBOSE=\"1\n", "line 1 does not parse"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			path := filepath.Join(fx.o.App, tc.file)
			fx.write(path, tc.body, 0o644)
			fx.ownLegacy(path)
			err := fx.run(false)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "Nothing changed") {
				t.Fatalf("err = %v", err)
			}
			fx.unchanged()
		})
	}
}

// TestMigrateDoesNotStopOnAnOptionalFileTheServiceBrokeAfterPreflight: a
// .env.shared the service broke between preflight and the stop can no longer
// be fixed where step 6 reads it. It is optional, so it is not carried
// (listed in .env.rejected, with a note on how to write it) instead of
// stopping every resume on it.
func TestMigrateDoesNotStopOnAnOptionalFileTheServiceBrokeAfterPreflight(t *testing.T) {
	fx := newFixture(t)
	fx.host.crashAt = "step 2 done"
	if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at") {
		t.Fatalf("run did not crash: %v", err)
	}
	path := filepath.Join(fx.o.App, ".env.shared")
	fx.write(path, "SCRAPER_VERBOSE=1\n# caf\xe9\n", 0o644)
	fx.ownLegacy(path)
	fx.mustRun(true)
	// Finished: Lens up, the journal retired.
	if !fx.host.units[lensUnit].active {
		t.Error("lens.service is not running")
	}
	if _, err := os.Stat(fx.path("opt", ".lens-migrate", JournalName)); err == nil {
		t.Error("the journal is still there")
	}
	if _, err := os.Lstat(path); err == nil {
		t.Errorf("%s was written", path)
	}
	rejected, err := os.ReadFile(filepath.Join(fx.o.App, ".env.rejected"))
	if err != nil || !strings.Contains(string(rejected), ".env.shared: the whole file (.env.shared does not parse") {
		t.Errorf(".env.rejected: %q %v", rejected, err)
	}
	if !strings.Contains(fx.out.String()+fx.err.String(), ".env.shared was not carried") ||
		!strings.Contains(fx.out.String()+fx.err.String(), "with: sudo lens env edit "+path) {
		t.Errorf("no note naming lens env edit %s:\n%s", path, fx.out.String())
	}
}

// TestMigrateResumeTurnsOffALingerTurnedOnSinceTheFirstRun: linger was off
// when the migration started, so the journal says so, and someone turned it
// on before --resume. Resume turns it off again (a lingering user manager
// would start the service's processes) instead of stopping on "linger is
// still on" at every resume, and step 10 leaves it as it was before the
// migration: off.
func TestMigrateResumeTurnsOffALingerTurnedOnSinceTheFirstRun(t *testing.T) {
	fx := newFixture(t)
	if err := os.Remove(fx.host.linger); err != nil {
		t.Fatal(err)
	}
	fx.host.crashAt = "masked " + lensUnit
	if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at") {
		t.Fatalf("did not crash: %v", err)
	}
	if err := os.WriteFile(fx.host.linger, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	fx.mustRun(true)
	if !fx.host.units[lensUnit].active {
		t.Error("lens.service is not running")
	}
	if _, err := os.Stat(fx.path("opt", ".lens-migrate", JournalName)); err == nil {
		t.Error("the journal is still there")
	}
	if _, err := os.Lstat(fx.host.linger); err == nil {
		t.Error("linger is on; it was off before the migration")
	}
}

// TestMigrateResumeRefusesAnOperatorEnvThatDoesNotParse: a .env the
// operator wrote with lens env edit after step 6 stopped is checked before
// resume carries on, a statement the parser skips included: systemd would
// start Lens without that setting.
func TestMigrateResumeRefusesAnOperatorEnvThatDoesNotParse(t *testing.T) {
	fx := newFixture(t)
	fx.host.crashAt = "step 2 done"
	if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at") {
		t.Fatalf("run did not crash: %v", err)
	}
	path := filepath.Join(fx.o.App, ".env")
	fx.write(path, "OPENROUTER_API_KEY=k\nLENS_ACCESS_DB=sub/../shadow\n", 0o644)
	fx.ownLegacy(path)
	if err := fx.run(true); err == nil || !strings.Contains(err.Error(), "LENS_ACCESS_DB") {
		t.Fatalf("resume did not stop at step 6: %v", err)
	}
	if err := testWriteConfig(path, []byte("OPENROUTER_API_KEY='k\nLENS_ACCESS_DB=/var/lib/lens/access.db\n"), int(fx.acct.GID)); err != nil {
		t.Fatal(err)
	}
	if err := fx.run(true); err == nil || !strings.Contains(err.Error(), "line 1 does not parse") || !strings.Contains(err.Error(), "lens env edit") {
		t.Fatalf("resume took a .env that does not parse: %v", err)
	}
	if err := testWriteConfig(path, []byte("OPENROUTER_API_KEY='k'\nLENS_ACCESS_DB=/var/lib/lens/access.db\n"), int(fx.acct.GID)); err != nil {
		t.Fatal(err)
	}
	fx.mustRun(true)
}

// TestMigratePreflightRefusesAServiceMountOverWhatItReads: preflight reads
// the home itself, .env and .env.shared as root before step 2 detaches the
// service's FUSE mounts, so a mount of the service's there would have its
// own daemon answer root (hang, fail, or fake a root-written .env). It is
// refused, by its path, with nothing changed. A mount inside one of the
// service's carried folders (podman's storage, managed-files) is not read
// by root and is detached in step 2, as before.
func TestMigratePreflightRefusesAServiceMountOverWhatItReads(t *testing.T) {
	for _, rel := range []string{"", ".env", ".env.shared", "config.json", "bin"} {
		t.Run("/"+rel, func(t *testing.T) {
			fx := newFixture(t)
			point := filepath.Join(fx.o.App, rel)
			fx.host.mounts = []string{fuseLine(1, point, fx.acct.UID)}
			err := fx.run(false)
			if err == nil || !strings.Contains(err.Error(), "FUSE mounts cover what migration reads") ||
				!strings.Contains(err.Error(), "("+point+")") || !strings.Contains(err.Error(), "nothing changed") {
				t.Fatalf("err = %v", err)
			}
			fx.unchanged()
		})
	}
	t.Run("inside a carried folder", func(t *testing.T) {
		fx := newFixture(t)
		point := filepath.Join(fx.o.App, ".local", "share", "containers", "storage", "overlay", "x", "merged")
		fx.mkdir(point)
		fx.host.mounts = []string{fuseLine(1, point, fx.acct.UID), fuseLine(2, filepath.Join(fx.o.App, "managed-files"), fx.acct.UID)}
		fx.mustRun(false)
		fx.checkMigrated()
	})
}

// unit is the release's unit for the fixture's home, run as user.
func (fx *fixture) unit(user string) string {
	group := strconv.FormatUint(uint64(fx.acct.GID), 10)
	if g, err := osuser.LookupGroupId(group); err == nil {
		group = g.Name
	}
	return "[Unit]\nDescription=Lens (layout 2)\n[Service]\nUser=" + user + "\nGroup=" + group +
		"\nWorkingDirectory=" + fx.o.App + "\nEnvironmentFile=" + fx.o.App + "/.env\nExecStart=" + fx.o.App +
		"/bin/lens serve --addr 127.0.0.1:8808\nReadWritePaths=" + fx.o.App + " " + fx.o.StateDir + "\n"
}

// TestMigratePreflightRefusesAHomeOrAccountTheUnitDoesNotName: step 10
// installs the release's unit unchanged, so a LENS_APP_DIR or LENS_APP_USER
// it does not name is refused before anything changes, never found out
// after the legacy home is retired.
func TestMigratePreflightRefusesAHomeOrAccountTheUnitDoesNotName(t *testing.T) {
	fx := newFixture(t)
	fx.write(filepath.Join(fx.origin, "deploy", "lens-layout2.service"), fx.unit("someone-else"), 0o644)
	gitIn(t, fx.origin, "commit", "--quiet", "-am", "a unit for another account")
	gitIn(t, fx.origin, "tag", "-f", "-a", testTag, "-m", "lens "+testTag)
	fx.commit = gitIn(t, fx.origin, "rev-parse", "HEAD")
	fx.host.selfCommit = fx.commit
	err := fx.run(false)
	if err == nil || !strings.Contains(err.Error(), "User=someone-else, not "+fx.o.User) || !strings.Contains(err.Error(), "nothing changed") {
		t.Fatalf("err = %v", err)
	}
	fx.unchanged()
}

// TestTheShippedUnitPassesTheDefaultHomeAndAccount: the real
// deploy/lens-layout2.service names the defaults checkUnit compares with.
func TestTheShippedUnitPassesTheDefaultHomeAndAccount(t *testing.T) {
	o, err := OptionsFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	m := &Migrator{o: o, acct: runner.Account{Name: "lens", GID: 4294967290}}
	// The group's name: lens, as bootstrap creates it (no such gid here,
	// so checkUnit falls back to the number; give it the name instead).
	raw := readString(t, filepath.Join("..", "..", "deploy", "lens-layout2.service"))
	path := filepath.Join(t.TempDir(), "unit")
	if err := os.WriteFile(path, []byte(strings.Replace(raw, "Group=lens", "Group=4294967290", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, "Group=lens\n") {
		t.Fatal("the shipped unit does not say Group=lens")
	}
	if err := m.checkUnit(path); err != nil {
		t.Fatal(err)
	}
}

// TestMigrateResumeRemedyItPrintsFixesTheFile: for each thing resume
// refuses in a .env or .env.shared the operator wrote after step 6 stopped
// (a byte-order mark, a key migration does not carry, a bare key, a
// statement not in step 6's form), the command it prints, run as printed
// (the real lens env edit, with an editor that makes the fix and, like vim
// on a file that had one, writes a byte-order mark back), fixes the file,
// and the next --resume finishes with the file as edited.
func TestMigrateResumeRemedyItPrintsFixesTheFile(t *testing.T) {
	const bom = "\xef\xbb\xbf"
	for _, name := range []string{".env", ".env.shared"} {
		head := "OPENROUTER_API_KEY='k'\n"
		if name == ".env.shared" {
			head = "SCRAPER_VERBOSE='1'\n"
		}
		for _, c := range []struct {
			what, body, want string
			fix              func(string) string
		}{
			{"byte-order mark", bom + head + "NO_PROXY='a'\n", "byte-order mark", func(s string) string { return bom + s }},
			{"a key migration does not carry", head + "LD_PRELOAD='/tmp/x.so'\n", "sets LD_PRELOAD",
				func(s string) string { return strings.Replace(s, "LD_PRELOAD='/tmp/x.so'\n", "", 1) }},
			{"bare key", head + "NO_PROXY\n", "NO_PROXY has no value",
				func(s string) string { return strings.Replace(s, "NO_PROXY\n", "NO_PROXY='a'\n", 1) }},
			{"export", head + "export NO_PROXY='a'\n", "NO_PROXY is not written the way",
				func(s string) string { return strings.Replace(s, "export ", "", 1) }},
		} {
			t.Run(name+" "+c.what, func(t *testing.T) {
				fx := newFixture(t)
				fx.host.crashAt = "step 5 done"
				if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at") {
					t.Fatalf("run did not crash: %v", err)
				}
				path := filepath.Join(fx.o.App, name)
				if err := testWriteConfig(path, []byte(c.body), int(fx.acct.GID)); err != nil {
					t.Fatal(err)
				}
				err := fx.run(true)
				if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "--resume") {
					t.Fatalf("resume: %v", err)
				}
				fx.runPrinted(err, name, c.fix)
				fx.mustRun(true)
				want := head + "NO_PROXY='a'\n"
				if c.what == "a key migration does not carry" {
					want = head
				}
				if got := readString(t, path); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
				if !fx.host.units[lensUnit].active {
					t.Error("lens.service is not running")
				}
				if _, err := os.Stat(fx.path("opt", ".lens-migrate", JournalName)); err == nil {
					t.Error("the journal is still there")
				}
			})
		}
	}
}

// TestMigrateResumeRemedyForALinkWorks: a link (or other non-file) where
// resume expects a file root wrote cannot be fixed with lens env edit or
// lens config edit, which refuse a link; resume prints a move aside, and
// after it step 6 writes the file from the old home's.
func TestMigrateResumeRemedyForALinkWorks(t *testing.T) {
	mv := regexp.MustCompile(`sudo mv -- (\S+) (\S+), then run migrate-layout --resume`)
	for _, name := range []string{".env", ".env.shared", "config.json"} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t)
			fx.host.crashAt = "step 5 done"
			if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at") {
				t.Fatalf("run did not crash: %v", err)
			}
			path := filepath.Join(fx.o.App, name)
			target := filepath.Join(t.TempDir(), name)
			if err := testWriteConfig(target, []byte("{}\n"), int(fx.acct.GID)); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			err := fx.run(true)
			m := mv.FindStringSubmatch(fmt.Sprint(err))
			if m == nil || m[1] != path {
				t.Fatalf("no move aside for %s in: %v", path, err)
			}
			if err := os.Rename(m[1], m[2]); err != nil {
				t.Fatal(err)
			}
			fx.mustRun(true)
			fx.checkMigrated()
		})
	}
}

// TestMigrateResumeChecksTheDatabasePathsOfAnOperatorEnv: a .env the
// operator wrote after step 6 stopped gets step 6's database checks before
// resume carries on: a path left in the home outside managed-files/ is
// refused, and the legacy default spelled relative (step 8 would read it as
// a custom path and leave the database where it is) is refused with the
// line to write instead.
func TestMigrateResumeChecksTheDatabasePathsOfAnOperatorEnv(t *testing.T) {
	fx := newFixture(t)
	fx.host.crashAt = "step 2 done"
	if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at") {
		t.Fatalf("run did not crash: %v", err)
	}
	path := filepath.Join(fx.o.App, ".env")
	fx.write(path, "OPENROUTER_API_KEY=k\nLENS_ACCESS_DB=sub/../shadow\n", 0o644)
	fx.ownLegacy(path)
	if err := fx.run(true); err == nil || !strings.Contains(err.Error(), "LENS_ACCESS_DB") {
		t.Fatalf("resume did not stop at step 6: %v", err)
	}
	const head = "OPENROUTER_API_KEY='k'\n"
	for _, c := range []struct{ body, want string }{
		{"LENS_ACCESS_DB=data/access.db\n", "LENS_ACCESS_DB=" + filepath.Join(fx.o.App, "data", "access.db")},
		{"LENS_API_TOKEN_DB=data/api_tokens.db\n", "under the Lens home"},
	} {
		if err := testWriteConfig(path, []byte(head+c.body), int(fx.acct.GID)); err != nil {
			t.Fatal(err)
		}
		if err := fx.run(true); err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), path) {
			t.Fatalf("%q: resume took it: %v", c.body, err)
		}
	}
	body := head + "LENS_ACCESS_DB=" + filepath.Join(fx.o.App, "data", "access.db") + "\n"
	if err := testWriteConfig(path, []byte(body), int(fx.acct.GID)); err != nil {
		t.Fatal(err)
	}
	fx.mustRun(true)
}

// TestMigrateResumeRefusesADatabasePathInAnOperatorEnvShared: step 6 does
// not carry a database path into .env.shared (nothing reads it there, and
// step 8 moves the database .env names), so resume refuses one an operator
// wrote there, whatever it says, with lens env edit on that file; the
// printed command, run, lets resume finish.
func TestMigrateResumeRefusesADatabasePathInAnOperatorEnvShared(t *testing.T) {
	for _, line := range []string{"LENS_ACCESS_DB='/opt/lens/data/access.db'\n", "LENS_API_TOKEN_DB='/var/lib/lens/api_tokens.db'\n"} {
		t.Run(line, func(t *testing.T) {
			fx := newFixture(t)
			fx.host.crashAt = "step 5 done"
			if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at") {
				t.Fatalf("run did not crash: %v", err)
			}
			path := filepath.Join(fx.o.App, ".env.shared")
			if err := testWriteConfig(path, []byte("SCRAPER_VERBOSE='1'\n"+line), int(fx.acct.GID)); err != nil {
				t.Fatal(err)
			}
			err := fx.run(true)
			if err == nil || !strings.Contains(err.Error(), "which migration does not write to .env.shared") ||
				!strings.Contains(err.Error(), "--resume") {
				t.Fatalf("resume: %v", err)
			}
			if fx.host.units[lensUnit].active {
				t.Error("lens.service is running")
			}
			fx.runPrinted(err, ".env.shared", func(shown string) string {
				return strings.Replace(shown, line, "", 1)
			})
			fx.mustRun(true)
			if got := readString(t, path); got != "SCRAPER_VERBOSE='1'\n" {
				t.Errorf(".env.shared = %q", got)
			}
		})
	}
}

// TestMigrateInterruptedWhileLensStartsMasksItAgain: Ctrl-C, a dropped SSH
// session or SIGTERM while step 10 waits for Lens's health check stops and
// masks lens.service again, as a failed health check does, so neither a
// reboot nor lens start brings up a Lens the migration has not finished
// with; resume finishes it.
func TestMigrateInterruptedWhileLensStartsMasksItAgain(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			fx := newFixture(t)
			fx.host.onHealth = func() {
				fx.host.onHealth = nil
				if err := syscall.Kill(os.Getpid(), sig); err != nil {
					t.Error(err)
				}
			}
			err := fx.run(false)
			if err == nil || !strings.Contains(err.Error(), "interrupted") {
				t.Fatalf("err = %v", err)
			}
			if fx.host.units[lensUnit].active || !fx.host.units[lensUnit].masked {
				t.Fatalf("lens.service after the interruption: %+v", *fx.host.units[lensUnit])
			}
			if _, err := os.Stat(fx.path("opt", ".lens-migrate", JournalName)); err != nil {
				t.Fatal("the journal is gone")
			}
			fx.host.reboot()
			if fx.host.units[lensUnit].active {
				t.Fatal("lens.service came up after a reboot")
			}
			fx.mustRun(true)
			fx.checkMigrated()
		})
	}
}

// TestMigrateLosingPowerWhileLensStartsLeavesItOffAtBoot: a power loss or
// kill -9 while step 10 waits for Lens's health check runs no handler, so
// lens.service is left unmasked. Step 2 removed its boot links by name, so
// the reboot does not start it, wherever the legacy unit was: copied into
// /etc (whose link unmask would remove anyway), linked in from elsewhere
// with systemctl link, or in /usr/lib (whose links unmask keeps, as systemd
// 252 does). Root never runs systemctl disable on the legacy unit, which
// would parse a file a link may lead into the service's tree: [Install]
// Also= there would have root disable other units.
func TestMigrateLosingPowerWhileLensStartsLeavesItOffAtBoot(t *testing.T) {
	for _, where := range []string{"copied", "linked", "usr-lib"} {
		t.Run(where, func(t *testing.T) {
			fx := newFixture(t)
			etc := filepath.Join(fx.o.EtcUnitDir, lensUnit)
			switch where {
			case "linked":
				// systemctl link to a file of the service's, naming
				// another unit in Also=.
				elsewhere := filepath.Join(fx.o.App, "deploy", "lens.service")
				fx.write(elsewhere, readString(t, etc)+"[Install]\nWantedBy=multi-user.target\nAlso=sshd.service\n", 0o644)
				fx.ownLegacy(elsewhere)
				if err := os.Remove(etc); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(elsewhere, etc); err != nil {
					t.Fatal(err)
				}
				fx.bootLink(elsewhere)
			case "usr-lib":
				usrLib := fx.path("usr", "lib", "systemd", "system", lensUnit)
				fx.write(usrLib, readString(t, etc), 0o644)
				if err := os.Remove(etc); err != nil {
					t.Fatal(err)
				}
				fx.bootLink(usrLib)
			}
			fx.host.onHealth = func() {
				fx.host.onHealth = nil
				panic(crashed{"waiting for health"})
			}
			if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at waiting for health") {
				t.Fatalf("err = %v", err)
			}
			for _, l := range fx.host.log {
				if strings.HasPrefix(l, "systemctl disable") {
					t.Errorf("root ran %q, which parses the legacy unit", l)
				}
			}
			fx.host.reboot()
			if fx.host.units[lensUnit].active {
				t.Fatal("lens.service came up at boot before the migration finished")
			}
			if _, err := os.Stat(fx.path("opt", ".lens-migrate", JournalName)); err != nil {
				t.Fatal("the journal is gone")
			}
			fx.mustRun(true)
			if where == "copied" {
				fx.checkMigrated() // which expects a saved copy of the legacy unit
			} else if !fx.host.units[lensUnit].active {
				t.Error("lens.service is not running after the migration")
			}
			if !fx.host.enabled(lensUnit) {
				t.Error("lens.service is not enabled after the migration")
			}
		})
	}
}

// TestMigrateResumeAfterTheEnableUnlinksItBeforeTheHealthWait: a run
// interrupted just after step 10 enabled lens.service is stopped and masked
// again, but the enable's own link stays (it points at the release's unit,
// not at the mask's path, so unmask keeps it). The resume's stop and clear
// removes it before step 10 unmasks, so a power loss in its health wait does
// not start Lens at boot either.
func TestMigrateResumeAfterTheEnableUnlinksItBeforeTheHealthWait(t *testing.T) {
	fx := newFixture(t)
	fx.host.onEnable = func() {
		fx.host.onEnable = nil
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Error(err)
		}
		time.Sleep(200 * time.Millisecond) // the signal reaches the migration
	}
	if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("err = %v", err)
	}
	if !fx.host.units[lensUnit].masked || !fx.host.enabled(lensUnit) {
		t.Fatalf("not masked with its enable link: %+v, links %v", *fx.host.units[lensUnit], fx.host.bootLinks(lensUnit))
	}
	fx.host.onHealth = func() {
		fx.host.onHealth = nil
		panic(crashed{"waiting for health"})
	}
	if err := fx.run(true); err == nil || !strings.Contains(err.Error(), "crashed at waiting for health") {
		t.Fatalf("resume: %v", err)
	}
	fx.host.reboot()
	if fx.host.units[lensUnit].active {
		t.Fatal("lens.service came up at boot during the resume's health wait")
	}
	fx.mustRun(true)
	fx.checkMigrated()
}

// TestMigrateStepTwoRefusesABootEntryThatIsNotALink: something other than a
// link named lens.service in a .wants folder is not removed blind; step 2
// stops and says where, and resume carries on once it is gone.
func TestMigrateStepTwoRefusesABootEntryThatIsNotALink(t *testing.T) {
	fx := newFixture(t)
	wants := filepath.Join(fx.o.EtcUnitDir, "multi-user.target.wants", lensUnit)
	if err := os.Remove(wants); err != nil {
		t.Fatal(err)
	}
	fx.write(wants, "[Service]\n", 0o644)
	err := fx.run(false)
	if err == nil || !strings.Contains(err.Error(), wants) || !strings.Contains(err.Error(), "look at it by hand") {
		t.Fatalf("err = %v", err)
	}
	// Stopped in step 2: Lens stopped, nothing swapped yet.
	if fx.host.units[lensUnit].active {
		t.Error("lens.service is running")
	}
	if _, err := os.Stat(filepath.Join(fx.o.App, "releases")); err == nil {
		t.Error("the home was swapped before step 2 finished")
	}
	if err := os.Remove(wants); err != nil {
		t.Fatal(err)
	}
	fx.mustRun(true)
	fx.checkMigrated()
}

// TestMigratePreflightReadsTheLegacyConfigOnlyAsTheService: before step 2
// the service still runs and can put a FUSE mount over .env at any moment,
// so preflight never opens or stats the legacy configuration as root, even
// a file root wrote: it asks the service (lens internal export-config). One
// the service cannot read is left to step 6, which reads it as root only
// after the service is dead and its mounts are detached. Real ownership:
// root only.
func TestMigratePreflightReadsTheLegacyConfigOnlyAsTheService(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: a .env of root's in a home nobody owns")
	}
	fx := newFixture(t)
	env := filepath.Join(fx.o.App, ".env")
	if err := os.Chown(env, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(env, 0o600); err != nil {
		t.Fatal(err)
	}
	fx.mustRun(false)
	fx.checkMigrated()
	stop := slices.IndexFunc(fx.host.log, func(l string) bool { return strings.HasPrefix(l, "systemctl mask") })
	if stop < 0 {
		t.Fatal("nothing masked")
	}
	for _, name := range []string{".env", ".env.shared"} {
		if !slices.Contains(fx.host.log[:stop], "service internal export-config -- "+filepath.Join(fx.o.App, name)) {
			t.Errorf("preflight did not ask the service for %s; root read it while the service ran", name)
		}
	}
}

// TestMigrateReportsAPodmanItCannotCheck: only a missing podman means there
// is nothing for podman system migrate to do; one root cannot stat (an I/O
// or permission error) is reported, not taken for absent.
func TestMigrateReportsAPodmanItCannotCheck(t *testing.T) {
	fx := newFixture(t)
	file := fx.path("not-a-dir")
	fx.write(file, "", 0o644)
	old := podmanPath
	podmanPath = filepath.Join(file, "podman")
	t.Cleanup(func() { podmanPath = old })
	fx.mustRun(false)
	if !strings.Contains(fx.err.String(), "checking for podman at "+podmanPath) {
		t.Fatalf("the unreadable podman was not reported:\n%s", fx.err.String())
	}
}

// TestMigrateRemovesTheRetiredFirecrawlStackAsTheService: the retired
// Firecrawl stack's containers, volumes, networks and images come along in
// the service's .local; step 10 removes them through lens internal
// firecrawl (which runs as the service), after podman's storage migration
// and while lens.service is still masked. Without podman neither runs.
func TestMigrateRemovesTheRetiredFirecrawlStackAsTheService(t *testing.T) {
	fx := newFixture(t)
	podman := fx.path("usr", "bin", "podman")
	fx.write(podman, "", 0o755)
	old := podmanPath
	podmanPath = podman
	t.Cleanup(func() { podmanPath = old })
	fx.mustRun(false)
	fx.checkMigrated()
	app := fx.o.App
	migrate := slices.Index(fx.host.log, fmt.Sprintf("root lens internal podman --app-dir %s --user lens -- system migrate", app))
	remove := slices.Index(fx.host.log, fmt.Sprintf("root lens internal firecrawl --app-dir %s --user lens", app))
	unmask := slices.Index(fx.host.log, "systemctl unmask -- "+lensUnit)
	if migrate < 0 || remove < 0 || unmask < 0 || migrate >= remove || remove >= unmask {
		t.Fatalf("podman migrate at %d, firecrawl at %d, lens.service unmasked at %d:\n%s",
			migrate, remove, unmask, strings.Join(fx.host.log, "\n"))
	}

	fx2 := newFixture(t)
	podmanPath = fx2.path("usr", "bin", "podman") // not installed
	fx2.mustRun(false)
	for _, l := range fx2.host.log {
		if strings.Contains(l, "internal firecrawl") || strings.Contains(l, "internal podman") {
			t.Errorf("ran %q without podman", l)
		}
	}
}

// TestMigrateStopsAtAStateDirectoryThatIsNotTheServices: a /var/lib/lens
// that is a directory or link but not the service's own may hold Lens's
// live access database (moved there before, its owner changed since).
// Replacing it would have the access database step seed a fresh one from
// the old home's copy, an older allowlist. Preflight refuses it with
// nothing changed; at step 8 (it changed after preflight) Lens stays
// stopped; either way it is left as it was, and once the operator has
// dealt with it the migration finishes.
func TestMigrateStopsAtAStateDirectoryThatIsNotTheServices(t *testing.T) {
	type plant struct {
		name, want string
		make       func(fx *fixture)
		fix        func(fx *fixture)
	}
	plants := []plant{{
		name: "symlink", want: "is a symbolic link",
		make: func(fx *fixture) {
			live := fx.path("srv", "lensdb")
			fx.write(filepath.Join(live, "access.db"), "live", 0o600)
			if err := os.Symlink(live, fx.o.StateDir); err != nil {
				t.Fatal(err)
			}
		},
		fix: func(fx *fixture) {
			if err := os.Remove(fx.o.StateDir); err != nil {
				t.Fatal(err)
			}
		},
	}}
	if os.Geteuid() == 0 {
		plants = append(plants, plant{
			name: "root's directory", want: "may hold Lens's live access database",
			make: func(fx *fixture) {
				fx.write(filepath.Join(fx.o.StateDir, "access.db"), "live", 0o600)
				if err := os.Chown(fx.o.StateDir, 0, 0); err != nil {
					t.Fatal(err)
				}
			},
			fix: func(fx *fixture) {
				for _, p := range []string{fx.o.StateDir, filepath.Join(fx.o.StateDir, "access.db")} {
					if err := os.Lchown(p, int(fx.acct.UID), int(fx.acct.GID)); err != nil {
						t.Fatal(err)
					}
				}
			},
		})
	}
	untouched := func(fx *fixture, p plant) {
		t.Helper()
		if got := readString(t, filepath.Join(fx.o.StateDir, "access.db")); got != "live" {
			t.Errorf("%s: the live database now reads %q", p.name, got)
		}
		for _, l := range fx.host.log {
			if strings.Contains(l, "migrate-access-db") {
				t.Errorf("%s: the access database step ran: %s", p.name, l)
			}
		}
	}
	for _, p := range plants {
		t.Run("preflight, "+p.name, func(t *testing.T) {
			fx := newFixture(t)
			p.make(fx)
			err := fx.run(false)
			if err == nil || !strings.Contains(err.Error(), p.want) || !strings.Contains(err.Error(), "Nothing changed") {
				t.Fatalf("run: %v", err)
			}
			if _, err := os.Lstat(fx.path("opt", ".lens-migrate", JournalName)); err == nil {
				t.Error("a journal was written")
			}
			untouched(fx, p)
			p.fix(fx)
			fx.mustRun(false)
			fx.checkMigrated()
		})
		t.Run("step 8, "+p.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.host.crashAt = "step 7 done"
			if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at") {
				t.Fatalf("run did not crash: %v", err)
			}
			p.make(fx)
			err := fx.run(true)
			if err == nil || !strings.Contains(err.Error(), p.want) || !strings.Contains(err.Error(), "Lens stays stopped") {
				t.Fatalf("resume: %v", err)
			}
			if fx.host.units[lensUnit].active {
				t.Error("lens.service is running")
			}
			untouched(fx, p)
			p.fix(fx)
			fx.mustRun(true)
			fx.checkMigrated()
		})
	}
}

// TestMigrateResumeHoldsAnOperatorFileToStep6sRules: a .env or config.json
// the operator wrote after step 6 stopped is held to what step 6 writes:
// root's, the service's group, 0640, one link; in a .env, only the keys
// migration carries, each value in a form systemd, the shell and Lens read
// alike. Otherwise resume stops before step 6 is recorded done (step 8 or
// the service would read another value), names the key, never the value,
// and once the file is dealt with the migration finishes.
func TestMigrateResumeHoldsAnOperatorFileToStep6sRules(t *testing.T) {
	const good = "OPENROUTER_API_KEY='k'\nLENS_ACCESS_DB=/var/lib/lens/access.db\n"
	type tc struct {
		name, file, body, want string
		after                  func(t *testing.T, path string)
	}
	cases := []tc{
		{"unquoted space", ".env", "OPENROUTER_API_KEY=sk two\n", "OPENROUTER_API_KEY is not written the way", nil},
		{"lens env set's escape", ".env", "OPENROUTER_API_KEY='k'\nLENS_ACCESS_DB='/srv/client\\'s/access.db'\n", "LENS_ACCESS_DB is not written the way", nil},
		{"mid-path hash", ".env", "OPENROUTER_API_KEY='k'\nLENS_ACCESS_DB=/srv/a#b/access.db\n", "LENS_ACCESS_DB is not written the way", nil},
		{"backslash", ".env", "OPENROUTER_API_KEY=\"sk\\\\x\"\n", "has a backslash", nil},
		{"interpolation", ".env", good + "AUTH_LOGIN_URL='https://auth.example/${USER}'\n", "a ${...}", nil},
		{"byte-order mark", ".env", "\xef\xbb\xbfLENS_ACCESS_DB='/opt/lens/data/access.db'\nOPENROUTER_API_KEY='k'\n", "byte-order mark", nil},
		{"export", ".env", "export OPENROUTER_API_KEY='k'\n", "OPENROUTER_API_KEY is not written the way", nil},
		{"trailing comment", ".env", "OPENROUTER_API_KEY='k' # the key\n", "OPENROUTER_API_KEY is not written the way", nil},
		{"carriage return", ".env", "OPENROUTER_API_KEY='k'\r\n", "OPENROUTER_API_KEY is not written the way", nil},
		{"a key migration drops", ".env", good + "LD_PRELOAD='/tmp/x.so'\n", "sets LD_PRELOAD, which is not a service setting", nil},
		{"no value", ".env", good + "SCRAPER_VERBOSE\n", "SCRAPER_VERBOSE has no value", nil},
		{"group or other readable", ".env", good, "with mode 0640", func(t *testing.T, path string) {
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"a second link", ".env", good, "one link", func(t *testing.T, path string) {
			if err := os.Link(path, path+".copy"); err != nil {
				t.Fatal(err)
			}
		}},
		{"config.json readable by all", "config.json", "{}\n", "lens config edit", func(t *testing.T, path string) {
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	}
	if os.Geteuid() == 0 {
		cases = append(cases, tc{"not root's", ".env", good, "not a file of root's", func(t *testing.T, path string) {
			if err := os.Chown(path, 1234, -1); err != nil {
				t.Fatal(err)
			}
		}})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.host.crashAt = "step 5 done"
			if err := fx.run(false); err == nil || !strings.Contains(err.Error(), "crashed at") {
				t.Fatalf("run did not crash: %v", err)
			}
			path := filepath.Join(fx.o.App, c.file)
			if err := testWriteConfig(path, []byte(c.body), int(fx.acct.GID)); err != nil {
				t.Fatal(err)
			}
			if c.after != nil {
				c.after(t, path)
			}
			err := fx.run(true)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "--resume") {
				t.Fatalf("resume: %v", err)
			}
			if strings.Contains(err.Error(), "sk two") || strings.Contains(err.Error(), `sk\`) {
				t.Errorf("the error shows the value: %v", err)
			}
			if fx.host.units[lensUnit].active {
				t.Error("lens.service is running")
			}
			// The operator takes the file away: step 6 carries the legacy
			// one, as on a first run.
			_ = os.Remove(path + ".copy")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			fx.mustRun(true)
			fx.checkMigrated()
		})
	}
}
