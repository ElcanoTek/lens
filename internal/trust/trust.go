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
// owner its daemon likes, so it is never trusted. A symlink component is
// followed only when root owns it, and its target is checked the same way.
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
// Scripts reach the check through `lens internal check-trusted`, so there is
// one implementation and no dependence on getfacl.
package trust

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// fuseSuperMagic is FUSE_SUPER_MAGIC (linux/magic.h), the f_type statfs
// reports for fuse and fuseblk mounts.
const fuseSuperMagic = 0x65735546

// maxLinks bounds symlink resolution, as the kernel's MAXSYMLINKS does.
const maxLinks = 40

// aclAttrs are the extended attributes that carry an ACL. A POSIX access ACL
// can grant a user or group write that the mode bits do not show; a default
// ACL on a directory hands it to every entry created there. An NFSv4 ACL is
// treated the same way. Any of them, whatever it says, makes a path untrusted.
var aclAttrs = []string{"system.posix_acl_access", "system.posix_acl_default", "system.nfs4_acl"}

// checker is the check with its test hook: root is a directory that stands
// in for / (empty in production), and rootUID the uid that counts as root
// (0 in production). Tests build a tree under t.TempDir() owned by the test
// user and point the check at it.
type checker struct {
	root    string
	rootUID uint32
}

// Check returns nil when path is root-trusted, and otherwise an error that
// names the first component that is not, and why. path must be absolute.
func Check(path string) error { return checker{}.check(path) }

// CheckTree returns nil when path is root-trusted (Check) and so is
// everything below it: every entry is root's, nothing but a symlink is
// writable by group or others, nothing carries an ACL or is a device, FIFO
// or socket, no directory is on FUSE, and nothing under a .git directory is
// a symlink. Symlinks in the tree are not followed. Root runs git, scripts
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

func (s *dirStack) path(name string) string {
	return "/" + strings.Join(append(append([]string(nil), s.names[1:]...), name), "/")
}

// resolve walks path from / and verifies every component, returning a
// descriptor (O_PATH) for the final one, which the caller closes, and its
// path as resolved.
func (c checker) resolve(path string) (int, string, error) {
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
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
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
	fd, _, err := c.resolve(path)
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

// verifyOwnerModeFSACL checks owner, mode, filesystem and ACL of fd.
func (c checker) verifyOwnerModeFSACL(fd int, st *unix.Stat_t) *checkError {
	if st.Uid != c.rootUID {
		return &checkError{fmt.Sprintf("is owned by uid %d, not root", st.Uid), nil}
	}
	if perm := st.Mode & 0o7777; perm&0o022 != 0 {
		return &checkError{fmt.Sprintf("is writable by its group or others (mode %04o)", perm), nil}
	}
	var sfs unix.Statfs_t
	if err := unix.Fstatfs(fd, &sfs); err != nil {
		return &checkError{"cannot be checked", err}
	}
	if uint32(sfs.Type) == fuseSuperMagic { //nolint:gosec // f_type is a 32-bit magic number
		return &checkError{"is on a FUSE filesystem, whose owners its daemon makes up", nil}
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
	fd, resolved, err := c.resolve(path)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return &UntrustedError{Path: path, Component: resolved, Reason: "cannot be checked", Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil // a trusted regular file has nothing below it
	}
	return c.walk(path, fd, resolved, filepath.Base(resolved) == ".git")
}

// walk checks every entry below the verified directory dirFD (an O_PATH
// descriptor for dir). inGit is set below a .git directory.
func (c checker) walk(path string, dirFD int, dir string, inGit bool) error {
	fail := func(component, reason string, err error) error {
		return &UntrustedError{Path: path, Component: component, Reason: reason, Err: err}
	}
	// O_PATH cannot list a directory; reopen the same inode for reading.
	listFD, err := unix.Openat(dirFD, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fail(dir, "cannot be listed", err)
	}
	list := os.NewFile(uintptr(listFD), dir)
	names, err := list.Readdirnames(-1)
	_ = list.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return fail(dir, "cannot be listed", err)
	}
	for _, name := range names {
		entry := strings.TrimSuffix(dir, "/") + "/" + name
		fd, err := unix.Openat(dirFD, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fail(entry, "cannot be checked", err)
		}
		werr := c.walkEntry(path, fd, entry, name, inGit)
		_ = unix.Close(fd)
		if werr != nil {
			return werr
		}
	}
	return nil
}

func (c checker) walkEntry(path string, fd int, entry, name string, inGit bool) error {
	fail := func(reason string, err error) error {
		return &UntrustedError{Path: path, Component: entry, Reason: reason, Err: err}
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fail("cannot be checked", err)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		if inGit {
			return fail("is a symlink inside .git", nil)
		}
		if st.Uid != c.rootUID {
			return fail(fmt.Sprintf("is a symlink owned by uid %d, not root", st.Uid), nil)
		}
		return nil
	case unix.S_IFREG:
		if cerr := c.verifyOwnerModeFSACL(fd, &st); cerr != nil {
			return fail(cerr.reason, cerr.err)
		}
		return nil
	case unix.S_IFDIR:
		if cerr := c.verifyOwnerModeFSACL(fd, &st); cerr != nil {
			return fail(cerr.reason, cerr.err)
		}
		return c.walk(path, fd, entry, inGit || name == ".git")
	default:
		return fail(fmt.Sprintf("is not a directory, regular file or symlink (type %#o)", st.Mode&unix.S_IFMT), nil)
	}
}

// hostRoot is the directory that stands for / (the test root, when set).
func (c checker) hostRoot() string {
	if c.root == "" {
		return "/"
	}
	return c.root
}
