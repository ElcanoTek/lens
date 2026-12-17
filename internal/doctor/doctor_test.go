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
	"syscall"
	"testing"
	"time"
)

// fakeHost is a machine where nothing exists unless a test says so.
type fakeHost struct {
	mu    sync.Mutex
	calls [][]string
	dirs  []string
	run   func(opts RunOptions, argv []string) (int, string)
	look  map[string]bool
	euid  int
	acct  *Account
}

func (f *fakeHost) host(root string) Host {
	return Host{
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
		DiskFree: func(string) (uint64, error) { return 100 << 30, nil },
		Now:      func() time.Time { return time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC) },
		Root:     root,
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
		mapEnv(map[string]string{"LENS_APP_DIR": dir, "LENS_SRC_DIR": dir}), f.host(t.TempDir()), Diagnose)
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

func TestBrokenInstallReportsWithoutCrashingOrRepairs(t *testing.T) {
	f := &fakeHost{}
	dir := t.TempDir()
	checks := byName(Diagnose(context.Background(),
		Options{App: filepath.Join(dir, "missing"), Src: filepath.Join(dir, "src"), User: "lens"}, f.host(dir)))
	for _, name := range []string{"readiness", "configuration", "binary", "release"} {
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

func TestPodmanProbeUsesServiceHomeNotRootCwd(t *testing.T) {
	app := t.TempDir()
	f := &fakeHost{euid: 0, acct: selfAccount(), look: map[string]bool{"podman": true}}
	f.run = func(opts RunOptions, argv []string) (int, string) {
		if contains(argv, "podman") && opts.Dir == app {
			return 0, ""
		}
		if contains(argv, "podman") {
			return 125, ""
		}
		return 127, ""
	}
	checks := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(t.TempDir())))
	if checks["podman"].Status != StatusOK {
		t.Fatalf("podman = %+v", checks["podman"])
	}
	var probe []string
	for _, argv := range f.calls {
		if contains(argv, "podman") {
			probe = argv
			break
		}
	}
	if strings.Join(probe[:4], " ") != "runuser -u lens --" {
		t.Fatalf("probe = %v", probe)
	}
	// The image probe runs only once podman works, and the same way.
	if checks["chrome-image"].Status != StatusOK || !strings.Contains(checks["chrome-image"].Detail, "standalone-chrome") {
		t.Fatalf("chrome-image = %+v", checks["chrome-image"])
	}
}

func TestPodmanRootlessPrerequisites(t *testing.T) {
	root := t.TempDir()
	app := t.TempDir()
	f := &fakeHost{euid: 1000, acct: selfAccount(), look: map[string]bool{"podman": true}}
	checks := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(root)))
	if c := checks["podman-rootless"]; c.Status != StatusWarn || !strings.Contains(c.Detail, "/etc/subuid") {
		t.Fatalf("podman-rootless = %+v", c)
	}
	if _, ok := checks["chrome-image"]; ok {
		t.Fatal("chrome-image probed although podman does not work")
	}
	writeFile(t, filepath.Join(root, "etc/subuid"), "lens:200000:65536\n", 0o644)
	writeFile(t, filepath.Join(root, "etc/subgid"), "lens:200000:65536\n", 0o644)
	writeFile(t, filepath.Join(root, "var/lib/systemd/linger/lens"), "", 0o644)
	checks = byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(root)))
	if c := checks["podman-rootless"]; c.Status != StatusOK {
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
		Options{App: dir, Src: dir, User: "lens", PublicURL: "https://lens.example.com"}, f.host(dir)))
	for _, name := range []string{"readiness", "public-tls"} {
		if checks[name].Status != StatusFail {
			t.Errorf("%s = %+v, want fail", name, checks[name])
		}
	}
}

func TestServiceUserCanRead(t *testing.T) {
	lensAcct := Account{UID: 987, GID: 987}
	cases := []struct {
		name string
		fi   FileInfo
		acct Account
		want bool
	}{
		{"root-owned private", FileInfo{Mode: 0o600, UID: 0, GID: 0}, lensAcct, false},
		{"owned private", FileInfo{Mode: 0o600, UID: 987, GID: 987}, lensAcct, true},
		{"root owner, lens group 0640", FileInfo{Mode: 0o640, UID: 0, GID: 987}, lensAcct, true},
		{"owner without read bit", FileInfo{Mode: 0o044, UID: 987, GID: 987}, lensAcct, false},
		{"supplementary group", FileInfo{Mode: 0o640, UID: 0, GID: 50}, Account{UID: 987, GID: 987, Groups: []int{50}}, true},
		{"world readable", FileInfo{Mode: 0o604, UID: 0, GID: 0}, lensAcct, true},
	}
	for _, tc := range cases {
		if got := ServiceUserCanRead(tc.fi, tc.acct); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFlagsEnvTheServiceUserCannotRead(t *testing.T) {
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	writeFile(t, env, "OPENROUTER_API_KEY=x\n", 0o600)
	f := &fakeHost{acct: &Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1}}
	checks := byName(Diagnose(context.Background(), Options{App: dir, Src: dir, User: "lens"}, f.host(dir)))
	if c := checks["env-readable"]; c.Status != StatusFail || !strings.Contains(c.Detail, "chown root:lens "+env) {
		t.Fatalf("env-readable = %+v", c)
	}
	if checks["env-permissions"].Status != StatusOK {
		t.Fatalf("env-permissions = %+v", checks["env-permissions"])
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
		c := byName(Diagnose(context.Background(), Options{App: dir, Src: dir, User: "lens"}, f.host(dir)))["sshd-passwords"]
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
	if _, ok := byName(Diagnose(context.Background(), Options{App: dir, Src: dir, User: "lens"}, f.host(dir)))["sshd-passwords"]; ok {
		t.Fatal("sshd-passwords reported without root")
	}
}

// goRelease lays out a deployed Go release under app.
func goRelease(t *testing.T, app, rev string) {
	t.Helper()
	writeFile(t, filepath.Join(app, "bin/lens"), "#!/bin/sh\n", 0o755)
	writeFile(t, filepath.Join(app, ".deployed-revision"), rev+"\n", 0o644)
}

func TestBinaryMatchesDeployedRevision(t *testing.T) {
	rev := strings.Repeat("ab", 20)
	for _, tc := range []struct {
		name, version, status string
	}{
		{"match", "lens v1 (" + rev + ")", StatusOK},
		{"stale", "lens v0 (" + strings.Repeat("cd", 20) + ")", StatusFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := t.TempDir()
			goRelease(t, app, rev)
			f := &fakeHost{}
			f.run = func(_ RunOptions, argv []string) (int, string) {
				if argv[0] == filepath.Join(app, "bin/lens") && argv[1] == "--version" {
					return 0, tc.version
				}
				if argv[0] == "git" && contains(argv, "rev-parse") {
					return 0, rev
				}
				return 127, ""
			}
			checks := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(t.TempDir())))
			if checks["binary"].Status != tc.status {
				t.Fatalf("binary = %+v", checks["binary"])
			}
			if checks["release"].Status != StatusOK {
				t.Fatalf("release = %+v", checks["release"])
			}
		})
	}
}

func TestRunningBinaryAndAssets(t *testing.T) {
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
	f.run = func(_ RunOptions, argv []string) (int, string) {
		if argv[0] == "systemctl" && contains(argv, "--property=MainPID") {
			return 0, "42"
		}
		return 127, ""
	}
	checks := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(root)))
	if checks["running-binary"].Status != StatusOK {
		t.Fatalf("running-binary = %+v", checks["running-binary"])
	}
	if checks["assets"].Status != StatusOK {
		t.Fatalf("assets = %+v", checks["assets"])
	}
}

func TestPythonVenvLeftoverIsAdvisory(t *testing.T) {
	app := t.TempDir()
	f := &fakeHost{}
	if c := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(app)))["python-venv"]; c.Status != StatusOK {
		t.Fatalf("python-venv = %+v", c)
	}
	if err := os.MkdirAll(filepath.Join(app, ".venv/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(app)))["python-venv"]
	if c.Status != StatusWarn || !strings.Contains(c.Detail, ".venv") {
		t.Fatalf("python-venv = %+v", c)
	}
}

func TestAuthDatabases(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	app := t.TempDir()
	db := filepath.Join(t.TempDir(), "access.db")
	writeFile(t, filepath.Join(app, ".env"), "LENS_AUTH_MODE=central\nOPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY="+key+
		"\nLENS_ACCESS_DB="+db+"\n", 0o600)
	f := &fakeHost{acct: selfAccount()}
	diag := func() map[string]Check {
		return byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(t.TempDir())))
	}
	c := diag()
	if c["access-db"].Status != StatusFail || !strings.Contains(c["access-db"].Detail, db) {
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
	f.acct = &Account{UID: os.Getuid() + 1}
	if c := diag()["access-db"]; c.Status != StatusFail || !strings.Contains(c.Detail, "chown -h lens:lens "+db) {
		t.Fatalf("foreign access-db = %+v", c)
	}
}

func TestManagedFilesAndJobs(t *testing.T) {
	app := t.TempDir()
	f := &fakeHost{acct: selfAccount()}
	diag := func() map[string]Check {
		return byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(t.TempDir())))
	}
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
	f.acct = &Account{UID: os.Getuid() + 1}
	if m := diag()["managed-files"]; m.Status != StatusFail || !strings.Contains(m.Detail, "chown -h lens:lens "+filepath.Join(app, "managed-files")) ||
		strings.Contains(m.Detail, "chown -R") {
		t.Fatalf("foreign managed-files = %+v", m)
	}
}

// managed-files is the service's: a link it planted in place of spool (to
// /etc, or to a directory of its own) is reported, not followed, and never
// earns a chown, let alone chown -R.
func TestManagedFilesFlagsALinkInsteadOfFollowingIt(t *testing.T) {
	for _, target := range []string{"own", "foreign"} {
		app := t.TempDir()
		for _, sub := range []string{"inputs", "outputs"} {
			if err := os.MkdirAll(filepath.Join(app, "managed-files", sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		elsewhere := t.TempDir()
		if err := os.Symlink(elsewhere, filepath.Join(app, "managed-files/spool")); err != nil {
			t.Fatal(err)
		}
		f := &fakeHost{acct: selfAccount()}
		if target == "foreign" {
			// What the link points at is someone else's, as /etc would be.
			f.acct = &Account{UID: os.Getuid() + 1}
		}
		m := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(t.TempDir())))["managed-files"]
		if m.Status != StatusFail || !strings.Contains(m.Detail, filepath.Join(app, "managed-files/spool")) ||
			!strings.Contains(m.Detail, "symlink") || strings.Contains(m.Detail, "chown -") {
			t.Fatalf("%s: managed-files = %+v", target, m)
		}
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
	c := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(root)))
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
	if c := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(root)))["os-support"]; c.Status != StatusOK {
		t.Fatalf("os-support = %+v", c)
	}
}

func TestDoctorDoesNotRequireGoOrMake(t *testing.T) {
	app := t.TempDir()
	f := &fakeHost{look: map[string]bool{
		"git":       true,
		"curl":      true,
		"rsync":     true,
		"dnf":       true,
		"systemctl": true,
	}}
	checks := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(app)))
	if _, hasMake := checks["make"]; hasMake {
		t.Fatalf("doctor must not require make on a signed-release box: %+v", checks["make"])
	}
	if checks["go-toolchain"].Status != StatusOK {
		t.Fatalf("go-toolchain without go installed = %+v, want StatusOK", checks["go-toolchain"])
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

// TestCaddyHTTP3Warning — bootstrap opens only TCP 443, so a Caddyfile whose
// global block does not limit protocols to h1 h2 is a warning whose remedy
// runs bootstrap's helper and reloads Caddy.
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
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "etc/caddy/Caddyfile"), tc.caddyfile, 0o644)
			f := &fakeHost{look: map[string]bool{"caddy": true}}
			f.run = func(RunOptions, []string) (int, string) { return 0, "" }
			c := byName(Diagnose(context.Background(), Options{App: root, Src: "/opt/lens-src", User: "lens"}, f.host(root)))["caddy-http3"]
			if c.Status != tc.status {
				t.Fatalf("%+v", c)
			}
			if tc.status == StatusWarn && !strings.Contains(c.Detail, ". /opt/lens-src/scripts/lib/caddy-site.sh && { lens_caddy_ensure_global /etc/caddy/Caddyfile || [ $? = 3 ]; }") {
				t.Fatalf("remedy = %q", c.Detail)
			}
		})
	}
}

// The service account may write managed-files, never the Lens home itself:
// there it could swap .env or bin/ for a link root follows.
func TestAppDirMustNotBeWritableByTheServiceUser(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	diag := func(acct *Account) Check {
		f := &fakeHost{acct: acct}
		return byName(Diagnose(context.Background(), Options{App: dir, Src: dir, User: "lens"}, f.host(dir)))["app-dir"]
	}
	other := &Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1}
	if c := diag(other); c.Status != StatusOK {
		t.Fatalf("root-style 0755 home: %+v", c)
	}
	// The service account owns it, as releases before this one left it.
	if c := diag(selfAccount()); c.Status != StatusFail || !strings.Contains(c.Detail, "run lens update") {
		t.Fatalf("service-owned home: %+v", c)
	}
	// Group-writable for the service's group, or world-writable.
	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	if c := diag(&Account{UID: os.Getuid() + 1, GID: os.Getgid()}); c.Status != StatusFail {
		t.Fatalf("group-writable home: %+v", c)
	}
	if err := os.Chmod(dir, 0o757); err != nil {
		t.Fatal(err)
	}
	if c := diag(other); c.Status != StatusFail {
		t.Fatalf("world-writable home: %+v", c)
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
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "etc/caddy/Caddyfile"), tc.caddyfile, 0o644)
			f := &fakeHost{look: map[string]bool{"caddy": true, "curl": true}}
			f.run = func(_ RunOptions, argv []string) (int, string) {
				if argv[0] == "curl" && argv[len(argv)-1] == "http://localhost:2019/" && !tc.apiAnswers {
					return 7, ""
				}
				return 0, ""
			}
			c := byName(Diagnose(context.Background(), Options{App: root, Src: "/opt/lens-src", User: "lens"}, f.host(root)))["caddy-admin"]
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
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "etc/caddy/Caddyfile"), "http:// {\n}\n", 0o644)
	f := &fakeHost{look: map[string]bool{"caddy": true}}
	f.run = func(RunOptions, []string) (int, string) { return 0, "" }
	remedy := byName(Diagnose(context.Background(), Options{App: root, Src: "/opt/lens-src", User: "lens"}, f.host(root)))["caddy-admin"].Detail
	_, cmd, ok := strings.Cut(remedy, "run: ")
	if !ok {
		t.Fatalf("remedy = %q", remedy)
	}
	cmd = strings.Replace(cmd, ". /opt/lens-src/scripts/lib/caddy-site.sh && ", "", 1)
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

// Doctor runs as root, so it must not run bin/lens or git where the service
// account could have put code: a replaced binary, or a .git/config naming an
// fsmonitor or hook. Its own git keeps hooks and fsmonitor off.
func TestDoctorRunsNothingTheServiceAccountCanWrite(t *testing.T) {
	rev := strings.Repeat("ab", 20)
	setup := func(t *testing.T) (app, src string) {
		app, src = t.TempDir(), t.TempDir()
		goRelease(t, app, rev)
		writeFile(t, filepath.Join(src, ".git/config"), "[core]\n", 0o644)
		return app, src
	}
	diagnose := func(app, src string, acct *Account) (map[string]Check, [][]string) {
		f := &fakeHost{acct: acct}
		f.run = func(_ RunOptions, argv []string) (int, string) {
			if argv[0] == "git" && contains(argv, "rev-parse") {
				return 0, rev
			}
			if argv[0] == "git" {
				return 0, ""
			}
			return 0, "lens v1 (" + rev + ")"
		}
		checks := byName(Diagnose(context.Background(), Options{App: app, Src: src, User: "lens"}, f.host(t.TempDir())))
		return checks, f.calls
	}
	ran := func(calls [][]string, name string) []string {
		for _, argv := range calls {
			if argv[0] == name {
				return argv
			}
		}
		return nil
	}

	t.Run("root's tree", func(t *testing.T) {
		app, src := setup(t)
		checks, calls := diagnose(app, src, &Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1})
		if checks["binary"].Status != StatusOK || checks["release"].Status != StatusOK || checks["checkout"].Status != StatusOK {
			t.Fatalf("binary=%+v release=%+v checkout=%+v", checks["binary"], checks["release"], checks["checkout"])
		}
		git := strings.Join(ran(calls, "git"), " ")
		if !strings.Contains(git, "-c core.hooksPath=/dev/null -c core.fsmonitor=false") {
			t.Fatalf("git ran with hooks or fsmonitor on: %s", git)
		}
	})
	t.Run("service-owned tree", func(t *testing.T) {
		app, src := setup(t)
		checks, calls := diagnose(app, src, selfAccount())
		if c := checks["binary"]; c.Status != StatusFail || !strings.Contains(c.Detail, "Not run: the service account can write") {
			t.Fatalf("binary = %+v", c)
		}
		for _, name := range []string{"release", "checkout"} {
			if c := checks[name]; c.Status != StatusFail || !strings.Contains(c.Detail, "root will not run git in "+src) {
				t.Fatalf("%s = %+v", name, c)
			}
		}
		if argv := ran(calls, filepath.Join(app, "bin/lens")); argv != nil {
			t.Fatalf("ran the service's binary: %v", argv)
		}
		if argv := ran(calls, "git"); argv != nil {
			t.Fatalf("ran git in the service's checkout: %v", argv)
		}
	})
	t.Run("one writable file", func(t *testing.T) {
		app, src := setup(t)
		other := &Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1}
		if err := os.Chmod(filepath.Join(src, ".git/config"), 0o666); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(app, "bin"), 0o777); err != nil {
			t.Fatal(err)
		}
		checks, calls := diagnose(app, src, other)
		if c := checks["binary"]; c.Status != StatusFail || !strings.Contains(c.Detail, filepath.Join(app, "bin")) {
			t.Fatalf("binary = %+v", c)
		}
		if c := checks["checkout"]; c.Status != StatusFail || !strings.Contains(c.Detail, filepath.Join(src, ".git/config")) {
			t.Fatalf("checkout = %+v", c)
		}
		if ran(calls, "git") != nil || ran(calls, filepath.Join(app, "bin/lens")) != nil {
			t.Fatalf("ran code the service could write: %v", calls)
		}
	})
	// A tree root cannot check is a tree root does not run git in.
	t.Run("unreadable tree", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a mode 000 directory")
		}
		app, src := setup(t)
		locked := filepath.Join(src, "locked")
		if err := os.Mkdir(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		checks, calls := diagnose(app, src, &Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1})
		if c := checks["checkout"]; c.Status != StatusFail || !strings.Contains(c.Detail, "cannot check who can write "+src) {
			t.Fatalf("checkout = %+v", c)
		}
		if argv := ran(calls, "git"); argv != nil {
			t.Fatalf("ran git in a checkout it could not check: %v", argv)
		}
	})
	t.Run("linked binary", func(t *testing.T) {
		app, src := setup(t)
		elsewhere := filepath.Join(t.TempDir(), "lens")
		writeFile(t, elsewhere, "#!/bin/sh\n", 0o755)
		bin := filepath.Join(app, "bin/lens")
		if err := os.Remove(bin); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, bin); err != nil {
			t.Fatal(err)
		}
		checks, calls := diagnose(app, src, &Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1})
		if c := checks["binary"]; c.Status != StatusFail || !strings.Contains(c.Detail, bin+" is a symlink") {
			t.Fatalf("binary = %+v", c)
		}
		if ran(calls, bin) != nil {
			t.Fatal("ran a linked binary")
		}
	})
}

// A sticky directory (/tmp) lets the owner of an entry remove it, so a link
// the service account owns there is a link it can repoint between the check
// and root's use of the path, whatever the link points at now.
func TestServiceWritablePathChecksTheLinksOnTheWay(t *testing.T) {
	fi, err := os.Lstat("/tmp")
	if err != nil || fi.Mode()&os.ModeSticky == 0 {
		t.Skip("needs a sticky /tmp")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) == os.Getuid() {
		t.Skip("needs a /tmp this account does not own")
	}
	tree := t.TempDir()
	writeFile(t, filepath.Join(tree, "scripts/update.sh"), "#!/bin/bash\n", 0o755)
	link := filepath.Join("/tmp", fmt.Sprintf("lens-trust-test-%d", os.Getpid()))
	if err := os.Symlink(tree, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
	// The test's account plays the service and owns the link.
	p, err := ServiceWritablePath(link, *selfAccount())
	if err != nil || p != link {
		t.Fatalf("ServiceWritablePath(%s) = %q, %v; want the link itself", link, p, err)
	}
	// Through a second link, the first is still on the way.
	via := filepath.Join(t.TempDir(), "via")
	if err := os.Symlink(link, via); err != nil {
		t.Fatal(err)
	}
	if _, found, err := serviceReplaceablePath(via, Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1}); err != nil || found != "" {
		t.Fatalf("another account: found %q, %v", found, err)
	}
	if _, found, err := serviceReplaceablePath(via, *selfAccount()); err != nil || found == "" {
		t.Fatalf("the link's owner: found %q, %v", found, err)
	}
}

// The service account writes through a supplementary group as well as its
// primary one.
func TestServiceWritablePathCountsSupplementaryGroups(t *testing.T) {
	tree := t.TempDir()
	writeFile(t, filepath.Join(tree, "scripts/update.sh"), "#!/bin/bash\n", 0o775)
	acct := Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1}
	if p, err := ServiceWritablePath(tree, acct); err != nil || p != "" {
		t.Fatalf("no shared group: %q, %v", p, err)
	}
	acct.Groups = []int{os.Getgid()}
	if p, err := ServiceWritablePath(tree, acct); err != nil || p != filepath.Join(tree, "scripts/update.sh") {
		t.Fatalf("shared supplementary group: %q, %v", p, err)
	}
}

// Doctor runs as root and prints chown remedies an operator will paste. For
// a link the service planted in its own /var/lib/lens (or in /opt/lens on a
// box not yet updated), a chown would hand the link's target to the service,
// so doctor flags the link instead and never reads through it.
func TestDoctorFlagsLinkedStateFilesInsteadOfChowningThem(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	secret := filepath.Join(t.TempDir(), "shadow")
	writeFile(t, secret, "LENS_AUTH_MODE=central\nOPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY="+key+"\n", 0o600)

	app, root := t.TempDir(), t.TempDir()
	tokens := filepath.Join(root, "var/lib/lens/api_tokens.db")
	if err := os.MkdirAll(filepath.Dir(tokens), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, tokens); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(app, ".env")); err != nil {
		t.Fatal(err)
	}
	f := &fakeHost{acct: &Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1}}
	checks := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(root)))
	if c := checks["configuration"]; c.Status != StatusFail || !strings.Contains(c.Detail, "is a symlink") {
		t.Fatalf("configuration = %+v", c)
	}
	if c := checks["env-readable"]; c.Name != "" {
		t.Fatalf("checked a linked .env's owner: %+v", c)
	}
	if c := checks["token-db"]; c.Status != StatusFail || !strings.Contains(c.Detail, "symlink") {
		t.Fatalf("token-db = %+v", c)
	}
	for _, c := range checks {
		suggests := strings.Contains(c.Detail, "chown lens:") || strings.Contains(c.Detail, "chown root:") || strings.Contains(c.Detail, "chmod 6")
		if suggests && (strings.Contains(c.Detail, tokens) || strings.Contains(c.Detail, ".env")) {
			t.Fatalf("%s suggests chowning a link: %s", c.Name, c.Detail)
		}
	}
}

// A FIFO the service put in place of its job queue must not hang doctor.
func TestDoctorDoesNotBlockOnAFIFOJobQueue(t *testing.T) {
	app := t.TempDir()
	jobs := filepath.Join(app, "managed-files/outputs/_jobs.json")
	if err := os.MkdirAll(filepath.Dir(jobs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(jobs, 0o644); err != nil {
		t.Fatalf("fixture: mkfifo: %v", err)
	}
	done := make(chan Check, 1)
	go func() {
		f := &fakeHost{acct: &Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1}}
		done <- byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(t.TempDir())))["jobs"]
	}()
	select {
	case c := <-done:
		if c.Status == StatusOK {
			t.Fatalf("jobs = %+v", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("doctor blocked opening a FIFO")
	}
}

// The app dir is only as safe as the way to it: a directory above it that the
// service can write (here world-writable) lets it swap the whole directory
// under root, though the directory itself is root-style 0755. Reached
// through a link, the link's target's parents count.
func TestAppDirCountsTheWayToIt(t *testing.T) {
	open := filepath.Join(t.TempDir(), "open")
	app := filepath.Join(open, "lens")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	via := filepath.Join(t.TempDir(), "via")
	if err := os.Symlink(app, via); err != nil {
		t.Fatal(err)
	}
	f := &fakeHost{acct: &Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1}}
	for _, path := range []string{app, via} {
		c := byName(Diagnose(context.Background(), Options{App: path, Src: path, User: "lens"}, f.host(t.TempDir())))["app-dir"]
		if c.Status != StatusFail || !strings.Contains(c.Detail, "can write "+open) {
			t.Fatalf("app-dir %s = %+v", path, c)
		}
	}
}

// A bin/ root took from the service account (marked by update) holds a
// binary root must not run, though it is root's now.
func TestDoctorNeverRunsAMarkedBinary(t *testing.T) {
	rev := strings.Repeat("ab", 20)
	app := t.TempDir()
	goRelease(t, app, rev)
	writeFile(t, filepath.Join(app, "bin", ServiceOwnedMarker), "", 0o644)
	f := &fakeHost{acct: &Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1}}
	c := byName(Diagnose(context.Background(), Options{App: app, Src: t.TempDir(), User: "lens"}, f.host(t.TempDir())))["binary"]
	if c.Status != StatusFail || !strings.Contains(c.Detail, "Not run") {
		t.Fatalf("binary = %+v", c)
	}
	for _, argv := range f.calls {
		if argv[0] == filepath.Join(app, "bin/lens") {
			t.Fatalf("ran a marked binary: %v", argv)
		}
	}
}

// chromeImageCheck runs doctor as root with working podman on app and
// returns its chrome-image check, failing the test if doctor blocks.
func chromeImageCheck(t *testing.T, app string) Check {
	t.Helper()
	t.Setenv("LENS_DEEP_SCRAPE_IMAGE", "")
	f := &fakeHost{euid: 0, acct: selfAccount(), look: map[string]bool{"podman": true}}
	f.run = func(opts RunOptions, argv []string) (int, string) {
		if contains(argv, "podman") && opts.Dir == app {
			return 0, ""
		}
		return 127, ""
	}
	h := f.host(t.TempDir())
	done := make(chan Check, 1)
	go func() {
		done <- byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, h))["chrome-image"]
	}()
	select {
	case c := <-done:
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("doctor blocked reading config.json")
	}
	return Check{}
}

// config.json is the service's file: doctor (root) reads it for the Chrome
// image without hanging on a FIFO the service put in its place.
func TestDoctorDoesNotBlockOnAFIFOConfigJSON(t *testing.T) {
	app := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(app, "config.json"), 0o644); err != nil {
		t.Fatalf("fixture: mkfifo: %v", err)
	}
	if c := chromeImageCheck(t, app); !strings.Contains(c.Detail, "standalone-chrome") {
		t.Fatalf("FIFO config.json: chrome-image = %+v", c)
	}
}

// Nor does it take an image name from whatever a link in its place points at.
func TestDoctorDoesNotFollowALinkedConfigJSON(t *testing.T) {
	app := t.TempDir()
	elsewhere := filepath.Join(t.TempDir(), "config.json")
	writeFile(t, elsewhere, `{"deep_scrape_image": "attacker/image"}`, 0o600)
	if err := os.Symlink(elsewhere, filepath.Join(app, "config.json")); err != nil {
		t.Fatal(err)
	}
	if c := chromeImageCheck(t, app); strings.Contains(c.Detail, "attacker") || !strings.Contains(c.Detail, "standalone-chrome") {
		t.Fatalf("linked config.json: chrome-image = %+v", c)
	}
	// The same file, read directly, does set the image: the link is what is refused.
	app = t.TempDir()
	writeFile(t, filepath.Join(app, "config.json"), `{"deep_scrape_image": "attacker/image"}`, 0o600)
	if c := chromeImageCheck(t, app); !strings.Contains(c.Detail, "attacker/image") {
		t.Fatalf("regular config.json: chrome-image = %+v", c)
	}
}

// A database path whose directory is a link (LENS_ACCESS_DB=.../sub/x with
// sub -> /etc) must not get a chown remedy either: it would act on the file
// in the link's target directory.
func TestDoctorGivesNoChownRemedyThroughALinkedDirectory(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	etc := t.TempDir()
	writeFile(t, filepath.Join(etc, "shadow"), "root:x\n", 0o640)
	// The state directory is the service's to write (world-writable here,
	// as the service account is not this test's), so it could repoint sub.
	state := t.TempDir()
	if err := os.Chmod(state, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(etc, filepath.Join(state, "sub")); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(state, "sub", "shadow")
	app := t.TempDir()
	writeFile(t, filepath.Join(app, ".env"), "LENS_AUTH_MODE=central\nOPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY="+key+
		"\nLENS_ACCESS_DB="+db+"\n", 0o600)
	// Another account, so the real file's owner would earn a chown remedy.
	f := &fakeHost{acct: &Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1}}
	c := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(t.TempDir())))["access-db"]
	if c.Status != StatusFail || strings.Contains(c.Detail, "chown") && !strings.Contains(c.Detail, "do not chown") ||
		!strings.Contains(c.Detail, "can be replaced by lens") {
		t.Fatalf("access-db = %+v", c)
	}
	// A link in a directory the service cannot write (root's /var ->
	// /private/var) is not the service's to repoint: the remedy stands.
	if err := os.Chmod(state, 0o755); err != nil {
		t.Fatal(err)
	}
	c = byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(t.TempDir())))["access-db"]
	if c.Status != StatusFail || !strings.Contains(c.Detail, "chown -h lens:lens "+db) {
		t.Fatalf("access-db through a link only root controls = %+v", c)
	}
}

// chown acts on the inode: a database with another hard link (a host file
// the service linked in where fs.protected_hardlinks is off) never earns one.
func TestDoctorGivesNoChownRemedyForAHardLinkedDatabase(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	victim := filepath.Join(t.TempDir(), "shadow")
	writeFile(t, victim, "root:x\n", 0o640)
	db := filepath.Join(t.TempDir(), "api_tokens.db")
	if err := os.Link(victim, db); err != nil {
		t.Fatalf("fixture: hard link: %v", err)
	}
	app := t.TempDir()
	writeFile(t, filepath.Join(app, ".env"), "LENS_AUTH_MODE=central\nOPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY="+key+
		"\nLENS_API_TOKEN_DB="+db+"\n", 0o600)
	f := &fakeHost{acct: &Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1}}
	c := byName(Diagnose(context.Background(), Options{App: app, Src: app, User: "lens"}, f.host(t.TempDir())))["token-db"]
	if c.Status != StatusFail || !strings.Contains(c.Detail, "hard links") || strings.Contains(c.Detail, "chown -h") {
		t.Fatalf("token-db = %+v", c)
	}
}
