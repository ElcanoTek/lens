// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package opscli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ElcanoTek/lens/internal/release"
	"github.com/ElcanoTek/lens/internal/runner"
)

// The F-127 redesign splits /opt/lens into root's set T and the service's
// set S. A box is on the new layout when its Lens home is root-trusted
// (internal/trust): owned by root, closed to everyone else, from / down.
// Only such a box takes the new paths in this file; every other box keeps
// the old behaviour until it is migrated.

// maxConfigBytes caps a configuration file root reads (.env, .env.shared,
// config.json).
const maxConfigBytes = 1 << 20

// NewLayout reports whether the Lens home is on the new layout.
func NewLayout() bool { return New().newLayout() }

// BrokenLayout is non-nil when the Lens home is root's and holds release
// folders but is not on the new layout (no current release, or a path that
// is not root-trusted): the scripts' lens_layout2_home exit 2. Neither
// layout's root steps may run there: the old ones would chown root's .env or
// write into the service's folders as root, and the new ones need a current
// release. Only this PR's scripts make release folders, so no other box is
// affected.
func BrokenLayout() error { return New().brokenLayout() }

func (c *CLI) brokenLayout() error { return c.brokenLayoutAt(c.appDir()) }

func (c *CLI) brokenLayoutAt(app string) error {
	if !c.ReleaseFolders(app) || c.newLayoutAt(app) {
		return nil
	}
	return fmt.Errorf("%s is root's and has release folders, but no current release on a root-trusted path "+
		"(current/bin/lens, every directory from / root's and closed); stopping before anything changes: "+
		"point current at a release that verifies (ln -sfnT releases/<id> %s/current) or fix the path's permissions",
		app, app)
}

// rootDecides reports whether this caller must re-run as root before it
// decides which layout the home is on: it is not root, and the home is root's
// (or closed to it). A home root owns is never an old-layout home whose
// commands an operator runs as themselves, and a caller who cannot see inside
// it (a 0750 root:lens home, say) would read either layout's markers as
// missing and take the wrong path; root sees them all.
func (c *CLI) rootDecides() bool {
	return c.Geteuid() != 0 && c.HomeIsRoots(c.appDir())
}

// homeIsRoots is the default HomeIsRoots.
func homeIsRoots(app string) bool {
	var st syscall.Stat_t
	if err := syscall.Stat(app, &st); err != nil {
		return errors.Is(err, fs.ErrPermission)
	}
	return st.Uid == 0
}

// refuseBroken prints BrokenLayout's reason and reports whether the command
// must stop.
func (c *CLI) refuseBroken(cmd string) bool {
	err := c.brokenLayout()
	if err == nil {
		return false
	}
	fmt.Fprintf(c.Stderr, "lens %s: %v\n", cmd, err)
	return true
}

// newLayout is the scripts' lens_new_layout: the home is root-trusted and
// holds release folders. A root-owned but empty home (made by hand, or a
// mounted volume) takes the old path, as in bootstrap and update.
func (c *CLI) newLayout() bool { return c.newLayoutAt(c.appDir()) }

func (c *CLI) newLayoutAt(app string) bool {
	return c.Trusted(app) == nil && c.ReleaseInstalled(app)
}

// RootRefusal is non-nil when root must not run a command in-process
// because a Lens home it acts on is on the new layout, or is a release home
// on neither layout (BrokenLayout): there the home and the service's files
// are reached only through the scripts and the runner. The homes asked about
// are LENS_APP_DIR, always, and each of homes: the one the command really
// uses (LENS_HOME, its working directory, a path it was given), which need
// not be LENS_APP_DIR. A directory in homes counts as a release home only
// when releases/ in it is a directory, so a root-owned working directory
// that happens to hold a file named current is no reason. Empty entries are
// skipped.
func RootRefusal(homes ...string) error { return New().rootRefusal(homes...) }

func (c *CLI) rootRefusal(homes ...string) error {
	app := c.appDir()
	seen := map[string]bool{}
	for i, h := range append([]string{app}, homes...) {
		if strings.TrimSpace(h) == "" {
			continue
		}
		h = filepath.Clean(h)
		if seen[h] {
			continue
		}
		seen[h] = true
		if c.newLayoutAt(h) {
			return fmt.Errorf("%s is a Lens home on the new layout", h)
		}
		if i > 0 && h != app {
			if fi, err := os.Lstat(filepath.Join(h, "releases")); err != nil || !fi.IsDir() {
				continue
			}
		}
		if err := c.brokenLayoutAt(h); err != nil {
			return err
		}
	}
	return nil
}

// currentRelease resolves app/current, a link only the scripts write
// (releases/<id>), and verifies that release folder whole: root-trusted from
// / down, every file in its MANIFEST with the sealed sum and mode, nothing
// else in it.
func currentRelease(app string) (string, error) {
	link := filepath.Join(app, "current")
	target, err := os.Readlink(link)
	if err != nil {
		return "", err
	}
	id, ok := strings.CutPrefix(target, "releases/")
	if !ok || !release.ValidID(id) {
		return "", fmt.Errorf("%s points at %q, not a release folder", link, target)
	}
	dir := filepath.Join(app, "releases", id)
	if err := release.Verify(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// releaseFolders reports whether app is root's and holds release folders
// (releases/, or a current or previous entry), whatever state they are in.
func releaseFolders(app string) bool {
	var st syscall.Stat_t
	if err := syscall.Stat(app, &st); err != nil || st.Uid != 0 {
		return false
	}
	for _, name := range []string{"releases", "current", "previous"} {
		if _, err := os.Lstat(filepath.Join(app, name)); err == nil {
			return true
		}
	}
	return false
}

// releaseInstalled is the scripts' lens_l2_installed: app/current is a
// symlink and app/current/bin/lens an executable regular file.
func releaseInstalled(app string) bool {
	if fi, err := os.Lstat(filepath.Join(app, "current")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return false
	}
	fi, err := os.Stat(filepath.Join(app, "current", "bin", "lens"))
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

// readConfig reads the configuration file at path without following a
// symlink in its place or blocking on a FIFO, only when it is a regular file
// no larger than maxConfigBytes. A missing file is (nil, nil) when
// missingOK.
func readConfig(path string, missingOK bool) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // opened without following links
	if missingOK && errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("refusing %s: it is a symlink", path)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing %s: not a regular file", path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err == nil && len(raw) > maxConfigBytes {
		err = fmt.Errorf("refusing %s: larger than %d bytes", path, maxConfigBytes)
	}
	return raw, err
}

// writeRootConfig replaces the configuration file at path with data, the one
// way root writes configuration on the new layout (R9): into an O_EXCL
// temporary file in the same directory, then fchown root:<gid>, fchmod 0640,
// fsync, rename over path, fsync the directory. The directory must be
// root-trusted, so nobody else can see, swap or pre-create the temporary
// name, and the rename replaces whatever stood at path (a symlink included)
// without following it. The service reads the file through its group.
func (c *CLI) writeRootConfig(path string, data []byte, gid int) error {
	dir := filepath.Dir(path)
	if err := c.Trusted(dir); err != nil {
		return fmt.Errorf("refusing to write %s: %w", path, err)
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+filepath.Base(path)+".tmp-"+hex.EncodeToString(suffix[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // fresh name in a root-trusted directory
	if err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := c.Fchown(f, 0, gid); err != nil {
		return err
	}
	if err := f.Chmod(0o640); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	done = true
	d, err := os.Open(dir) //nolint:gosec // root-trusted directory
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// serviceGID is the service account's primary group, which reads root's
// configuration files.
func (c *CLI) serviceGID() (int, error) {
	name := c.serviceUser()
	_, gid, err := c.LookupUser(name)
	if err != nil {
		return 0, fmt.Errorf("service account %q missing: %w", name, err)
	}
	return gid, nil
}

// deployTmpFile makes an empty 0600 file in root's deploy directory
// (/run/lens-deploy, root:root 0700): the only place root keeps a temporary
// copy, never the shared /tmp.
func (c *CLI) deployTmpFile(pattern string) (*os.File, error) {
	dir := c.DeployTmp
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	var st syscall.Stat_t
	if err := syscall.Lstat(dir, &st); err != nil {
		return nil, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR || int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("%s is not a directory this user owns", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a directory: owner-only is 0700
		return nil, err
	}
	return os.CreateTemp(dir, pattern)
}

// ServiceCommand runs a command that acts on the service's files (lens token,
// lens access) on the new layout: a caller who is neither root nor the
// service re-runs `lens cmd args...` under sudo, root runs
// `lens internal cmd args...` as the service through the runner (R6), and the
// service account itself runs inProcess. A service account that is root is
// refused, whoever runs it. It returns (false, 0) on a box not
// on the new layout, which keeps the old path.
func ServiceCommand(cmd string, args []string, inProcess func() int) (bool, int) {
	return New().ServiceCommand(cmd, args, inProcess)
}

// ServiceCommand is the method form of the package-level ServiceCommand.
func (c *CLI) ServiceCommand(cmd string, args []string, inProcess func() int) (bool, int) {
	if c.rootDecides() {
		if uid, _, err := c.LookupUser(c.serviceUser()); err != nil || c.Geteuid() != uid {
			return true, c.reexecAsRoot(cmd, args)
		}
	}
	if c.refuseBroken(cmd) {
		return true, 1
	}
	if !c.newLayout() {
		return false, 0
	}
	name := c.serviceUser()
	uid, _, err := c.LookupUser(name)
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens: service account %q missing; run bootstrap.sh\n", name)
		return true, 1
	}
	// Root first: LENS_APP_USER crosses the sudo re-run, so the account
	// named may be root itself, and root is never the service account here
	// (the runner refuses a uid-0 account for the same reason).
	switch euid := c.Geteuid(); {
	case uid == 0:
		fmt.Fprintf(c.Stderr, "lens %s: the service account %q is root; set LENS_APP_USER to the service account\n", cmd, name)
		return true, 1
	case euid == 0:
	case euid == uid:
		return true, inProcess()
	default:
		return true, c.reexecAsRoot(cmd, args)
	}
	exe, err := c.Executable()
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens: cannot locate this binary: %v\n", err)
		return true, 1
	}
	code, err := c.RunAsService(context.Background(), runner.Spec{
		Binary: exe, Args: append([]string{"internal", cmd}, args...), Stdout: c.Stdout, Stderr: c.Stderr,
	})
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens %s: %v\n", cmd, err)
		return true, 1
	}
	return true, code
}

// runAsService is the production RunAsService: the runner for this install.
func (c *CLI) runAsService(ctx context.Context, spec runner.Spec) (int, error) {
	return runner.New(c.serviceUser(), c.appDir()).Run(ctx, spec)
}

// SetRootEnv merges key=value pairs into the .env at path, the way root
// writes configuration on the new layout (`lens env set`'s new-layout path),
// group-readable by the service account user (the account the caller
// selected, as the scripts' APP_USER; empty means LENS_APP_USER, else lens).
// path's directory must be root-trusted.
func SetRootEnv(path, user string, values [][2]string) error {
	return New().setRootEnvAs(path, user, values)
}

func (c *CLI) setRootEnvAs(path, user string, values [][2]string) error {
	as := *c
	if user != "" {
		getenv := c.Getenv
		as.Getenv = func(k string) string {
			if k == "LENS_APP_USER" {
				return user
			}
			return getenv(k)
		}
	}
	var stderr strings.Builder
	as.Stderr = &stderr
	if as.envSetRoot(path, values) != 0 {
		return errors.New(strings.TrimSpace(stderr.String()))
	}
	return nil
}
