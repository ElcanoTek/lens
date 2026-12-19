// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package runner is how root reaches the service's files on the new layout
// (F-127 redesign, R6 and R7): it never opens them itself, it starts a
// process as the service account and lets the kernel apply the service's own
// rights. Every service-side step goes through Run: migrate-access-db, the
// service half of lens submit, lens token and lens access, and podman.
//
// The child gets:
//   - the service's uid, primary gid and supplementary groups, nothing more;
//   - a new session with no controlling terminal, so it cannot push input
//     into the operator's terminal (TIOCSTI) or read from it;
//   - stdin from /dev/null or a pipe, and stdout and stderr through pipes;
//   - only HOME, LENS_HOME, USER, LOGNAME and a fixed PATH, plus
//     XDG_RUNTIME_DIR and DBUS_SESSION_BUS_ADDRESS when /run/user/<uid>
//     exists;
//   - the Lens home as its working directory;
//   - a byte cap on its output and a timeout, after which its whole process
//     group is killed.
//
// The runner executes only a binary root trusts (internal/trust) in a place
// the service can reach: a release binary (<home>/releases/<id>/bin/lens),
// the operator CLI (/usr/local/bin/lens), /usr/bin/podman, or a verified
// binary root staged into /run/lens-runner (StageSelf).
//
// What the child prints is data (R7): Run strips every control character
// but newline and tab before passing it on, and root never uses it as a
// path, a command, an owner or a mode.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ElcanoTek/lens/internal/trust"
)

// Fixed locations the runner may execute from.
const (
	CLIPath    = "/usr/local/bin/lens"
	PodmanPath = "/usr/bin/podman"
	// StageDir holds verified binaries root copies out of a root-only
	// staging tree so the service can execute them (root:root 0755).
	StageDir = "/run/lens-runner"
	// childPath is the only PATH a child sees.
	childPath = "/usr/local/bin:/usr/bin:/bin"
)

// DefaultTimeout bounds a step when Spec.Timeout is zero.
const DefaultTimeout = 10 * time.Minute

// DefaultMaxOutput caps each of stdout and stderr when Spec.MaxOutput is
// zero.
const DefaultMaxOutput = 4 << 20

// Spec is one service-side step.
type Spec struct {
	// Binary is the absolute path executed; see the package comment for
	// where it may be.
	Binary string
	// Args are the arguments after argv[0].
	Args []string
	// Stdin feeds the child through a pipe; nil means /dev/null.
	Stdin io.Reader
	// Stdout and Stderr receive the child's output with control
	// characters stripped; nil discards it.
	Stdout, Stderr io.Writer
	// Timeout ends the step; zero means DefaultTimeout.
	Timeout time.Duration
	// MaxOutput caps each stream in bytes; zero means DefaultMaxOutput.
	// Output past the cap is read and dropped, so the child never blocks.
	MaxOutput int64
}

// Account is the service account as the child runs it.
type Account struct {
	Name   string
	UID    uint32
	GID    uint32
	Groups []uint32
}

// Runner starts service-side steps for one Lens install.
type Runner struct {
	// User is the service account (lens).
	User string
	// Home is the Lens home: the child's HOME, LENS_HOME and working
	// directory.
	Home string

	// Test hooks; nil means the real machine.
	lookup     func(name string) (Account, error)
	trusted    func(path string) error
	geteuid    func() int
	runtimeDir func(uid uint32) string
	// cliPath stands in for CLIPath.
	cliPath string
	// asSelf runs the child without switching credentials (tests run as
	// an unprivileged user, who cannot call setgroups).
	asSelf bool
}

// New returns a Runner for the service account user and the Lens home.
func New(user, home string) *Runner { return &Runner{User: user, Home: filepath.Clean(home)} }

// Error is a step that could not run, or did not finish.
type Error struct {
	Step   string
	Reason string
	Err    error
}

func (e *Error) Error() string {
	msg := "service step " + e.Step + ": " + e.Reason
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Err }

// Run starts spec as the service account, waits for it, and returns its exit
// status. An error means the step did not start, timed out or was killed;
// a child that ran and failed returns its non-zero status and a nil error.
func (r *Runner) Run(ctx context.Context, spec Spec) (int, error) {
	step := filepath.Base(spec.Binary)
	fail := func(reason string, err error) (int, error) {
		return -1, &Error{Step: step, Reason: reason, Err: err}
	}
	if r.euid() != 0 && !r.asSelf {
		return fail("needs root", nil)
	}
	if err := r.allowed(spec.Binary); err != nil {
		return fail("refusing to run "+spec.Binary, err)
	}
	acct, err := r.account()
	if err != nil {
		return fail("service account "+strconv.Quote(r.User)+" missing", err)
	}
	if acct.UID == 0 {
		return fail("the service account is root", nil)
	}
	runtime, haveRuntime, err := r.runtime(acct.UID)
	if err != nil {
		return fail("cannot check "+runtime, err)
	}
	if spec.Binary == PodmanPath && !haveRuntime {
		// Without its runtime directory podman records a run root under
		// /tmp that breaks every later call.
		return fail("podman needs "+runtime+", owned by the service and mode 0700 (start user@"+
			strconv.FormatUint(uint64(acct.UID), 10)+".service)", nil)
	}

	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	limit := spec.MaxOutput
	if limit <= 0 {
		limit = DefaultMaxOutput
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, spec.Binary, spec.Args...) //nolint:gosec // allowed() checked the binary
	cmd.Dir = r.Home
	cmd.Env = r.env(acct, runtime, haveRuntime)
	cmd.Stdin = spec.Stdin // nil: /dev/null
	stdout := NewSanitizer(orDiscard(spec.Stdout), limit)
	stderr := NewSanitizer(orDiscard(spec.Stderr), limit)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	attr := &syscall.SysProcAttr{
		// A new session has no controlling terminal: the child cannot
		// open /dev/tty or inject input with TIOCSTI.
		Setsid:    true,
		Pdeathsig: syscall.SIGKILL,
	}
	if !r.asSelf {
		attr.Credential = &syscall.Credential{Uid: acct.UID, Gid: acct.GID, Groups: acct.Groups}
	}
	cmd.SysProcAttr = attr
	// The child leads its own process group (Setsid), so a timeout kills
	// everything it started, not just the first process.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second

	err = cmd.Run()
	_ = stdout.Flush()
	_ = stderr.Flush()
	if ctx.Err() != nil {
		return fail("timed out after "+timeout.String(), ctx.Err())
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if exit.ExitCode() < 0 {
			return fail("was killed", err)
		}
		return exit.ExitCode(), nil
	}
	if err != nil {
		return fail("could not start", err)
	}
	return 0, nil
}

func orDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

func (r *Runner) euid() int {
	if r.geteuid != nil {
		return r.geteuid()
	}
	return os.Geteuid()
}

func (r *Runner) account() (Account, error) {
	if r.lookup != nil {
		return r.lookup(r.User)
	}
	return LookupAccount(r.User)
}

// LookupAccount returns name's uid, primary gid and supplementary groups, as
// the system's user and group databases list them.
func LookupAccount(name string) (Account, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return Account{}, err
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return Account{}, err
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return Account{}, err
	}
	ids, err := u.GroupIds()
	if err != nil {
		return Account{}, err
	}
	acct := Account{Name: u.Username, UID: uint32(uid), GID: uint32(gid)}
	for _, id := range ids {
		g, err := strconv.ParseUint(id, 10, 32)
		if err != nil {
			return Account{}, err
		}
		acct.Groups = append(acct.Groups, uint32(g))
	}
	return acct, nil
}

// allowed checks that binary is one of the places the runner executes from
// and that root trusts it (nobody but root can change it): the trust check
// covers every component, so <home>/bin/lens passes only while the home and
// its bin are root's. os.Executable reports a binary by its resolved path,
// so a place reached through symlinks root owns (/opt/lens to /srv/lens,
// /usr/local to /srv/local) also matches by its resolved spelling; a place
// must pass the trust check before its resolution is used.
func (r *Runner) allowed(binary string) error {
	if !filepath.IsAbs(binary) || filepath.Clean(binary) != binary {
		return fmt.Errorf("%q is not a clean absolute path", binary)
	}
	check := trust.Check
	if r.trusted != nil {
		check = r.trusted
	}
	cliPath := CLIPath
	if r.cliPath != "" {
		cliPath = r.cliPath
	}
	staged := filepath.Dir(binary) == StageDir
	ok := binary == cliPath || binary == PodmanPath || staged || inHome(binary, r.Home)
	resolved := func(path string) (string, bool) {
		if check(path) != nil {
			return "", false
		}
		target, err := filepath.EvalSymlinks(path)
		return target, err == nil && target != path
	}
	if !ok {
		if cli, found := resolved(cliPath); found {
			ok = binary == cli
		}
	}
	if !ok {
		if home, found := resolved(r.Home); found {
			ok = inHome(binary, home)
		}
	}
	if !ok {
		return fmt.Errorf("%s is not a release binary, %s/bin/lens, %s, %s or a binary staged in %s",
			binary, r.Home, CLIPath, PodmanPath, StageDir)
	}
	return check(binary)
}

// inHome reports whether binary is home's bin/lens or a release's
// (home/releases/<id>/bin/lens).
func inHome(binary, home string) bool {
	if binary == home+"/bin/lens" {
		return true
	}
	rel, found := strings.CutPrefix(binary, home+"/releases/")
	return found && strings.HasSuffix(rel, "/bin/lens") && strings.Count(rel, "/") == 2
}

// runtime returns /run/user/<uid>, and whether it exists as the service's
// own 0700 directory. A runtime directory that exists in any other shape is
// an error: something other than systemd-logind made it.
func (r *Runner) runtime(uid uint32) (string, bool, error) {
	dir := "/run/user/" + strconv.FormatUint(uint64(uid), 10)
	if r.runtimeDir != nil {
		dir = r.runtimeDir(uid)
	}
	var st syscall.Stat_t
	err := syscall.Lstat(dir, &st)
	switch {
	case errors.Is(err, syscall.ENOENT):
		return dir, false, nil
	case err != nil:
		return dir, false, err
	case st.Mode&syscall.S_IFMT != syscall.S_IFDIR || st.Uid != uid || st.Mode&0o7777 != 0o700:
		return dir, false, fmt.Errorf("%s is not a 0700 directory owned by uid %d", dir, uid)
	}
	return dir, true, nil
}

func (r *Runner) env(acct Account, runtime string, haveRuntime bool) []string {
	env := []string{
		"HOME=" + r.Home, "LENS_HOME=" + r.Home,
		"USER=" + acct.Name, "LOGNAME=" + acct.Name, "PATH=" + childPath,
	}
	if haveRuntime {
		env = append(env, "XDG_RUNTIME_DIR="+runtime, "DBUS_SESSION_BUS_ADDRESS=unix:path="+runtime+"/bus")
	}
	return env
}

// Sanitizer passes text on with every control character removed except
// newline and tab (C0, DEL, and the C1 range encoded as UTF-8), and stops
// passing it on after a byte limit. It never fails a write, so the child
// never sees a broken pipe because of what root does with its output.
type Sanitizer struct {
	w         io.Writer
	left      int64
	pending   bool // the last byte written was 0xC2, the lead byte of a C1 control
	truncated bool
	err       error
}

// NewSanitizer returns a Sanitizer writing to w, passing on at most limit
// bytes.
func NewSanitizer(w io.Writer, limit int64) *Sanitizer { return &Sanitizer{w: w, left: limit} }

// Write implements io.Writer.
func (s *Sanitizer) Write(p []byte) (int, error) {
	var out bytes.Buffer
	for _, b := range p {
		if s.pending {
			s.pending = false
			if b >= 0x80 && b <= 0x9f { // U+0080..U+009F: a C1 control
				continue
			}
			out.WriteByte(0xc2)
		}
		switch {
		case b == '\n' || b == '\t':
			out.WriteByte(b)
		case b < 0x20 || b == 0x7f:
			// dropped
		case b == 0xc2:
			s.pending = true
		default:
			out.WriteByte(b)
		}
	}
	s.emit(out.Bytes())
	return len(p), nil
}

// Flush passes on a lead byte held back at the end of the stream.
func (s *Sanitizer) Flush() error {
	if s.pending {
		s.pending = false
		s.emit([]byte{0xc2})
	}
	return s.err
}

// Truncated reports whether output past the limit was dropped.
func (s *Sanitizer) Truncated() bool { return s.truncated }

func (s *Sanitizer) emit(b []byte) {
	if int64(len(b)) > s.left {
		b = b[:s.left]
		s.truncated = true
	}
	s.left -= int64(len(b))
	if len(b) > 0 && s.err == nil {
		_, s.err = s.w.Write(b)
	}
}

// Sanitize returns s with every control character but newline and tab
// removed, for root to echo a value it read from the service.
func Sanitize(s string) string {
	var b bytes.Buffer
	z := NewSanitizer(&b, int64(len(s)))
	_, _ = z.Write([]byte(s))
	_ = z.Flush()
	return b.String()
}
