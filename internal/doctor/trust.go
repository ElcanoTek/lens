// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package doctor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ServiceCanWrite reports whether acct could change the entry fi describes:
// it owns it, or (for anything but a symlink, whose mode means nothing) the
// entry is world-writable or group-writable by one of acct's groups.
func ServiceCanWrite(fi FileInfo, acct Account) bool {
	if fi.UID == acct.UID {
		return true
	}
	if fi.Mode&fs.ModeSymlink != 0 {
		return false
	}
	perm := fi.Mode.Perm()
	return perm&0o002 != 0 || (perm&0o020 != 0 && (fi.GID == acct.GID || containsInt(acct.Groups, fi.GID)))
}

// ServiceWritablePath returns the first path the service account acct could
// change in the tree at dir, or on the way to it (a directory it could swap
// dir or one of its parents in, or a link it could repoint), or "" when there
// is none. Root runs code from such a tree (`lens update` runs its scripts,
// doctor runs git in it), so a file the service could write there is a file
// it could make root execute. Inside the tree links are not followed: a
// link's owner is checked, never its target.
func ServiceWritablePath(dir string, acct Account) (string, error) {
	resolved, found, err := serviceReplaceablePath(dir, acct)
	if err != nil || found != "" {
		return found, err
	}
	err = filepath.WalkDir(resolved, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := lstatFile(path)
		if err != nil {
			return err
		}
		if ServiceCanWrite(fi, acct) {
			found = path
			return fs.SkipAll
		}
		return nil
	})
	return found, err
}

// maxLinkHops is the kernel's limit on links followed in one lookup.
const maxLinkHops = 40

// serviceReplaceablePath resolves path one name at a time, from /, the way
// the kernel will when root later opens it, and returns the real directory
// it names. found is the first step acct could change: a directory on the
// way that it could add, rename or replace names in, or a name it owns in a
// sticky directory (/tmp lets the owner of an entry remove it, so a link
// acct owns there is a link it can repoint). Every link on the way is
// checked this way too, and so is every directory its target passes.
func serviceReplaceablePath(path string, acct Account) (resolved, found string, err error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", "", err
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
		parent, err := lstatFile(cur)
		if err != nil {
			return "", "", err
		}
		next := filepath.Join(cur, name)
		if parent.UID == acct.UID || (parent.Mode&fs.ModeSticky == 0 && ServiceCanWrite(parent, acct)) {
			return "", cur, nil
		}
		fi, err := lstatFile(next)
		if err != nil {
			return "", "", err
		}
		if parent.Mode&fs.ModeSticky != 0 && fi.UID == acct.UID {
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

// lstatFile is statFile without following a final symlink.
func lstatFile(path string) (FileInfo, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return FileInfo{}, err
	}
	return fileInfo(fi), nil
}

func fileInfo(fi os.FileInfo) FileInfo {
	out := FileInfo{Mode: fi.Mode(), IsDir: fi.IsDir(), UID: -1, GID: -1}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		out.UID, out.GID = int(st.Uid), int(st.Gid)
	}
	return out
}

// untrustedForRoot explains why root must not run code from the given
// paths: one of them is a symlink (paths[1:] only; the first may be a
// configured location such as /opt/lens, reached through links acct cannot
// repoint) or something acct could change. "" means they are safe to run,
// and so does a missing service account.
func untrustedForRoot(acct *Account, paths ...string) string {
	if acct == nil {
		return ""
	}
	for i, p := range paths {
		name := p
		if i == 0 {
			resolved, found, err := serviceReplaceablePath(p, *acct)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return ""
			case err != nil:
				return fmt.Sprintf("cannot check %s: %v", p, err)
			case found != "":
				return "the service account can write " + found
			}
			name = resolved
		}
		fi, err := lstatFile(name)
		if errors.Is(err, fs.ErrNotExist) {
			return ""
		}
		if err != nil {
			return fmt.Sprintf("cannot check %s: %v", p, err)
		}
		if fi.Mode&fs.ModeSymlink != 0 {
			return p + " is a symlink"
		}
		if ServiceCanWrite(fi, *acct) {
			return "the service account can write " + p
		}
	}
	return ""
}
