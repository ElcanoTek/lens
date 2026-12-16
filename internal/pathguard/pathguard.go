// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package pathguard is how root looks at a path another account may control:
// it opens files without following a link in their place, and it walks a
// path one name at a time to find a step another account could change.
//
// Root runs the operator commands, update's migration and doctor, while the
// service account owns directories they read or write (managed-files,
// /var/lib/lens, and all of /opt/lens on a box not yet updated). In such a
// directory any name can become a link the service planted, and Linux's
// fs.protected_symlinks does not stop root following it unless the
// directory is sticky.
package pathguard

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Info is what the walk needs to know about one step.
type Info struct {
	Mode fs.FileMode
	UID  int
	GID  int
}

// Lstat describes path without following a final link.
func Lstat(path string) (Info, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return Info{}, err
	}
	return infoOf(fi), nil
}

func infoOf(fi os.FileInfo) Info {
	out := Info{Mode: fi.Mode(), UID: -1, GID: -1}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		out.UID, out.GID = int(st.Uid), int(st.Gid)
	}
	return out
}

// Other describes the account root must not let change a path: Owns says
// whether it owns an entry, CanWrite whether it could add, rename or replace
// names in a directory (owning it included).
type Other struct {
	Owns     func(Info) bool
	CanWrite func(Info) bool
}

// AnyoneElse is every account but the effective user and root: it owns what
// they do not, and can write any directory with group or world write.
func AnyoneElse() Other {
	me := os.Geteuid()
	owns := func(fi Info) bool { return fi.UID != me && fi.UID != 0 }
	return Other{
		Owns:     owns,
		CanWrite: func(fi Info) bool { return owns(fi) || fi.Mode.Perm()&0o022 != 0 },
	}
}

// maxLinkHops is the kernel's limit on links followed in one lookup.
const maxLinkHops = 40

// Resolve follows path one name at a time from /, the way the kernel will
// when root later opens it, and returns the real path it names. found is the
// first step other could change: a directory on the way it could write (a
// sticky one, such as /tmp, only when it owns it), or a name it owns in a
// sticky directory (the owner of an entry there may remove it, so a link it
// owns there is a link it can repoint). Every link on the way is checked
// this way, and so is every directory its target passes. The last name of
// path is checked as an entry, not as a directory: callers check what it is.
func Resolve(path string, other Other) (resolved, found string, err error) {
	// Not filepath.Abs: it cleans "link/.." away on paper, while the kernel
	// resolves the link first and then takes its target's parent.
	abs := path
	if !filepath.IsAbs(abs) {
		wd, err := os.Getwd()
		if err != nil {
			return "", "", err
		}
		abs = wd + "/" + abs
	}
	rest := strings.Split(strings.TrimPrefix(abs, "/"), "/")
	cur, hops := "/", 0
	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		parent, err := Lstat(cur)
		if err != nil {
			return "", "", err
		}
		sticky := parent.Mode&fs.ModeSticky != 0
		if other.Owns(parent) || (!sticky && other.CanWrite(parent)) {
			return "", cur, nil
		}
		next := filepath.Join(cur, name)
		fi, err := Lstat(next)
		if err != nil {
			return "", "", err
		}
		if sticky && other.Owns(fi) {
			return "", next, nil
		}
		if fi.Mode&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		if hops++; hops > maxLinkHops {
			return "", "", fmt.Errorf("%s: too many levels of symbolic links", abs)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", "", err
		}
		if filepath.IsAbs(target) {
			cur = "/"
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	return cur, "", nil
}

// OthersCanReplace returns the first step of dir, or dir itself, that
// another account (AnyoneElse) could change, or "". Root writes a file in
// dir and renames it into place, so nobody else may be able to swap the file
// or dir under it.
func OthersCanReplace(dir string) (string, error) {
	other := AnyoneElse()
	resolved, found, err := Resolve(dir, other)
	if err != nil || found != "" {
		return found, err
	}
	fi, err := Lstat(resolved)
	if err != nil {
		return "", err
	}
	if !fi.Mode.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	if other.CanWrite(fi) {
		return resolved, nil
	}
	return "", nil
}

// ErrLink is returned (wrapped) by OpenRegular for a link in path's place.
var ErrLink = errors.New("it is a symlink")

// OpenRegular opens path read-only without following a link in its place
// (O_NONBLOCK keeps a FIFO there from hanging the open) and only when it is
// a regular file.
func OpenRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // opened without following links
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("refusing %s: %w; replace it with the real file", path, ErrLink)
	}
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("refusing %s: not a regular file", path)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// ReadRegular reads the file OpenRegular opens, refusing one over limit
// bytes.
func ReadRegular(path string, limit int64) ([]byte, error) {
	f, err := OpenRegular(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(raw)) > limit {
		err = fmt.Errorf("refusing %s: larger than %d bytes", path, limit)
	}
	return raw, err
}
