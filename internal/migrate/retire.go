// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ElcanoTek/lens/internal/dotenv"
	"github.com/ElcanoTek/lens/internal/runner"
	"github.com/ElcanoTek/lens/internal/trust"
)

// What happens to retired trees after the migration (spec section 3, R2's
// exception (b)). Everything root moves out of the way, it moves into a
// root-only .lens-retired folder on the same filesystem and never deletes on
// the spot, so a person can look at it: the legacy home and the old clone
// (/opt/.lens-retired), a foreign state directory (/var/lib/.lens-retired),
// a release that no longer verified and the legacy data folder
// (/opt/lens/.lens-retired). Each lands in a folder named for the UTC time
// it was retired (<stamp> or <stamp>-XXXXXX); Purge deletes those older than
// RetiredKeep.

// RetiredKeep is how long a retired tree is kept before an update purges it.
const RetiredKeep = 14 * 24 * time.Hour

// stampLayout is the UTC time in a retired folder's name.
const stampLayout = "20060102T150405Z"

// retiredBase is the name of the root-only folder retired trees live in.
const retiredBase = ".lens-retired"

// stampAge reads the time a retired folder's name was made at: <stamp> or
// <stamp>-<suffix>, as migration and the deploy scripts name them. Any other
// name is not one of ours.
func stampAge(name string) (time.Time, bool) {
	if len(name) < len(stampLayout) || (len(name) > len(stampLayout) && name[len(stampLayout)] != '-') {
		return time.Time{}, false
	}
	t, err := time.Parse(stampLayout, name[:len(stampLayout)])
	return t, err == nil
}

// RetiredDirs are the .lens-retired folders an install uses: beside the
// Lens home, inside it, and beside the state directory.
func RetiredDirs(app, state string) []string {
	var out []string
	for _, d := range []string{filepath.Dir(app), app, filepath.Dir(state)} {
		p := filepath.Join(d, retiredBase)
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// PurgeOptions are one purge's inputs.
type PurgeOptions struct {
	// Dirs are the .lens-retired folders to purge in; a missing one is
	// skipped.
	Dirs []string
	// Keep is how old a retired folder must be before it is deleted.
	Keep time.Duration
	Now  time.Time
	// RootUID owns each .lens-retired folder and each stamped folder in it
	// (0; the test user in tests).
	RootUID uint32
	// Deletable says whose entries the purge may delete: root, the service
	// account and its subordinate uids. Anything else is left where it is
	// and reported, with the folders above it.
	Deletable func(uid uint32) bool
	// Trusted is the root-trusted check (trust.Check) each .lens-retired
	// folder must pass; nil skips it (tests outside a root-owned tree).
	Trusted        func(string) error
	Stdout, Stderr io.Writer
}

// maxPurgeDepth bounds the descent (one descriptor per level).
const maxPurgeDepth = 256

// Purge deletes every retired folder older than Keep, by descriptor (R2's
// exception (b)):
//
//   - each .lens-retired folder must be root-trusted, root's and closed to
//     group and other (0700), and each stamped folder in it root's and 0700;
//   - every entry is looked at with statx(AT_SYMLINK_NOFOLLOW,
//     AT_STATX_DONT_SYNC), which follows no link and asks a FUSE daemon
//     nothing; one on another device or the root of a mount is left alone;
//   - a directory is opened with O_DIRECTORY|O_NOFOLLOW, which opens nothing
//     else (no link, FIFO or device), and must still be the inode statx
//     saw; anything that is not a directory is never opened, only unlinked
//     by name in the directory root holds by descriptor;
//   - nothing is read, chowned or chmodded.
//
// So a symlink planted inside a retired tree is removed as a link and what
// it names is untouched. Every retired tree came there from a stop and
// clear (migration) or from root's own release folders; root's 0700 folders
// above it keep the service from reaching in since. A folder that is not
// emptied (an entry of another owner, another filesystem, an error) is left
// with what is still in it and reported; the next update tries again. The
// error says how many were left.
func Purge(o PurgeOptions) error {
	if o.Deletable == nil {
		return errors.New("purge: no owner rule")
	}
	left := 0
	for _, base := range o.Dirs {
		n, err := purgeBase(o, base)
		if err != nil {
			fmt.Fprintf(o.Stderr, "! not purging %s: %v\n", base, err)
			left++
			continue
		}
		left += n
	}
	if left > 0 {
		return fmt.Errorf("%d retired folder(s) could not be purged (see above); the next update tries again", left)
	}
	return nil
}

// purgeBase purges the old stamped folders in one .lens-retired folder and
// returns how many it had to leave.
func purgeBase(o PurgeOptions, base string) (int, error) {
	if _, err := os.Lstat(base); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if o.Trusted != nil {
		if err := o.Trusted(base); err != nil {
			return 0, err
		}
	}
	fd, err := unix.Open(base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, err
	}
	if st.Uid != o.RootUID || st.Mode&0o077 != 0 {
		return 0, fmt.Errorf("not a root-only folder (uid %d, mode %04o)", st.Uid, st.Mode&0o7777)
	}
	names, err := dirNames(fd)
	if err != nil {
		return 0, err
	}
	p := purger{o: o, major: unix.Major(st.Dev), minor: unix.Minor(st.Dev)}
	left := 0
	for _, name := range names {
		at, ok := stampAge(name)
		if !ok || o.Now.Sub(at) < o.Keep {
			continue // not ours, or not old enough yet
		}
		var sx unix.Statx_t
		if err := p.statx(fd, name, &sx); err != nil {
			fmt.Fprintf(o.Stderr, "! %s/%s: %v\n", base, name, err)
			left++
			continue
		}
		if uint32(sx.Mode)&unix.S_IFMT != unix.S_IFDIR || sx.Uid != o.RootUID || sx.Mode&0o077 != 0 {
			fmt.Fprintf(o.Stderr, "! %s/%s is not a root-only folder; left in place\n", base, name)
			left++
			continue
		}
		if p.remove(fd, filepath.Join(base, name), name, 0) {
			fmt.Fprintf(o.Stdout, "purged %s/%s (retired %s)\n", base, name, at.Format(time.DateOnly))
		} else {
			left++
		}
	}
	return left, nil
}

type purger struct {
	o            PurgeOptions
	major, minor uint32
}

func (p purger) statx(dirfd int, name string, sx *unix.Statx_t) error {
	return unix.Statx(dirfd, name, unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_DONT_SYNC,
		unix.STATX_TYPE|unix.STATX_UID|unix.STATX_INO, sx)
}

// remove deletes name in the directory parent holds, and everything below
// it, reporting what it has to leave; true when name is gone. path is only
// for messages.
func (p purger) remove(parent int, path, name string, depth int) bool {
	leave := func(why string) bool {
		fmt.Fprintf(p.o.Stderr, "! left %s: %s\n", path, why)
		return false
	}
	var sx unix.Statx_t
	switch err := p.statx(parent, name, &sx); {
	case errors.Is(err, unix.ENOENT):
		return true
	case err != nil:
		return leave(err.Error())
	}
	switch {
	case sx.Dev_major != p.major || sx.Dev_minor != p.minor || sx.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0:
		return leave("on another filesystem or a mount point")
	case !p.o.Deletable(sx.Uid):
		return leave(fmt.Sprintf("owned by uid %d, neither root's nor the service's", sx.Uid))
	}
	if uint32(sx.Mode)&unix.S_IFMT != unix.S_IFDIR {
		if err := unix.Unlinkat(parent, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return leave(err.Error())
		}
		return true
	}
	if depth >= maxPurgeDepth {
		return leave("nested too deep")
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return leave(err.Error())
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Ino != sx.Ino || unix.Major(st.Dev) != p.major || unix.Minor(st.Dev) != p.minor {
		_ = unix.Close(fd)
		return leave("changed while it was being purged")
	}
	names, err := dirNames(fd)
	all := err == nil
	if err != nil {
		fmt.Fprintf(p.o.Stderr, "! left %s: %v\n", path, err)
	}
	for _, n := range names {
		if !p.remove(fd, filepath.Join(path, n), n, depth+1) {
			all = false
		}
	}
	_ = unix.Close(fd)
	if !all {
		return false
	}
	if err := unix.Unlinkat(parent, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return leave(err.Error())
	}
	return true
}

// dirNames lists the directory fd holds, through a duplicate descriptor so
// fd stays open.
func dirNames(fd int) ([]string, error) {
	dup, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dup), "")
	defer func() { _ = f.Close() }()
	return f.Readdirnames(-1)
}

// ── retiring the legacy data folder ─────────────────────────────────────

// dataDir is the legacy access database's folder in the Lens home.
const dataDir = "data"

// RetireData moves <app>/data into the home's root-only .lens-retired once
// nothing reads it: neither LENS_ACCESS_DB nor LENS_API_TOKEN_DB in root's
// .env (resolved against the home, as the service resolves them) is in it.
// `lens internal migrate-access-db` calls it after the access database step
// succeeded with the service stopped, so the database the service uses is
// already in the state directory (or central auth keeps none). It says what
// it did on stdout, or why it left data where it is; an error means
// something it could not tell or do. Root reads only its own .env, looks at
// the top-level name with one statx, and renames it (R2): nothing below
// data is opened.
func RetireData(app string, rootUID uint32, now time.Time, stdout io.Writer) error {
	envFile := filepath.Join(app, ".env")
	for _, key := range []string{"LENS_ACCESS_DB", "LENS_API_TOKEN_DB"} {
		value, err := envValue(envFile, key)
		if err != nil {
			return err
		}
		if value == "" {
			continue // unset: the default, in the state directory
		}
		if !filepath.IsAbs(value) {
			value = filepath.Join(app, value)
		}
		if atOrBelow(filepath.Clean(value), filepath.Join(app, dataDir)) {
			fmt.Fprintf(stdout, "kept %s: %s names %s\n", filepath.Join(app, dataDir), key, value)
			return nil
		}
	}
	afd, err := unix.Open(app, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(afd) }()
	var sx unix.Statx_t
	switch err := unix.Statx(afd, dataDir, unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_DONT_SYNC, unix.STATX_TYPE, &sx); {
	case errors.Is(err, unix.ENOENT):
		return nil // nothing to retire
	case err != nil:
		return err
	case sx.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0:
		return fmt.Errorf("%s is a mount point; not retiring it", filepath.Join(app, dataDir))
	}
	dir, err := retiredFolder(app, rootUID, now)
	if err != nil {
		return err
	}
	dfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dfd) }()
	if err := unix.Renameat2(afd, dataDir, dfd, dataDir, unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("retiring %s: %w", filepath.Join(app, dataDir), err)
	}
	if err := unix.Fsync(dfd); err != nil {
		return err
	}
	if err := unix.Fsync(afd); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "retired %s to %s (the access database is in the state directory; purged after %d days)\n",
		filepath.Join(app, dataDir), dir, int(RetiredKeep.Hours()/24))
	return nil
}

// envValue is KEY's last value in a root-written .env ("" when the file or
// the key is absent), parsed as the service's dotenv parses it. The file is
// root's on the new layout; it is read without following a link or
// blocking.
func envValue(path, key string) (string, error) {
	raw, err := readNoFollow(path, maxConfig)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", nil
	case err != nil:
		return "", err
	}
	value := ""
	for _, b := range dotenv.ParseBindings(string(raw)) {
		if b.Key != nil && *b.Key == key {
			value = ""
			if b.Value != nil {
				value = *b.Value
			}
		}
	}
	return value, nil
}

// retiredFolder makes a fresh <dir>/.lens-retired/<stamp>-XXXXXX, root-only.
func retiredFolder(dir string, rootUID uint32, now time.Time) (string, error) {
	base := filepath.Join(dir, retiredBase)
	if err := os.Mkdir(base, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	var st unix.Stat_t
	if err := unix.Lstat(base, &st); err != nil {
		return "", err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != rootUID {
		return "", fmt.Errorf("%s is not a directory of root's", base)
	}
	if err := os.Chmod(base, 0o700); err != nil { //nolint:gosec // a root-only directory
		return "", err
	}
	var suffix [3]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	out := filepath.Join(base, now.UTC().Format(stampLayout)+"-"+hex.EncodeToString(suffix[:]))
	if err := os.Mkdir(out, 0o700); err != nil {
		return "", err
	}
	return out, nil
}

// PurgeMain is `lens internal purge-retired --app-dir DIR --state-dir DIR
// [--user USER]`, which update.sh runs as root from the release it just
// made current, once that release is healthy: Purge over RetiredDirs, with
// the service account and its subordinate uids as the owners whose entries
// may go besides root's.
func PurgeMain(args []string, user string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("lens internal purge-retired", flag.ContinueOnError)
	fs.SetOutput(stderr)
	appDir := fs.String("app-dir", "", "the Lens home (root-trusted)")
	stateDir := fs.String("state-dir", "", "the service's state directory (/var/lib/lens)")
	fs.StringVar(&user, "user", user, "the service account")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *appDir == "" || *stateDir == "" {
		fmt.Fprintln(stderr, "usage: lens internal purge-retired --app-dir DIR --state-dir DIR [--user USER]")
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "lens internal purge-retired: %v\n", err)
		return 1
	}
	if os.Geteuid() != 0 {
		return fail(errors.New("needs root"))
	}
	app, state := filepath.Clean(*appDir), filepath.Clean(*stateDir)
	if err := trust.Check(app); err != nil {
		return fail(err)
	}
	acct, err := runner.LookupAccount(user)
	if err != nil {
		return fail(fmt.Errorf("service account %q: %w", user, err))
	}
	if acct.UID == 0 {
		return fail(errors.New("the service account is root"))
	}
	subuid, err := readSubIDs("/etc/subuid", acct.Name, acct.UID)
	if err != nil {
		return fail(err)
	}
	ids := serviceIDs{uid: acct.UID, subuid: subuid}
	err = Purge(PurgeOptions{
		Dirs: RetiredDirs(app, state), Keep: RetiredKeep, Now: time.Now().UTC(),
		Deletable: func(uid uint32) bool { return uid == 0 || ids.owns(uid) },
		Trusted:   trust.Check, Stdout: stdout, Stderr: stderr,
	})
	if err != nil {
		return fail(err)
	}
	return 0
}
