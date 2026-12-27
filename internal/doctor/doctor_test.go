// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package doctor

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHost is a machine where nothing exists unless a test says so. Its
// Lens home is on the old layout unless trusted says otherwise, and its
// service half runs in-process (serviceMain), as the test's own user.
type fakeHost struct {
	mu    sync.Mutex
	calls [][]string
	dirs  []string
	run   func(opts RunOptions, argv []string) (int, string)
	look  map[string]bool
	euid  int
	acct  *Account
	// trusted stands in for trust.Check; nil trusts nothing.
	trusted func(path string) error
	// lstat overrides Lstat for the paths it lists.
	lstat map[string]FileInfo
	// svcUID is the service half's uid (default: the test's own).
	svcUID *int
	// runtime is XDG_RUNTIME_DIR as the runner would give the service half.
	runtime string
	// service replaces the in-process service half.
	service     func(args []string) ([]byte, error)
	serviceArgs []string
}

func (f *fakeHost) host(root string) Host {
	h := Host{
		Run: func(_ context.Context, opts RunOptions, name string, args ...string) (int, string) {
			argv := append([]string{name}, args...)
			f.mu.Lock()
			f.calls = append(f.calls, argv)
			f.dirs = append(f.dirs, opts.Dir)
			f.mu.Unlock()
			if f.run != nil {
				return f.run(opts, argv)
			}
			return 127, ""
		},
		LookPath: func(name string) bool { return f.look[name] },
		Geteuid:  func() int { return f.euid },
		LookupUser: func(string) (Account, error) {
			if f.acct == nil {
				return Account{}, errors.New("no such user")
			}
			return *f.acct, nil
		},
		Lstat: func(path string) (FileInfo, error) {
			if fi, ok := f.lstat[path]; ok {
				return fi, nil
			}
			return lstatFile(path)
		},
		Trusted: func(path string) error {
			if f.trusted != nil {
				return f.trusted(path)
			}
			return errors.New("not root's")
		},
		DiskFree: func(string) (uint64, error) { return 100 << 30, nil },
		Now:      func() time.Time { return time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC) },
		Root:     root,
	}
	svc := h
	svc.Geteuid = func() int {
		if f.svcUID != nil {
			return *f.svcUID
		}
		return os.Geteuid()
	}
	h.Service = func(ctx context.Context, _ Options, args []string) ([]byte, error) {
		f.mu.Lock()
		f.serviceArgs = args
		f.mu.Unlock()
		if f.service != nil {
			return f.service(args)
		}
		var out, stderr bytes.Buffer
		getenv := func(k string) string {
			if k == "XDG_RUNTIME_DIR" {
				return f.runtime
			}
			return ""
		}
		if code := serviceMain(ctx, args, getenv, &out, &stderr, svc); code != 0 {
			return nil, fmt.Errorf("exit %d: %s", code, stderr.String())
		}
		return out.Bytes(), nil
	}
	return h
}

// trustUnder makes every existing path under dir root-trusted: the Lens home
// on the new layout.
func trustUnder(dir string) func(string) error {
	return func(path string) error {
		if path != dir && !strings.HasPrefix(path, dir+"/") {
			return errors.New("not root's")
		}
		_, err := os.Lstat(path)
		return err
	}
}

func byName(checks []Check) map[string]Check {
	out := map[string]Check{}
	for _, c := range checks {
		out[c.Name] = c
	}
	return out
}

func selfAccount() *Account {
	return &Account{UID: os.Getuid(), GID: os.Getgid()}
}

func writeFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestInspectEnvNeverExecutesOrDisclosesValues(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "executed")
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 32))
	env := filepath.Join(dir, ".env")
	writeFile(t, env, "OPENROUTER_API_KEY='$(touch "+marker+")'\nAUTH_SIGNING_PUBKEY="+key+"\nLENS_AUTH_MODE=central\n", 0o600)

	r, err := inspectEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	if !r.KeyOK || r.SessionOK || !r.Central {
		t.Fatalf("report = %+v", r)
	}
	if !contains(r.Missing, "AUTH_CLIENT_SECRET") {
		t.Fatalf("missing = %v", r.Missing)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal(".env was executed")
	}

	// The whole JSON report must carry neither the key nor the payload.
	f := &fakeHost{acct: selfAccount()}
	var out bytes.Buffer
	code := run(context.Background(), []string{"--json"}, &out, &bytes.Buffer{},
		mapEnv(map[string]string{"LENS_APP_DIR": dir}), f.host(t.TempDir()), Diagnose)
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (broken install)", code)
	}
	if strings.Contains(out.String(), key) || strings.Contains(out.String(), "touch") {
		t.Fatalf("report leaks a value:\n%s", out.String())
	}
}

func TestInspectEnvModes(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	cases := []struct {
		name, body          string
		modeOK, session, ok bool
	}{
		{"elcano default", "OPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY=" + key + "\n", true, true, true},
		{"central normalised", "LENS_AUTH_MODE= Central\nOPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY=" + key +
			"\nAUTH_ISSUER_URL=https://a\nLENS_PUBLIC_URL=https://b\nAUTH_CLIENT_ID=lens\nAUTH_CLIENT_SECRET=s\nLENS_SESSION_SECRET=" +
			strings.Repeat("s", 32) + "\n", true, true, true},
		{"bogus mode", "LENS_AUTH_MODE=magic\nOPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY=" + key + "\n", false, true, false},
		{"short key", "OPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY=" + base64.StdEncoding.EncodeToString([]byte("short")) + "\n", true, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := filepath.Join(t.TempDir(), ".env")
			writeFile(t, env, tc.body, 0o600)
			r, err := inspectEnv(env)
			if err != nil {
				t.Fatal(err)
			}
			good := len(r.Missing) == 0 && r.KeyOK && r.ModeOK && r.SessionOK
			if r.ModeOK != tc.modeOK || r.SessionOK != tc.session || good != tc.ok {
				t.Fatalf("report = %+v", r)
			}
		})
	}
}

func diagnose(f *fakeHost, app, root string) map[string]Check {
	return byName(Diagnose(context.Background(), Options{App: app, User: "lens"}, f.host(root)))
}

func TestBrokenInstallReportsWithoutCrashingOrRepairs(t *testing.T) {
	f := &fakeHost{}
	dir := t.TempDir()
	checks := diagnose(f, filepath.Join(dir, "missing"), dir)
	for _, name := range []string{"readiness", "service-checks"} {
		if checks[name].Status != StatusFail {
			t.Errorf("%s = %+v, want fail", name, checks[name])
		}
	}
	// The service half starts in the home, so a missing one is reported as
	// such instead of as a service half that would not start.
	if c := checks["service-checks"]; !strings.Contains(c.Detail, "the Lens home is missing; rerun bootstrap") {
		t.Errorf("service-checks = %+v", c)
	}
	if f.serviceArgs != nil {
		t.Errorf("the service half was started without a home: %v", f.serviceArgs)
	}
	// With a home, the release and configuration checks run and fail.
	checks = diagnose(f, dir, dir)
	for _, name := range []string{"configuration", "binary", "env-readable"} {
		if checks[name].Status != StatusFail {
			t.Errorf("%s = %+v, want fail", name, checks[name])
		}
	}
	for _, argv := range f.calls {
		for _, tok := range argv {
			switch tok {
			case "install", "upgrade", "restart", "start", "pull", "fetch":
				t.Fatalf("doctor ran a mutating command: %v", argv)
			}
		}
	}
}

func TestExecRunnerTimeoutIsAFailure(t *testing.T) {
	code, out := ExecRunner(context.Background(), RunOptions{Timeout: 10 * time.Millisecond}, "sleep", "5")
	if code != 127 || out != "" {
		t.Fatalf("got (%d, %q), want (127, \"\")", code, out)
	}
	code, out = ExecRunner(context.Background(), RunOptions{}, "sh", "-c", "echo hi; exit 3")
	if code != 3 || out != "hi" {
		t.Fatalf("got (%d, %q), want (3, \"hi\")", code, out)
	}
	if code, _ := ExecRunner(context.Background(), RunOptions{}, "/nonexistent/binary"); code != 127 {
		t.Fatalf("missing binary code = %d", code)
	}
}

// The podman probe is the service half's: podman itself, as the service
// (the runner already switched to it, so no runuser), from the Lens home,
// and never without the service's runtime directory.
func TestPodmanProbeRunsInTheServiceHalfFromItsHome(t *testing.T) {
	app := t.TempDir()
	f := &fakeHost{euid: 0, acct: selfAccount(), look: map[string]bool{"podman": true}, runtime: "/run/user/990"}
	f.run = func(opts RunOptions, argv []string) (int, string) {
		if argv[0] == "podman" && opts.Dir == app {
			return 0, ""
		}
		return 127, ""
	}
	checks := diagnose(f, app, t.TempDir())
	if checks["podman"].Status != StatusOK {
		t.Fatalf("podman = %+v", checks["podman"])
	}
	for _, argv := range f.calls {
		if contains(argv, "runuser") || (contains(argv, "podman") && argv[0] != "podman") {
			t.Fatalf("podman probed through %v", argv)
		}
	}
	// The image probe runs only once podman works, and the same way.
	if checks["chrome-image"].Status != StatusOK || !strings.Contains(checks["chrome-image"].Detail, "standalone-chrome") {
		t.Fatalf("chrome-image = %+v", checks["chrome-image"])
	}

	// Without /run/user/<uid> podman would record a /tmp run root that
	// breaks every later call: it is not started at all.
	f = &fakeHost{euid: 0, acct: selfAccount(), look: map[string]bool{"podman": true}}
	f.run = func(RunOptions, []string) (int, string) { return 0, "" }
	checks = diagnose(f, app, t.TempDir())
	if c := checks["podman"]; c.Status != StatusWarn || !strings.Contains(c.Detail, "runtime directory") {
		t.Fatalf("podman without a runtime dir = %+v", c)
	}
	for _, argv := range f.calls {
		if argv[0] == "podman" {
			t.Fatalf("podman ran without a runtime directory: %v", argv)
		}
	}
}

// Once firecrawl.service is gone or masked (migration masks it), only the
// service half's podman listing shows what the retired stack left behind:
// leftovers are reported with what removes them, a clean storage is OK,
// and a listing that fails is "could not check", never "none left".
func TestFirecrawlLeftoversAreReportedByTheServiceHalf(t *testing.T) {
	app := t.TempDir()
	host := func(volumes string, volumesCode int) *fakeHost {
		f := &fakeHost{euid: 0, acct: selfAccount(), look: map[string]bool{"podman": true}, runtime: "/run/user/990"}
		f.run = func(opts RunOptions, argv []string) (int, string) {
			if argv[0] != "podman" || opts.Dir != app {
				return 127, ""
			}
			if strings.Join(argv[1:], " ") == "volume ls --format {{.Name}}" {
				return volumesCode, volumes
			}
			if argv[1] == "images" {
				return 0, "i1 ghcr.io/firecrawl/firecrawl:latest\ni2 docker.io/selenium/standalone-chrome:latest"
			}
			return 0, ""
		}
		return f
	}
	c := diagnose(host("elcano-firecrawl_nuq-postgres-data\nother", 0), app, t.TempDir())["firecrawl-leftovers"]
	if c.Status != StatusWarn || !strings.Contains(c.Detail, "1 volume, 1 image") || !strings.Contains(c.Detail, "removes them") {
		t.Fatalf("firecrawl-leftovers with leftovers = %+v", c)
	}
	f := host("other", 0)
	f.run = func(opts RunOptions, argv []string) (int, string) {
		if argv[0] == "podman" && opts.Dir == app {
			return 0, ""
		}
		return 127, ""
	}
	if c := diagnose(f, app, t.TempDir())["firecrawl-leftovers"]; c.Status != StatusOK {
		t.Fatalf("firecrawl-leftovers on a clean storage = %+v", c)
	}
	if c := diagnose(host("", 125), app, t.TempDir())["firecrawl-leftovers"]; c.Status != StatusWarn || !strings.Contains(c.Detail, "Could not check") {
		t.Fatalf("firecrawl-leftovers when a listing fails = %+v", c)
	}
}

func TestPodmanRootlessPrerequisites(t *testing.T) {
	root := t.TempDir()
	app := t.TempDir()
	f := &fakeHost{euid: 1000, acct: selfAccount(), look: map[string]bool{"podman": true}, runtime: "/run/user/990"}
	checks := diagnose(f, app, root)
	if c := checks["podman-rootless"]; c.Status != StatusWarn || !strings.Contains(c.Detail, "/etc/subuid") {
		t.Fatalf("podman-rootless = %+v", c)
	}
	if _, ok := checks["chrome-image"]; ok {
		t.Fatal("chrome-image probed although podman does not work")
	}
	writeFile(t, filepath.Join(root, "etc/subuid"), "lens:200000:65536\n", 0o644)
	writeFile(t, filepath.Join(root, "etc/subgid"), "lens:200000:65536\n", 0o644)
	writeFile(t, filepath.Join(root, "var/lib/systemd/linger/lens"), "", 0o644)
	if c := diagnose(f, app, root)["podman-rootless"]; c.Status != StatusOK {
		t.Fatalf("podman-rootless = %+v", c)
	}
}

func TestJSONExitContract(t *testing.T) {
	diag := func(context.Context, Options, Host) []Check {
		return []Check{{Name: "podman", Status: StatusWarn, Detail: "optional runtime missing"}}
	}
	for _, tc := range []struct {
		strict bool
		want   int
	}{{false, 0}, {true, 1}} {
		args := []string{"--json"}
		if tc.strict {
			args = append(args, "--strict")
		}
		var out bytes.Buffer
		if got := run(context.Background(), args, &out, &bytes.Buffer{}, mapEnv(nil), Host{}, diag); got != tc.want {
			t.Fatalf("strict=%v exit = %d, want %d", tc.strict, got, tc.want)
		}
		var report struct {
			OK     bool    `json:"ok"`
			Checks []Check `json:"checks"`
		}
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if report.OK != !tc.strict || report.Checks[0].Status != StatusWarn {
			t.Fatalf("report = %+v", report)
		}
	}
}

func TestUsageErrors(t *testing.T) {
	diag := func(context.Context, Options, Host) []Check { return nil }
	for _, args := range [][]string{{"--public-url", "http://lens.example.com"}, {"--bogus"}, {"extra"}} {
		if got := run(context.Background(), args, &bytes.Buffer{}, &bytes.Buffer{}, mapEnv(nil), Host{}, diag); got != 2 {
			t.Fatalf("%v exit = %d, want 2", args, got)
		}
	}
	var out bytes.Buffer
	if got := run(context.Background(), []string{"--check"}, &out, &bytes.Buffer{}, mapEnv(nil), Host{}, diag); got != 0 {
		t.Fatalf("--check exit = %d", got)
	}
	if !strings.Contains(out.String(), "Doctor changes nothing.") {
		t.Fatalf("text report = %q", out.String())
	}
}

func TestLoginRedirectIsNotReadiness(t *testing.T) {
	f := &fakeHost{}
	f.run = func(_ RunOptions, argv []string) (int, string) {
		if argv[0] == "curl" {
			return 0, "302"
		}
		return 127, ""
	}
	dir := t.TempDir()
	checks := byName(Diagnose(context.Background(),
		Options{App: dir, User: "lens", PublicURL: "https://lens.example.com"}, f.host(dir)))
	for _, name := range []string{"readiness", "public-tls"} {
		if checks[name].Status != StatusFail {
			t.Errorf("%s = %+v, want fail", name, checks[name])
		}
	}
}

// The service reads .env itself: a file it cannot open fails env-readable
// even when the mode looks private, and the remedy is not a root chown.
func TestFlagsEnvTheServiceUserCannotRead(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".env"), "OPENROUTER_API_KEY=x\n", 0o600)
	if err := os.Chmod(filepath.Join(dir, ".env"), 0); err != nil {
		t.Fatal(err)
	}
	checks := diagnose(&fakeHost{acct: selfAccount()}, dir, dir)
	// The mode check holds whoever runs the test.
	if c := checks["env-permissions"]; c.Status != StatusFail {
		t.Fatalf("env-permissions (mode 0000 on the old layout) = %+v", c)
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-0000 file, so env-readable passes as root")
	}
	if c := checks["env-readable"]; c.Status != StatusFail || !strings.Contains(c.Detail, "permission denied") ||
		!strings.Contains(c.Detail, "lens migrate-layout") || strings.Contains(c.Detail, "sudo lens env edit") || strings.Contains(c.Detail, "chown") {
		t.Fatalf("env-readable = %+v", c)
	}
}

func TestSSHDPasswordWarning(t *testing.T) {
	cases := []struct {
		effective, status string
	}{
		{"passwordauthentication no\npermitrootlogin prohibit-password", StatusOK},
		{"passwordauthentication yes\npermitrootlogin prohibit-password", StatusWarn},
		{"passwordauthentication no\npermitrootlogin yes", StatusWarn},
	}
	for _, tc := range cases {
		f := &fakeHost{euid: 0, look: map[string]bool{"sshd": true}}
		f.run = func(_ RunOptions, argv []string) (int, string) {
			if argv[0] == "sshd" {
				return 0, tc.effective
			}
			return 127, ""
		}
		dir := t.TempDir()
		c := diagnose(f, dir, dir)["sshd-passwords"]
		if c.Status != tc.status {
			t.Fatalf("%q: %+v", tc.effective, c)
		}
		if tc.status == StatusWarn && !strings.Contains(c.Detail, "production-support README, Access: SSH keys") {
			t.Fatalf("remedy = %q", c.Detail)
		}
	}
}

func TestSSHDCheckSkippedWhenNotRoot(t *testing.T) {
	f := &fakeHost{euid: 1000, look: map[string]bool{"sshd": true}}
	f.run = func(RunOptions, []string) (int, string) { return 0, "passwordauthentication yes" }
	dir := t.TempDir()
	if _, ok := diagnose(f, dir, dir)["sshd-passwords"]; ok {
		t.Fatal("sshd-passwords reported without root")
	}
}

// goRelease lays out a deployed Go release under app.
func goRelease(t *testing.T, app, rev string) {
	t.Helper()
	writeFile(t, filepath.Join(app, "bin/lens"), "#!/bin/sh\n", 0o755)
	writeFile(t, filepath.Join(app, ".deployed-revision"), rev+"\n", 0o644)
}

// The release binary must run and report the deployed revision. On the new
// layout root runs it (it is root's); on the old layout only the service
// half does, as the service.
func TestBinaryMatchesDeployedRevision(t *testing.T) {
	rev := strings.Repeat("ab", 20)
	for _, layout := range []string{"old", "new"} {
		for _, tc := range []struct {
			name, version, status string
		}{
			{"match", "lens v1 (" + rev + ")", StatusOK},
			{"stale", "lens v0 (" + strings.Repeat("cd", 20) + ")", StatusFail},
		} {
			t.Run(layout+"/"+tc.name, func(t *testing.T) {
				app := t.TempDir()
				goRelease(t, app, rev)
				f := &fakeHost{}
				if layout == "new" {
					f.trusted = trustUnder(app)
				}
				f.run = func(_ RunOptions, argv []string) (int, string) {
					if argv[0] == filepath.Join(app, "bin/lens") && argv[1] == "--version" {
						return 0, tc.version
					}
					return 127, ""
				}
				checks := diagnose(f, app, t.TempDir())
				if checks["binary"].Status != tc.status {
					t.Fatalf("binary = %+v", checks["binary"])
				}
				if _, ok := checks["release"]; ok {
					t.Fatal("doctor still reports a git release check")
				}
			})
		}
	}
}

func TestRunningBinaryAndAssets(t *testing.T) {
	for _, layout := range []string{"old", "new"} {
		t.Run(layout, func(t *testing.T) {
			app := t.TempDir()
			root := t.TempDir()
			goRelease(t, app, "rev")
			if err := os.MkdirAll(filepath.Join(root, "proc/42"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(app, "bin/lens"), filepath.Join(root, "proc/42/exe")); err != nil {
				t.Fatal(err)
			}
			f := &fakeHost{}
			if layout == "new" {
				f.trusted = trustUnder(app)
			}
			f.run = func(_ RunOptions, argv []string) (int, string) {
				if argv[0] == "systemctl" && contains(argv, "--property=MainPID") {
					return 0, "42"
				}
				return 127, ""
			}
			checks := diagnose(f, app, root)
			if checks["running-binary"].Status != StatusOK {
				t.Fatalf("running-binary = %+v", checks["running-binary"])
			}
			if checks["assets"].Status != StatusOK {
				t.Fatalf("assets = %+v", checks["assets"])
			}
			// Only the old layout hands the pid to the service half.
			if got := contains(f.serviceArgs, "--main-pid"); got != (layout == "old") {
				t.Fatalf("service args = %v", f.serviceArgs)
			}
		})
	}
}

func TestPythonVenvLeftoverIsAdvisory(t *testing.T) {
	app := t.TempDir()
	f := &fakeHost{}
	if c := diagnose(f, app, app)["python-venv"]; c.Status != StatusOK {
		t.Fatalf("python-venv = %+v", c)
	}
	if err := os.MkdirAll(filepath.Join(app, ".venv/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := diagnose(f, app, app)["python-venv"]
	if c.Status != StatusWarn || !strings.Contains(c.Detail, ".venv") || strings.Contains(c.Detail, app) {
		t.Fatalf("python-venv = %+v", c)
	}
}

func TestAuthDatabases(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	app := t.TempDir()
	db := filepath.Join(t.TempDir(), "access.db")
	writeFile(t, filepath.Join(app, ".env"), "LENS_AUTH_MODE=central\nOPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY="+key+
		"\nLENS_ACCESS_DB="+db+"\nLENS_API_TOKEN_DB=data/api_tokens.db\n", 0o600)
	f := &fakeHost{acct: selfAccount()}
	diag := func() map[string]Check { return diagnose(f, app, t.TempDir()) }
	c := diag()
	if c["access-db"].Status != StatusFail || !strings.Contains(c["access-db"].Detail, "missing") {
		t.Fatalf("access-db = %+v", c["access-db"])
	}
	if c["token-db"].Status != StatusOK {
		t.Fatalf("token-db = %+v", c["token-db"])
	}
	writeFile(t, db, "", 0o644)
	if c := diag()["access-db"]; c.Status != StatusWarn {
		t.Fatalf("world-readable access-db = %+v", c)
	}
	writeFile(t, db, "", 0o600)
	if c := diag()["access-db"]; c.Status != StatusOK {
		t.Fatalf("private access-db = %+v", c)
	}
	// A relative path is the service's, resolved against the Lens home.
	writeFile(t, filepath.Join(app, "data/api_tokens.db"), "", 0o640)
	if c := diag()["token-db"]; c.Status != StatusWarn {
		t.Fatalf("group-readable relative token-db = %+v", c)
	}
	other := os.Geteuid() + 1
	f.svcUID = &other
	if c := diag()["access-db"]; c.Status != StatusFail || strings.Contains(c.Detail, "chown") || strings.Contains(c.Detail, db) {
		t.Fatalf("foreign access-db = %+v", c)
	}
}

func TestManagedFilesAndJobs(t *testing.T) {
	app := t.TempDir()
	f := &fakeHost{acct: selfAccount()}
	diag := func() map[string]Check { return diagnose(f, app, t.TempDir()) }
	c := diag()
	if c["managed-files"].Status != StatusWarn || c["jobs"].Status != StatusOK {
		t.Fatalf("empty box: managed-files=%+v jobs=%+v", c["managed-files"], c["jobs"])
	}
	for _, sub := range []string{"inputs", "outputs", "spool"} {
		if err := os.MkdirAll(filepath.Join(app, "managed-files", sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(app, "managed-files/outputs/_jobs.json"),
		`{"saved_at":"x","jobs":[{"status":"running"},{"status":"queued"},{"status":"queued"},{"status":"completed"}]}`, 0o644)
	c = diag()
	if c["managed-files"].Status != StatusOK {
		t.Fatalf("managed-files = %+v", c["managed-files"])
	}
	if j := c["jobs"]; j.Status != StatusOK || !strings.Contains(j.Detail, "1 running, 2 queued") {
		t.Fatalf("jobs = %+v", j)
	}
	writeFile(t, filepath.Join(app, "managed-files/outputs/_jobs.json"), `{not json`, 0o644)
	if j := diag()["jobs"]; j.Status != StatusWarn {
		t.Fatalf("corrupt jobs = %+v", j)
	}
	other := os.Geteuid() + 1
	f.svcUID = &other
	if m := diag()["managed-files"]; m.Status != StatusFail || strings.Contains(m.Detail, "chown") ||
		!strings.Contains(m.Detail, "managed-files is a directory owned by uid") {
		t.Fatalf("foreign managed-files = %+v", m)
	}
}

func TestOSSupportAndFirecrawlAndCockpit(t *testing.T) {
	root := t.TempDir()
	app := t.TempDir()
	writeFile(t, filepath.Join(root, "etc/os-release"), "NAME=\"Fedora Linux\"\nSUPPORT_END=2026-11-01\n", 0o644)
	f := &fakeHost{look: map[string]bool{"rpm": true}}
	f.run = func(_ RunOptions, argv []string) (int, string) {
		switch {
		case argv[0] == "systemctl" && contains(argv, "firecrawl.service"):
			return 0, "loaded"
		case argv[0] == "rpm":
			return 0, "cockpit-ws-300"
		}
		return 127, ""
	}
	c := diagnose(f, app, root)
	if c["os-support"].Status != StatusWarn || !strings.Contains(c["os-support"].Detail, "2026-11-01") {
		t.Fatalf("os-support = %+v", c["os-support"])
	}
	if c["firecrawl"].Status != StatusWarn {
		t.Fatalf("firecrawl = %+v", c["firecrawl"])
	}
	if c["cockpit"].Status != StatusWarn {
		t.Fatalf("cockpit = %+v", c["cockpit"])
	}
	writeFile(t, filepath.Join(root, "etc/os-release"), "SUPPORT_END=2027-06-01\n", 0o644)
	if c := diagnose(f, app, root)["os-support"]; c.Status != StatusOK {
		t.Fatalf("os-support = %+v", c)
	}
}

// A box runs signed releases only: doctor asks for no build tool, and says
// what is left of the days it built its own, with the command that removes it.
func TestDoctorReportsWhatABinaryOnlyBoxDoesNotNeed(t *testing.T) {
	diagnoseBox := func(t *testing.T, look map[string]bool, files ...string) map[string]Check {
		t.Helper()
		root := t.TempDir()
		app := filepath.Join(root, "opt", "lens")
		if err := os.MkdirAll(app, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			writeFile(t, filepath.Join(root, f), "x", 0o755)
		}
		f := &fakeHost{look: map[string]bool{"curl": true, "dnf": true, "systemctl": true}, trusted: trustUnder(app)}
		for k, v := range look {
			f.look[k] = v
		}
		return diagnose(f, app, root)
	}
	clean := diagnoseBox(t, nil)
	if c := clean["binary-only"]; c.Status != StatusOK {
		t.Fatalf("binary-only on a clean box = %+v", c)
	}
	for _, name := range []string{"make", "git", "rsync", "go-toolchain"} {
		if c, ok := clean[name]; ok {
			t.Errorf("doctor still checks %s: %+v", name, c)
		}
	}
	for name, tc := range map[string]struct {
		look  map[string]bool
		files []string
		want  []string
		not   string
	}{
		"checkout":      {nil, []string{"opt/lens-src/.git/HEAD"}, []string{"sudo rm -rf /opt/lens-src"}, "dnf remove"},
		"build cache":   {nil, []string{"var/cache/lens-build/x"}, []string{"sudo rm -rf /var/cache/lens-build"}, "dnf remove"},
		"go on PATH":    {map[string]bool{"go": true}, nil, []string{"toolchain (go)", "dnf remove golang nodejs npm"}, "rm -rf"},
		"node":          {nil, []string{"usr/bin/node"}, []string{"toolchain (node)"}, "rm -rf"},
		"go in its own": {nil, []string{"usr/local/go/bin/go"}, []string{"toolchain (go)", "sudo rm -rf /usr/local/go"}, "lens-src"},
		"all": {map[string]bool{"go": true, "node": true, "npm": true}, []string{"opt/lens-src/x"},
			[]string{"sudo rm -rf /opt/lens-src", "toolchain (go, node, npm)"}, "/usr/local/go"},
	} {
		t.Run(name, func(t *testing.T) {
			c := diagnoseBox(t, tc.look, tc.files...)["binary-only"]
			if c.Status != StatusWarn {
				t.Fatalf("binary-only = %+v, want a warning", c)
			}
			for _, want := range tc.want {
				if !strings.Contains(c.Detail, want) {
					t.Errorf("%q lacks %q", c.Detail, want)
				}
			}
			if strings.Contains(c.Detail, tc.not) {
				t.Errorf("%q names %q", c.Detail, tc.not)
			}
		})
	}
	// An old-layout box is told to migrate, not to delete what it runs from.
	app := t.TempDir()
	if c, ok := diagnose(&fakeHost{}, app, app)["binary-only"]; ok {
		t.Errorf("on the old layout: %+v", c)
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func mapEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// caddyHost is a new-layout box whose current release carries bootstrap's
// Caddy helper, so the remedy can run it.
func caddyHost(t *testing.T, caddyfile string) (*fakeHost, string, string) {
	t.Helper()
	root, app := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "etc/caddy/Caddyfile"), caddyfile, 0o644)
	writeFile(t, filepath.Join(app, "current/scripts/lib/caddy-site.sh"), "", 0o644)
	return &fakeHost{look: map[string]bool{"caddy": true, "curl": true}, trusted: trustUnder(app)}, app, root
}

// TestCaddyHTTP3Warning — bootstrap opens only TCP 443, so a Caddyfile whose
// global block does not limit protocols to h1 h2 is a warning whose remedy
// runs bootstrap's helper from the current release and restarts Caddy.
func TestCaddyHTTP3Warning(t *testing.T) {
	stock := "http:// {\n\tfile_server\n}\n"
	for _, tc := range []struct{ name, caddyfile, status string }{
		{"no global block", stock, StatusWarn},
		{"email only", "{\n\temail ops@example.org\n}\n\n" + stock, StatusWarn},
		{"h1 h2", "# note\n{\n\temail ops@example.org # contact\n\tservers {\n\t\tprotocols h1 h2\n\t}\n}\n\n" + stock, StatusOK},
		{"h3 kept", "{\n\tservers {\n\t\tprotocols h1 h2 h3\n\t}\n}\n\n" + stock, StatusWarn},
		{"protocols outside the global block", "{\n\temail ops@example.org\n}\n\nsite {\n\tprotocols h1 h2\n}\n", StatusWarn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, app, root := caddyHost(t, tc.caddyfile)
			f.run = func(RunOptions, []string) (int, string) { return 0, "" }
			c := diagnose(f, app, root)["caddy-http3"]
			if c.Status != tc.status {
				t.Fatalf("%+v", c)
			}
			want := ". " + app + "/current/scripts/lib/caddy-site.sh && { lens_caddy_ensure_global /etc/caddy/Caddyfile || [ $? = 3 ]; }"
			if tc.status == StatusWarn && !strings.Contains(c.Detail, want) {
				t.Fatalf("remedy = %q", c.Detail)
			}
		})
	}
}

// On a box with no current release root trusts (the old layout, where the
// checkout and the home are the service's), the Caddy remedy runs nothing
// from them: it is lens update, which applies the same options.
func TestCaddyRemedyOnTheOldLayoutSourcesNothing(t *testing.T) {
	root, app := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "etc/caddy/Caddyfile"), "http:// {\n}\n", 0o644)
	writeFile(t, filepath.Join(app, "current/scripts/lib/caddy-site.sh"), "", 0o644) // planted by the service
	f := &fakeHost{look: map[string]bool{"caddy": true}}
	f.run = func(RunOptions, []string) (int, string) { return 0, "" }
	checks := diagnose(f, app, root)
	for _, name := range []string{"caddy-http3", "caddy-admin"} {
		c := checks[name]
		if c.Status != StatusWarn || !strings.Contains(c.Detail, "run lens update") ||
			strings.Contains(c.Detail, "bash -c") || strings.Contains(c.Detail, app) {
			t.Fatalf("%s = %+v", name, c)
		}
	}
}

// TestCaddyAdminWarning: Caddy's admin API (localhost:2019 by default, no
// authentication) must be off in the global block and in the running Caddy;
// the remedy runs bootstrap's helper and restarts, since there is no reload
// without it.
func TestCaddyAdminWarning(t *testing.T) {
	stock := "http:// {\n\tfile_server\n}\n"
	off := "{\n\temail ops@example.org\n\tadmin off # no API\n\tservers {\n\t\tprotocols h1 h2\n\t}\n}\n\n" + stock
	const helperRemedy = "lens_caddy_ensure_global /etc/caddy/Caddyfile || [ $? = 3 ]; }' && caddy validate --adapter caddyfile --config /etc/caddy/Caddyfile && lens tls restart"
	for _, tc := range []struct {
		name, caddyfile string
		apiAnswers      bool
		status, remedy  string
	}{
		{"no global block", stock, true, StatusWarn, helperRemedy},
		{"default admin", "{\n\temail ops@example.org\n}\n\n" + stock, true, StatusWarn, helperRemedy},
		{"admin on another address", "{\n\tadmin localhost:2020\n}\n\n" + stock, true, StatusWarn, helperRemedy},
		{"admin off", off, false, StatusOK, ""},
		// The file was fixed but Caddy was never restarted (the old remedy
		// stopped at the helper's exit 3): the API is still live.
		{"admin off in the file only", off, true, StatusWarn, "still answers on localhost:2019"},
		{"admin off outside the global block", "{\n\temail ops@example.org\n}\n\nsite {\n\tadmin off\n}\n", true, StatusWarn, helperRemedy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, app, root := caddyHost(t, tc.caddyfile)
			f.run = func(_ RunOptions, argv []string) (int, string) {
				if argv[0] == "curl" && argv[len(argv)-1] == "http://localhost:2019/" && !tc.apiAnswers {
					return 7, ""
				}
				return 0, ""
			}
			c := diagnose(f, app, root)["caddy-admin"]
			if c.Status != tc.status || !strings.Contains(c.Detail, tc.remedy) {
				t.Fatalf("%+v", c)
			}
		})
	}
}

// The remedy must reach the restart when the helper exits 3 (it wrote
// `admin off` but left a hand-written servers block alone), and must stop
// when the helper fails.
func TestCaddyRemedyRestartsAfterHelperExit3(t *testing.T) {
	f, app, root := caddyHost(t, "http:// {\n}\n")
	f.run = func(RunOptions, []string) (int, string) { return 0, "" }
	remedy := diagnose(f, app, root)["caddy-admin"].Detail
	_, cmd, ok := strings.Cut(remedy, "run: ")
	if !ok {
		t.Fatalf("remedy = %q", remedy)
	}
	cmd = strings.Replace(cmd, ". "+app+"/current/scripts/lib/caddy-site.sh && ", "", 1)
	for _, tc := range []struct {
		helper  int
		restart bool
	}{{0, true}, {3, true}, {1, false}} {
		script := fmt.Sprintf("lens_caddy_ensure_global() { return %d; }; export -f lens_caddy_ensure_global; caddy() { :; }; lens() { echo RESTARTED; }; %s", tc.helper, cmd)
		out, _ := exec.Command("bash", "-c", script).CombinedOutput()
		if got := strings.Contains(string(out), "RESTARTED"); got != tc.restart {
			t.Errorf("helper exit %d: restarted %v, output %q", tc.helper, got, out)
		}
	}
}

// Images only root's Podman storage holds are reported, from its files:
// podman never runs as root here.
func TestRootPodmanImages(t *testing.T) {
	const images, containers = "var/lib/containers/storage/overlay-images/images.json", "var/lib/containers/storage/overlay-containers/containers.json"
	for name, tc := range map[string]struct {
		images, containers string
		want               string // "" for no check
	}{
		"no storage": {},
		"no images":  {images: `[]`},
		"unused":     {images: `[{"id": "a"}, {"id": "b"}]`, containers: `[{"id": "c", "image": "b"}]`, want: "holds 1 unused image(s)"},
		"all used":   {images: `[{"id": "a"}]`, containers: `[{"id": "c", "image": "a"}]`},
		"garbage":    {images: `{`},
	} {
		root := t.TempDir()
		if tc.images != "" {
			writeFile(t, filepath.Join(root, images), tc.images, 0o600)
		}
		if tc.containers != "" {
			writeFile(t, filepath.Join(root, containers), tc.containers, 0o600)
		}
		f := &fakeHost{acct: selfAccount(), look: map[string]bool{"podman": true}, trusted: trustUnder(filepath.Join(root, "var/lib/containers"))}
		c, found := diagnose(f, filepath.Join(root, "opt/lens"), root)["root-podman-images"]
		if found != (tc.want != "") {
			t.Errorf("%s: %+v", name, c)
		} else if found && (c.Status != StatusWarn || !strings.Contains(c.Detail, tc.want) || !strings.Contains(c.Detail, "podman system prune -a -f")) {
			t.Errorf("%s: %+v", name, c)
		}
		for _, argv := range f.calls {
			if argv[0] == "podman" {
				t.Errorf("%s: ran %v", name, argv)
			}
		}
	}
}
