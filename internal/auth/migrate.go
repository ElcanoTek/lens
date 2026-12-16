// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	sqlite "modernc.org/sqlite"

	"github.com/ElcanoTek/lens/internal/pathguard"
)

// pyWS is the character class Python's re \s matches in a str pattern.
const pyWS = `[\t\n\v\f\r \x{1c}-\x{1f}\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}]`

var accessDBAssignment = regexp.MustCompile(
	`^(` + pyWS + `*(?:export` + pyWS + `+)?LENS_ACCESS_DB` + pyWS + `*=` + pyWS + `*)(.*?)(\r?\n?)$`)

// syncDirectory fsyncs a directory so a rename or link in it is durable.
func syncDirectory(path string) error {
	dir, err := os.Open(path) //nolint:gosec // operator-supplied deployment path
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func ownerOf(info fs.FileInfo) (int, int, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

// ownThrough gives the open file f to uid:gid when it is not theirs already:
// through the descriptor, so a name swapped in the meantime cannot redirect
// it. Root runs migrate-access-db, and the state directory is the service
// account's, so any name in it may be a link the service planted.
func ownThrough(f *os.File, uid, gid int) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if u, g, ok := ownerOf(info); ok && (u != uid || g != gid) {
		return f.Chown(uid, gid)
	}
	return nil
}

// openNoFollow opens path read-only without following a symlink in its last
// component (O_NONBLOCK keeps a FIFO there from hanging the open) and only
// when it is a regular file.
func openNoFollow(path, what string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // deployment path, opened without following links
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("refusing symlink at %s: %s", what, path)
	}
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		if err == nil {
			err = fmt.Errorf("%s is not a regular file: %s", what, path)
		}
		return nil, err
	}
	return f, nil
}

// onlyMineToWrite fails unless no other account can write dir or swap it on
// the way there (pathguard.OthersCanReplace): root renames a file it wrote
// into dir, and anyone else who could write dir could swap that file.
func onlyMineToWrite(dir string) error {
	found, err := pathguard.OthersCanReplace(dir)
	if err != nil {
		return fmt.Errorf("refusing to rewrite the env file: %w", err)
	}
	if found != "" {
		return fmt.Errorf("refusing to rewrite the env file: another account can write %s; "+
			"run lens update, which makes it root's 0755", found)
	}
	return nil
}

// copyNoFollow copies the regular file at src (see openNoFollow) to a new
// file dst, mode 0600.
func copyNoFollow(src, dst, what string) error {
	in, err := openNoFollow(src, what)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // our own private directory
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func ensureStateDirectory(path string, uid, gid int) error {
	if info, err := os.Lstat(path); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("refusing symlink at access database directory: %s", path)
	}
	if err := os.MkdirAll(path, 0o777); err != nil { //nolint:gosec // narrowed to 0750 right below, as the Python did
		return err
	}
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0) //nolint:gosec // deployment path, opened without following links
	switch {
	case errors.Is(err, syscall.ELOOP):
		return fmt.Errorf("refusing symlink at access database directory: %s", path)
	case errors.Is(err, syscall.ENOTDIR):
		return fmt.Errorf("access database parent is not a directory: %s", path)
	case err != nil:
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := ownThrough(dir, uid, gid); err != nil {
		return err
	}
	return dir.Chmod(0o750) // the service group reads its state directory
}

func quickCheck(ctx context.Context, db *sql.DB, what string) error {
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("%s failed quick_check: ('%s',)", what, result)
	}
	return nil
}

func validateDatabase(ctx context.Context, path string) error {
	dsn, err := sqliteDSN(path, "mode=ro")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return quickCheck(ctx, db, "access database")
}

type backupConn interface {
	NewBackup(dstURI string) (*sqlite.Backup, error)
}

// backupDatabase copies the SQLite database at source (a private copy, so it
// may be opened read-write and replay a copied WAL) into destination with
// SQLite's online backup API, then checks the copy.
func backupDatabase(ctx context.Context, source, destination string) error {
	sourceDSN, err := sqliteDSN(source)
	if err != nil {
		return err
	}
	destinationDSN, err := sqliteDSN(destination)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", sourceDSN)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	err = conn.Raw(func(driverConn any) error {
		src, ok := driverConn.(backupConn)
		if !ok {
			return errors.New("sqlite driver does not support online backup")
		}
		backup, err := src.NewBackup(destinationDSN)
		if err != nil {
			return err
		}
		for {
			more, err := backup.Step(-1)
			if err != nil {
				_ = backup.Finish()
				return err
			}
			if !more {
				break
			}
		}
		return backup.Finish()
	})
	if err != nil {
		return err
	}
	dest, err := sql.Open("sqlite", destinationDSN)
	if err != nil {
		return err
	}
	defer func() { _ = dest.Close() }()
	return quickCheck(ctx, dest, "migrated access database")
}

// testHookTempMade runs once the temporary file is in the target directory
// (tests swap it, as the service account could).
var testHookTempMade = func(string) {}

// MigrateAccessDatabase atomically copies a legacy SQLite access database to
// target, never replacing an existing target. It returns true when it
// created target. An existing target is validated and re-owned/re-moded
// instead; a missing legacy database is not an error.
//
// Root runs this, and both the legacy directory (data/) and the target's
// directory (/var/lib/lens) belong to the service account, which could swap
// any name in them for a link. So root reads the legacy files and owns the
// target only through descriptors opened without following links, does its
// SQLite work in a private directory of its own, and publishes the result
// by writing it into a fresh O_EXCL file and linking that, never by name.
func MigrateAccessDatabase(ctx context.Context, legacy, target string, uid, gid int) (bool, error) {
	if err := ensureStateDirectory(filepath.Dir(target), uid, gid); err != nil {
		return false, err
	}
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return false, fmt.Errorf("refusing symlink at access database target: %s", target)
		}
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("access database target is not a regular file: %s", target)
		}
		return false, adoptExistingTarget(ctx, target, uid, gid)
	}
	info, err := os.Lstat(legacy)
	if err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return false, fmt.Errorf("refusing symlink at legacy access database path: %s", legacy)
	}
	if err != nil || !info.Mode().IsRegular() {
		return false, nil
	}
	if dir, err := os.Lstat(filepath.Dir(legacy)); err == nil && dir.Mode()&fs.ModeSymlink != 0 {
		return false, fmt.Errorf("refusing symlink at legacy access database directory: %s", filepath.Dir(legacy))
	}

	private, err := os.MkdirTemp("", "lens-migrate-access-db-*")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(private) }()
	legacyCopy, migratedPath := filepath.Join(private, "legacy.db"), filepath.Join(private, "access.db")
	if err := copyNoFollow(legacy, legacyCopy, "legacy access database path"); err != nil {
		return false, err
	}
	// A WAL the release left behind holds committed writes not yet in the
	// main file; SQLite replays it from the copy.
	if err := copyNoFollow(legacy+"-wal", legacyCopy+"-wal", "legacy access database WAL"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err := backupDatabase(ctx, legacyCopy, migratedPath); err != nil {
		return false, err
	}

	temp, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".migrating-*")
	if err != nil {
		return false, err
	}
	tempPath := temp.Name()
	defer func() { _ = temp.Close(); _ = os.Remove(tempPath) }()
	testHookTempMade(tempPath)
	migrated, err := os.Open(migratedPath) //nolint:gosec // our own private directory
	if err != nil {
		return false, err
	}
	_, err = io.Copy(temp, migrated)
	_ = migrated.Close()
	if err != nil {
		return false, err
	}
	if err := temp.Chmod(0o600); err != nil {
		return false, err
	}
	if err := ownThrough(temp, uid, gid); err != nil {
		return false, err
	}
	if err := temp.Sync(); err != nil {
		return false, err
	}
	// Link only the file written above: if the name now stands for something
	// else, the service swapped it.
	written, err := temp.Stat()
	if err != nil {
		return false, err
	}
	if named, err := os.Lstat(tempPath); err != nil || !os.SameFile(written, named) {
		return false, fmt.Errorf("refusing to publish %s: %s was replaced while migrating", target, tempPath)
	}
	// A hard link is an atomic create-without-replace operation. Both paths
	// live in the target directory, so it also cannot cross a filesystem
	// boundary.
	if err := os.Link(tempPath, target); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, syncDirectory(filepath.Dir(target))
}

// singleLink fails when f has another name: the service could have linked a
// host file (/etc/shadow) into its own directory where fs.protected_hardlinks
// is off, and root is about to chown and chmod f.
func singleLink(f *os.File, name string) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		return fmt.Errorf("refusing %s: it has %d hard links; copy it to a fresh file first", name, st.Nlink)
	}
	return nil
}

// adoptExistingTarget validates the database already at target and gives it
// (and its WAL and shared-memory files, when present) to uid:gid, mode 0600.
// SQLite opens a database's -wal and -shm by name and creates them when
// missing, so it never runs on target itself: root would create root-owned
// files the service then cannot open. It checks a private copy instead.
func adoptExistingTarget(ctx context.Context, target string, uid, gid int) error {
	private, err := os.MkdirTemp("", "lens-migrate-access-db-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(private) }()
	check := filepath.Join(private, "access.db")
	if err := copyNoFollow(target, check, "access database target"); err != nil {
		return err
	}
	if err := copyNoFollow(target+"-wal", check+"-wal", "access database WAL"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := validateDatabase(ctx, check); err != nil {
		return err
	}
	for _, name := range []string{target, target + "-wal", target + "-shm"} {
		f, err := openNoFollow(name, "access database target")
		if errors.Is(err, fs.ErrNotExist) && name != target {
			continue
		}
		if err != nil {
			return err
		}
		err = singleLink(f, name)
		if err == nil {
			err = ownThrough(f, uid, gid)
		}
		if err == nil {
			err = f.Chmod(0o600)
		}
		_ = f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// readTextFile is Python's Path.read_text(): UTF-8 with universal newlines.
// Root runs migrate-access-db, so the file is read through openNoFollow and
// its description (owner, mode) comes from the same descriptor.
func readTextFile(path string) (string, fs.FileInfo, error) {
	f, err := openNoFollow(path, "env file")
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return "", nil, err
	}
	text, err := decodeText(path, data)
	return text, info, err
}

func decodeText(path string, data []byte) (string, error) {
	if !utf8.Valid(data) {
		return "", fmt.Errorf("%s is not valid UTF-8", path)
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n"), nil
}

// splitLinesKeepEnds is Python's str.splitlines(keepends=True) for text that
// has already been through universal-newline translation.
func splitLinesKeepEnds(text string) []string {
	var lines []string
	start := 0
	for i, r := range text {
		switch r {
		case '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', ' ', ' ':
			end := i + utf8.RuneLen(r)
			lines = append(lines, text[start:end])
			start = end
		}
	}
	if start < len(text) {
		lines = append(lines, text[start:])
	}
	return lines
}

// envFileAbsent reports whether there is no env file to read at path: nothing
// there, or something other than a regular file or a link (Python's
// is_file()). A link is not absent: readTextFile refuses it.
func envFileAbsent(path string) bool {
	info, err := os.Lstat(path)
	return err != nil || (!info.Mode().IsRegular() && info.Mode()&fs.ModeSymlink == 0)
}

func unquoteShellValue(value string) (string, bool) {
	parsed, err := shlexSplit(value)
	if err != nil || len(parsed) != 1 {
		return "", false
	}
	return parsed[0], true
}

// ConfiguredAccessPath returns the last LENS_ACCESS_DB assignment in an env
// file ("", false when the file or the assignment is absent). An assignment
// that is not exactly one shell word is an error: guessing could migrate to
// the wrong place.
func ConfiguredAccessPath(envFile string) (string, bool, error) {
	if envFileAbsent(envFile) {
		return "", false, nil
	}
	text, _, err := readTextFile(envFile)
	if err != nil {
		return "", false, err
	}
	configured, found := "", false
	for _, line := range splitLinesKeepEnds(text) {
		match := accessDBAssignment.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		value, ok := unquoteShellValue(match[2])
		if !ok {
			return "", false, fmt.Errorf("invalid LENS_ACCESS_DB assignment in %s", envFile)
		}
		configured, found = value, true
	}
	return configured, found, nil
}

// RewriteLegacyEnvPath rewrites only Lens's generated legacy default
// (LENS_ACCESS_DB=<legacy>) to target, atomically and preserving the file's
// mode and owner; custom paths are left alone. True when the file changed.
// Root runs it: the env file is read without following a link, the new one
// is owned and moded through its descriptor, and only in a directory no
// other account can write, so nothing can swap the temporary file before
// the rename.
func RewriteLegacyEnvPath(envFile, legacy, target string) (bool, error) {
	if envFileAbsent(envFile) {
		return false, nil
	}
	text, info, err := readTextFile(envFile)
	if err != nil {
		return false, err
	}
	var b strings.Builder
	changed := false
	for _, line := range splitLinesKeepEnds(text) {
		if match := accessDBAssignment.FindStringSubmatch(line); match != nil {
			if value, ok := unquoteShellValue(match[2]); ok && value == legacy {
				line = match[1] + `"` + target + `"` + match[3]
				changed = true
			}
		}
		b.WriteString(line)
	}
	if !changed {
		return false, nil
	}
	dir := filepath.Dir(envFile)
	if err := onlyMineToWrite(dir); err != nil {
		return false, err
	}
	temp, err := os.CreateTemp(dir, "."+filepath.Base(envFile)+".*")
	if err != nil {
		return false, err
	}
	tempPath := temp.Name()
	defer func() { _ = temp.Close(); _ = os.Remove(tempPath) }()
	if _, err := io.WriteString(temp, b.String()); err != nil {
		return false, err
	}
	if err := temp.Chmod(info.Mode().Perm() | (info.Mode() & (fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky))); err != nil {
		return false, err
	}
	if u, g, ok := ownerOf(info); ok {
		if err := ownThrough(temp, u, g); err != nil {
			return false, err
		}
	}
	if err := temp.Sync(); err != nil {
		return false, err
	}
	if err := temp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tempPath, envFile); err != nil {
		return false, err
	}
	return true, syncDirectory(dir)
}

// pyPath is str(pathlib.PurePosixPath(p)): repeated slashes and "."
// components collapse and a trailing slash goes, but ".." is kept.
func pyPath(p string) string {
	if p == "" {
		return "."
	}
	prefix := ""
	switch {
	case strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///"):
		prefix = "//"
	case strings.HasPrefix(p, "/"):
		prefix = "/"
	}
	var parts []string
	for _, part := range strings.Split(p, "/") {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	out := prefix + strings.Join(parts, "/")
	if out == "" {
		return "."
	}
	return out
}

// MigrateAccessDBMain is `lens migrate-access-db --legacy PATH --target PATH
// --env-file PATH --owner USER`, run by bootstrap.sh and update.sh with the
// service stopped: it safely moves Lens's persistent access database out of
// the release tree. Idempotent: an existing target is only validated and
// re-owned; a custom LENS_ACCESS_DB is never moved or rewritten.
func MigrateAccessDBMain(args []string) int {
	return migrateMain(context.Background(), args, os.Stdout, os.Stderr)
}

func migrateMain(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	const usage = "usage: lens migrate-access-db [-h] --legacy LEGACY --target TARGET --env-file ENV_FILE --owner OWNER\n"
	values := map[string]string{}
	for rest := args; len(rest) > 0; {
		arg := rest[0]
		rest = rest[1:]
		name, value, hasValue := strings.Cut(arg, "=")
		switch name {
		case "-h", "--help":
			_, _ = fmt.Fprint(stdout, usage+"\nSafely move Lens's persistent access database out of the release tree.\n")
			return 0
		case "--legacy", "--target", "--env-file", "--owner":
			if !hasValue {
				if len(rest) == 0 {
					_, _ = fmt.Fprintf(stderr, "%slens migrate-access-db: error: argument %s: expected one argument\n", usage, name)
					return 2
				}
				value, rest = rest[0], rest[1:]
			}
			values[name] = value
		default:
			_, _ = fmt.Fprintf(stderr, "%slens migrate-access-db: error: unrecognized arguments: %s\n", usage, arg)
			return 2
		}
	}
	var missing []string
	for _, name := range []string{"--legacy", "--target", "--env-file", "--owner"} {
		if _, ok := values[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		_, _ = fmt.Fprintf(stderr, "%slens migrate-access-db: error: the following arguments are required: %s\n", usage, strings.Join(missing, ", "))
		return 2
	}
	legacy, target, envFile := pyPath(values["--legacy"]), pyPath(values["--target"]), pyPath(values["--env-file"])

	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "lens migrate-access-db: %v\n", err)
		return 1
	}
	account, err := user.Lookup(values["--owner"])
	if err != nil {
		return fail(err)
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		return fail(err)
	}
	gid, err := strconv.Atoi(account.Gid)
	if err != nil {
		return fail(err)
	}
	configured, found, err := ConfiguredAccessPath(envFile)
	if err != nil {
		return fail(err)
	}
	if found && configured != legacy && configured != target {
		_, _ = fmt.Fprintf(stdout, "custom LENS_ACCESS_DB preserved: %s\n", configured)
		return 0
	}
	migrated, err := MigrateAccessDatabase(ctx, legacy, target, uid, gid)
	if err != nil {
		return fail(err)
	}
	rewritten, err := RewriteLegacyEnvPath(envFile, legacy, target)
	if err != nil {
		return fail(err)
	}
	switch {
	case migrated:
		_, _ = fmt.Fprintf(stdout, "migrated Lens access database to %s\n", target)
	case pathExists(target):
		_, _ = fmt.Fprintf(stdout, "Lens access database ready at %s\n", target)
	default:
		_, _ = fmt.Fprintf(stdout, "Lens access database directory ready at %s\n", pyPath(filepath.Dir(target)))
	}
	if rewritten {
		_, _ = fmt.Fprintf(stdout, "updated LENS_ACCESS_DB in %s\n", envFile)
	}
	return 0
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
