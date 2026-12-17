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
// Any error (a missing component, a permission error, a symlink loop, an
// unreadable ACL) means untrusted: the check fails closed.
//
// Scripts reach the check through `lens internal check-trusted`, so there is
// one implementation and no dependence on getfacl.
package trust

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

func (c checker) check(path string) error {
	fail := func(component, reason string, err error) error {
		return &UntrustedError{Path: path, Component: component, Reason: reason, Err: err}
	}
	if !filepath.IsAbs(path) {
		return fail(path, "is not an absolute path", nil)
	}
	if err := c.verify("/", true); err != nil {
		return fail("/", err.reason, err.err)
	}
	// resolved holds the components verified so far, below /: real
	// directories only, so ".." can pop one without asking the filesystem.
	var resolved []string
	pending := splitPath(path)
	links := 0
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			if len(resolved) > 0 {
				resolved = resolved[:len(resolved)-1]
			}
			continue
		}
		component := "/" + strings.Join(append(append([]string(nil), resolved...), name), "/")
		fi, err := os.Lstat(c.host(component))
		if err != nil {
			return fail(component, "cannot be checked", err)
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return fail(component, "has no ownership information", nil)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			// The link's own mode bits mean nothing; only its owner can
			// change it (its parent is already verified closed).
			if st.Uid != c.rootUID {
				return fail(component, fmt.Sprintf("is a symlink owned by uid %d, not root", st.Uid), nil)
			}
			if links++; links > maxLinks {
				return fail(component, "resolves through too many symlinks", syscall.ELOOP)
			}
			target, err := os.Readlink(c.host(component))
			if err != nil {
				return fail(component, "cannot be read", err)
			}
			if filepath.IsAbs(target) {
				resolved = nil
			}
			pending = append(splitPath(target), pending...)
			continue
		}
		// A trailing slash leaves "" pending, so a regular file there is
		// not the last component and fails as "not a directory".
		last := len(pending) == 0
		if verr := c.verifyStat(component, fi, st, last); verr != nil {
			return fail(component, verr.reason, verr.err)
		}
		resolved = append(resolved, name)
	}
	return nil
}

// checkError is one component's failure, before it is attached to the path.
type checkError struct {
	reason string
	err    error
}

// verify checks a directory component by path (used for / itself).
func (c checker) verify(component string, last bool) *checkError {
	fi, err := os.Lstat(c.host(component))
	if err != nil {
		return &checkError{"cannot be checked", err}
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return &checkError{"has no ownership information", nil}
	}
	return c.verifyStat(component, fi, st, last)
}

// verifyStat applies the T rules to one resolved, non-symlink component. A
// component with more names after it must be a directory; the last one may
// also be a regular file.
func (c checker) verifyStat(component string, fi fs.FileInfo, st *syscall.Stat_t, last bool) *checkError {
	switch {
	case fi.IsDir():
	case fi.Mode().IsRegular() && last:
	case fi.Mode().IsRegular():
		return &checkError{"is not a directory", syscall.ENOTDIR}
	default:
		return &checkError{fmt.Sprintf("is not a directory or regular file (%v)", fi.Mode().Type()), nil}
	}
	if st.Uid != c.rootUID {
		return &checkError{fmt.Sprintf("is owned by uid %d, not root", st.Uid), nil}
	}
	if perm := fi.Mode().Perm(); perm&0o022 != 0 {
		return &checkError{fmt.Sprintf("is writable by its group or others (mode %04o)", perm), nil}
	}
	host := c.host(component)
	var sfs syscall.Statfs_t
	if err := syscall.Statfs(host, &sfs); err != nil {
		return &checkError{"cannot be checked", err}
	}
	if uint32(sfs.Type) == fuseSuperMagic { //nolint:gosec // f_type is a 32-bit magic number
		return &checkError{"is on a FUSE filesystem, whose owners its daemon makes up", nil}
	}
	for _, attr := range aclAttrs {
		has, err := hasXattr(host, attr)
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
	_, err := syscall.Getxattr(path, attr, nil)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, syscall.ENODATA), errors.Is(err, syscall.EOPNOTSUPP), errors.Is(err, syscall.ENOTSUP):
		return false, nil
	default:
		return false, err
	}
}

// host maps a resolved absolute path onto the filesystem (under the test
// root, when one is set).
func (c checker) host(p string) string {
	if c.root == "" {
		return p
	}
	return filepath.Join(c.root, p)
}

func splitPath(p string) []string { return strings.Split(p, "/") }
