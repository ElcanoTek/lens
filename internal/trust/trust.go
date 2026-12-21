// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package trust decides whether a path is root-trusted ("in T"): whether
// nobody but root can change what it names, now or later.
//
// A path is trusted when every component from / is a real directory, or a
// regular file at the end, that
//   - is owned by uid 0,
//   - is not writable by its group or by others (sticky or not), and
//   - carries no ACL,
//
// and lies on a filesystem whose owners the kernel vouches for: FUSE, the one
// filesystem an unprivileged user can mount on this host, reports whatever
// owner its daemon likes, so it is never trusted. Nor is procfs: its magic
// links (/proc/self/fd/N, and /dev/stdin through it) open a file their
// readlink text does not name, so no path through /proc is trusted. A
// symlink component is followed only when root owns it, and its target
// (its text, which on any other filesystem is what the kernel follows) is
// checked the same way.
//
// Root's deploy steps act only on trusted paths. Because every component is
// root's and closed to everyone else, nothing the service account can do
// changes the answer between the check and the use: checking once is enough,
// with no race. The check deliberately ignores which groups the service
// account has: "root-owned and not writable by group or other" holds whatever
// they are.
//
// The walk holds a descriptor for each component (openat with O_PATH and
// O_NOFOLLOW from the verified parent) and asks every question of that one
// descriptor: its owner and mode (fstat), its filesystem (fstatfs) and its
// ACL (getxattr through /proc/self/fd). A path is never resolved twice, so a
// FUSE daemon that answers the first lookup and then unmounts cannot make a
// later question land on a different inode.
//
// Any error (a missing component, a permission error, a symlink loop, an
// unreadable ACL) means untrusted: the check fails closed.
//
// Scripts reach the checks through `lens internal check-trusted` and
// `check-trusted-tree`, so there is one implementation and no dependence on
// getfacl.
package trust

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// fuseSuperMagic is FUSE_SUPER_MAGIC (linux/magic.h), the f_type statfs
// reports for fuse and fuseblk mounts.
const fuseSuperMagic = 0x65735546

// procSuperMagic is PROC_SUPER_MAGIC (linux/magic.h), procfs's f_type.
const procSuperMagic = 0x9fa0

// gitNotDir is why a .git that is a symlink or a "gitdir:" file is refused:
// either sends git to a repository the check never saw.
const gitNotDir = "is a .git that is not a directory, so git would read a repository outside the tree"

// maxLinks bounds symlink resolution, as the kernel's MAXSYMLINKS does.
const maxLinks = 40

// aclAttrs are the extended attributes that carry an ACL. A POSIX access ACL
// can grant a user or group write that the mode bits do not show; a default
// ACL on a directory hands it to every entry created there. An NFSv4 ACL is
// treated the same way. Any of them, whatever it says, makes a path untrusted.
var aclAttrs = []string{"system.posix_acl_access", "system.posix_acl_default", "system.nfs4_acl"}

// checker is the check with its test hooks: root is a directory that
// stands in for / (empty in production), rootUID the uid that counts as
// root (0 in production), and fstatfs the filesystem query (unix.Fstatfs
// when nil). Tests build a tree under t.TempDir() owned by the test user
// and point the check at it.
type checker struct {
	root    string
	rootUID uint32
	// fstatfs stands in for unix.Fstatfs when set, so tests can report a
	// FUSE filesystem without mounting one.
	fstatfs func(fd int, buf *unix.Statfs_t) error
}

// Check returns nil when path is root-trusted, and otherwise an error that
// names the first component that is not, and why. path must be absolute.
func Check(path string) error { return checker{}.check(path) }

// CheckTree returns nil when path is root-trusted (Check) and so is
// everything below it: every entry is root's, nothing but a symlink is
// writable by group or others, nothing carries an ACL or is a device, FIFO
// or socket, nothing is on FUSE or procfs, every .git is a real directory
// with no symlink below it, nothing in it points git at another repository
// (commondir, object alternates, a config [include]), and every other
// symlink resolves inside the tree. Root runs git, scripts
// and builds only in a source checkout that passes it: a checkout's own
// config can name programs (hooks, filters, credential helpers, ...) that no
// git setting turns off as a class, so only who can write it decides.
func CheckTree(path string) error { return checker{}.checkTree(path) }

// UntrustedError reports why a path is not root-trusted.
type UntrustedError struct {
	Path      string // the path that was checked
	Component string // the component that failed, as resolved from /
	Reason    string
	Err       error // the underlying error, if a system call failed
}

func (e *UntrustedError) Error() string {
	msg := fmt.Sprintf("%q is not root-trusted: %q %s", e.Path, e.Component, e.Reason)
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *UntrustedError) Unwrap() error { return e.Err }

// checkError is one component's failure, before it is attached to the path.
type checkError struct {
	reason string
	err    error
}

// dirStack is the walk's position: one O_PATH descriptor per resolved
// directory from / down, with the names that lead to them. Only real,
// verified directories are on it, so ".." pops one.
type dirStack struct {
	fds   []int
	names []string
}

func (s *dirStack) top() int { return s.fds[len(s.fds)-1] }

func (s *dirStack) push(fd int, name string) {
	s.fds = append(s.fds, fd)
	s.names = append(s.names, name)
}

func (s *dirStack) pop() {
	if len(s.fds) > 1 {
		_ = unix.Close(s.top())
		s.fds = s.fds[:len(s.fds)-1]
		s.names = s.names[:len(s.names)-1]
	}
}

// toRoot drops back to / (for an absolute symlink target).
func (s *dirStack) toRoot() {
	for len(s.fds) > 1 {
		s.pop()
	}
}

func (s *dirStack) close() {
	for _, fd := range s.fds {
		_ = unix.Close(fd)
	}
	s.fds, s.names = nil, nil
}

// inGit reports whether the walk is at or below a .git directory.
func (s *dirStack) inGit() bool {
	for _, name := range s.names {
		if name == ".git" {
			return true
		}
	}
	return false
}

func (s *dirStack) path(name string) string {
	return "/" + strings.Join(append(append([]string(nil), s.names[1:]...), name), "/")
}

// resolve walks path from / and verifies every component, returning a
// descriptor (O_PATH) for the final one, which the caller closes, and its
// path as resolved. With gitRules (the tree check), the path itself must
// also keep the .git rules: no component named .git that is not a real
// directory, and no symlink at or below one.
func (c checker) resolve(path string, gitRules bool) (int, string, error) {
	fail := func(component, reason string, err error) (int, string, error) {
		return -1, "", &UntrustedError{Path: path, Component: component, Reason: reason, Err: err}
	}
	if !filepath.IsAbs(path) {
		return fail(path, "is not an absolute path", nil)
	}
	rootFD, err := unix.Open(c.hostRoot(), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fail("/", "cannot be checked", err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(rootFD, &st); err != nil {
		_ = unix.Close(rootFD)
		return fail("/", "cannot be checked", err)
	}
	if cerr := c.verify(rootFD, &st, true); cerr != nil {
		_ = unix.Close(rootFD)
		return fail("/", cerr.reason, cerr.err)
	}
	stack := &dirStack{fds: []int{rootFD}, names: []string{""}}
	pending := strings.Split(path, "/")
	links := 0
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			stack.pop()
			continue
		}
		component := stack.path(name)
		fd, err := unix.Openat(stack.top(), name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			stack.close()
			return fail(component, "cannot be checked", err)
		}
		if err := unix.Fstat(fd, &st); err != nil {
			_ = unix.Close(fd)
			stack.close()
			return fail(component, "cannot be checked", err)
		}
		if gitRules && name == ".git" && st.Mode&unix.S_IFMT != unix.S_IFDIR {
			_ = unix.Close(fd)
			stack.close()
			return fail(component, gitNotDir, nil)
		}
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			if gitRules && stack.inGit() {
				_ = unix.Close(fd)
				stack.close()
				return fail(component, "is a symlink inside .git", nil)
			}
			target, cerr := c.readLink(fd, &st)
			_ = unix.Close(fd)
			if cerr != nil {
				stack.close()
				return fail(component, cerr.reason, cerr.err)
			}
			if links++; links > maxLinks {
				stack.close()
				return fail(component, "resolves through too many symlinks", unix.ELOOP)
			}
			if filepath.IsAbs(target) {
				stack.toRoot()
			}
			pending = append(strings.Split(target, "/"), pending...)
			continue
		}
		// A trailing slash leaves "" pending, so a regular file there is
		// not the last component and fails as "not a directory".
		if cerr := c.verify(fd, &st, len(pending) == 0); cerr != nil {
			_ = unix.Close(fd)
			stack.close()
			return fail(component, cerr.reason, cerr.err)
		}
		stack.push(fd, name)
	}
	// The last pushed descriptor is the answer; the rest are closed.
	fd := stack.fds[len(stack.fds)-1]
	resolved := "/" + strings.Join(stack.names[1:], "/")
	stack.fds = stack.fds[:len(stack.fds)-1]
	stack.close()
	return fd, resolved, nil
}

func (c checker) check(path string) error {
	fd, _, err := c.resolve(path, false)
	if err != nil {
		return err
	}
	return unix.Close(fd)
}

// readLink returns the target of the symlink fd refers to, after checking
// root owns it. The link's own mode bits mean nothing; only its owner can
// change it, and its parent is already verified closed.
func (c checker) readLink(fd int, st *unix.Stat_t) (string, *checkError) {
	if st.Uid != c.rootUID {
		return "", &checkError{fmt.Sprintf("is a symlink owned by uid %d, not root", st.Uid), nil}
	}
	buf := make([]byte, unix.PathMax)
	n, err := unix.Readlinkat(fd, "", buf)
	if err != nil {
		return "", &checkError{"cannot be read", err}
	}
	if n >= len(buf) {
		return "", &checkError{"has a target that is too long", unix.ENAMETOOLONG}
	}
	return string(buf[:n]), nil
}

// verify applies the T rules to the non-symlink object fd refers to. One
// with more names after it must be a directory; the last one may also be a
// regular file.
func (c checker) verify(fd int, st *unix.Stat_t, last bool) *checkError {
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
	case unix.S_IFREG:
		if !last {
			return &checkError{"is not a directory", unix.ENOTDIR}
		}
	default:
		return &checkError{fmt.Sprintf("is not a directory or regular file (type %#o)", st.Mode&unix.S_IFMT), nil}
	}
	return c.verifyOwnerModeFSACL(fd, st)
}

// verifyOwnerModeFSACL checks filesystem, owner, mode and ACL of fd. The
// filesystem comes first: on FUSE or procfs the owner and mode say nothing.
func (c checker) verifyOwnerModeFSACL(fd int, st *unix.Stat_t) *checkError {
	var sfs unix.Statfs_t
	fstatfs := unix.Fstatfs
	if c.fstatfs != nil {
		fstatfs = c.fstatfs
	}
	if err := fstatfs(fd, &sfs); err != nil {
		return &checkError{"cannot be checked", err}
	}
	switch uint32(sfs.Type) { //nolint:gosec // f_type is a 32-bit magic number
	case fuseSuperMagic:
		return &checkError{"is on a FUSE filesystem, whose owners its daemon makes up", nil}
	case procSuperMagic:
		// procfs's magic links (/proc/self/fd/N, /proc/<pid>/root, and
		// /dev/stdin through them) open the descriptor's own file, which
		// may sit in another mount namespace; readlink only returns text
		// naming some path, so following that text checks the wrong file.
		return &checkError{"is on procfs, whose magic links open a file other than the path they name", nil}
	}
	if st.Uid != c.rootUID {
		return &checkError{fmt.Sprintf("is owned by uid %d, not root", st.Uid), nil}
	}
	if perm := st.Mode & 0o7777; perm&0o022 != 0 {
		return &checkError{fmt.Sprintf("is writable by its group or others (mode %04o)", perm), nil}
	}
	// getxattr cannot take an O_PATH descriptor; /proc/self/fd/N names the
	// very inode the descriptor holds, without resolving the path again.
	proc := "/proc/self/fd/" + strconv.Itoa(fd)
	for _, attr := range aclAttrs {
		has, err := hasXattr(proc, attr)
		if err != nil {
			return &checkError{"has an ACL that cannot be read", err}
		}
		if has {
			return &checkError{"has an ACL (" + attr + ")", nil}
		}
	}
	return nil
}

// UntrustedFilesystem returns a reason when fd (any descriptor, O_PATH
// included) lies on a filesystem whose owners say nothing: FUSE, whose daemon
// reports whatever owner it likes (and the one filesystem an unprivileged user
// can mount on this host), or procfs, whose magic links open a file other than
// the path they name. It returns "" for any other filesystem, and an error
// when fstatfs fails. Other walkers (lens submit's opener) share this rule.
func UntrustedFilesystem(fd int) (string, error) {
	var sfs unix.Statfs_t
	if err := unix.Fstatfs(fd, &sfs); err != nil {
		return "", err
	}
	switch uint32(sfs.Type) { //nolint:gosec // f_type is a 32-bit magic number
	case fuseSuperMagic:
		return "is on a FUSE filesystem, whose owners its daemon makes up", nil
	case procSuperMagic:
		return "is on procfs, whose magic links open a file other than the path they name", nil
	}
	return "", nil
}

// HasACL reports whether the inode fd holds (any descriptor, O_PATH
// included) carries a POSIX or NFSv4 ACL. An error means the answer is
// unknown, and callers fail closed.
func HasACL(fd int) (bool, error) {
	proc := "/proc/self/fd/" + strconv.Itoa(fd)
	for _, attr := range aclAttrs {
		has, err := hasXattr(proc, attr)
		if err != nil || has {
			return has, err
		}
	}
	return false, nil
}

// hasXattr reports whether path carries attr. A filesystem without extended
// attributes cannot hold an ACL; any other error is returned, so the caller
// fails closed.
func hasXattr(path, attr string) (bool, error) {
	_, err := unix.Getxattr(path, attr, nil)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENODATA), errors.Is(err, unix.EOPNOTSUPP):
		return false, nil
	default:
		return false, err
	}
}

func (c checker) checkTree(path string) error {
	fd, resolved, err := c.resolve(path, true)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return &UntrustedError{Path: path, Component: resolved, Reason: "cannot be checked", Err: err}
	}
	inGit := false
	for _, name := range strings.Split(resolved, "/") {
		inGit = inGit || name == ".git"
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		// A trusted regular file has nothing below it, but one inside .git
		// is held to the walk's rule for it.
		if inGit {
			if cerr := gitPointer(fd, resolved, filepath.Base(resolved)); cerr != nil {
				return &UntrustedError{Path: path, Component: resolved, Reason: cerr.reason, Err: cerr.err}
			}
		}
		return nil
	}
	return tree{c: c, path: path, top: resolved}.walk(fd, resolved, inGit)
}

// tree is one CheckTree walk: path as asked, top as resolved.
type tree struct {
	c    checker
	path string
	top  string
}

func (w tree) fail(component, reason string, err error) error {
	return &UntrustedError{Path: w.path, Component: component, Reason: reason, Err: err}
}

// walk checks every entry below the verified directory dirFD (an O_PATH
// descriptor for dir). inGit is set at or below a .git directory.
func (w tree) walk(dirFD int, dir string, inGit bool) error {
	// O_PATH cannot list a directory; reopen the same inode for reading.
	listFD, err := unix.Openat(dirFD, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return w.fail(dir, "cannot be listed", err)
	}
	list := os.NewFile(uintptr(listFD), dir)
	names, err := list.Readdirnames(-1)
	_ = list.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return w.fail(dir, "cannot be listed", err)
	}
	for _, name := range names {
		entry := strings.TrimSuffix(dir, "/") + "/" + name
		fd, err := unix.Openat(dirFD, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return w.fail(entry, "cannot be checked", err)
		}
		werr := w.entry(fd, entry, name, inGit)
		_ = unix.Close(fd)
		if werr != nil {
			return werr
		}
	}
	return nil
}

func (w tree) entry(fd int, entry, name string, inGit bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return w.fail(entry, "cannot be checked", err)
	}
	kind := st.Mode & unix.S_IFMT
	// git follows a .git symlink, and a .git file ("gitdir: ...") names its
	// repository elsewhere: either would send root's git to config the walk
	// never saw.
	if name == ".git" && kind != unix.S_IFDIR {
		return w.fail(entry, gitNotDir, nil)
	}
	switch kind {
	case unix.S_IFLNK:
		return w.symlink(fd, &st, entry, inGit)
	case unix.S_IFREG:
		if cerr := w.c.verifyOwnerModeFSACL(fd, &st); cerr != nil {
			return w.fail(entry, cerr.reason, cerr.err)
		}
		if inGit {
			if cerr := gitPointer(fd, entry, name); cerr != nil {
				return w.fail(entry, cerr.reason, cerr.err)
			}
		}
		return nil
	case unix.S_IFDIR:
		if cerr := w.c.verifyOwnerModeFSACL(fd, &st); cerr != nil {
			return w.fail(entry, cerr.reason, cerr.err)
		}
		return w.walk(fd, entry, inGit || name == ".git")
	default:
		return w.fail(entry, fmt.Sprintf("is not a directory, regular file or symlink (type %#o)", kind), nil)
	}
}

// symlink accepts a root-owned link outside .git whose target resolves,
// through trusted components, to a path inside the tree, so whatever it
// names is checked by this same walk. A link out of the tree could name a
// file the service can write, which a build or script would then read as
// root. The target is resolved the way the kernel would (resolve follows
// links and applies ".." to the directory it is in), not cleaned
// lexically: "s/../x" leaves the tree when s is a link to "..".
func (w tree) symlink(fd int, st *unix.Stat_t, entry string, inGit bool) error {
	if inGit {
		return w.fail(entry, "is a symlink inside .git", nil)
	}
	target, cerr := w.c.readLink(fd, st)
	if cerr != nil {
		return w.fail(entry, cerr.reason, cerr.err)
	}
	dest := target
	if !filepath.IsAbs(target) {
		dest = filepath.Dir(entry) + "/" + target
	}
	destFD, resolved, err := w.c.resolve(dest, true)
	if err != nil {
		return w.fail(entry, fmt.Sprintf("is a symlink (to %q) whose target is not root-trusted", target), err)
	}
	_ = unix.Close(destFD)
	if resolved != w.top && !strings.HasPrefix(resolved, strings.TrimSuffix(w.top, "/")+"/") {
		return w.fail(entry, fmt.Sprintf("is a symlink out of the tree (to %q, resolving to %q)", target, resolved), nil)
	}
	return nil
}

// maxGitConfig bounds how much of a repository config gitPointer reads; a
// clone's own config is a few hundred bytes.
const maxGitConfig = 1 << 20

// gitParseTimeout bounds the git that parses a config for gitConfigNames.
const gitParseTimeout = 30 * time.Second

// gitPath is where the trust check looks for git: the fixed system folders,
// never the PATH its caller (root, under sudo or a shell) runs with, so
// what parses a checkout's config as root is the system's git. (A variable
// only so a test can stand for a box without git.)
var gitPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// systemGit is git from gitPath's folders.
func systemGit() (string, error) {
	for _, dir := range filepath.SplitList(gitPath) {
		p := filepath.Join(dir, "git")
		fi, err := os.Stat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue // only a folder without git is passed over
		case err != nil:
			return "", fmt.Errorf("looking for git: %w", err)
		case !fi.Mode().IsRegular() || fi.Mode()&0o111 == 0:
			return "", fmt.Errorf("looking for git: %s is not an executable file", p)
		}
		return p, nil
	}
	return "", fmt.Errorf("git: not found in %s", gitPath)
}

// gitConfigNames returns the names of the variables a git config file sets,
// in git's own spelling (section lowercased). git does the parsing: the
// format has quoted subsection names, escapes and several section headers
// on one line, which a hand-written scanner gets wrong in ways git does
// not. The contents go in on stdin and `--no-includes` keeps git from
// following an include, so the parse reads nothing else and runs nothing;
// no system or global config is read. An error (git missing, a file git
// cannot parse) is returned, and the caller fails closed.
var gitConfigNames = func(data []byte) ([]string, error) {
	git, err := systemGit()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitParseTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, git, "config", "--file", "-", "--no-includes", "--null", "--name-only", "--list") //nolint:gosec // git from the fixed system path, fixed argv; the config goes in on stdin, never as an argument
	cmd.Dir = "/"
	cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "HOME=/nonexistent", "LC_ALL=C"}
	cmd.Stdin = bytes.NewReader(data)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	var names []string
	for _, name := range strings.Split(stdout.String(), "\x00") {
		if name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// gitPointer refuses a file inside .git that points git at another
// repository, whose config or objects the walk never saw:
//   - commondir (in .git or a worktree's directory) sets $GIT_COMMON_DIR,
//     which supplies the config and objects;
//   - objects/info/alternates and http-alternates add object stores;
//   - an [include] or [includeIf] section in a config or config.worktree
//     reads another config file.
//
// fd is the file's O_PATH descriptor; a config is read through
// /proc/self/fd, which reopens that very inode, and git parses what was
// read (gitConfigNames), never the path.
func gitPointer(fd int, entry, name string) *checkError {
	const elsewhere = "points git at another repository"
	switch name {
	case "commondir":
		return &checkError{"is a commondir, which " + elsewhere, nil}
	case "alternates", "http-alternates":
		if filepath.Base(filepath.Dir(entry)) == "info" {
			return &checkError{"is an object alternates file, which " + elsewhere, nil}
		}
	case "config", "config.worktree":
		f, err := os.Open("/proc/self/fd/" + strconv.Itoa(fd))
		if err != nil {
			return &checkError{"cannot be read", err}
		}
		defer func() { _ = f.Close() }()
		data, err := io.ReadAll(io.LimitReader(f, maxGitConfig+1))
		if err != nil {
			return &checkError{"cannot be read", err}
		}
		if len(data) > maxGitConfig {
			return &checkError{fmt.Sprintf("is too large for a git config (over %d bytes)", maxGitConfig), nil}
		}
		names, err := gitConfigNames(data)
		if err != nil {
			return &checkError{"is a config git cannot parse", err}
		}
		for _, name := range names {
			if lower := strings.ToLower(name); strings.HasPrefix(lower, "include.") || strings.HasPrefix(lower, "includeif.") {
				return &checkError{"includes another file (" + name + "), which git would read as config", nil}
			}
		}
	}
	return nil
}

// hostRoot is the directory that stands for / (the test root, when set).
func (c checker) hostRoot() string {
	if c.root == "" {
		return "/"
	}
	return c.root
}
