// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package runner

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ElcanoTek/lens/internal/runner/runnertest"
)

// childScript reports what the runner gave the child: its environment, its
// working directory, its ids, its session and controlling terminal, and
// whether it can open /dev/tty. It is a release binary as far as the runner
// knows (<home>/releases/r1/bin/lens).
const childScript = `#!/bin/sh
case "$1" in
  sleep) sleep 30 & sleep 30 ;;
  spew) i=0; while [ $i -lt 2000 ]; do echo 0123456789; i=$((i+1)); done ;;
  stdin) cat ;;
  fail) echo bad >&2; exit 7 ;;
  *)
    env | sort
    echo "cwd=$(pwd)"
    echo "ids=$(id -u):$(id -g):$(id -G)"
    read -r line < /proc/$$/stat
    set -- $line
    echo "pid=$1 sid=$6 tty=$7"
    if ( : < /dev/tty ) 2>/dev/null; then echo devtty=yes; else echo devtty=no; fi
    ;;
esac
`

// testUser is the service account the tests run their child as: the test
// user itself (the runner's asSelf mode) when not root, and under root the
// real switch to nobody.
func testUser(t *testing.T) (string, bool) {
	t.Helper()
	if os.Geteuid() == 0 {
		runnertest.RequireAccount(t, "nobody")
		if _, err := LookupAccount("nobody"); err != nil {
			t.Fatalf("LookupAccount(nobody): %v", err)
		}
		return "nobody", false
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	return u.Username, true
}

// testRunner is a Runner over a scratch home whose release binary is
// childScript, running as testUser with the trust check passed: these tests
// are about what the child gets, not about the T check.
func testRunner(t *testing.T) (*Runner, string) {
	t.Helper()
	home := rootTempDir(t)
	bin := filepath.Join(home, "releases", "r1", "bin", "lens")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte(childScript), 0o755); err != nil {
		t.Fatal(err)
	}
	name, self := testUser(t)
	r := New(name, home)
	r.asSelf = self
	r.trusted = func(string) error { return nil }
	r.runtimeDir = func(uint32) string { return filepath.Join(home, "no-runtime") }
	return r, bin
}

// giveToService chowns path to the runner's account when the tests run as
// root (otherwise the test user already owns it).
func giveToService(t *testing.T, r *Runner, path string) {
	t.Helper()
	if os.Geteuid() != 0 {
		return
	}
	acct, err := LookupAccount(r.User)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, int(acct.UID), int(acct.GID)); err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, r *Runner, spec Spec) (string, string, int, error) {
	t.Helper()
	var out, errb bytes.Buffer
	spec.Stdout, spec.Stderr = &out, &errb
	code, err := r.Run(context.Background(), spec)
	return out.String(), errb.String(), code, err
}

func TestChildGetsOnlyTheFixedEnvironmentAndTheHome(t *testing.T) {
	r, bin := testRunner(t)
	t.Setenv("OPENROUTER_API_KEY", "must-not-leak")
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	out, _, code, err := run(t, r, Spec{Binary: bin})
	if err != nil || code != 0 {
		t.Fatalf("code %d, err %v", code, err)
	}
	var keys []string
	for _, line := range strings.Split(out, "\n") {
		if k, _, ok := strings.Cut(line, "="); ok && !strings.Contains(k, " ") && strings.ToUpper(k) == k {
			keys = append(keys, k)
		}
	}
	// sh itself adds PWD (and some shells SHLVL or _); everything else must
	// come from the runner.
	keys = slices.DeleteFunc(keys, func(k string) bool { return k == "PWD" || k == "SHLVL" || k == "_" || k == "OLDPWD" })
	want := []string{"HOME", "LENS_HOME", "LOGNAME", "PATH", "USER"}
	if !slices.Equal(keys, want) {
		t.Fatalf("child environment keys = %v, want %v\n%s", keys, want, out)
	}
	for _, line := range []string{"HOME=" + r.Home, "LENS_HOME=" + r.Home, "PATH=" + childPath, "cwd=" + r.Home} {
		if !strings.Contains(out, line+"\n") {
			t.Fatalf("child output lacks %q:\n%s", line, out)
		}
	}
}

func TestChildGetsTheRuntimeDirectoryWhenTheServiceHasOne(t *testing.T) {
	r, bin := testRunner(t)
	runtime := filepath.Join(r.Home, "run-user")
	if err := os.Mkdir(runtime, 0o700); err != nil {
		t.Fatal(err)
	}
	giveToService(t, r, runtime)
	r.runtimeDir = func(uint32) string { return runtime }
	out, _, code, err := run(t, r, Spec{Binary: bin})
	if err != nil || code != 0 {
		t.Fatalf("code %d, err %v", code, err)
	}
	for _, line := range []string{"XDG_RUNTIME_DIR=" + runtime, "DBUS_SESSION_BUS_ADDRESS=unix:path=" + runtime + "/bus"} {
		if !strings.Contains(out, line+"\n") {
			t.Fatalf("child output lacks %q:\n%s", line, out)
		}
	}
	// A runtime directory others can enter is not one logind made.
	if err := os.Chmod(runtime, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := run(t, r, Spec{Binary: bin}); err == nil {
		t.Fatal("ran with a 0755 runtime directory")
	}
}

func TestPodmanNeedsTheServicesRuntimeDirectory(t *testing.T) {
	r, _ := testRunner(t)
	_, _, _, err := run(t, r, Spec{Binary: PodmanPath, Args: []string{"info"}})
	if err == nil || !strings.Contains(err.Error(), "podman needs") {
		t.Fatalf("err = %v, want podman refused without /run/user/<uid>", err)
	}
}

func TestRunnerRefusesBinariesOutsideItsAllowlist(t *testing.T) {
	r, bin := testRunner(t)
	for _, path := range []string{
		"/bin/sh", "/tmp/lens", "relative/lens",
		r.Home + "/releases/r1/bin/../bin/lens",
		filepath.Join(r.Home, "releases", "r1", "bin", "sh"),
		filepath.Join(r.Home, "releases", "r1", "x", "bin", "lens"),
		filepath.Join(r.Home, "bin", "sh"),
		filepath.Join(r.Home, "x", "bin", "lens"),
		filepath.Join(StageDir, "sub", "lens"),
	} {
		if _, _, _, err := run(t, r, Spec{Binary: path}); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("%s: err = %v, want refused", path, err)
		}
	}
	// <home>/bin/lens, what an operator runs as /opt/lens/bin/lens, is one of
	// the places.
	homeBin := filepath.Join(r.Home, "bin", "lens")
	if err := os.MkdirAll(filepath.Dir(homeBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeBin, []byte(childScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := run(t, r, Spec{Binary: homeBin}); err != nil {
		t.Fatalf("%s: %v", homeBin, err)
	}
	// An allowed place is still refused when root does not trust it.
	r.trusted = func(string) error { return errors.New("owned by uid 1000") }
	if _, _, _, err := run(t, r, Spec{Binary: homeBin}); err == nil || !strings.Contains(err.Error(), "uid 1000") {
		t.Fatalf("err = %v, want the trust check's reason", err)
	}
	if _, _, _, err := run(t, r, Spec{Binary: bin}); err == nil || !strings.Contains(err.Error(), "uid 1000") {
		t.Fatalf("err = %v, want the trust check's reason", err)
	}
}

// A home reached through a symlink (/opt/lens to /srv/lens) runs its own
// binaries by their resolved path, which is what os.Executable reports for
// /opt/lens/bin/lens; but only while the home itself is root-trusted.
func TestRunnerAllowsAHomeBehindASymlinkByItsResolvedPath(t *testing.T) {
	r, _ := testRunner(t)
	homeDir := r.Home
	link := filepath.Join(t.TempDir(), "lens")
	if err := os.Symlink(homeDir, link); err != nil {
		t.Fatal(err)
	}
	r.Home = link
	bins := make([]string, 0, 2)
	for _, rel := range []string{"bin/lens", "releases/r1/bin/lens"} {
		bin := filepath.Join(homeDir, rel)
		if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, []byte(childScript), 0o755); err != nil {
			t.Fatal(err)
		}
		bins = append(bins, bin)
	}
	for _, bin := range bins {
		if _, _, _, err := run(t, r, Spec{Binary: bin}); err != nil {
			t.Errorf("%s: %v", bin, err)
		}
	}
	// Outside the resolved home's places it is still refused.
	if _, _, _, err := run(t, r, Spec{Binary: filepath.Join(homeDir, "x", "bin", "lens")}); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Errorf("err = %v, want refused", err)
	}
	// A home root does not trust is never resolved.
	r.trusted = func(path string) error {
		if path == link {
			return errors.New("is a symlink owned by uid 1000, not root")
		}
		return nil
	}
	if _, _, _, err := run(t, r, Spec{Binary: bins[0]}); err == nil || !strings.Contains(err.Error(), "is not a release binary") {
		t.Errorf("untrusted home: err = %v, want refused", err)
	}
}

// The installed CLI reached through a symlink root owns (/usr/local to
// /srv/local) runs by its resolved path, which is what os.Executable reports;
// but only while the CLI's own path is root-trusted.
func TestRunnerAllowsTheCLIBehindASymlinkByItsResolvedPath(t *testing.T) {
	r, _ := testRunner(t)
	storage := t.TempDir()
	cli := filepath.Join(storage, "bin", "lens")
	if err := os.MkdirAll(filepath.Dir(cli), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cli, []byte(childScript), 0o755); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(t.TempDir(), "local")
	if err := os.Symlink(storage, local); err != nil {
		t.Fatal(err)
	}
	r.cliPath = filepath.Join(local, "bin", "lens")
	if _, _, _, err := run(t, r, Spec{Binary: cli}); err != nil {
		t.Fatalf("%s: %v", cli, err)
	}
	// Another binary beside it is not the CLI.
	other := filepath.Join(storage, "bin", "other")
	if err := os.WriteFile(other, []byte(childScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := run(t, r, Spec{Binary: other}); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Errorf("err = %v, want refused", err)
	}
	// A CLI path root does not trust is never resolved.
	r.trusted = func(path string) error {
		if path == r.cliPath {
			return errors.New("is a symlink owned by uid 1000, not root")
		}
		return nil
	}
	if _, _, _, err := run(t, r, Spec{Binary: cli}); err == nil || !strings.Contains(err.Error(), "is not a release binary") {
		t.Errorf("untrusted CLI path: err = %v, want refused", err)
	}
}

func TestRunnerNeedsRoot(t *testing.T) {
	r, bin := testRunner(t)
	r.asSelf = false
	r.geteuid = func() int { return 1000 }
	if _, _, _, err := run(t, r, Spec{Binary: bin}); err == nil || !strings.Contains(err.Error(), "needs root") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunnerRefusesARootServiceAccount(t *testing.T) {
	r, bin := testRunner(t)
	r.lookup = func(string) (Account, error) { return Account{Name: "root"}, nil }
	if _, _, _, err := run(t, r, Spec{Binary: bin}); err == nil || !strings.Contains(err.Error(), "is root") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunnerReturnsTheChildsStatusAndStderr(t *testing.T) {
	r, bin := testRunner(t)
	_, errOut, code, err := run(t, r, Spec{Binary: bin, Args: []string{"fail"}})
	if err != nil || code != 7 || errOut != "bad\n" {
		t.Fatalf("code %d, stderr %q, err %v", code, errOut, err)
	}
}

func TestRunnerPipesStdin(t *testing.T) {
	r, bin := testRunner(t)
	out, _, code, err := run(t, r, Spec{Binary: bin, Args: []string{"stdin"}, Stdin: strings.NewReader("hello\n")})
	if err != nil || code != 0 || out != "hello\n" {
		t.Fatalf("out %q, code %d, err %v", out, code, err)
	}
}

func TestRunnerTimeoutKillsTheWholeProcessGroup(t *testing.T) {
	r, bin := testRunner(t)
	start := time.Now()
	_, _, _, err := run(t, r, Spec{Binary: bin, Args: []string{"sleep"}, Timeout: 300 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want a timeout", err)
	}
	// The background sleep holds the output pipe: had only the first
	// process been killed, Run would wait for WaitDelay (5s).
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Run took %v: the child's background process outlived the timeout", d)
	}
}

func TestRunnerCapsOutput(t *testing.T) {
	r, bin := testRunner(t)
	out, _, code, err := run(t, r, Spec{Binary: bin, Args: []string{"spew"}, MaxOutput: 100})
	if err != nil || code != 0 || len(out) != 100 {
		t.Fatalf("len(out) = %d, code %d, err %v", len(out), code, err)
	}
}

func TestSanitizerStripsControlCharactersButNewlineAndTab(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"plain\ttext\n", "plain\ttext\n"},
		{"\x1b[31mred\x1b[0m\r\n", "[31mred[0m\n"},
		{"bell\x07 del\x7f nul\x00", "bell del nul"},
		{"csi\u009b31m nel\u0085", "csi31m nel"},
		{"é ü 日本 \u00a0nbsp", "é ü 日本 \u00a0nbsp"},
	} {
		if got := Sanitize(tc.in); got != tc.want {
			t.Errorf("Sanitize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	// A C1 control split across two writes is still caught.
	var b bytes.Buffer
	s := NewSanitizer(&b, 100)
	_, _ = s.Write([]byte("a\xc2"))
	_, _ = s.Write([]byte("\x9bb\xc2"))
	_ = s.Flush()
	if b.String() != "ab\xc2" {
		t.Fatalf("split write = %q", b.String())
	}
}

func TestStageCopiesATrustedBinaryUnderAFreshName(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "lens")
	if err := os.WriteFile(src, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	stageDir := filepath.Join(dir, "lens-runner")
	path, cleanup, err := stage(src, stageDir, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o755 || filepath.Dir(path) != stageDir {
		t.Fatalf("staged %s: %v %v", path, fi, err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "binary" {
		t.Fatalf("staged copy = %q", raw)
	}
	cleanup()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup left %s", path)
	}
	untrusted := func(p string) error {
		if p == stageDir {
			return errors.New("group-writable")
		}
		return nil
	}
	if _, _, err := stage(src, stageDir, untrusted); err == nil {
		t.Fatal("staged into an untrusted directory")
	}
	if _, _, err := stage(src, stageDir, func(string) error { return errors.New("no") }); err == nil {
		t.Fatal("staged an untrusted binary")
	}
}

// openPTY returns a new pseudo-terminal's master and slave.
func openPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("this machine has no /dev/ptmx")
	}
	if err != nil {
		t.Fatalf("opening a pseudo-terminal: %v", err)
	}
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	return master, slave
}

// TestChildHasNoControllingTerminal runs the runner from a process whose
// controlling terminal is a pseudo-terminal, the way an operator's sudo
// shell runs it, and checks the child has none: it is in a session of its
// own, its tty_nr is 0 and /dev/tty does not open. Without Setsid the child
// would inherit the terminal and could push input into it (TIOCSTI).
func TestChildHasNoControllingTerminal(t *testing.T) {
	master, slave := openPTY(t)
	defer func() { _ = master.Close(); _ = slave.Close() }()
	r, bin := testRunner(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestRunnerCTTYHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), "LENS_RUNNER_CTTY_HELPER=1", "HELPER_HOME="+r.Home, "HELPER_BIN="+bin, "HELPER_USER="+r.User)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	var out bytes.Buffer
	done := make(chan struct{})
	go func() { _, _ = out.ReadFrom(master); close(done) }()
	err := cmd.Run()
	_ = slave.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
	text := strings.ReplaceAll(out.String(), "\r", "")
	if err != nil {
		t.Fatalf("helper: %v\n%s", err, text)
	}
	var helperTTY, childTTY, childSID, childPID string
	for _, line := range strings.Split(text, "\n") {
		if v, ok := strings.CutPrefix(line, "helper tty="); ok {
			helperTTY = v
		}
		if strings.HasPrefix(line, "pid=") {
			for _, f := range strings.Fields(line) {
				k, v, _ := strings.Cut(f, "=")
				switch k {
				case "pid":
					childPID = v
				case "sid":
					childSID = v
				case "tty":
					childTTY = v
				}
			}
		}
	}
	if helperTTY == "" || helperTTY == "0" {
		t.Fatalf("the helper has no controlling terminal, so this test proves nothing:\n%s", text)
	}
	if childTTY != "0" || childSID != childPID || !strings.Contains(text, "devtty=no") {
		t.Fatalf("child has a controlling terminal (tty=%s sid=%s pid=%s):\n%s", childTTY, childSID, childPID, text)
	}
}

// TestRunnerCTTYHelper is TestChildHasNoControllingTerminal's helper
// process; it does nothing unless that test starts it.
func TestRunnerCTTYHelper(t *testing.T) {
	if os.Getenv("LENS_RUNNER_CTTY_HELPER") != "1" {
		t.Skip("helper process")
	}
	raw, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
	os.Stdout.WriteString("helper tty=" + fields[4] + "\n") // tty_nr is field 7; fields[0] is field 3
	r := New(os.Getenv("HELPER_USER"), os.Getenv("HELPER_HOME"))
	r.asSelf = os.Geteuid() != 0 // as root: the real switch to the service account
	r.trusted = func(string) error { return nil }
	r.runtimeDir = func(uint32) string { return "/nonexistent" }
	code, err := r.Run(context.Background(), Spec{Binary: os.Getenv("HELPER_BIN"), Stdout: os.Stdout, Stderr: os.Stdout})
	if err != nil || code != 0 {
		t.Fatalf("code %d, err %v", code, err)
	}
}

// rootTempDir is a scratch directory the service account can enter: as
// root, t.TempDir's 0700 directories would keep it out.
func rootTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for d := dir; d != filepath.Dir(d) && d != os.TempDir(); d = filepath.Dir(d) {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestChildRunsAsTheServiceWithItsGroups is the real switch: as root, with a
// non-root service account (nobody), the child's uid, gid and supplementary
// groups are exactly the account's, and root's own groups are gone.
func TestChildRunsAsTheServiceWithItsGroups(t *testing.T) {
	runnertest.RequireRoot(t)
	runnertest.RequireAccount(t, "nobody")
	acct, err := LookupAccount("nobody")
	if err != nil {
		t.Fatalf("LookupAccount(nobody): %v", err)
	}
	home := rootTempDir(t)
	bin := filepath.Join(home, "releases", "r1", "bin", "lens")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte(childScript), 0o755); err != nil {
		t.Fatal(err)
	}
	r := New("nobody", home)
	r.trusted = func(string) error { return nil } // a /tmp path: the T check is not under test here
	out, errOut, code, err := run(t, r, Spec{Binary: bin})
	if err != nil || code != 0 {
		t.Fatalf("code %d, err %v, stderr %s", code, err, errOut)
	}
	want := map[string]bool{}
	want[strconv.FormatUint(uint64(acct.GID), 10)] = true
	for _, g := range acct.Groups {
		want[strconv.FormatUint(uint64(g), 10)] = true
	}
	var ids string
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "ids="); ok {
			ids = v
		}
	}
	parts := strings.SplitN(ids, ":", 3)
	if len(parts) != 3 || parts[0] != strconv.FormatUint(uint64(acct.UID), 10) || parts[1] != strconv.FormatUint(uint64(acct.GID), 10) {
		t.Fatalf("child ids %q, want uid %d gid %d", ids, acct.UID, acct.GID)
	}
	got := map[string]bool{}
	for _, g := range strings.Fields(parts[2]) {
		got[g] = true
	}
	if len(got) != len(want) {
		t.Fatalf("child groups %v, want %v", got, want)
	}
	for g := range want {
		if !got[g] {
			t.Fatalf("child groups %v, want %v", got, want)
		}
	}
	if got["0"] {
		t.Fatal("child kept root's group")
	}
}
