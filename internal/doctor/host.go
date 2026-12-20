// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package doctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ElcanoTek/lens/internal/runner"
	"github.com/ElcanoTek/lens/internal/trust"
)

// RunOptions bounds one external command.
type RunOptions struct {
	Timeout time.Duration // zero means defaultCommandTimeout
	Dir     string        // working directory; "" inherits doctor's
}

// Runner executes name with args and returns its exit code and trimmed
// stdout. A command that cannot start or exceeds its timeout returns
// (127, ""), so a hung probe reads as a failure, never as success.
type Runner func(ctx context.Context, opts RunOptions, name string, args ...string) (int, string)

// Account is the subset of a passwd/group lookup doctor needs.
type Account struct {
	UID    int
	GID    int
	Groups []int // supplementary group ids
}

// FileInfo is the subset of stat(2) doctor needs.
type FileInfo struct {
	Mode  fs.FileMode
	UID   int
	GID   int
	IsDir bool
}

// Host is every side effect-free dependency on the machine. Zero fields fall
// back to the real implementation (see DefaultHost).
type Host struct {
	Run        Runner
	LookPath   func(name string) bool
	Geteuid    func() int
	LookupUser func(name string) (Account, error)
	Stat       func(path string) (FileInfo, error)
	Lstat      func(path string) (FileInfo, error)
	SameFile   func(a, b string) bool
	DiskFree   func(path string) (uint64, error)
	Now        func() time.Time
	// Trusted is the root-trusted path check (trust.Check): nil when only
	// root can change path. The Lens home passing it is the new layout.
	Trusted func(path string) error
	// Service runs doctor's service half (`lens internal doctor-service
	// args...`) as the service account and returns what it printed.
	Service func(ctx context.Context, opts Options, args []string) ([]byte, error)
	// Root prefixes fixed host paths (/etc/os-release, /etc/subuid,
	// /proc/<pid>/exe, /var/lib/lens/*, …) so tests can supply a fake tree.
	// App and Src from Options are never prefixed.
	Root string
}

// DefaultHost returns the real machine.
func DefaultHost() Host { return Host{}.withDefaults() }

func (h Host) withDefaults() Host {
	if h.Run == nil {
		h.Run = ExecRunner
	}
	if h.LookPath == nil {
		h.LookPath = func(name string) bool { _, err := exec.LookPath(name); return err == nil }
	}
	if h.Geteuid == nil {
		h.Geteuid = os.Geteuid
	}
	if h.LookupUser == nil {
		h.LookupUser = lookupUser
	}
	if h.Stat == nil {
		h.Stat = statFile
	}
	if h.Lstat == nil {
		h.Lstat = lstatFile
	}
	if h.Trusted == nil {
		h.Trusted = trust.Check
	}
	if h.Service == nil {
		h.Service = serviceViaRunner
	}
	if h.SameFile == nil {
		h.SameFile = sameFile
	}
	if h.DiskFree == nil {
		h.DiskFree = diskFree
	}
	if h.Now == nil {
		h.Now = time.Now
	}
	return h
}

func (h Host) path(p string) string {
	if h.Root == "" {
		return p
	}
	return filepath.Join(h.Root, p)
}

// ExecRunner is the real Runner: bounded, stdin closed, stderr discarded.
func ExecRunner(ctx context.Context, opts RunOptions, name string, args ...string) (int, string) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultCommandTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // fixed diagnostic commands; argv, never a shell
	cmd.Dir = opts.Dir
	// A killed command's grandchildren can hold the stdout pipe open; stop
	// waiting for them shortly after the kill.
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return 127, ""
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), strings.TrimSpace(string(out))
		}
		return 127, ""
	}
	return 0, strings.TrimSpace(string(out))
}

func lookupUser(name string) (Account, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return Account{}, err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return Account{}, err
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return Account{}, err
	}
	acct := Account{UID: uid, GID: gid}
	// Supplementary groups are best effort, like os.getgrouplist in Python.
	if ids, err := u.GroupIds(); err == nil {
		for _, s := range ids {
			if g, err := strconv.Atoi(s); err == nil {
				acct.Groups = append(acct.Groups, g)
			}
		}
	}
	return acct, nil
}

func statFile(path string) (FileInfo, error) { return fileInfo(os.Stat(path)) }

func lstatFile(path string) (FileInfo, error) { return fileInfo(os.Lstat(path)) }

func fileInfo(fi os.FileInfo, err error) (FileInfo, error) {
	if err != nil {
		return FileInfo{}, err
	}
	out := FileInfo{Mode: fi.Mode(), IsDir: fi.IsDir(), UID: -1, GID: -1}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		out.UID, out.GID = int(st.Uid), int(st.Gid)
	}
	return out, nil
}

func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(fa, fb)
}

func diskFree(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil //nolint:gosec // Bsize is a positive block size
}

// Bounds on the service half as root runs it.
const (
	serviceTimeout   = 2 * time.Minute
	maxServiceOutput = 1 << 20
)

// serviceViaRunner is the production Host.Service: this same binary's
// `lens internal doctor-service`, started as the service through the runner
// (R6). The runner refuses a binary root does not trust, so doctor's
// service half runs only from the installed CLI or a release binary.
func serviceViaRunner(ctx context.Context, opts Options, args []string) ([]byte, error) {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot locate this binary: %w", err)
	}
	var stdout, stderr bytes.Buffer
	code, err := runner.New(opts.User, opts.App).Run(ctx, runner.Spec{
		Binary:    exe,
		Args:      append([]string{"internal", "doctor-service"}, args...),
		Stdout:    &stdout,
		Stderr:    &stderr,
		Timeout:   serviceTimeout,
		MaxOutput: maxServiceOutput,
	})
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("exited %d: %s", code, firstLine(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// maxConfigBytes caps a configuration file doctor reads (.env, config.json).
const maxConfigBytes = 1 << 20

// errNotRegular is a path that is something other than a regular file.
var errNotRegular = errors.New("not a regular file")

// errNotDir is a path with a component that is not a directory.
var errNotDir = errors.New("a component is not a directory")

// errSymlink is a path that is a symlink, which doctor never follows.
var errSymlink = errors.New("a symlink")

// readRegular reads path only when it is a regular file of at most limit
// bytes, without following a symlink in its place or blocking on a FIFO:
// O_NOFOLLOW fails on a symlink, O_NONBLOCK opens a FIFO at once, and the
// fstat of what was opened refuses anything but a regular file.
func readRegular(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // opened without following links
	if errors.Is(err, syscall.ELOOP) {
		return nil, errSymlink
	}
	if err != nil {
		return nil, err
	}
	return readOpened(f, limit)
}

// readInHome is readRegular for rel, a path below the Lens home, that also
// refuses a symlink in any directory between the home and the file: each
// directory is opened from the one before it with O_NOFOLLOW, so a
// managed-files that is a link to somewhere else is never read through.
func readInHome(home, rel string, limit int64) ([]byte, error) {
	dir, leaf, err := openParentBeneath(home, rel)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Openat(dir, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	_ = unix.Close(dir)
	if errors.Is(err, unix.ELOOP) {
		return nil, errSymlink
	}
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: rel, Err: err}
	}
	return readOpened(os.NewFile(uintptr(fd), rel), limit)
}

// lstatBeneath is lstat of rel below base that, like readInHome, refuses a
// symlink in any directory between base and the last component, and does
// not follow the last component either.
func lstatBeneath(base, rel string) (FileInfo, error) {
	dir, leaf, err := openParentBeneath(base, rel)
	if err != nil {
		return FileInfo{}, err
	}
	defer func() { _ = unix.Close(dir) }()
	var st unix.Stat_t
	if err := unix.Fstatat(dir, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return FileInfo{}, &fs.PathError{Op: "lstat", Path: rel, Err: err}
	}
	return statInfo(&st), nil
}

// openParentBeneath opens base, then each directory of rel but the last
// component from the one before it with O_NOFOLLOW, and returns the last
// directory's descriptor (O_PATH) and the last component's name.
func openParentBeneath(base, rel string) (int, string, error) {
	dir, err := unix.Open(base, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, "", &fs.PathError{Op: "open", Path: base, Err: err}
	}
	parts := strings.Split(filepath.Clean(rel), "/")
	for _, part := range parts[:len(parts)-1] {
		// O_PATH with O_NOFOLLOW opens a symlink itself, so the fstat
		// below tells a link from a directory.
		next, err := unix.Openat(dir, part, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(dir)
		if err != nil {
			return -1, "", &fs.PathError{Op: "open", Path: rel, Err: err}
		}
		var st unix.Stat_t
		if err := unix.Fstat(next, &st); err != nil {
			_ = unix.Close(next)
			return -1, "", &fs.PathError{Op: "stat", Path: rel, Err: err}
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
		case unix.S_IFLNK:
			_ = unix.Close(next)
			return -1, "", errSymlink
		default:
			_ = unix.Close(next)
			return -1, "", errNotDir
		}
		dir = next
	}
	return dir, parts[len(parts)-1], nil
}

// statInfo converts a raw stat to FileInfo.
func statInfo(st *unix.Stat_t) FileInfo {
	mode := fs.FileMode(st.Mode & 0o777)
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		mode |= fs.ModeDir
	case unix.S_IFLNK:
		mode |= fs.ModeSymlink
	case unix.S_IFIFO:
		mode |= fs.ModeNamedPipe
	case unix.S_IFSOCK:
		mode |= fs.ModeSocket
	case unix.S_IFCHR:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case unix.S_IFBLK:
		mode |= fs.ModeDevice
	}
	return FileInfo{Mode: mode, UID: int(st.Uid), GID: int(st.Gid), IsDir: mode.IsDir()}
}

func readOpened(f *os.File, limit int64) ([]byte, error) {
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errNotRegular
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(raw)) > limit {
		err = fmt.Errorf("larger than %d bytes", limit)
	}
	return raw, err
}
