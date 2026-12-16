// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package doctor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
// change in the tree at dir, or in a directory above it (where it could swap
// dir itself), or "" when there is none. Root runs code from such a tree
// (`lens update` runs its scripts, doctor runs git in it), so a file the
// service could write there is a file it could make root execute. Inside the
// tree links are not followed: a link's owner is checked, never its target.
// When dir itself is reached through links, the directories above both the
// name and the real directory are checked, and the real one is walked.
func ServiceWritablePath(dir string, acct Account) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	for _, start := range []string{abs, resolved} {
		for p := filepath.Dir(start); ; p = filepath.Dir(p) {
			fi, err := lstatFile(p)
			if err != nil {
				return "", err
			}
			// A sticky directory (/tmp) lets acct add names but never rename
			// or replace one it does not own, so only its owner matters here.
			if fi.UID == acct.UID || (fi.Mode&fs.ModeSticky == 0 && ServiceCanWrite(fi, acct)) {
				return p, nil
			}
			if p == filepath.Dir(p) {
				break
			}
		}
	}
	found := ""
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
// configured location such as /opt/lens) or something acct could change.
// "" means they are safe to run, and so does a missing service account.
func untrustedForRoot(acct *Account, paths ...string) string {
	if acct == nil {
		return ""
	}
	for i, p := range paths {
		fi, err := lstatFile(p)
		if i == 0 && err == nil && fi.Mode&fs.ModeSymlink != 0 {
			fi, err = statFile(p)
		}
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
