// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Mount is one line of /proc/self/mountinfo, as much of it as migrate needs.
type Mount struct {
	Point  string
	FSType string
	// UserID is the user_id= a FUSE mount carries in its super options
	// (who mounted it); -1 when there is none.
	UserID int64
}

// fuse reports whether m is a FUSE filesystem (fuse, fuse.<name>, fuseblk).
func (m Mount) fuse() bool {
	return m.FSType == "fuse" || m.FSType == "fuseblk" || strings.HasPrefix(m.FSType, "fuse.")
}

// parseMountinfo reads /proc/self/mountinfo's lines: field 5 is the mount
// point (octal-escaped), and after the " - " separator come the type, the
// source (possibly empty) and the super options.
func parseMountinfo(data []byte) ([]Mount, error) {
	var out []Mount
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		pre, post, ok := strings.Cut(line, " - ")
		if !ok {
			return nil, fmt.Errorf("mountinfo line without a separator: %q", line)
		}
		// Single spaces separate the fields, and only space, tab, newline
		// and backslash are escaped: strings.Fields would also split on a
		// carriage return (or any other space) inside a mount point and
		// collapse an empty source field.
		f := strings.Split(pre, " ")
		g := strings.Split(post, " ")
		if len(f) < 5 || len(g) < 1 {
			return nil, fmt.Errorf("short mountinfo line: %q", line)
		}
		m := Mount{Point: unescapeMount(f[4]), FSType: g[0], UserID: -1}
		if len(g) >= 3 {
			for _, opt := range strings.Split(g[2], ",") {
				if v, found := strings.CutPrefix(opt, "user_id="); found {
					if id, err := strconv.ParseInt(v, 10, 64); err == nil {
						m.UserID = id
					}
				}
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// unescapeMount undoes mountinfo's \ooo escapes (space, tab, newline,
// backslash).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// atOrBelow reports whether path is dir or below it.
func atOrBelow(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+"/")
}

// depth is the number of components in an absolute path.
func depth(p string) int {
	if p == "/" {
		return 0
	}
	return strings.Count(p, "/")
}

// serviceIDs is the service account's uid and its subordinate uid ranges:
// whose processes the stop and clear kills and whose FUSE mounts it detaches.
type serviceIDs struct {
	uid    uint32
	subuid []IDRange
}

func (s serviceIDs) owns(id uint32) bool {
	if id == s.uid {
		return true
	}
	for _, r := range s.subuid {
		if r.has(id) {
			return true
		}
	}
	return false
}

// serviceFUSE reports whether m is a FUSE mount the service (or one of its
// subordinate uids) made.
func (s serviceIDs) serviceFUSE(m Mount) bool {
	return m.fuse() && m.UserID >= 0 && m.UserID <= int64(^uint32(0)) && s.owns(uint32(m.UserID))
}

// guardedMounts is preflight's refusal: any mount at or below one of roots
// (the Lens home, its siblings named <home>.*, the old checkout, the state
// directory) other than a FUSE mount of the service's, which the stop and
// clear detaches. A real data volume there is the operator's to move first.
func guardedMounts(mounts []Mount, app, src, state string, ids serviceIDs) error {
	parent, base := filepath.Dir(app), filepath.Base(app)
	var bad []string
	for _, m := range mounts {
		p := m.Point
		hit := atOrBelow(p, app) || atOrBelow(p, src) || atOrBelow(p, state)
		if top := firstBelow(p, parent); top != "" && strings.HasPrefix(filepath.Base(top), base+".") {
			hit = true // a sibling such as <home>.rollback.X or <home>.staging.X
		}
		if hit && !ids.serviceFUSE(m) {
			bad = append(bad, fmt.Sprintf("%s (%s)", p, m.FSType))
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("these mounts are where migration moves the Lens home, the old source checkout or its state: %s; "+
			"move the data off them (or unmount them) first, nothing changed", strings.Join(bad, ", "))
	}
	return nil
}

// readThroughMounts refuses the service's FUSE mounts over what preflight
// reads as root: the home itself and its top-level names other than the
// service's carried folders (.env, .env.shared and the rest). Preflight runs
// before step 2 stops the service and detaches its mounts, so through such a
// mount the service's own daemon would answer root: hang the read, fail it,
// or serve a .env that looks root-written. A mount inside a carried folder
// (podman's storage under .local, managed-files) is not read by root and is
// detached in step 2.
func readThroughMounts(mounts []Mount, app string, ids serviceIDs) error {
	var bad []string
	for _, m := range mounts {
		if !ids.serviceFUSE(m) {
			continue
		}
		if m.Point == app || (filepath.Dir(m.Point) == app && !slices.Contains(carried, filepath.Base(m.Point))) {
			bad = append(bad, m.Point)
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("the service's FUSE mounts cover what migration reads before it stops the service (%s): "+
			"unmount them first (fusermount -u PATH, as the service account), nothing changed", strings.Join(bad, ", "))
	}
	return nil
}

// firstBelow is the component of p directly below dir (dir/<x>), or "" when
// p is not below dir.
func firstBelow(p, dir string) string {
	rest, ok := strings.CutPrefix(p, dir+"/")
	if !ok {
		return ""
	}
	first, _, _ := strings.Cut(rest, "/")
	return dir + "/" + first
}

// detachServiceFUSE detaches every FUSE mount the service or its subordinate
// uids made, anywhere (R2 exception c): with nothing of the service running,
// its mounts are dead weight that may still hide or fake the trees migration
// moves. It works top down, taking the shallowest mount first, and re-reads
// mountinfo after each, since detaching one also detaches the mounts below
// it. For each it walks only the mount's parent directories, which are on
// the host's filesystems, opening each with O_DIRECTORY|O_NOFOLLOW, and never
// opens the mount point itself, which may be dead or a file; then it detaches
// the mount point's name in its parent.
func detachServiceFUSE(read func() ([]byte, error), unmount func(dirfd int, name string) error, ids serviceIDs) (int, error) {
	n := 0
	for tries := 0; tries < 1000; tries++ {
		data, err := read()
		if err != nil {
			return n, err
		}
		mounts, err := parseMountinfo(data)
		if err != nil {
			return n, err
		}
		var next *Mount
		for i := range mounts {
			m := mounts[i]
			if !ids.serviceFUSE(m) || !filepath.IsAbs(m.Point) || m.Point == "/" {
				continue
			}
			if next == nil || depth(m.Point) < depth(next.Point) {
				next = &mounts[i]
			}
		}
		if next == nil {
			return n, nil
		}
		if err := detachAt(next.Point, unmount); err != nil {
			return n, fmt.Errorf("detaching the service's FUSE mount at %s: %w", next.Point, err)
		}
		n++
	}
	return n, errors.New("the service's FUSE mounts keep coming back")
}

// detachAt walks to point's parent from / without following a link and
// detaches point's last component there.
func detachAt(point string, unmount func(dirfd int, name string) error) error {
	clean := filepath.Clean(point)
	if clean != point || !filepath.IsAbs(point) {
		return fmt.Errorf("%q is not a clean absolute path", point)
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	parts := strings.Split(strings.TrimPrefix(filepath.Dir(point), "/"), "/")
	for _, part := range parts {
		if part == "" {
			continue
		}
		next, err := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(fd)
		if err != nil {
			return err
		}
		fd = next
	}
	defer func() { _ = unix.Close(fd) }()
	return unmount(fd, filepath.Base(point))
}
