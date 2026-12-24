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
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ElcanoTek/lens/internal/envline"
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
func RetiredDirs(app, state string, srcs ...string) []string {
	var out []string
	dirs := []string{filepath.Dir(app), app, filepath.Dir(state)}
	for _, s := range srcs {
		if s != "" {
			dirs = append(dirs, filepath.Dir(filepath.Clean(s)))
		}
	}
	for _, d := range dirs {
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
	// The folder above is asked first: a FUSE or untrusted parent would
	// answer the lstat itself.
	if o.Trusted != nil {
		if err := o.Trusted(filepath.Dir(base)); err != nil {
			return 0, err
		}
	}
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

// statxCall is unix.Statx; tests replace it to return less than was asked.
var statxCall = unix.Statx

// purgeStatxMask is what the purge decides on: the type (directory or not),
// mode and owner (root-only), and the inode (the folder opened is the one
// looked at).
const purgeStatxMask = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_UID | unix.STATX_INO

// statx looks at name in dirfd without following a link or waiting on a
// FUSE daemon, and fails unless the kernel filled in every field the purge
// decides on and could say whether it is a mount point: a field it did not
// return reads as zero (root's uid, mode 0), which must never pass for a
// root-only folder.
func (p purger) statx(dirfd int, name string, sx *unix.Statx_t) error {
	if err := statxCall(dirfd, name, unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_DONT_SYNC, purgeStatxMask, sx); err != nil {
		return err
	}
	if sx.Mask&purgeStatxMask != purgeStatxMask {
		return fmt.Errorf("statx returned only fields %#x of %#x; left in place", sx.Mask&purgeStatxMask, purgeStatxMask)
	}
	if sx.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return errors.New("statx cannot say whether it is a mount point; left in place")
	}
	return nil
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
	if sx.Dev_major != p.major || sx.Dev_minor != p.minor || sx.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0 {
		return leave("on another filesystem or a mount point")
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
// nothing reads it: root's .env leaves LENS_ACCESS_DB and LENS_API_TOKEN_DB
// unset (their defaults are in /var/lib/lens) or sets them to a path in the
// state directory, and says so in the form every reader takes the same way
// (dataStillNamed). Anything else keeps data: a database set anywhere else
// may be in it by a path root cannot judge (a symlink to the home, a
// relative path, a reader that parses the line differently), and keeping
// data only costs disk. `lens internal migrate-access-db` calls it after
// the access database step succeeded with the service stopped, so the
// database the service uses is already in the state directory (or central
// auth keeps none). It says what it did on stdout, or why it left data
// where it is; an error means something it could not tell or do. Root
// reads only its own .env, looks at the top-level name with one statx, and
// renames it (R2): nothing below data is opened.
func RetireData(app, state string, rootUID uint32, now time.Time, stdout io.Writer) error {
	why, err := dataStillNamed(filepath.Join(app, ".env"), state)
	if err != nil {
		return err
	}
	if why != "" {
		fmt.Fprintf(stdout, "kept %s: %s\n", filepath.Join(app, dataDir), why)
		return nil
	}
	afd, err := unix.Open(app, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(afd) }()
	var sx unix.Statx_t
	switch err := statxCall(afd, dataDir, unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_DONT_SYNC, unix.STATX_TYPE, &sx); {
	case errors.Is(err, unix.ENOENT):
		return nil // nothing to retire
	case err != nil:
		return err
	case sx.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0:
		// The kernel cannot say whether it is a mount point: keep it.
		fmt.Fprintf(stdout, "kept %s: statx cannot say whether it is a mount point\n", filepath.Join(app, dataDir))
		return nil
	case sx.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0:
		// Something is mounted there (by an operator, or a FUSE daemon the
		// service left running): not a folder to rename away. Keep it, as
		// every other doubt does, and let the update go on.
		fmt.Fprintf(stdout, "kept %s: it is a mount point\n", filepath.Join(app, dataDir))
		return nil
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

// dataStillNamed says why root's .env may still name a database in the
// legacy data folder ("" when it cannot). The file is root's on the new
// layout; it is read without following a link or blocking, and a missing
// file names nothing. The answer is "" only when the readers of .env agree
// (systemd's EnvironmentFile, the shell words migrate-access-db reads and
// the service's dotenv): the file parses with no statement skipped, and
// every line that mentions a database key, other than a comment starting
// in its first column, is exactly the KEY='value' line envline.Format writes
// (as `lens env set` and migration do), or KEY="value" for a value with
// nothing double quotes treat specially; and each database key set is an
// absolute path at or below state. Values are compared as written, never
// resolved (R7).
func dataStillNamed(envFile, state string) (string, error) {
	raw, err := readNoFollow(envFile)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", nil
	case err != nil:
		return "", err
	}
	pairs, err := parseEnv(raw)
	if err != nil {
		return ".env " + err.Error() + ", so where its databases are is not certain", nil
	}
	canonical := map[string]bool{}
	for _, p := range pairs {
		if !dbKey(p.Key) {
			continue
		}
		if p.Value == nil {
			return p.Key + " is named without a value", nil
		}
		line, ok := envline.Format(p.Key, *p.Value)
		if !ok {
			return p.Key + "'s value is read differently by systemd, the shell and Lens", nil
		}
		canonical[strings.TrimSuffix(line, "\n")] = true
		if !strings.ContainsAny(*p.Value, "\"\\$`") {
			// KEY="value" reads the same too when nothing in value is
			// special inside double quotes.
			canonical[p.Key+`="`+*p.Value+`"`] = true
		}
		v := *p.Value
		if slices.Contains(strings.Split(v, "/"), "..") {
			return fmt.Sprintf("%s=%s has a .. in it, which the kernel resolves after the link before it", p.Key, safeName(v)), nil
		}
		if !filepath.IsAbs(v) || !atOrBelow(filepath.Clean(v), filepath.Clean(state)) {
			return fmt.Sprintf("%s=%s is not in %s", p.Key, safeName(v), state), nil
		}
	}
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSuffix(line, "\r")
		// Readers split lines at more than \n (dotenv and systemd at a lone
		// \r too) and systemd joins a line ending in a backslash to the
		// next: either could hide a database line from the checks below.
		if envline.HasControl(strings.ReplaceAll(line, "\t", "")) {
			return fmt.Sprintf(".env line %d has a line break or control character other than a newline", i+1), nil
		}
		if strings.HasSuffix(line, "\\") {
			return fmt.Sprintf(".env line %d ends with a backslash, which systemd joins to the next line", i+1), nil
		}
		if strings.HasPrefix(line, "#") {
			continue // a comment to every reader
		}
		if (strings.Contains(line, "LENS_ACCESS_DB") || strings.Contains(line, "LENS_API_TOKEN_DB")) && !canonical[line] {
			return fmt.Sprintf(".env line %d names a database in a form not every reader takes the same way", i+1), nil
		}
	}
	return "", nil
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
// [--src-dir DIR]` (the old source checkout, whose parent holds the folder
// migration, and bootstrap before Lens was binary-only, retired one into),
// which update.sh and bootstrap run as root from the release they just made
// current, once that release is healthy: Purge over RetiredDirs. Whose
// entries are inside does not matter: every retired tree is in root's 0700
// folders, nothing is followed or opened but a directory, and unlinking a
// name changes nothing it pointed at.
func PurgeMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("lens internal purge-retired", flag.ContinueOnError)
	fs.SetOutput(stderr)
	appDir := fs.String("app-dir", "", "the Lens home (root-trusted)")
	stateDir := fs.String("state-dir", "", "the service's state directory (/var/lib/lens)")
	srcDir := fs.String("src-dir", "", "the old source checkout (/opt/lens-src), to purge what was retired beside it")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *appDir == "" || *stateDir == "" {
		fmt.Fprintln(stderr, "usage: lens internal purge-retired --app-dir DIR --state-dir DIR [--src-dir DIR]")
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
	err := Purge(PurgeOptions{
		Dirs: RetiredDirs(app, state, *srcDir), Keep: RetiredKeep, Now: time.Now().UTC(),
		Trusted: trust.Check, Stdout: stdout, Stderr: stderr,
	})
	if err != nil {
		return fail(err)
	}
	return 0
}

// DataInUse is the service's half of retiring data (run as the service
// through the runner, `lens internal data-in-use`): it reads the home's
// .env as the service's dotenv does, takes each database's path (defaults
// gives the path when the key is unset; a relative one is resolved against
// the home, the service's working directory), resolves the links on it as
// the service's processes would, and says why one is at or below the
// home's data folder, resolved the same way ("" when none is, or there is
// no data folder). Root never resolves these paths itself (R7): the service
// owns what they pass through, and root acts only on the answer, by keeping
// data when in doubt. A path that cannot be resolved counts as in use.
func DataInUse(app string, defaults map[string]string) (string, error) {
	data, err := filepath.EvalSymlinks(filepath.Join(app, dataDir))
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Nothing there is nothing to keep; a link that is there but does
		// not resolve (its target is on a volume not mounted yet, say) may
		// still be on a database path, so it counts as in use.
		if _, lerr := os.Lstat(filepath.Join(app, dataDir)); errors.Is(lerr, os.ErrNotExist) {
			return "", nil
		}
		return filepath.Join(app, dataDir) + " is there but does not resolve (a link to something missing)", nil
	case err != nil:
		return "", err
	}
	w, err := newDataWalker(data)
	if err != nil {
		return "", err
	}
	raw, err := readNoFollow(filepath.Join(app, ".env"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	pairs, err := parseEnv(raw)
	if err != nil {
		return ".env " + err.Error(), nil
	}
	keys := make([]string, 0, len(defaults))
	for k := range defaults {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, key := range keys {
		value, set := defaults[key], false
		for _, p := range pairs {
			if p.Key == key {
				set = true
				if p.Value == nil {
					return key + " is named without a value", nil
				}
				value = *p.Value
			}
		}
		if !filepath.IsAbs(value) {
			value = app + "/" + value // not filepath.Join, which would clean away a link/..
		}
		via, err := w.through(value)
		if err != nil {
			return fmt.Sprintf("%s (%s) cannot be resolved: %v", key, safeName(value), err), nil
		}
		if via != "" {
			how := "set to"
			if !set {
				how = "defaults to"
			}
			return fmt.Sprintf("%s %s %s, which passes through %s, in %s", key, how, safeName(value), safeName(via), data), nil
		}
	}
	return "", nil
}

// dataWalker resolves a path the way the kernel does, one component at a
// time, and reports the first place on the way that is the data folder or
// below it: a path that passes through data and leaves it again by another
// link (data/live -> elsewhere), or comes back out of it with .., still
// stops opening once data is renamed. Nothing is cleaned lexically first,
// so link/.. is resolved through link.
type dataWalker struct {
	data   string
	dataFI os.FileInfo
	links  int
}

// maxLinks is the kernel's limit on links followed in one lookup.
const maxLinks = 40

func newDataWalker(data string) (*dataWalker, error) {
	fi, err := os.Stat(data)
	if err != nil {
		return nil, err
	}
	return &dataWalker{data: data, dataFI: fi}, nil
}

// through walks p (absolute) and returns the first point on it in data
// ("" when none is). A component after one that does not exist is taken as
// written, where the database would be made; a .. after one is an error, as
// it is for the kernel.
func (w *dataWalker) through(p string) (string, error) {
	pending := strings.Split(p, "/")
	cur, missing := "/", false
	for len(pending) > 0 {
		c := pending[0]
		pending = pending[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			if missing {
				return "", fmt.Errorf("%s does not exist, so .. after it cannot be resolved", cur)
			}
			cur = filepath.Dir(cur)
		default:
			next := filepath.Join(cur, c)
			if missing {
				cur = next
				break
			}
			fi, err := os.Lstat(next)
			switch {
			case errors.Is(err, os.ErrNotExist):
				missing, cur = true, next
			case err != nil:
				return "", err
			case fi.Mode()&os.ModeSymlink != 0:
				if w.links++; w.links > maxLinks {
					return "", errors.New("too many links")
				}
				target, err := os.Readlink(next)
				if err != nil {
					return "", err
				}
				if filepath.IsAbs(target) {
					cur = "/"
				}
				pending = append(strings.Split(target, "/"), pending...)
				continue
			default:
				cur = next
			}
		}
		if w.in(cur, missing) {
			return cur, nil
		}
	}
	return "", nil
}

// in is whether cur, reached by resolving every link before it, is data or
// below it: by path, and for a folder that exists also by identity (data
// reached by another name, a bind mount).
func (w *dataWalker) in(cur string, missing bool) bool {
	if atOrBelow(cur, w.data) {
		return true
	}
	if missing {
		return false
	}
	fi, err := os.Stat(cur)
	return err == nil && os.SameFile(fi, w.dataFI)
}
