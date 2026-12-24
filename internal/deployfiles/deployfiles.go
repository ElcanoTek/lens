// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package deployfiles writes the deploy files the binary carries (the unit,
// proxy configs, motd and layout marker in deploy/, and the operator scripts
// in scripts/) into a folder. It is how a box gets them: production has no
// source checkout, so a release folder's scripts/ and deploy/ come out of
// the same cosign-verified binary as its bin/lens (`lens extract-deploy DIR`,
// run by scripts/lib/layout2.sh, bootstrap.sh, install.sh and
// internal/migrate).
package deployfiles

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	lens "github.com/ElcanoTek/lens"
)

// tops are the folders Extract makes, and the only names it makes in DIR.
var tops = []string{"deploy", "scripts"}

// Extract writes the embedded deploy files into dir as dir/deploy and
// dir/scripts. dir is made (0755) when missing; its parent must exist.
//
// Nothing is written through a symlink or outside dir: dir itself may not be
// a symlink or be spelled with "..", every write goes through an os.Root on
// it, and both folders must be new, so an existing file is never overwritten
// or followed. Folders are 0755, the scripts run by name 0755 and every
// other file 0644, whatever the umask. On an error, what this call made in
// dir is removed.
func Extract(dir string) error { return extract(lens.DeployFiles, dir) }

func extract(src fs.FS, dir string) (err error) {
	if dir == "" {
		return errors.New("no folder named")
	}
	if slices.Contains(strings.Split(filepath.ToSlash(dir), "/"), "..") {
		return fmt.Errorf("%s: a path with .. is refused", dir)
	}
	dir = filepath.Clean(dir)
	madeDir := false
	switch err := os.Mkdir(dir, 0o755); { //nolint:gosec // root's deploy files are world-readable
	case err == nil:
		madeDir = true
	case !errors.Is(err, fs.ErrExist):
		return err
	}
	before, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !before.IsDir() {
		return fmt.Errorf("%s is not a directory (a symlink is refused)", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	// OpenRoot follows a symlink; what it opened must be what Lstat saw.
	opened, err := root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(before, opened) {
		return fmt.Errorf("%s changed while it was opened", dir)
	}
	if madeDir {
		if err := root.Chmod(".", 0o755); err != nil {
			return err
		}
	}

	var made []string
	defer func() {
		if err == nil {
			return
		}
		for _, top := range made {
			err = errors.Join(err, root.RemoveAll(top))
		}
	}()
	for _, top := range tops {
		if err := root.Mkdir(top, 0o755); err != nil {
			return fmt.Errorf("%s must be new: %w", filepath.Join(dir, top), err)
		}
		made = append(made, top)
		if err := writeTree(root, src, top); err != nil {
			return err
		}
	}
	return nil
}

// writeTree writes src's folder top into root, where top already exists.
func writeTree(root *os.Root, src fs.FS, top string) error {
	return fs.WalkDir(src, top, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !fs.ValidPath(name) {
			return fmt.Errorf("embedded name %q is not a clean relative path", name)
		}
		if d.IsDir() {
			if name != top {
				if err := root.Mkdir(name, 0o755); err != nil {
					return err
				}
			}
			return root.Chmod(name, 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("embedded %s is not a regular file", name)
		}
		return writeFile(root, src, name)
	})
}

func writeFile(root *os.Root, src fs.FS, name string) (err error) {
	in, err := src.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	mode := Mode(name)
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Chmod(mode) // embed keeps no modes, and the umask may narrow one
}

// Mode is the mode Extract gives the embedded file name: 0755 for a script
// that is run by name (scripts/*.sh), 0644 for the rest (the libraries in
// scripts/lib are sourced, never run).
func Mode(name string) fs.FileMode {
	if path.Dir(name) == "scripts" && path.Ext(name) == ".sh" {
		return 0o755
	}
	return 0o644
}

const usage = `usage: lens extract-deploy DIR

Write the deploy files this binary carries into DIR/deploy (systemd unit,
proxy configs, motd) and DIR/scripts (update, rollback, bootstrap and host
scripts, their libraries and cosign.lock). DIR is made when missing. It may not
be a symlink, and neither folder may exist in it yet.
`

// Main is `lens extract-deploy DIR`.
func Main(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	} else if len(args) > 0 && strings.HasPrefix(args[0], "-") {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if len(args) != 1 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err := Extract(args[0]); err != nil {
		fmt.Fprintf(stderr, "lens extract-deploy: %v\n", err)
		return 1
	}
	return 0
}
