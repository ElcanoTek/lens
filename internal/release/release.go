// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package release seals and verifies the immutable release folders of the
// new layout (F-127 redesign, R4): /opt/lens/releases/<id>/, each holding
// bin/lens, scripts/, deploy/ and a MANIFEST.
//
// A release is assembled by root in a fresh root-only folder
// (releases/.incoming-XXXXXX) from a cosign-verified binary and the deploy
// files it carries. Seal then:
//   - refuses anything but directories and regular files (a symlink, a FIFO,
//     a device), a regular file with more than one link, a setuid or setgid
//     file, a name with a control character, and a release that does not say
//     it is layout 2 (deploy/layout holding "2");
//   - sets every directory to 0755 and every file to 0755 when it had any
//     execute bit and 0644 otherwise;
//   - writes MANIFEST last: one "<sha256> <mode> <path>" line per regular
//     file (mode as four octal digits), sorted by path.
//
// The caller renames the sealed folder to releases/<id>. Nothing ever writes
// into an existing release: one that is to be reused must pass Verify, which
// checks that the whole tree is root-trusted (trust.CheckTree), that its
// modes are the ones Seal sets, and that its files are exactly MANIFEST's,
// byte for byte. Anything else is retired, not repaired.
package release

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/ElcanoTek/lens/internal/trust"
)

// ManifestName is the file Seal writes last at the top of a release.
const ManifestName = "MANIFEST"

// LayoutFile names the release's layout marker, relative to its top.
const LayoutFile = "deploy/layout"

// Layout is the layout this code installs; a release must say it is this
// layout to be staged, reused, rolled back to or installed.
const Layout = "2"

// maxManifest caps the MANIFEST Verify reads.
const maxManifest = 4 << 20

// Tree is the seal and verify logic with its one test hook.
type Tree struct {
	// CheckTree is the root-trusted tree check; nil means trust.CheckTree.
	CheckTree func(string) error
}

// idPattern is the release ids the scripts make (lens_l2_valid_id): a tag,
// or src-<sha12>-<UTC time> for one built on the box before Lens was binary-only. Always one plain path
// component.
var idPattern = regexp.MustCompile(`^(v[0-9]{4}\.[0-9]{2}\.[0-9]{2}\.[1-9][0-9]*|src-[0-9a-f]{12}-[0-9]{8}T[0-9]{6}Z)$`)

// ValidID reports whether id names a release folder (releases/<id>).
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Seal seals the release folder dir (see the package comment).
func Seal(dir string) error { return Tree{}.Seal(dir) }

// Verify checks a sealed release folder (see the package comment).
func Verify(dir string) error { return Tree{}.Verify(dir) }

// entry is one object below a release's top.
type entry struct {
	rel  string
	mode fs.FileMode
}

// scan lists everything below dir, refusing what no release may hold.
func scan(dir string) ([]entry, error) {
	var st syscall.Stat_t
	if err := syscall.Lstat(dir, &st); err != nil {
		return nil, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	var out []entry
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if hasControl(rel) {
			return fmt.Errorf("%q has a control character in its name", rel)
		}
		var st syscall.Stat_t
		if err := syscall.Lstat(path, &st); err != nil {
			return err
		}
		mode := fs.FileMode(st.Mode & 0o7777)
		switch st.Mode & syscall.S_IFMT {
		case syscall.S_IFDIR:
			out = append(out, entry{rel: rel, mode: mode | fs.ModeDir})
		case syscall.S_IFREG:
			if st.Mode&(syscall.S_ISUID|syscall.S_ISGID) != 0 {
				return fmt.Errorf("%s is a setuid or setgid file", rel)
			}
			if st.Nlink != 1 {
				return fmt.Errorf("%s has %d links", rel, st.Nlink)
			}
			out = append(out, entry{rel: rel, mode: mode})
		case syscall.S_IFLNK:
			return fmt.Errorf("%s is a symlink", rel)
		default:
			return fmt.Errorf("%s is not a directory or a regular file", rel)
		}
		return nil
	})
	return out, err
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return true
		}
	}
	return false
}

// sealedMode is the mode Seal gives an entry.
func sealedMode(e entry) fs.FileMode {
	switch {
	case e.mode.IsDir():
		return 0o755
	case e.mode&0o111 != 0:
		return 0o755
	default:
		return 0o644
	}
}

// checkLayout requires dir to say it is layout 2.
func checkLayout(dir string) error {
	raw, err := readRegular(filepath.Join(dir, LayoutFile), 64)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s has no %s: it is not a layout-%s release", dir, LayoutFile, Layout)
	}
	if err != nil {
		return err
	}
	if got := strings.TrimSpace(string(raw)); got != Layout {
		return fmt.Errorf("%s says layout %q, not layout %s", dir, got, Layout)
	}
	return nil
}

// Seal seals dir: see the package comment.
func (Tree) Seal(dir string) error {
	dir = filepath.Clean(dir)
	entries, err := scan(dir)
	if err != nil {
		return fmt.Errorf("refusing to seal %s: %w", dir, err)
	}
	for _, e := range entries {
		if e.rel == ManifestName {
			return fmt.Errorf("refusing to seal %s: it already has a %s", dir, ManifestName)
		}
	}
	if err := checkLayout(dir); err != nil {
		return fmt.Errorf("refusing to seal: %w", err)
	}
	var files []entry
	for _, e := range entries {
		if err := os.Chmod(filepath.Join(dir, e.rel), sealedMode(e)); err != nil {
			return err
		}
		if !e.mode.IsDir() {
			files = append(files, e)
		}
	}
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // a release folder: everyone reads it, only root writes it
		return err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })
	var manifest bytes.Buffer
	for _, e := range files {
		sum, err := hashFile(filepath.Join(dir, e.rel))
		if err != nil {
			return err
		}
		fmt.Fprintf(&manifest, "%s %04o %s\n", sum, sealedMode(e), filepath.ToSlash(e.rel))
	}
	path := filepath.Join(dir, ManifestName)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o644) //nolint:gosec // a fresh name in the folder being sealed
	if err != nil {
		return err
	}
	if _, err = f.Write(manifest.Bytes()); err == nil {
		err = f.Chmod(0o644)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// Verify checks dir: see the package comment.
func (t Tree) Verify(dir string) error {
	dir = filepath.Clean(dir)
	check := t.CheckTree
	if check == nil {
		check = trust.CheckTree
	}
	if err := check(dir); err != nil {
		return err
	}
	want, err := readManifest(filepath.Join(dir, ManifestName))
	if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	entries, err := scan(dir)
	if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	if err := checkLayout(dir); err != nil {
		return err
	}
	seen := make(map[string]bool, len(want))
	for _, e := range entries {
		got := e.mode &^ fs.ModeDir
		if e.rel == ManifestName {
			if got != 0o644 {
				return fmt.Errorf("%s: %s has mode %04o, not 0644", dir, ManifestName, got)
			}
			continue
		}
		if got != sealedMode(e) {
			return fmt.Errorf("%s: %s has mode %04o, not the sealed %04o", dir, e.rel, got, sealedMode(e))
		}
		if e.mode.IsDir() {
			continue
		}
		rel := filepath.ToSlash(e.rel)
		line, ok := want[rel]
		if !ok {
			return fmt.Errorf("%s: %s is not in %s", dir, rel, ManifestName)
		}
		if got != line.mode {
			return fmt.Errorf("%s: %s has mode %04o, %s says %04o", dir, rel, got, ManifestName, line.mode)
		}
		sum, err := hashFile(filepath.Join(dir, e.rel))
		if err != nil {
			return err
		}
		if sum != line.sum {
			return fmt.Errorf("%s: %s does not match %s", dir, rel, ManifestName)
		}
		seen[rel] = true
	}
	for rel := range want {
		if !seen[rel] {
			return fmt.Errorf("%s: %s lists %s, which is missing", dir, ManifestName, rel)
		}
	}
	if fi, err := os.Lstat(dir); err != nil || fi.Mode().Perm() != 0o755 {
		return fmt.Errorf("%s is not mode 0755", dir)
	}
	return nil
}

// manifestLine is one file MANIFEST lists.
type manifestLine struct {
	sum  string
	mode fs.FileMode
}

// readManifest parses MANIFEST into path -> line.
func readManifest(path string) (map[string]manifestLine, error) {
	raw, err := readRegular(path, maxManifest)
	if err != nil {
		return nil, err
	}
	out := map[string]manifestLine{}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), maxManifest)
	for sc.Scan() {
		line := sc.Text()
		sum, rest, ok1 := strings.Cut(line, " ")
		perm, rel, ok2 := strings.Cut(rest, " ")
		var m fs.FileMode
		switch perm {
		case "0644":
			m = 0o644
		case "0755":
			m = 0o755
		}
		if !ok1 || !ok2 || m == 0 || len(sum) != 64 || !isHex(sum) || rel == "" || rel == ManifestName ||
			filepath.IsAbs(rel) || filepath.Clean(rel) != rel || rel == ".." || strings.HasPrefix(rel, "../") {
			return nil, fmt.Errorf("%s has a malformed line %q", ManifestName, line)
		}
		if _, dup := out[rel]; dup {
			return nil, fmt.Errorf("%s lists %s twice", ManifestName, rel)
		}
		out[rel] = manifestLine{sum: sum, mode: m}
	}
	return out, sc.Err()
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

// readRegular reads a regular file without following a symlink in its place
// or blocking on a FIFO, up to limit bytes.
func readRegular(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // opened without following links
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(raw)) > limit {
		err = fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	return raw, err
}

func hashFile(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // opened without following links
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
