// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

// The service-side steps of a migration. Root starts each through the
// runner, as the service account (lens internal export-config,
// copy-legacy-cli, service-modes), so the legacy home, the service's own
// tree, is read with the service's rights, never root's (R2, R6), and what
// comes back to root is data (R7).

// maxLegacyCLIFile caps one legacy CLI file CopyLegacyCLI copies.
const maxLegacyCLIFile = 512 << 20

// ExportConfig reads the configuration file at path for root: without
// following a link or blocking on a FIFO, only a regular file of at most
// 1 MiB. What it cannot read is a state, not an error: root decides.
func ExportConfig(path string) Exported {
	refused := func(reason string) Exported { return Exported{State: "refused", Reason: reason} }
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) //nolint:gosec // the service's own file, read as the service
	switch {
	case errors.Is(err, os.ErrNotExist):
		return Exported{State: "missing"}
	case errors.Is(err, unix.ELOOP):
		return refused("a symlink")
	case err != nil:
		return refused(err.Error())
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return refused(err.Error())
	}
	if !fi.Mode().IsRegular() {
		return refused("not a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxConfig+1))
	if err != nil {
		return refused(err.Error())
	}
	if len(raw) > maxConfig {
		return refused("larger than 1 MiB")
	}
	return Exported{State: "ok", Data: base64.StdEncoding.EncodeToString(raw)}
}

// isLegacyCLIFile is a top-level file the CLI wrote into the old home when
// operators ran lens run there: input.csv, output.csv, progress.json, *.log.
func isLegacyCLIFile(name string) bool {
	switch name {
	case "input.csv", "output.csv", "progress.json":
		return true
	}
	return strings.HasSuffix(name, ".log") && !strings.HasPrefix(name, ".")
}

// CopyLegacyCLI copies from's top-level legacy CLI files into to (made when
// missing). Only a regular file with one link and at most 512 MiB is copied,
// opened without following a link or blocking; anything else is skipped and
// reported on stdout. A copy goes through a temp name and a rename, so a
// second run replaces it whole.
func CopyLegacyCLI(from, to string, stdout io.Writer) error {
	dir, err := os.OpenFile(from, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0) //nolint:gosec // the service's own tree
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	sort.Strings(names)
	var want []string
	for _, n := range names {
		if isLegacyCLIFile(n) {
			want = append(want, n)
		}
	}
	if len(want) == 0 {
		return nil
	}
	if err := os.Mkdir(to, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if fi, err := os.Lstat(to); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", to)
	}
	for _, n := range want {
		if reason := copyOneLegacy(int(dir.Fd()), n, to); reason != "" {
			fmt.Fprintf(stdout, "skipped %s: %s\n", n, reason)
		} else {
			fmt.Fprintf(stdout, "copied %s to %s\n", n, to)
		}
	}
	return nil
}

func copyOneLegacy(dirfd int, name, to string) string {
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ELOOP) {
		return "a symlink"
	}
	if err != nil {
		return err.Error()
	}
	in := os.NewFile(uintptr(fd), name)
	defer func() { _ = in.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err.Error()
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return "not a regular file"
	case st.Nlink != 1:
		return fmt.Sprintf("%d links", st.Nlink)
	case st.Size > maxLegacyCLIFile:
		return "larger than 512 MiB"
	}
	tmp, err := os.CreateTemp(to, "."+name+".copy-*")
	if err != nil {
		return err.Error()
	}
	_, err = io.Copy(tmp, io.LimitReader(in, maxLegacyCLIFile))
	if err == nil {
		err = tmp.Chmod(0o640)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(to, name))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return err.Error()
	}
	return ""
}

// ServiceModes drops group and other write from each of the service's
// top-level folders in home that is a directory uid owns (carried from a
// legacy home, they keep whatever umask made them). Run as the service.
func ServiceModes(home string, uid uint32, stdout, stderr io.Writer) int {
	code := 0
	for _, name := range carried {
		path := filepath.Join(home, name)
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			if !errors.Is(err, unix.ENOENT) {
				fmt.Fprintf(stderr, "%s: %v\n", name, err)
				code = 1
			}
			continue
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != uid {
			continue
		}
		if mode := st.Mode & 0o7777; mode&0o022 != 0 {
			if err := unix.Fchmodat(unix.AT_FDCWD, path, mode&^0o022, 0); err != nil {
				fmt.Fprintf(stderr, "%s: %v\n", name, err)
				code = 1
				continue
			}
			fmt.Fprintf(stdout, "%s: mode %04o -> %04o\n", name, mode, mode&^0o022)
		}
	}
	return code
}
