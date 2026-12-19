// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package submit

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/ElcanoTek/lens/internal/trust"
)

// The opener is the half of `lens submit` that reads the operator's files on
// the new layout (F-127 redesign, R11). It runs as the caller (the operator
// who ran `sudo lens submit`, or root in a root shell), with the caller's
// groups, so it can only ever read what the caller could read. It also walks
// each path from / and refuses one another account could have changed under
// it: root's submit must never be the way the service account (or anyone
// else) gets the caller to stream a file the caller did not name.
//
// Every directory on the way must be
//   - owned by root or the caller, with no ACL, and
//   - not writable by others; group write only through the caller's own
//     user-private group with no other members (Fedora's umask 0002);
//   - or sticky (/tmp), in which case the next entry must be the caller's.
//
// A symlink is followed when root owns it in a root directory, or the caller
// owns it in a directory accepted as the caller's; its target is walked by
// the same rules. The file itself must be a regular file with one link,
// owned by the caller. FUSE and procfs are refused before any owner is
// trusted (a FUSE daemon reports whatever owner it likes), and so is any
// path that resolves into the service's own directories (S).

// maxSymlinks bounds the links one walk follows, as the kernel's MAXSYMLINKS.
const maxSymlinks = 40

// opener holds the walk's rules and its test hooks.
type opener struct {
	caller uint32
	// privateGID is the caller's user-private group (-1 when it has none
	// that qualifies): group write through it is the caller's alone.
	privateGID int64
	// service lists the service's directories (S); a path resolving into
	// one is refused.
	service []string
	// fsCheck and acl stand in for trust.UntrustedFilesystem and
	// trust.HasACL in tests.
	fsCheck func(fd int) (string, error)
	acl     func(fd int) (bool, error)
}

// walkDir is one verified directory on the walk.
type walkDir struct {
	fd   int
	name string
	uid  uint32
	// sticky is set when the directory was accepted only because it is
	// sticky: others can write it, so the next entry must be the caller's.
	sticky bool
}

// OpenError is a path the opener refuses.
type OpenError struct {
	Path, Component, Reason string
}

func (e *OpenError) Error() string {
	return fmt.Sprintf("refusing %s: %s %s", e.Path, e.Component, e.Reason)
}

// open walks path and returns it opened read-only.
func (o opener) open(path string) (*os.File, error) {
	refuse := func(component, reason string) (*os.File, error) {
		return nil, &OpenError{Path: path, Component: component, Reason: reason}
	}
	if !filepath.IsAbs(path) {
		return refuse(path, "is not an absolute path")
	}
	rootFD, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(rootFD, &st); err != nil {
		_ = unix.Close(rootFD)
		return nil, err
	}
	stack := []walkDir{{fd: rootFD, name: "", uid: st.Uid}}
	defer func() {
		for _, d := range stack {
			_ = unix.Close(d.fd)
		}
	}()
	if reason := o.checkDir(rootFD, &st); reason != "" {
		return refuse("/", reason)
	}
	pathOf := func(name string) string {
		var parts []string
		for _, d := range stack[1:] {
			parts = append(parts, d.name)
		}
		return "/" + strings.Join(append(parts, name), "/")
	}

	rest := strings.Split(path, "/")
	links := 0
	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			if len(stack) > 1 {
				_ = unix.Close(stack[len(stack)-1].fd)
				stack = stack[:len(stack)-1]
			}
			continue
		}
		last := !hasMore(rest)
		parent := stack[len(stack)-1]
		component := pathOf(name)
		fd, err := unix.Openat(parent.fd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return refuse(component, "cannot be opened: "+err.Error())
		}
		if err := unix.Fstat(fd, &st); err != nil {
			_ = unix.Close(fd)
			return refuse(component, "cannot be checked: "+err.Error())
		}
		if reason := o.checkFS(fd); reason != "" {
			_ = unix.Close(fd)
			return refuse(component, reason)
		}
		if parent.sticky && st.Uid != o.caller {
			_ = unix.Close(fd)
			return refuse(component, fmt.Sprintf("is owned by uid %d in a directory others can write (sticky), not by you", st.Uid))
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFLNK:
			target, reason := o.readLink(fd, &st, parent)
			_ = unix.Close(fd)
			if reason != "" {
				return refuse(component, reason)
			}
			if links++; links > maxSymlinks {
				return refuse(component, "has too many levels of symbolic links")
			}
			if strings.HasPrefix(target, "/") {
				for len(stack) > 1 {
					_ = unix.Close(stack[len(stack)-1].fd)
					stack = stack[:len(stack)-1]
				}
			}
			rest = append(strings.Split(target, "/"), rest...)
		case unix.S_IFDIR:
			if reason := o.checkDir(fd, &st); reason != "" {
				_ = unix.Close(fd)
				return refuse(component, reason)
			}
			if last {
				_ = unix.Close(fd)
				return refuse(component, "is a directory, not a file")
			}
			stack = append(stack, walkDir{fd: fd, name: name, uid: st.Uid, sticky: o.othersCanWrite(&st)})
		case unix.S_IFREG:
			_ = unix.Close(fd)
			if !last {
				return refuse(component, "is not a directory")
			}
			if reason := o.inService(component); reason != "" {
				return refuse(component, reason)
			}
			return o.openLeaf(parent.fd, name, component, path)
		default:
			_ = unix.Close(fd)
			return refuse(component, fmt.Sprintf("is not a regular file or directory (type %#o)", st.Mode&unix.S_IFMT))
		}
	}
	return refuse(path, "names no file")
}

func hasMore(rest []string) bool {
	for _, n := range rest {
		if n != "" && n != "." {
			return true
		}
	}
	return false
}

// openLeaf opens the file read-only, without following a link in its place
// and without blocking on a FIFO, and checks the file it got: a regular file
// with one link, owned by the caller, that nobody else can write (no write
// bit for others, a group write bit only for the caller's private group, no
// ACL), on a filesystem whose owners mean something. Otherwise the service
// could change the file while root streams it as the caller's submission.
func (o opener) openLeaf(dirFD int, name, component, path string) (*os.File, error) {
	refuse := func(reason string) (*os.File, error) {
		return nil, &OpenError{Path: path, Component: component, Reason: reason}
	}
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return refuse("cannot be opened: " + err.Error())
	}
	f := os.NewFile(uintptr(fd), path)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = f.Close()
		return refuse("cannot be checked: " + err.Error())
	}
	reason := o.checkFS(fd)
	switch {
	case reason != "":
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		reason = "is not a regular file"
	case st.Nlink != 1:
		reason = fmt.Sprintf("has %d hard links; copy it to a fresh file first", st.Nlink)
	case st.Uid != o.caller:
		reason = fmt.Sprintf("is owned by uid %d, not by you (uid %d); copy it to a file of your own first", st.Uid, o.caller)
	case o.othersCanWrite(&st):
		reason = fmt.Sprintf("is a file others can write (mode %04o); copy it to a file only you can write first", st.Mode&0o7777)
	}
	if reason == "" {
		switch has, err := o.hasACL(fd); {
		case err != nil:
			reason = "has an ACL that cannot be read: " + err.Error()
		case has:
			reason = "has an ACL; copy it to a fresh file first"
		}
	}
	if reason != "" {
		_ = f.Close()
		return refuse(reason)
	}
	// Back to blocking reads: it is a regular file.
	if err := unix.SetNonblock(fd, false); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// readLink returns the target of the symlink fd refers to when the walk may
// follow it: root's in a root directory, or the caller's in a directory
// accepted as the caller's (a sticky one included: then only the caller can
// replace it).
func (o opener) readLink(fd int, st *unix.Stat_t, parent walkDir) (string, string) {
	rootsInRoots := st.Uid == 0 && parent.uid == 0
	callers := st.Uid == o.caller && (parent.uid == o.caller || parent.sticky)
	if !rootsInRoots && !callers {
		return "", fmt.Sprintf("is a symlink owned by uid %d in a directory owned by uid %d; only root's links in root's directories and your own in yours are followed", st.Uid, parent.uid)
	}
	buf := make([]byte, unix.PathMax)
	n, err := unix.Readlinkat(fd, "", buf)
	if err != nil {
		return "", "cannot be read: " + err.Error()
	}
	if n >= len(buf) {
		return "", "has a target that is too long"
	}
	return string(buf[:n]), ""
}

// checkDir applies the directory rules; "" means accepted.
func (o opener) checkDir(fd int, st *unix.Stat_t) string {
	if reason := o.checkFS(fd); reason != "" {
		return reason
	}
	if st.Uid != 0 && st.Uid != o.caller {
		return fmt.Sprintf("is a directory owned by uid %d, not by root or you", st.Uid)
	}
	has, err := o.hasACL(fd)
	if err != nil {
		return "has an ACL that cannot be read: " + err.Error()
	}
	if has {
		return "has an ACL"
	}
	if o.othersCanWrite(st) && st.Mode&unix.S_ISVTX == 0 {
		return fmt.Sprintf("is a directory others can write (mode %04o)", st.Mode&0o7777)
	}
	return ""
}

// othersCanWrite reports whether anyone but the owner (and the caller's
// private group) can write the directory or file.
func (o opener) othersCanWrite(st *unix.Stat_t) bool {
	if st.Mode&0o002 != 0 {
		return true
	}
	return st.Mode&0o020 != 0 && int64(st.Gid) != o.privateGID
}

func (o opener) checkFS(fd int) string {
	check := trust.UntrustedFilesystem
	if o.fsCheck != nil {
		check = o.fsCheck
	}
	reason, err := check(fd)
	if err != nil {
		return "cannot be checked: " + err.Error()
	}
	return reason
}

func (o opener) hasACL(fd int) (bool, error) {
	if o.acl != nil {
		return o.acl(fd)
	}
	return trust.HasACL(fd)
}

// inService refuses a resolved path inside the service's directories.
func (o opener) inService(resolved string) string {
	for _, dir := range o.service {
		if resolved == dir || strings.HasPrefix(resolved, dir+"/") {
			return "is inside " + dir + ", which the service account controls; copy it out first"
		}
	}
	return ""
}

// serviceDirs are the service's directories (S) for the Lens home app. The
// walk reports the path it resolved, so each is listed both as spelled and
// through its parent's resolved path: a home reached through a symlink root
// owns (/opt/lens to /srv/lens), or /var/lib on other storage, puts S at the
// resolved spelling too.
func serviceDirs(app string) []string {
	names := []string{"managed-files", "data", ".local", ".config", ".cache"}
	var out []string
	add := func(parent string, names ...string) {
		parents := []string{parent}
		if resolved, err := filepath.EvalSymlinks(parent); err == nil && resolved != parent {
			parents = append(parents, resolved)
		}
		for _, p := range parents {
			for _, name := range names {
				out = append(out, filepath.Join(p, name))
			}
		}
	}
	add("/var/lib", "lens")
	add(app, names...)
	return out
}

// privateGroup returns uid's user-private group: its primary group, when that
// group is named after the user, lists no other member, and is no other
// account's primary group. Otherwise -1. passwd and group are the contents of
// /etc/passwd and /etc/group.
func privateGroup(uid uint32, passwd, group string) int64 {
	var name string
	gid := int64(-1)
	others := map[int64]bool{}
	for _, line := range lines(passwd) {
		f := strings.Split(line, ":")
		if len(f) < 4 {
			continue
		}
		u, err1 := strconv.ParseUint(f[2], 10, 32)
		g, err2 := strconv.ParseInt(f[3], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		if uint32(u) == uid && name == "" {
			name, gid = f[0], g
		} else {
			others[g] = true
		}
	}
	if gid < 0 || others[gid] {
		return -1
	}
	for _, line := range lines(group) {
		f := strings.Split(line, ":")
		if len(f) < 4 {
			continue
		}
		g, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil || g != gid {
			continue
		}
		if f[0] != name {
			return -1
		}
		for _, m := range strings.Split(f[3], ",") {
			if m != "" && m != name {
				return -1
			}
		}
		return gid
	}
	return -1
}

func lines(s string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

// newOpener builds the opener for the running caller.
func newOpener(app string) opener {
	uid := uint32(os.Geteuid()) //nolint:gosec // a uid
	passwd, err1 := os.ReadFile("/etc/passwd")
	group, err2 := os.ReadFile("/etc/group")
	priv := int64(-1)
	if errors.Join(err1, err2) == nil {
		priv = privateGroup(uid, string(passwd), string(group))
	}
	return opener{caller: uid, privateGID: priv, service: serviceDirs(app)}
}
