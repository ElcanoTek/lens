// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package opscli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ElcanoTek/lens/internal/doctor"
	"github.com/ElcanoTek/lens/internal/dotenv"
)

type execCall struct {
	argv []string
	dir  string
}

type harness struct {
	*CLI
	execs  []execCall
	runs   [][]string
	owns   []string
	stdout bytes.Buffer
	stderr bytes.Buffer
}

func newHarness(t *testing.T, euid int, env map[string]string) *harness {
	t.Helper()
	h := &harness{}
	h.CLI = &CLI{
		Getenv:    func(k string) string { return env[k] },
		LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		Geteuid:   func() int { return euid },
		LookupUser: func(name string) (doctor.Account, error) {
			if name != "lens" {
				return doctor.Account{}, errors.New("unknown user")
			}
			return doctor.Account{UID: 987, GID: 986}, nil
		},
		Executable: func() (string, error) { return "/opt/lens/bin/lens", nil },
		Exec: func(argv, _ []string, dir string) error {
			h.execs = append(h.execs, execCall{argv: argv, dir: dir})
			return nil
		},
		LookPath: func(name string) (string, error) { return "/usr/bin/" + name, nil },
		// Records the call; a real fchown to root needs root.
		Own: func(f *os.File, uid, gid int, mode os.FileMode) error {
			h.owns = append(h.owns, strings.Join([]string{f.Name(), strconv.Itoa(uid), strconv.Itoa(gid), mode.String()}, " "))
			return nil
		},
		Doctor: func(args []string) int { h.runs = append(h.runs, append([]string{"doctor"}, args...)); return 0 },
		Stdin:  strings.NewReader(""),
	}
	h.Run = func(_ context.Context, argv []string) int {
		h.runs = append(h.runs, argv)
		return 0
	}
	h.Stdout, h.Stderr = &h.stdout, &h.stderr
	return h
}

func (h *harness) lastExec(t *testing.T) execCall {
	t.Helper()
	if len(h.execs) == 0 {
		t.Fatalf("nothing exec'd; stderr=%s", h.stderr.String())
	}
	return h.execs[len(h.execs)-1]
}

const sudoPrefix = "sudo --preserve-env=LENS_SRC_DIR,LENS_APP_DIR,LENS_UPDATE_YES,LENS_UPDATE_BRANCH,LENS_UPDATE_SKIP_DEEP,LENS_KEEP_ROLLBACKS,EDITOR,LENS_APP_USER,LENS_HOME,LENS_FROM_SOURCE,LENS_UPDATE_TAG,LENS_ALLOW_DOWNGRADE"

func TestServiceCommandsUseSudoOnlyWhenNotRoot(t *testing.T) {
	src := t.TempDir()
	if err := os.Mkdir(filepath.Join(src, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		cmd  string
		args []string
		want string
	}{
		{"start", nil, "systemctl start lens.service"},
		{"stop", nil, "systemctl stop lens.service"},
		{"restart", nil, "systemctl restart lens.service"},
		{"status", nil, "systemctl status lens.service"},
		{"logs", nil, "journalctl -fu lens.service"},
		{"logs", []string{"--since", "-10min"}, "journalctl -u lens.service --since -10min"},
		{"update", []string{"--yes"}, "bash " + src + "/scripts/update.sh --yes"},
		{"rebuild", nil, "env LENS_UPDATE_NO_PULL=1 LENS_UPDATE_YES=1 bash " + src + "/scripts/update.sh"},
		{"host", []string{"update", "--yes"}, "bash " + src + "/scripts/host.sh update --yes"},
		{"doctor", []string{"--json"}, "/opt/lens/bin/lens doctor --json"},
	}
	for _, tc := range cases {
		for _, euid := range []int{0, 1000} {
			h := newHarness(t, euid, map[string]string{"LENS_SRC_DIR": src})
			code := h.Main(tc.cmd, tc.args)
			if code != 0 {
				t.Fatalf("%s: exit %d, stderr=%s", tc.cmd, code, h.stderr.String())
			}
			if euid == 0 && tc.cmd == "doctor" {
				// Root runs doctor in-process.
				if len(h.execs) != 0 || strings.Join(h.runs[0], " ") != "doctor --json" {
					t.Fatalf("doctor as root: execs=%v runs=%v", h.execs, h.runs)
				}
				continue
			}
			want := tc.want
			switch {
			case euid != 0 && (tc.cmd == "update" || tc.cmd == "rebuild" || tc.cmd == "host"):
				// Re-run as root, which checks the checkout before running
				// a script from it.
				want = strings.Join(append([]string{sudoPrefix, "/opt/lens/bin/lens", tc.cmd}, tc.args...), " ")
			case euid != 0:
				want = sudoPrefix + " " + want
			}
			if got := strings.Join(h.lastExec(t).argv, " "); got != want {
				t.Errorf("%s euid=%d:\n got %s\nwant %s", tc.cmd, euid, got, want)
			}
		}
	}
}

func TestUpdateNeedsACheckout(t *testing.T) {
	for _, cmd := range []string{"update", "rebuild"} {
		h := newHarness(t, 0, map[string]string{"LENS_SRC_DIR": t.TempDir()})
		if code := h.Main(cmd, nil); code != 1 || len(h.execs) != 0 {
			t.Fatalf("%s: code=%d execs=%v", cmd, code, h.execs)
		}
		if !strings.Contains(h.stderr.String(), "no source checkout at") {
			t.Fatalf("stderr = %q", h.stderr.String())
		}
	}
}

// update, rebuild and host run scripts from the checkout as root: one the
// service account could have changed is refused before bash reads a line.
func TestRootScriptsRefuseACheckoutTheServiceCanWrite(t *testing.T) {
	for _, rel := range []string{"scripts/update.sh", "scripts/lib", "scripts/host.sh", ".git/config", "."} {
		for _, cmd := range []string{"update", "rebuild", "host"} {
			src := t.TempDir()
			for _, f := range []string{"scripts/update.sh", "scripts/host.sh", "scripts/lib/deploy.sh", ".git/config"} {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(src, f)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(src, f), []byte("true\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(src, rel)
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, fi.Mode().Perm()|0o002); err != nil {
				t.Fatal(err)
			}
			h := newHarness(t, 0, map[string]string{"LENS_SRC_DIR": src})
			if code := h.Main(cmd, nil); code != 1 || len(h.execs) != 0 {
				t.Fatalf("%s with %s writable: code=%d execs=%v", cmd, rel, code, h.execs)
			}
			if want := "the service account lens can write " + path; !strings.Contains(h.stderr.String(), want) {
				t.Fatalf("%s: stderr = %q, want %q", cmd, h.stderr.String(), want)
			}
		}
	}
}

// A supplementary group of the service account is as good as its primary
// one for writing a group-writable script or .env directory.
func TestRootRefusesWhatTheServiceWritesThroughASupplementaryGroup(t *testing.T) {
	src := t.TempDir()
	script := filepath.Join(src, "scripts/update.sh")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The files are the test account's group's; the service is in it only
	// as a supplementary member.
	service := func(string) (doctor.Account, error) {
		return doctor.Account{UID: os.Getuid() + 1, GID: os.Getgid() + 1, Groups: []int{os.Getgid()}}, nil
	}
	h := newHarness(t, 0, map[string]string{"LENS_SRC_DIR": src})
	h.LookupUser = service
	if code := h.Main("update", nil); code != 0 || len(h.execs) != 1 {
		t.Fatalf("clean checkout: code=%d execs=%v stderr=%q", code, h.execs, h.stderr.String())
	}
	if err := os.Chmod(script, 0o664); err != nil {
		t.Fatal(err)
	}
	h = newHarness(t, 0, map[string]string{"LENS_SRC_DIR": src})
	h.LookupUser = service
	if code := h.Main("update", nil); code != 1 || len(h.execs) != 0 || !strings.Contains(h.stderr.String(), "can write "+script) {
		t.Fatalf("group-writable script: code=%d execs=%v stderr=%q", code, h.execs, h.stderr.String())
	}

	app, _, editor := envEditBox(t)
	if err := os.WriteFile(filepath.Join(app, ".env"), []byte("K=v\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(app, 0o775); err != nil {
		t.Fatal(err)
	}
	h = newHarness(t, 0, map[string]string{"LENS_APP_DIR": app, "EDITOR": editor})
	h.LookupUser = service
	if code := h.Main("env", []string{"edit"}); code != 1 || len(h.runs) != 0 || !strings.Contains(h.stderr.String(), "can write "+app) {
		t.Fatalf("group-writable app dir: code=%d runs=%v stderr=%q", code, h.runs, h.stderr.String())
	}
}

// Root reads .env for env show and env dump0 without following a link the
// service account could have put in its place.
func TestEnvShowAndDump0RefuseALinkedEnvFile(t *testing.T) {
	app := t.TempDir()
	secret := filepath.Join(t.TempDir(), "shadow")
	if err := os.WriteFile(secret, []byte("root=$6$hash\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := filepath.Join(app, ".env")
	if err := os.Symlink(secret, env); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, 0, map[string]string{"LENS_APP_DIR": app})
	if code := h.Main("env", []string{"show"}); code != 1 || h.stdout.Len() != 0 || !strings.Contains(h.stderr.String(), "symlink") {
		t.Fatalf("show: code=%d stdout=%q stderr=%q", code, h.stdout.String(), h.stderr.String())
	}
	h = newHarness(t, 0, nil)
	if code := h.Main("env", []string{"dump0", env}); code != 1 || h.stdout.Len() != 0 || !strings.Contains(h.stderr.String(), "symlink") {
		t.Fatalf("dump0: code=%d stdout=%q stderr=%q", code, h.stdout.String(), h.stderr.String())
	}
}

func TestHelpAndUnknown(t *testing.T) {
	h := newHarness(t, 1000, nil)
	if code := h.Main("help", nil); code != 0 {
		t.Fatal(code)
	}
	for _, want := range []string{"lens update [--yes]", "lens doctor", "lens access grant", "lens submit FILE",
		"lens token create --label NAME", "lens tls status|reload|restart", "lens env edit", "lens host check"} {
		if !strings.Contains(h.stdout.String(), want) {
			t.Errorf("help lacks %q", want)
		}
	}
	if code := h.Main("bogus", nil); code != 2 || !strings.Contains(h.stderr.String(), "unknown command: bogus") {
		t.Fatalf("code=%d stderr=%q", code, h.stderr.String())
	}
}

func TestEnvShowRedactsSecrets(t *testing.T) {
	in := strings.Join([]string{
		"# OPENROUTER_API_KEY=commented",
		"  # indented comment",
		"OPENROUTER_API_KEY=sk-live",
		"AUTH_SIGNING_PUBKEY='abc='",
		"LENS_SESSION_SECRET=s3cret",
		"LENS_AUTH_MODE=central",
		"LENS_PUBLIC_URL=https://lens.example.com",
		"EMPTY=",
		"",
		"no equals sign",
		"ADMIN_PASSWORD=hunter2",
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := RedactEnv(&out, strings.NewReader(in)); err != nil {
		t.Fatal(err)
	}
	want := "OPENROUTER_API_KEY=[REDACTED]\nAUTH_SIGNING_PUBKEY=[REDACTED]\nLENS_SESSION_SECRET=[REDACTED]\n" +
		"LENS_AUTH_MODE=central\nLENS_PUBLIC_URL=https://lens.example.com\nEMPTY=\nADMIN_PASSWORD=[REDACTED]\n"
	if out.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out.String(), want)
	}
	for _, secret := range []string{"sk-live", "abc=", "s3cret", "hunter2", "commented"} {
		if strings.Contains(out.String(), secret) {
			t.Fatalf("leaked %q", secret)
		}
	}
}

func TestEnvShowAsRootAndViaSudo(t *testing.T) {
	app := t.TempDir()
	if err := os.WriteFile(filepath.Join(app, ".env"), []byte("OPENROUTER_API_KEY=x\nLENS_AUTH_MODE=elcano\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, 0, map[string]string{"LENS_APP_DIR": app})
	if code := h.Main("env", nil); code != 0 {
		t.Fatal(h.stderr.String())
	}
	if h.stdout.String() != "OPENROUTER_API_KEY=[REDACTED]\nLENS_AUTH_MODE=elcano\n" {
		t.Fatalf("stdout = %q", h.stdout.String())
	}
	h = newHarness(t, 1000, map[string]string{"LENS_APP_DIR": app})
	h.Main("env", []string{"show"})
	if got := strings.Join(h.lastExec(t).argv, " "); got != sudoPrefix+" /opt/lens/bin/lens env show" {
		t.Fatalf("exec = %s", got)
	}
	h = newHarness(t, 0, map[string]string{"LENS_APP_DIR": t.TempDir()})
	if code := h.Main("env", nil); code != 1 || !strings.Contains(h.stderr.String(), "missing — run bootstrap.sh") {
		t.Fatalf("code=%d stderr=%q", code, h.stderr.String())
	}
}

// The editor may replace the inode (vim does), leaving a root:root 0600 .env
// that every job then fails to open; edit must make it root:lens 0640 again.
func TestEnvEditGivesTheServiceGroupReadAccess(t *testing.T) {
	app := t.TempDir()
	env := filepath.Join(app, ".env")
	if err := os.WriteFile(env, []byte("OPENROUTER_API_KEY=present\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	editor := filepath.Join(t.TempDir(), "ed")
	if err := os.WriteFile(editor, []byte("#!/bin/sh\nprintf 'OPENROUTER_API_KEY=edited\\n' > \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, 0, map[string]string{"LENS_APP_DIR": app, "EDITOR": editor})
	h.Run = New().runChild // the real child runner, so the stub editor actually edits
	if code := h.Main("env", []string{"edit"}); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if len(h.owns) != 1 || h.owns[0] != env+" 0 986 -rw-r-----" {
		t.Fatalf("owns = %v", h.owns)
	}
	raw, _ := os.ReadFile(env)
	if string(raw) != "OPENROUTER_API_KEY=edited\n" {
		t.Fatalf(".env = %q", raw)
	}

	// Not root: the whole edit re-runs under sudo, with EDITOR preserved.
	h = newHarness(t, 1000, map[string]string{"LENS_APP_DIR": app, "EDITOR": editor})
	h.Main("env", []string{"edit"})
	if got := strings.Join(h.lastExec(t).argv, " "); got != sudoPrefix+" /opt/lens/bin/lens env edit" {
		t.Fatalf("exec = %s", got)
	}
}

// envEditBox is an app dir holding a victim file root must never touch and
// an EDITOR stub that would append to whatever it is handed.
func envEditBox(t *testing.T) (app, victim, editor string) {
	t.Helper()
	app = t.TempDir()
	victim = filepath.Join(t.TempDir(), "shadow")
	if err := os.WriteFile(victim, []byte("root:x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	editor = filepath.Join(t.TempDir(), "ed")
	if err := os.WriteFile(editor, []byte("#!/bin/sh\necho EDITED >> \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return app, victim, editor
}

func (h *harness) assertVictimUntouched(t *testing.T, code int, victim string) {
	t.Helper()
	fi, err := os.Stat(victim)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(victim)
	if code != 1 || fi.Mode().Perm() != 0o644 || string(raw) != "root:x\n" || len(h.owns) != 0 || len(h.runs) != 0 {
		t.Fatalf("code %d, victim %v %q, owns %v, editor runs %v, stderr %q",
			code, fi.Mode().Perm(), raw, h.owns, h.runs, h.stderr.String())
	}
}

// A .env the service account replaced with a link: root's editor would
// write through it and the chown would hand the target to the service.
func TestEnvEditRefusesASymlinkedEnvFile(t *testing.T) {
	app, victim, editor := envEditBox(t)
	if err := os.Symlink(victim, filepath.Join(app, ".env")); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, 0, map[string]string{"LENS_APP_DIR": app, "EDITOR": editor})
	h.assertVictimUntouched(t, h.Main("env", []string{"edit"}), victim)
	if !strings.Contains(h.stderr.String(), "symlink") {
		t.Fatalf("stderr = %q", h.stderr.String())
	}
}

// A second name for the same inode: chowning .env would chown the target.
func TestEnvEditRefusesAHardLinkedEnvFile(t *testing.T) {
	app, _, editor := envEditBox(t)
	env := filepath.Join(app, ".env")
	if err := os.WriteFile(env, []byte("K=v\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(env, filepath.Join(t.TempDir(), "other")); err != nil {
		t.Fatalf("fixture: hard link: %v", err)
	}
	h := newHarness(t, 0, map[string]string{"LENS_APP_DIR": app, "EDITOR": editor})
	if code := h.Main("env", []string{"edit"}); code != 1 || len(h.owns) != 0 || len(h.runs) != 0 ||
		!strings.Contains(h.stderr.String(), "hard links") {
		t.Fatalf("code %d owns %v runs %v stderr %q", code, h.owns, h.runs, h.stderr.String())
	}
}

// While the service account can write the directory it could swap .env for
// a link at any moment of the edit, so root does not start one.
func TestEnvEditRefusesADirectoryTheServiceUserCanWrite(t *testing.T) {
	app, _, editor := envEditBox(t)
	if err := os.WriteFile(filepath.Join(app, ".env"), []byte("K=v\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, 0, map[string]string{"LENS_APP_DIR": app, "EDITOR": editor})
	// The test's own account plays the service user, so it owns the app dir
	// (and the temporary directory above it, which the check reaches first).
	h.LookupUser = func(string) (doctor.Account, error) { return doctor.Account{UID: os.Getuid(), GID: os.Getgid()}, nil }
	if code := h.Main("env", []string{"edit"}); code != 1 || len(h.owns) != 0 || len(h.runs) != 0 ||
		!strings.Contains(h.stderr.String(), "lens can write "+filepath.Dir(app)) {
		t.Fatalf("code %d owns %v runs %v stderr %q", code, h.owns, h.runs, h.stderr.String())
	}
	// World-writable is no better, whoever owns it.
	h = newHarness(t, 0, map[string]string{"LENS_APP_DIR": app, "EDITOR": editor})
	if err := os.Chmod(app, 0o777); err != nil {
		t.Fatal(err)
	}
	if code := h.Main("env", []string{"edit"}); code != 1 || len(h.runs) != 0 {
		t.Fatalf("world-writable dir: code %d runs %v", code, h.runs)
	}
}

// `lens env set` rewrites .env: it must keep the owner and mode bootstrap
// or update gave it (root:lens 0640), or every job, which reads .env as the
// service user, fails. And it writes a temporary file and renames it, so it
// refuses a directory another account could write.
func TestEnvSetKeepsTheOwnerAndModeAndRefusesASharedDirectory(t *testing.T) {
	app := t.TempDir()
	if err := os.Chmod(app, 0o755); err != nil {
		t.Fatal(err)
	}
	env := filepath.Join(app, ".env")
	if err := os.WriteFile(env, []byte("K=v\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(env, 0o640); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, 0, map[string]string{"NEW_KEY": "v"})
	if code := h.Main("env", []string{"set", env, "NEW_KEY"}); code != 0 {
		t.Fatalf("code %d stderr %q", code, h.stderr.String())
	}
	if fi, err := os.Stat(env); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf(".env is %v after env set (%v), want -rw-r-----", fi.Mode(), err)
	}
	// A new file stays private to its writer.
	fresh := filepath.Join(app, "fresh.env")
	if code := h.Main("env", []string{"set", fresh, "NEW_KEY"}); code != 0 {
		t.Fatalf("code %d stderr %q", code, h.stderr.String())
	}
	if fi, err := os.Stat(fresh); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("new .env is %v (%v), want -rw-------", fi.Mode(), err)
	}
	for _, mode := range []os.FileMode{0o775, 0o757} {
		if err := os.Chmod(app, mode); err != nil {
			t.Fatal(err)
		}
		h := newHarness(t, 0, map[string]string{"NEW_KEY": "w"})
		if code := h.Main("env", []string{"set", env, "NEW_KEY"}); code != 1 ||
			!strings.Contains(h.stderr.String(), "another account can write "+app) {
			t.Fatalf("dir %v: code %d stderr %q", mode, code, h.stderr.String())
		}
	}
	if raw, _ := os.ReadFile(env); strings.Contains(string(raw), "NEW_KEY='w'") {
		t.Fatalf("written through a shared directory: %q", raw)
	}
}

// bootstrap.sh runs `lens env set` as root: reading through a planted link
// would copy the target (say /etc/shadow) into a .env the service reads.
func TestEnvSetNeverReadsThroughASymlink(t *testing.T) {
	app, victim, _ := envEditBox(t)
	env := filepath.Join(app, ".env")
	if err := os.Symlink(victim, env); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, 0, map[string]string{"NEW_KEY": "v"})
	if code := h.Main("env", []string{"set", env, "NEW_KEY"}); code != 1 {
		t.Fatalf("code %d", code)
	}
	if fi, err := os.Lstat(env); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf(".env replaced: %v %v", fi, err)
	}
	if raw, _ := os.ReadFile(victim); string(raw) != "root:x\n" {
		t.Fatalf("victim = %q", raw)
	}
}

func TestAsServiceUser(t *testing.T) {
	env := map[string]string{"LENS_APP_DIR": "/srv/lens", "LENS_API_TOKEN_DB": "/var/lib/lens/t.db"}
	// Already the service user: carry on in-process.
	h := newHarness(t, 987, env)
	if done, _ := h.AsServiceUser([]string{"token", "list"}); done || len(h.execs) != 0 {
		t.Fatalf("done=%v execs=%v", done, h.execs)
	}
	// Root: runuser, from the Lens home.
	h = newHarness(t, 0, env)
	done, code := h.AsServiceUser([]string{"token", "create", "--label", "fleet-acme"})
	if !done || code != 0 {
		t.Fatalf("done=%v code=%d", done, code)
	}
	call := h.lastExec(t)
	want := "runuser -u lens -- env LENS_HOME=/srv/lens LENS_APP_DIR=/srv/lens LENS_API_TOKEN_DB=/var/lib/lens/t.db /opt/lens/bin/lens token create --label fleet-acme"
	if got := strings.Join(call.argv, " "); got != want || call.dir != "/srv/lens" {
		t.Fatalf("exec = %s (dir %s)", got, call.dir)
	}
	// Another account: sudo -u.
	h = newHarness(t, 1000, env)
	h.AsServiceUser([]string{"submit", "/tmp/x.csv"})
	if got := strings.Join(h.lastExec(t).argv[:3], " "); got != "sudo -u lens" {
		t.Fatalf("exec = %v", h.lastExec(t).argv)
	}
	// Missing account.
	h = newHarness(t, 0, map[string]string{"LENS_APP_USER": "nobody-here"})
	if done, code := h.AsServiceUser([]string{"token", "list"}); !done || code != 1 {
		t.Fatalf("done=%v code=%d", done, code)
	}
}

func TestEnvSetMatchesPythonDotenvSetKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	orig := "# keep me\nTYPESAFE_API_KEY='existing-secret'\nOTHER_SETTING='preserved'\nexport AUTH_CLIENT_ID=old\nMULTI=\"line one\nline two\"\nTAIL=no-newline"
	if err := os.WriteFile(path, []byte(orig), 0o640); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"AUTH_CLIENT_ID": "lens", "MULTI": "one", "NEW_KEY": "it's"}
	h := newHarness(t, 0, env)
	if code := h.Main("env", []string{"set", path, "AUTH_CLIENT_ID", "MULTI", "NEW_KEY"}); code != 0 {
		t.Fatal(h.stderr.String())
	}
	raw, _ := os.ReadFile(path)
	want := "# keep me\nTYPESAFE_API_KEY='existing-secret'\nOTHER_SETTING='preserved'\nAUTH_CLIENT_ID='lens'\nMULTI='one'\nTAIL=no-newline\nNEW_KEY='it\\'s'\n"
	if string(raw) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", raw, want)
	}
	// The rewrite keeps the file's mode (see
	// TestEnvSetKeepsTheOwnerAndModeAndRefusesASharedDirectory).
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v", fi.Mode())
	}
	if code := h.Main("env", []string{"set", path, "UNSET_KEY"}); code != 1 {
		t.Fatal("an unset variable must fail, not write an empty value")
	}
}

// The bootstrap round trip: reuse an existing TYPESAFE_API_KEY (dump0 →
// exported), write the merged keys back (set), never lose other settings.
func TestBootstrapEnvRoundTripPreservesExistingKey(t *testing.T) {
	for _, existing := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), ".env")
		if existing {
			if err := os.WriteFile(path, []byte("TYPESAFE_API_KEY='existing-secret'\nOTHER_SETTING='preserved'\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		env := map[string]string{"TYPESAFE_API_KEY": "provided-secret", "OPENROUTER_API_KEY": "test"}
		if existing {
			h := newHarness(t, 0, nil)
			if code := h.Main("env", []string{"dump0", path}); code != 0 {
				t.Fatal(h.stderr.String())
			}
			fields := strings.Split(strings.TrimSuffix(h.stdout.String(), "\x00"), "\x00")
			for i := 0; i+1 < len(fields); i += 2 {
				if strings.HasPrefix(fields[i], "TYPESAFE_") {
					env[fields[i]] = fields[i+1]
				}
			}
		}
		h := newHarness(t, 0, env)
		if code := h.Main("env", []string{"set", path, "OPENROUTER_API_KEY", "TYPESAFE_API_KEY"}); code != 0 {
			t.Fatal(h.stderr.String())
		}
		pairs, err := dotenv.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, p := range pairs {
			if p.Value != nil {
				got[p.Key] = *p.Value
			}
		}
		want := "provided-secret"
		if existing {
			want = "existing-secret"
			if got["OTHER_SETTING"] != "preserved" {
				t.Fatalf("lost OTHER_SETTING: %v", got)
			}
		}
		if got["TYPESAFE_API_KEY"] != want {
			t.Fatalf("existing=%v TYPESAFE_API_KEY=%q", existing, got["TYPESAFE_API_KEY"])
		}
		if strings.Contains(h.stdout.String()+h.stderr.String(), "secret") {
			t.Fatal("set printed a value")
		}
	}
}

func TestTLSStatusFindsEitherSiteLocation(t *testing.T) {
	root := t.TempDir()
	site := filepath.Join(root, "etc/caddy/Caddyfile.d/lens.caddyfile")
	if err := os.MkdirAll(filepath.Dir(site), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "# Caddy site block for Lens, imported by /etc/caddy/Caddyfile via\n\n" +
		"127.0.0.1 {\n\treverse_proxy 127.0.0.1:8808\n}\n"
	if err := os.WriteFile(site, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := siteHost(site); got != "127.0.0.1" {
		t.Fatalf("siteHost = %q", got)
	}
	h := newHarness(t, 1000, nil)
	h.Root = root
	if code := h.Main("tls", []string{"status"}); code != 0 {
		t.Fatal(h.stderr.String())
	}
	out := h.stdout.String()
	if !strings.Contains(out, "Host: 127.0.0.1") || !strings.Contains(out, "could not reach 127.0.0.1:443") {
		t.Fatalf("stdout = %q", out)
	}
	if strings.Join(h.runs[len(h.runs)-1], " ") != "systemctl is-active caddy.service" {
		t.Fatalf("runs = %v", h.runs)
	}

	h = newHarness(t, 1000, nil)
	h.Root = t.TempDir()
	h.Main("tls", nil)
	if !strings.Contains(h.stdout.String(), "No Caddy site block at") {
		t.Fatalf("stdout = %q", h.stdout.String())
	}

	h = newHarness(t, 1000, nil)
	h.LookPath = func(string) (string, error) { return "", errors.New("not found") }
	if code := h.Main("tls", []string{"status"}); code != 1 || !strings.Contains(h.stderr.String(), "Caddy not installed") {
		t.Fatalf("code=%d stderr=%q", code, h.stderr.String())
	}

	// Caddy runs with its admin API off, so `caddy reload` cannot work;
	// reload applies the Caddyfile by restarting.
	h = newHarness(t, 1000, nil)
	h.Main("tls", []string{"reload"})
	if got := strings.Join(h.lastExec(t).argv, " "); got != sudoPrefix+" systemctl restart caddy.service" {
		t.Fatalf("exec = %s", got)
	}
}

// Values with backslashes and quotes must read back unchanged through the
// dotenv parser the service uses (secrets can contain both).
func TestSetKeyRoundTripsBackslashesAndQuotes(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	values := []string{`a\\b`, `ends\`, `it's`, `mix\'d\\'`, `plain`}
	for i, v := range values {
		if err := SetKey(path, fmt.Sprintf("K%d", i), v); err != nil {
			t.Fatal(err)
		}
	}
	pairs, err := dotenv.ValuesFile(path, false)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, p := range pairs {
		if p.Value != nil {
			got[p.Key] = *p.Value
		}
	}
	for i, v := range values {
		if k := fmt.Sprintf("K%d", i); got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

// The .env directory is only as safe as the way to it: under a directory the
// service can write (here world-writable), it could swap the app dir
// mid-edit, so root's editor would write wherever it chose.
func TestEnvEditRefusesAnAppDirUnderOneTheServiceCanWrite(t *testing.T) {
	_, _, editor := envEditBox(t)
	open := filepath.Join(t.TempDir(), "open")
	app := filepath.Join(open, "lens")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, ".env"), []byte("K=v\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, 0, map[string]string{"LENS_APP_DIR": app, "EDITOR": editor})
	if code := h.Main("env", []string{"edit"}); code != 1 || len(h.runs) != 0 || !strings.Contains(h.stderr.String(), "can write "+open) {
		t.Fatalf("code=%d runs=%v stderr=%q", code, h.runs, h.stderr.String())
	}
}

// env set renames a new .env into a directory no other account may be
// able to swap: a parent another account can write is as bad as the
// directory itself.
func TestEnvSetRefusesADirectoryUnderOneOthersCanWrite(t *testing.T) {
	shared := t.TempDir()
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(shared, "lens")
	if err := os.Mkdir(app, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SetKey(filepath.Join(app, ".env"), "K", "v"); err == nil || !strings.Contains(err.Error(), "another account can write "+shared) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(app, ".env")); err == nil {
		t.Fatal("wrote .env anyway")
	}
}
