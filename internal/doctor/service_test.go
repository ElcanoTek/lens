// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ElcanoTek/lens/internal/runner"
)

// within fails the test instead of hanging when fn blocks (a FIFO opened
// for reading without O_NONBLOCK waits for a writer forever).
func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("%s blocked (a FIFO opened without O_NONBLOCK?)", what)
	}
}

func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

// recordingHost is the real machine with every command and every path
// doctor's root half asks about recorded. Commands that reach real services
// (systemctl, curl, sshd, rpm, caddy) answer 127 instead of running; every
// other command really runs, so a planted binary or a git shim on PATH
// would leave its canary.
type recordingHost struct {
	mu    sync.Mutex
	argv  [][]string
	paths []string
}

func (r *recordingHost) note(p string) {
	r.mu.Lock()
	r.paths = append(r.paths, p)
	r.mu.Unlock()
}

func (r *recordingHost) host(root string, service func([]string) ([]byte, error)) Host {
	h := Host{Root: root}.withDefaults()
	run, stat, lstat, trusted, same := h.Run, h.Stat, h.Lstat, h.Trusted, h.SameFile
	h.Run = func(ctx context.Context, opts RunOptions, name string, args ...string) (int, string) {
		r.mu.Lock()
		r.argv = append(r.argv, append([]string{name}, args...))
		r.mu.Unlock()
		switch name {
		case "systemctl", "curl", "sshd", "rpm", "caddy":
			return 127, ""
		}
		return run(ctx, opts, name, args...)
	}
	h.Stat = func(p string) (FileInfo, error) { r.note(p); return stat(p) }
	h.Lstat = func(p string) (FileInfo, error) { r.note(p); return lstat(p) }
	h.Trusted = func(p string) error { r.note(p); return trusted(p) }
	h.SameFile = func(a, b string) bool { r.note(a); r.note(b); return same(a, b) }
	h.DiskFree = func(p string) (uint64, error) { r.note(p); return 100 << 30, nil }
	h.LookPath = func(name string) bool { return name == "git" || name == "podman" || name == "caddy" }
	h.Service = func(_ context.Context, _ Options, args []string) ([]byte, error) { return service(args) }
	return h
}

// On the old layout the service account owns the whole Lens home, so the
// root half must run nothing from it (no planted bin/lens), run no git (a
// shim first on PATH stands in for a checkout's hooks and filters), read
// nothing in it (a FIFO .env would block a plain open forever) and ask about
// nothing below it: its only question is whether the home is root's.
func TestRootHalfLeavesTheOldLayoutHomeAlone(t *testing.T) {
	app, shims, canaries := t.TempDir(), t.TempDir(), t.TempDir()
	plant := func(path string) {
		writeFile(t, path, "#!/bin/sh\ntouch "+filepath.Join(canaries, filepath.Base(path))+"-ran-as-$(id -u)\necho lens\n", 0o755)
	}
	plant(filepath.Join(app, "bin/lens"))
	plant(filepath.Join(shims, "git"))
	t.Setenv("PATH", shims+":"+os.Getenv("PATH"))
	mkfifo(t, filepath.Join(app, ".env"))
	mkfifo(t, filepath.Join(app, ".deployed-revision"))
	mkfifo(t, filepath.Join(app, "config.json"))
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "etc/caddy/Caddyfile"), "http:// {\n}\n", 0o644)

	rec := &recordingHost{}
	var checks map[string]Check
	within(t, "doctor's root half", func() {
		checks = byName(Diagnose(context.Background(), Options{App: app, User: "lens"},
			rec.host(root, func([]string) ([]byte, error) { return []byte(`{"checks":[]}`), nil })))
	})

	if ents, _ := os.ReadDir(canaries); len(ents) > 0 {
		for _, e := range ents {
			t.Errorf("root half ran a planted program: %s", e.Name())
		}
	}
	for _, argv := range rec.argv {
		if argv[0] == "git" || strings.HasPrefix(argv[0], app) {
			t.Errorf("root half ran %v", argv)
		}
	}
	for _, p := range rec.paths {
		if p != app && strings.HasPrefix(p, app) {
			t.Errorf("root half looked at %s inside the old-layout home", p)
		}
	}
	// An old-layout box can no longer be updated: doctor fails it and points
	// at the out-of-band migration.
	if c := checks["layout"]; c.Status != StatusFail || !strings.Contains(c.Detail, "lens migrate-layout") {
		t.Errorf("layout = %+v, want a failure naming lens migrate-layout", c)
	}
	for _, c := range checks {
		if strings.Contains(c.Detail, app) {
			t.Errorf("%s names a path in the old-layout home: %q", c.Name, c.Detail)
		}
	}
}

// Doctor never runs git, on either layout.
func TestDoctorRunsNoGit(t *testing.T) {
	for _, layout := range []string{"old", "new"} {
		t.Run(layout, func(t *testing.T) {
			app := t.TempDir()
			f := &fakeHost{look: map[string]bool{"git": true}}
			if layout == "new" {
				f.trusted = trustUnder(app)
			}
			run(context.Background(), nil, &bytes.Buffer{}, &bytes.Buffer{},
				mapEnv(map[string]string{"LENS_APP_DIR": app, "LENS_SRC_DIR": app}), f.host(app), Diagnose)
			for _, argv := range f.calls {
				if argv[0] == "git" {
					t.Fatalf("doctor ran %v", argv)
				}
			}
		})
	}
}

// brokenBox makes every check that can name a file fail: the service's
// files are links, FIFOs and files it does not own, the release is missing,
// Podman is broken and Caddy's admin API is on.
func brokenBox(t *testing.T, app, root string) {
	t.Helper()
	writeFile(t, filepath.Join(app, ".env"), "LENS_AUTH_MODE=central\nLENS_ACCESS_DB=data/access.db\n"+
		"LENS_API_TOKEN_DB="+filepath.Join(app, "managed-files/tokens.db")+"\n", 0o644)
	symlink(t, "/etc/passwd", filepath.Join(app, "data/access.db"))
	mkfifo(t, filepath.Join(app, "managed-files/tokens.db"))
	symlink(t, "/etc", filepath.Join(app, "managed-files/inputs"))
	mkfifo(t, filepath.Join(app, "managed-files/spool"))
	mkfifo(t, filepath.Join(app, "managed-files/outputs/_jobs.json"))
	mkfifo(t, filepath.Join(app, "config.json"))
	if err := os.MkdirAll(filepath.Join(app, ".venv"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "etc/caddy/Caddyfile"), "http:// {\n}\n", 0o644)
}

// No remedy is a root command on a path in the service's set S: no remedy
// names an S path at all, none is a chown or chmod for root to run, and on
// the old layout no check names a path in the Lens home.
func TestNoRemedyNamesAServicePath(t *testing.T) {
	for _, layout := range []string{"old", "new"} {
		for _, foreign := range []bool{false, true} {
			name := layout
			if foreign {
				name += "/foreign-owner"
			}
			t.Run(name, func(t *testing.T) {
				app, root := t.TempDir(), t.TempDir()
				brokenBox(t, app, root)
				f := &fakeHost{euid: 0, acct: selfAccount(), runtime: "/run/user/990",
					look: map[string]bool{"podman": true, "caddy": true, "curl": true}}
				if layout == "new" {
					f.trusted = trustUnder(app)
				}
				if foreign {
					other := os.Geteuid() + 1
					f.svcUID = &other
				}
				f.run = func(_ RunOptions, argv []string) (int, string) {
					if argv[0] == "systemctl" && contains(argv, "--property=MainPID") {
						return 0, "42"
					}
					return 1, ""
				}
				var checks []Check
				within(t, "doctor", func() {
					checks = Diagnose(context.Background(), Options{App: app, User: "lens"}, f.host(root))
				})
				service := []string{
					filepath.Join(app, "managed-files"), filepath.Join(app, "data"), filepath.Join(app, ".local"),
					filepath.Join(app, ".config"), filepath.Join(app, ".cache"), filepath.Join(root, "var/lib/lens"),
				}
				var failing int
				for _, c := range checks {
					if c.Status != StatusOK {
						failing++
					}
					for _, bad := range []string{"chown", "sudo chmod", "chmod -R"} {
						if strings.Contains(c.Detail, bad) {
							t.Errorf("%s: %q is a root ownership remedy", c.Name, c.Detail)
						}
					}
					if layout == "old" && strings.Contains(c.Detail, app) {
						t.Errorf("%s names a path in the old-layout home: %q", c.Name, c.Detail)
					}
					for _, s := range service {
						if c.Status != StatusOK && strings.Contains(c.Detail, s) {
							t.Errorf("%s: remedy names the service's %s: %q", c.Name, s, c.Detail)
						}
					}
				}
				byN := byName(checks)
				for _, want := range []string{"access-db", "token-db", "managed-files", "jobs", "config-readable", "python-venv", "caddy-admin"} {
					if byN[want].Status == StatusOK || byN[want].Name == "" {
						t.Errorf("%s = %+v, want it reported", want, byN[want])
					}
				}
				if failing < 10 {
					t.Fatalf("only %d checks failed; the box is not broken enough to test the remedies", failing)
				}
			})
		}
	}
}

// The service half reports symlinks and FIFOs in the service's files and
// does not follow or block on them: every link below points at something
// that would pass if it were followed.
func TestServiceHalfReportsLinksAndFIFOsWithoutFollowing(t *testing.T) {
	key := "AUTH_SIGNING_PUBKEY=" + strings.Repeat("A", 43) + "=\n"
	elsewhere := t.TempDir()
	writeFile(t, filepath.Join(elsewhere, "env"), "OPENROUTER_API_KEY=x\n"+key, 0o600)
	writeFile(t, filepath.Join(elsewhere, "access.db"), "", 0o600)
	for _, sub := range []string{"inputs", "outputs", "spool"} {
		if err := os.MkdirAll(filepath.Join(elsewhere, "mf", sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(elsewhere, "mf/outputs/_jobs.json"), `{"jobs":[]}`, 0o644)

	t.Run("links", func(t *testing.T) {
		app := t.TempDir()
		symlink(t, filepath.Join(elsewhere, "env"), filepath.Join(app, ".env"))
		symlink(t, filepath.Join(elsewhere, "mf"), filepath.Join(app, "managed-files"))
		symlink(t, filepath.Join(elsewhere, "access.db"), filepath.Join(app, "access.db"))
		writeFile(t, filepath.Join(app, "token.env"), "", 0o600)
		checks := byName(serviceDiagnose(context.Background(), serviceOptions{Home: app}, (&fakeHost{}).host(t.TempDir()).withDefaults()))
		for name, want := range map[string]string{
			"env-permissions": "symlink", "env-readable": "symlink", "managed-files": "managed-files is a symlink",
			"jobs": "symlink",
		} {
			if c := checks[name]; c.Status == StatusOK || !strings.Contains(c.Detail, want) {
				t.Errorf("%s = %+v, want it reported as a %s", name, c, want)
			}
		}
	})

	t.Run("database links", func(t *testing.T) {
		app := t.TempDir()
		writeFile(t, filepath.Join(app, ".env"), "LENS_ACCESS_DB=access.db\n", 0o600)
		symlink(t, filepath.Join(elsewhere, "access.db"), filepath.Join(app, "access.db"))
		c := byName(serviceDiagnose(context.Background(), serviceOptions{Home: app}, (&fakeHost{}).host(t.TempDir()).withDefaults()))["access-db"]
		if c.Status != StatusFail || !strings.Contains(c.Detail, "a symlink") {
			t.Fatalf("access-db = %+v", c)
		}
	})

	t.Run("fifos", func(t *testing.T) {
		app := t.TempDir()
		for _, p := range []string{".env", "config.json", ".deployed-revision", "managed-files/outputs/_jobs.json"} {
			mkfifo(t, filepath.Join(app, p))
		}
		writeFile(t, filepath.Join(app, "bin/lens"), "#!/bin/sh\n", 0o755)
		var checks map[string]Check
		within(t, "the service half", func() {
			checks = byName(serviceDiagnose(context.Background(), serviceOptions{Home: app}, (&fakeHost{}).host(t.TempDir()).withDefaults()))
		})
		for name, want := range map[string]string{
			"env-permissions": "a FIFO", "env-readable": "not a regular file", "config-readable": "not a regular file",
			"jobs": "not a regular file", "binary": "",
		} {
			if c := checks[name]; c.Status == StatusOK || !strings.Contains(c.Detail, want) {
				t.Errorf("%s = %+v, want it reported (%s)", name, c, want)
			}
		}
	})
}

// What the service half prints is data (R7): root keeps only the check
// names it expects from it, once each, with one of the three statuses, and
// echoes each detail on one line with every control character removed.
func TestServiceOutputIsData(t *testing.T) {
	long := strings.Repeat("é", maxDetail)
	report, err := json.Marshal(map[string]any{"checks": []Check{
		{"configuration", StatusFail, "\x1b[2J\x1b]0;title\x07fine\nFAIL sshd-passwords: key-only\ttab\u009b31m\x7f"},
		{"configuration", StatusOK, "a second answer"},
		{"sshd-passwords", StatusOK, "key-only"}, // a root check: not the service's to report
		{"rm -rf /", StatusOK, "x"},
		{"disk", "OK", "wrong case"},
		{"jobs", StatusOK, long},
	}})
	if err != nil {
		t.Fatal(err)
	}
	app := t.TempDir()
	f := &fakeHost{service: func([]string) ([]byte, error) { return report, nil }}
	var out bytes.Buffer
	run(context.Background(), nil, &out, &bytes.Buffer{}, mapEnv(map[string]string{"LENS_APP_DIR": app}), f.host(app), Diagnose)
	checks := byName(Diagnose(context.Background(), Options{App: app, User: "lens"}, f.host(app)))

	c := checks["configuration"]
	if c.Status != StatusFail || c.Detail != "[2J]0;titlefine FAIL sshd-passwords: key-only tab31m" {
		t.Fatalf("configuration = %+q", c)
	}
	if _, ok := checks["sshd-passwords"]; ok {
		t.Error("the service half reported a root check")
	}
	if _, ok := checks["rm -rf /"]; ok {
		t.Error("an unknown check name was accepted")
	}
	if _, ok := checks["disk"]; ok {
		t.Error("a check with an unknown status was accepted")
	}
	if j := checks["jobs"]; len(j.Detail) > maxDetail+len("…") || !strings.HasSuffix(j.Detail, "…") {
		t.Errorf("jobs detail is %d bytes, want it capped", len(j.Detail))
	}
	if s := checks["service-checks"]; s.Status != StatusOK || !strings.Contains(s.Detail, "ignored 4") {
		t.Errorf("service-checks = %+v", s)
	}
	for i, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		for _, r := range line {
			if r < 0x20 && r != '\t' || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
				t.Fatalf("report line %d carries control character %U: %q", i, r, line)
			}
		}
		if strings.HasPrefix(line, "FAIL sshd-passwords") {
			t.Fatalf("the service half forged a report line: %q", line)
		}
	}
}

// A service half that cannot run, or prints something that is not a
// report, fails doctor, and the reason names no path.
func TestServiceHalfFailureIsReported(t *testing.T) {
	app := t.TempDir()
	want := map[string]string{
		"refused": "run doctor through the installed CLI: sudo lens doctor",
		"garbage": "its output is not a doctor report",
		"no home": "could not start in the Lens home, which the service account must be able to enter",
	}
	for name, svc := range map[string]func([]string) ([]byte, error){
		"no home": func([]string) ([]byte, error) {
			return nil, &runner.Error{Step: "lens", Reason: "could not start", Err: errors.New("chdir " + app + ": permission denied")}
		},
		"refused": func([]string) ([]byte, error) {
			return nil, &runner.Error{Step: "lens", Reason: "refusing to run " + app + "/bin/lens", Err: errors.New(app + " is not root's")}
		},
		"garbage": func([]string) ([]byte, error) { return []byte("not json " + app), nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeHost{service: svc}
			c := byName(Diagnose(context.Background(), Options{App: app, User: "lens"}, f.host(app)))["service-checks"]
			if c.Status != StatusFail || strings.Contains(c.Detail, app) || !strings.Contains(c.Detail, want[name]) {
				t.Fatalf("service-checks = %+v", c)
			}
		})
	}
}

// The production service half goes through the runner, which runs nothing
// for a caller who is not root.
func TestProductionServiceHalfNeedsTheRunner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root the runner would start the service half")
	}
	app := t.TempDir()
	h := (&fakeHost{}).host(app)
	h.Service = nil
	c := byName(Diagnose(context.Background(), Options{App: app, User: "lens"}, h))["service-checks"]
	if c.Status != StatusFail || !strings.Contains(c.Detail, "only root can start it") {
		t.Fatalf("service-checks = %+v", c)
	}
}

// Root tells the service half the layout, the main pid (old layout only)
// and the operator's Chrome image, and nothing else.
func TestServiceHalfArguments(t *testing.T) {
	for _, layout := range []string{"old", "new"} {
		t.Run(layout, func(t *testing.T) {
			app := t.TempDir()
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
			run(context.Background(), nil, &bytes.Buffer{}, &bytes.Buffer{},
				mapEnv(map[string]string{"LENS_APP_DIR": app, "LENS_DEEP_SCRAPE_IMAGE": " example/chrome:1 "}), f.host(app), Diagnose)
			want := []string{"--home", app, "--main-pid", "42", "--image=example/chrome:1"}
			if layout == "new" {
				want = []string{"--home", app, "--new-layout", "--image=example/chrome:1"}
			}
			if strings.Join(f.serviceArgs, " ") != strings.Join(want, " ") {
				t.Fatalf("service args = %q, want %q", f.serviceArgs, want)
			}
		})
	}
}

// On the new layout root checks its own configuration files: regular,
// root's, group the service's, mode 0640. A file another account made is
// moved aside, never taken over.
func TestRootConfigFilesOnTheNewLayout(t *testing.T) {
	app := t.TempDir()
	env := filepath.Join(app, ".env")
	writeFile(t, env, "OPENROUTER_API_KEY=x\n", 0o640)
	acct := &Account{UID: 990, GID: 990}
	for _, tc := range []struct {
		name   string
		fi     *FileInfo
		status string
		want   string
	}{
		{"root:lens 0640", &FileInfo{Mode: 0o640, UID: 0, GID: 990}, StatusOK, "root:lens 0640"},
		{"root 0600", &FileInfo{Mode: 0o600, UID: 0, GID: 0}, StatusFail, "sudo lens env edit"},
		{"made by the service", &FileInfo{Mode: 0o640, UID: 990, GID: 990}, StatusFail, "sudo mv " + env + " " + env + ".untrusted"},
		{"a symlink", &FileInfo{Mode: os.ModeSymlink | 0o777, UID: 0, GID: 0}, StatusFail, "move it aside"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeHost{acct: acct, trusted: trustUnder(app), lstat: map[string]FileInfo{env: *tc.fi}}
			c := byName(Diagnose(context.Background(), Options{App: app, User: "lens"}, f.host(app)))["env-permissions"]
			if c.Status != tc.status || !strings.Contains(c.Detail, tc.want) || strings.Contains(c.Detail, "chown") {
				t.Fatalf("env-permissions = %+v", c)
			}
		})
	}
	// config.json is optional; when present it is held to the same rules.
	f := &fakeHost{acct: acct, trusted: trustUnder(app)}
	if c := byName(Diagnose(context.Background(), Options{App: app, User: "lens"}, f.host(app)))["config-permissions"]; c.Status != StatusOK {
		t.Fatalf("missing config.json = %+v", c)
	}
}
