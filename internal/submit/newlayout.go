// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package submit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ElcanoTek/lens/internal/jobs"
	"github.com/ElcanoTek/lens/internal/runner"
	"github.com/ElcanoTek/lens/internal/trust"
)

// On the new layout (F-127 redesign, R11) `lens submit` never touches the
// spool as root, and never reads the operator's files as root either:
//
//  1. a non-root operator re-runs it under sudo, as on the old layout;
//  2. root starts the opener (`lens internal submit-open`) as the caller,
//     which walks and opens FILE and --categories by the opener's rules and
//     streams them to stdout;
//  3. root starts the service half (`lens internal submit-service`) as the
//     service through the runner (R6), with the opener's stdout as its
//     stdin: root connects the pipe and never reads it;
//  4. the service half makes the spool entry, writes the files and
//     request.json, and waits for the service's answer, exactly as the old
//     client half did.

// Caller is the account whose files lens submit reads.
type Caller struct {
	UID, GID uint32
	Groups   []uint32
}

// sudoContext is what callerOf reads about how this process was started:
// the environment sudo set, the directory it runs in, the root-trusted path
// check (trust.Check) and the caller's account.
type sudoContext struct {
	getenv  func(string) string
	getwd   func() (string, error)
	trusted func(path string) error
	lookup  func(uid string) (runner.Account, error)
}

// callerOf decides whose files a root `lens submit` reads. It is SUDO_UID's
// account when this very command was run through sudo (SUDO_COMMAND names
// the lens binary), and root only when SUDO_COMMAND names some other program
// that nobody but root can change: in a root shell opened with `sudo -i` or
// `sudo -s`, SUDO_UID still names the operator, but the command is root's
// own, so the caller is root, and a root-shell `lens submit /tmp/sites.csv`
// reads a root-owned file. Anything else is refused: root reading FILE is
// never the fallback for a command that could not be matched.
func callerOf(s sudoContext, exe string) (Caller, error) {
	uid := s.getenv("SUDO_UID")
	if uid == "" {
		return Caller{}, nil
	}
	if _, err := strconv.ParseUint(uid, 10, 32); err != nil {
		return Caller{}, fmt.Errorf("SUDO_UID %q is not a uid", uid)
	}
	fields := strings.Fields(s.getenv("SUDO_COMMAND"))
	if len(fields) == 0 {
		return Caller{}, errors.New("SUDO_UID is set but SUDO_COMMAND is not; cannot tell whose file this is")
	}
	cmd := fields[0]
	if !filepath.IsAbs(cmd) {
		// sudo keeps a command path with a slash as typed (./bin/lens), and
		// the command runs in the directory sudo ran in.
		wd, err := s.getwd()
		if err != nil {
			return Caller{}, fmt.Errorf("cannot resolve SUDO_COMMAND %q: %w", cmd, err)
		}
		cmd = wd + "/" + cmd
	}
	if cmd == exe || cmd == runner.CLIPath {
		return lookupCaller(s, uid)
	}
	ran, err := os.Stat(cmd)
	if err != nil {
		return Caller{}, fmt.Errorf("cannot tell whether sudo ran this binary (SUDO_COMMAND %q): %w; run `sudo %s submit ...` or submit from a root shell", fields[0], err, runner.CLIPath)
	}
	if !sameFile(ran, exe) {
		// Another program ran lens (a root shell, su). It counts as root's
		// own only when nobody but root could have changed what its path
		// names since sudo started it: a path through a directory the
		// operator controls could have been swapped from lens to a shell.
		if err := s.trusted(cmd); err != nil {
			return Caller{}, fmt.Errorf("cannot tell whether sudo ran this binary (SUDO_COMMAND %q is not it): %w; run `sudo %s submit ...` or submit from a root shell", fields[0], err, runner.CLIPath)
		}
		return Caller{}, nil
	}
	return lookupCaller(s, uid)
}

// lookupCaller is SUDO_UID's account.
func lookupCaller(s sudoContext, uid string) (Caller, error) {
	acct, err := s.lookup(uid)
	if err != nil {
		return Caller{}, fmt.Errorf("sudo caller uid %s: %w", uid, err)
	}
	return Caller{UID: acct.UID, GID: acct.GID, Groups: acct.Groups}, nil
}

// sameFile reports whether the command sudo ran (which stats as ran) is the
// file exe: a link to it, or a relative path sudo kept as typed.
func sameFile(ran os.FileInfo, exe string) bool {
	self, err := os.Stat(exe)
	return err == nil && os.SameFile(ran, self)
}

// lookupUID is the production caller lookup.
func lookupUID(uid string) (runner.Account, error) {
	name, err := lookupUserByID(uid)
	if err != nil {
		return runner.Account{}, err
	}
	return runner.LookupAccount(name)
}

// absolute makes path absolute against the working directory without
// cleaning it: "link/.." must stay for the walk, which resolves the link
// before taking its parent, as the kernel does.
func absolute(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return wd + "/" + path, nil
}

// operatorNewLayout is the root side of `lens submit` on the new layout.
func (r *Runner) operatorNewLayout(file string, opts *options) int {
	if r.Geteuid() != 0 {
		return r.sudo(file, opts)
	}
	exe, err := r.Executable()
	if err != nil {
		fmt.Fprintf(r.Stderr, "lens: cannot locate this binary: %v\n", err)
		return 1
	}
	caller, err := callerOf(sudoContext{getenv: r.Getenv, getwd: r.Getwd, trusted: r.Trusted, lookup: r.LookupUID}, exe)
	if err != nil {
		fmt.Fprintf(r.Stderr, "lens submit: %v\n", err)
		return 1
	}
	if file, err = absolute(file); err != nil {
		fmt.Fprintf(r.Stderr, "lens submit: %v\n", err)
		return 1
	}
	openArgs := []string{"internal", "submit-open", "--home", r.AppDir}
	if opts.categories != "" {
		cats, err := absolute(opts.categories)
		if err != nil {
			fmt.Fprintf(r.Stderr, "lens submit: %v\n", err)
			return 1
		}
		openArgs = append(openArgs, "--categories", cats)
	}
	openArgs = append(openArgs, "--", file)

	serviceArgs := []string{"internal", "submit-service", "--input", filepath.Base(file)}
	if opts.categories != "" {
		serviceArgs = append(serviceArgs, "--categories-streamed")
	}
	fwd := *opts
	fwd.categories = ""
	serviceArgs = append(serviceArgs, fwd.forward()...)

	pr, pw, err := os.Pipe()
	if err != nil {
		fmt.Fprintf(r.Stderr, "lens submit: %v\n", err)
		return 1
	}
	// The service half waits opts.timeout for the service, after streaming
	// the input; the opener, which streams it, gets the same bound.
	timeout := time.Duration(opts.timeout*float64(time.Second)) + 10*time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	wait, err := r.StartOpener(ctx, exe, openArgs, caller, pw, r.Stderr)
	_ = pw.Close()
	if err != nil {
		_ = pr.Close()
		fmt.Fprintf(r.Stderr, "lens submit: cannot read %s as the caller: %v\n", file, err)
		return 1
	}
	code, err := r.RunAsService(ctx, runner.Spec{
		Binary: exe, Args: serviceArgs, Stdin: pr, Stdout: r.Stdout, Stderr: r.Stderr, Timeout: timeout,
	})
	_ = pr.Close()
	openErr := wait()
	switch {
	case openErr != nil:
		// The service half saw an incomplete stream and queued nothing;
		// the opener said why on stderr.
		return 1
	case err != nil:
		fmt.Fprintf(r.Stderr, "lens submit: %v\n", err)
		return 1
	}
	return code
}

// startOpener is the production StartOpener: `exe args...` as the caller
// (root's own credentials when the caller is root), in a session of its own,
// with stdout to w and stderr, stripped of control characters, to stderr.
// exe must pass the root-trusted check: root starts it, so nobody but root
// may be able to replace it.
func startOpener(ctx context.Context, exe string, args []string, caller Caller, w *os.File, stderr io.Writer) (func() error, error) {
	if err := trust.Check(exe); err != nil {
		return nil, fmt.Errorf("refusing to run %s: %w", exe, err)
	}
	cmd := exec.CommandContext(ctx, exe, args...) //nolint:gosec // checked root-trusted above
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	cmd.Stdout = w
	cmd.Stderr = runner.NewSanitizer(stderr, 64<<10)
	attr := &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
	if caller.UID != 0 {
		attr.Credential = &syscall.Credential{Uid: caller.UID, Gid: caller.GID, Groups: caller.Groups}
	}
	cmd.SysProcAttr = attr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Wait, nil
}

// OpenMain is `lens internal submit-open --home APP [--categories PATH] [--]
// FILE`: the opener. It runs as the caller, never elevates, and writes the
// stream (stream.go) to stdout.
func OpenMain(args []string, stdout, stderr io.Writer) int {
	const usage = "usage: lens internal submit-open --home APP [--categories PATH] [--] FILE\n"
	var home, cats, file string
	for len(args) > 0 {
		switch a := args[0]; {
		case a == "--home" && len(args) > 1:
			home, args = args[1], args[2:]
		case a == "--categories" && len(args) > 1:
			cats, args = args[1], args[2:]
		case a == "--" && len(args) == 2:
			file, args = args[1], nil
		case !strings.HasPrefix(a, "-") && len(args) == 1:
			file, args = a, nil
		default:
			fmt.Fprint(stderr, usage)
			return 2
		}
	}
	if home == "" || file == "" {
		fmt.Fprint(stderr, usage)
		return 2
	}
	return openAndStream(newOpener(home), file, cats, stdout, stderr)
}

func openAndStream(o opener, file, cats string, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		fmt.Fprintf(stderr, "lens submit: %s\n", runner.Sanitize(err.Error()))
		return 1
	}
	// Both files are opened before anything is streamed, so a refused
	// categories file never leaves a half-sent input behind.
	var catsFile *os.File
	if cats != "" {
		f, err := o.open(cats)
		if err != nil {
			return fail(err)
		}
		defer func() { _ = f.Close() }()
		catsFile = f
	}
	in, err := o.open(file)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = in.Close() }()
	w := bufio.NewWriterSize(stdout, chunkSize+8)
	if catsFile != nil {
		if err := writeRecord(w, kindCategories, catsFile); err != nil {
			return fail(err)
		}
	}
	if err := writeRecord(w, kindInput, in); err != nil {
		return fail(err)
	}
	if err := writeEnd(w); err != nil {
		return fail(err)
	}
	if err := w.Flush(); err != nil {
		return fail(err)
	}
	return 0
}

// ServiceMain is `lens internal submit-service --input NAME
// [--categories-streamed] [options]`: the service half, run as the service
// through the runner. It reads the opener's stream from stdin, makes the
// spool entry and its files with the service's own rights, then queues the
// request as the old client half did.
func (r *Runner) ServiceMain(args []string, stdin io.Reader) int {
	opts, rest, err := parseFlags(args, r.Stderr, true)
	if err != nil {
		return 2
	}
	if opts.input == "" || opts.entry != "" || len(rest) > 0 {
		fmt.Fprint(r.Stderr, usage)
		return 2
	}
	name := cleanName(opts.input)
	if name == "" || name == "." || name == ".." || name == "categories.json" {
		fmt.Fprintf(r.Stderr, "lens submit: unusable file name: %q\n", runner.Sanitize(opts.input))
		return 1
	}
	home := firstNonEmpty(os.Getenv("LENS_HOME"), r.AppDir)
	spool := filepath.Join(home, "managed-files", "spool")
	// This half runs as the service (through the runner): LENS_HOME names
	// the service's own home, and the kernel holds it to the service's rights.
	if st, err := os.Stat(spool); err != nil || !st.IsDir() { //nolint:gosec // see above
		fmt.Fprintf(r.Stderr, "lens submit: %s missing; run lens update so the service creates it\n", spool)
		return 1
	}
	entry, err := os.MkdirTemp(spool, "submit-")
	if err != nil {
		fmt.Fprintf(r.Stderr, "lens submit: %v\n", err)
		return 1
	}
	fail := func(err error) int {
		_ = os.RemoveAll(entry) //nolint:gosec // the service's own spool entry, as the service
		fmt.Fprintf(r.Stderr, "lens submit: %v\n", err)
		return 1
	}
	kind, err := readKind(stdin)
	if err != nil {
		return fail(err)
	}
	if opts.streamed {
		if kind != kindCategories {
			return fail(errors.New("malformed input stream (no categories)"))
		}
		dst := filepath.Join(entry, "categories.json")
		if err := receive(stdin, dst, maxCategoriesBytes); err != nil {
			return fail(err)
		}
		opts.categories = dst
		if kind, err = readKind(stdin); err != nil {
			return fail(err)
		}
	}
	if kind != kindInput {
		return fail(errors.New("malformed input stream (no input)"))
	}
	if err := receive(stdin, filepath.Join(entry, name), jobs.MaxUploadBytes); err != nil {
		return fail(err)
	}
	if kind, err = readKind(stdin); err != nil || kind != kindEnd {
		return fail(errIncomplete)
	}
	opts.input = name
	return r.client(append([]string{"--entry", entry, "--input", name}, opts.forward()...))
}

// receive writes one record's body to a new file at dst (mode 0640).
func receive(r io.Reader, dst string, limit int64) error {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640) //nolint:gosec // inside a fresh spool entry
	if err != nil {
		return err
	}
	if err := readRecordBody(r, out, limit); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// cleanName is the dashboard's upload name rule, applied before the file
// exists.
func cleanName(name string) string {
	return strings.TrimSpace(unsafeChars.ReplaceAllString(filepath.Base(name), "_"))
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
