// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package migrate is `lens migrate-layout`: the one-time, out-of-band move of
// a box installed with `chown -R lens:lens /opt/lens` (the old layout) to the
// new one, where root and the service account never share a tree (F-127
// redesign, section 3 of the spec).
//
// The operator runs it as root from a release binary they downloaded and
// verified themselves, never from anything on the box. It works on the old
// tree only through the spec's R2 exceptions, and what it reads from that
// tree reaches root only as data:
//
//  1. Preflight, changing nothing the box runs: the paths are root-trusted,
//     no mount but the service's own FUSE mounts sits where things move, the
//     service account exists, and the new home is built beside the old one
//     (/opt/.lens-new-XXXXXX: one sealed layout-2 release, current, bin) with
//     a fresh root-only clone beside the old clone. Then the journal.
//  2. Stop and clear: the legacy unit is saved and removed, lens.service,
//     the service's user manager, crond, atd (and an old firecrawl.service)
//     are masked and stopped, lens.service's boot links removed by name,
//     linger is turned off, the service's crontab
//     and at jobs are retired, its session ended, every process of it and
//     its subordinate uids killed, and their FUSE mounts detached. Masks
//     survive a reboot; resume does all of it again first.
//  3. Swap: the new home and the old one trade places (RENAME_EXCHANGE),
//     and the old one becomes <home>.legacy-<stamp>, pinned by descriptor.
//  4. Root's side final: the CLI and motd from the release; the old clone
//     and every <home>.rollback.*, .staging.* and .deploybin.* retired; the
//     new clone renamed into place. From here every root command is new code.
//  5. Carry: each of managed-files, data, .local, .config and .cache that is
//     a directory the service owns is renamed into the new home; anything
//     else stays behind and an empty one is made.
//  6. Configuration: .env, .env.shared and config.json are read as data
//     (through the runner, or directly when root wrote them) and only the
//     allowlisted keys and fields are written back by root (R9).
//  7. The legacy top-level CLI files are copied, as the service, into
//     managed-files/legacy-cli/.
//  8. The state directory is made (or a foreign one retired) and the
//     access database migrated as the service.
//  9. The legacy home is retired.
//  10. Start: the release's unit is installed, the stop and clear undone as
//     the journal recorded it, podman's storage migrated and the retired
//     Firecrawl stack's leftovers removed from it (both as the service),
//     and Lens started and health-checked. Only then is the journal
//     retired.
//
// Every rename is journaled: its intent (with the inodes involved) before,
// its result after, both fsynced, so `--resume` can tell a rename that
// happened from one that did not after a crash or a reboot at any point. A
// failure after step 2 never goes back to the legacy tree: Lens stays
// stopped on the new layout with its data in place, and the operator fixes
// the cause and runs `lens migrate-layout --resume`.
package migrate

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ElcanoTek/lens/internal/dotenv"
	"github.com/ElcanoTek/lens/internal/release"
	"github.com/ElcanoTek/lens/internal/runner"
)

// Options are the paths and choices of one migration. Every path is root's
// own, from the operator's environment (R7), absolute and clean.
type Options struct {
	App      string // the Lens home, /opt/lens
	Src      string // the root-only clone, /opt/lens-src
	StateDir string // /var/lib/lens
	User     string // the service account, lens

	CLI        string // /usr/local/bin/lens
	Motd       string // /etc/motd
	UnitDir    string // /usr/local/lib/systemd/system
	EtcUnitDir string // /etc/systemd/system
	LingerDir  string // /var/lib/systemd/linger
	CronSpool  string // /var/spool/cron
	AtSpool    string // /var/spool/at
	DeployTmp  string // /run/lens-deploy: the deploy lock

	RepoURL    string
	Tag        string
	FromSource bool
	Resume     bool

	Stdout, Stderr io.Writer
}

// The service's top-level folders migration carries (set S), in order.
var carried = []string{"managed-files", "data", ".local", ".config", ".cache"}

// The legacy configuration files step 6 reads as data.
var configFiles = []string{".env", ".env.shared", "config.json"}

// maxConfig caps a carried configuration file.
const maxConfig = 1 << 20

// The units the stop and clear masks and stops. user@<uid>.service is added
// with the service's uid.
const (
	lensUnit      = "lens.service"
	firecrawlUnit = "firecrawl.service"
)

var (
	tagPattern = regexp.MustCompile(`^v[0-9]{4}\.[0-9]{2}\.[0-9]{2}\.[1-9][0-9]*$`)
	shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Migrator runs one migration.
type Migrator struct {
	o     Options
	h     Host
	j     *Journal
	store journalStore
	acct  runner.Account
	ids   serviceIDs
	// legacy is the pinned legacy home (-1 when not open).
	legacy int
	// writeConfig writes root's configuration files (opscli.WriteRootConfig
	// in production: an O_EXCL temp file, root:<gid> 0640, fsync, rename).
	writeConfig func(path string, data []byte, gid int) error
	// euid is the owner of what root writes (0; the test user in tests).
	euid int
}

// New returns a Migrator for o on h.
func New(o Options, h Host, writeConfig func(path string, data []byte, gid int) error) *Migrator {
	return &Migrator{o: o, h: h, legacy: -1, writeConfig: writeConfig, euid: os.Geteuid(),
		store: journalStore{dir: filepath.Join(filepath.Dir(o.App), ".lens-migrate"), uid: os.Geteuid()}}
}

func (m *Migrator) say(format string, a ...any) { fmt.Fprintf(m.o.Stdout, format+"\n", a...) }
func (m *Migrator) warn(format string, a ...any) {
	fmt.Fprintf(m.o.Stderr, "! "+format+"\n", a...)
}

// Run migrates, or with Resume carries on from the journal.
func (m *Migrator) Run() (err error) {
	release, err := lockDeploy(m.o.DeployTmp, m.euid)
	if err != nil {
		return err
	}
	defer release()
	defer func() {
		if m.legacy >= 0 {
			_ = unix.Close(m.legacy)
			m.legacy = -1
		}
	}()
	have, err := m.store.exists()
	if err != nil {
		return err
	}
	switch {
	case m.o.Resume && !have:
		return fmt.Errorf("no migration in progress (no journal in %s)", m.store.dir)
	case !m.o.Resume && have:
		return fmt.Errorf("a migration is in progress (journal in %s): run %s migrate-layout --resume", m.store.dir, m.self())
	}
	if m.o.Resume {
		if m.j, err = m.store.load(); err != nil {
			return err
		}
		m.o.App, m.o.Src, m.o.StateDir, m.o.User = m.j.App, m.j.Src, m.j.StateDir, m.j.User
		if err := m.account(); err != nil {
			return err
		}
		m.say("▸ Resuming the migration of %s to releases/%s (started %s, step %d of 10 done)", m.o.App, m.j.Release, m.j.Started, m.j.Step)
		if m.j.Step < 10 {
			m.say("▸ 2/10  Stopping and clearing everything of %s again", m.o.User)
			if err := m.stopAndClear(); err != nil {
				return m.stopped(err)
			}
			if err := m.j.reconcile(); err != nil {
				return m.stopped(err)
			}
			// A finished stop and clear is step 2 finished.
			if m.j.Step < 2 {
				m.j.Step = 2
			}
			if err := m.store.save(m.j); err != nil {
				return m.stopped(err)
			}
		}
	} else {
		if err := m.preflight(); err != nil {
			return err
		}
	}
	return m.continueFrom()
}

// stopped wraps a failure after the stop and clear: Lens stays stopped on
// whatever layout the journal reached, and resume is the way on.
func (m *Migrator) stopped(err error) error {
	return fmt.Errorf("%w\nLens is stopped. Fix the cause, then run as root: %s migrate-layout --resume", err, m.self())
}

// self is the running binary's path, for the resume hint: until step 5
// installs the new CLI, /usr/local/bin/lens is the old release, which has no
// migrate-layout.
func (m *Migrator) self() string {
	if path, _, _, err := m.h.Self(); err == nil && path != "" {
		return path
	}
	return "lens"
}

func (m *Migrator) continueFrom() error {
	steps := []struct {
		name string
		run  func() error
	}{
		{"Preflight", m.preflight},
		{"Stopping and clearing everything of the service account", m.stopAndClear},
		{"Swapping the new home into place", m.swap},
		{"Installing the CLI and motd, retiring the old clone", m.rootFinal},
		{"Carrying the service's folders", m.carry},
		{"Carrying the configuration", m.configure},
		{"Copying the legacy CLI files", m.cliFiles},
		{"Migrating the access database", m.accessDB},
		{"Retiring the legacy home", m.retireLegacy},
		{"Starting Lens", m.start},
	}
	for n := m.j.Step + 1; n <= len(steps); n++ {
		m.say("▸ %d/10  %s", n, steps[n-1].name)
		if n >= 3 {
			if err := m.pinLegacy(); err != nil {
				return m.stopped(err)
			}
		}
		if err := steps[n-1].run(); err != nil {
			if n >= 2 {
				return m.stopped(err)
			}
			return err
		}
		m.j.Step = n
		if err := m.store.save(m.j); err != nil {
			return m.stopped(err)
		}
		m.h.Crash(fmt.Sprintf("step %d done", n))
	}
	return m.finish()
}

// account looks up the service account and its subordinate uids.
func (m *Migrator) account() error {
	acct, err := m.h.Lookup(m.o.User)
	if err != nil {
		return fmt.Errorf("service account %q: %w", m.o.User, err)
	}
	if acct.UID == 0 {
		return fmt.Errorf("the service account %q is root", m.o.User)
	}
	subuid, _, err := m.h.SubIDs(acct.Name, acct.UID)
	if err != nil {
		return err
	}
	m.acct, m.ids = acct, serviceIDs{uid: acct.UID, subuid: subuid}
	return nil
}

func (m *Migrator) opt() string { return filepath.Dir(m.o.App) }

// resolvedPlaces spells each path with its parent's symlinks resolved, as
// mountinfo names mount points. The parents passed the trust check (every
// link on the way root's), so resolving them reads nothing the service
// controls; the last component is kept, since the home itself must not be
// a link (legacyHome refuses one).
func resolvedPlaces(paths []string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		dir, err := filepath.EvalSymlinks(filepath.Dir(p))
		if err != nil {
			return nil, fmt.Errorf("resolving %s: %w", filepath.Dir(p), err)
		}
		out = append(out, filepath.Join(dir, filepath.Base(p)))
	}
	return out, nil
}

// retiredDir is DIR/.lens-retired/<stamp> (root-only, made when missing):
// where migration moves what it retires under DIR, on DIR's filesystem.
func (m *Migrator) retiredDir(dir string) (string, error) {
	base := filepath.Join(dir, ".lens-retired")
	for _, d := range []string{base, filepath.Join(base, m.j.Stamp)} {
		if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		var st unix.Stat_t
		if err := unix.Lstat(d, &st); err != nil {
			return "", err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != m.euid {
			return "", fmt.Errorf("%s is not a directory of root's", d)
		}
		if err := os.Chmod(d, 0o700); err != nil { //nolint:gosec // a root-only directory
			return "", err
		}
	}
	return filepath.Join(base, m.j.Stamp), nil
}

// ── step 1: preflight ─────────────────────────────────────────────────────

func (m *Migrator) preflight() error {
	o := m.o
	if (o.Tag == "") == !o.FromSource {
		return errors.New("give exactly one of --tag vYYYY.MM.DD.N and --from-source")
	}
	if o.Tag != "" && !tagPattern.MatchString(o.Tag) {
		return fmt.Errorf("not a release tag: %q", o.Tag)
	}
	for _, p := range []string{o.App, o.Src, o.StateDir} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
			return fmt.Errorf("%q is not a clean absolute path", p)
		}
	}
	for _, d := range []string{m.opt(), filepath.Dir(o.Src), filepath.Dir(o.StateDir)} {
		if err := m.h.Trusted(d); err != nil {
			return fmt.Errorf("%s is not root-trusted: %w", d, err)
		}
	}
	if err := m.account(); err != nil {
		return err
	}
	data, err := m.h.Mountinfo()
	if err != nil {
		return err
	}
	mounts, err := parseMountinfo(data)
	if err != nil {
		return err
	}
	// mountinfo names mounts by their resolved paths, and a parent passes
	// the trust check through symlinks root owns (/opt to /srv/opt): every
	// place is checked as spelled and as resolved.
	spelled := []string{o.App, o.Src, o.StateDir}
	resolved, err := resolvedPlaces(spelled)
	if err != nil {
		return err
	}
	for _, set := range [][]string{spelled, resolved} {
		if err := guardedMounts(mounts, set[0], set[1], set[2], m.ids); err != nil {
			return err
		}
		if err := readThroughMounts(mounts, set[0], m.ids); err != nil {
			return err
		}
	}
	legacyID, err := m.legacyHome()
	if err != nil {
		return err
	}
	if _, err := m.stateDir("Nothing changed", "again"); err != nil {
		return err
	}
	if err := m.sweep(); err != nil {
		return err
	}

	now := m.h.Now().UTC()
	m.j = &Journal{Version: journalVersion, Started: now.Format(time.RFC3339), Stamp: now.Format("20060102T150405Z"),
		App: o.App, Src: o.Src, StateDir: o.StateDir, User: o.User, LegacyID: legacyID}
	m.j.Legacy = filepath.Base(o.App) + ".legacy-" + m.j.Stamp

	newSrc, sha, err := m.clone()
	if err != nil {
		return err
	}
	newHome, id, err := m.buildHome(newSrc, sha)
	if err != nil {
		_ = os.RemoveAll(newSrc)
		return err
	}
	if err := m.checkUnit(filepath.Join(newHome, "releases", id, "deploy", "lens-layout2.service")); err != nil {
		_ = os.RemoveAll(newHome)
		_ = os.RemoveAll(newSrc)
		return err
	}
	if err := m.checkCarriedEnv(newHome, id); err != nil {
		_ = os.RemoveAll(newHome)
		_ = os.RemoveAll(newSrc)
		return err
	}
	m.j.NewSrc, m.j.NewHome, m.j.Release, m.j.Commit, m.j.Step = newSrc, newHome, id, sha, 1
	if err := m.store.ensureDir(); err != nil {
		return err
	}
	if err := m.store.save(m.j); err != nil {
		return err
	}
	m.say("  staged releases/%s (%s) in %s", id, sha[:12], newHome)
	return nil
}

// envFilter is step 6's filter for this home, which it also recognises
// spelled through its parent's resolved symlinks.
func (m *Migrator) envFilter() envFilter {
	f := envFilter{app: m.o.App}
	if spelled, err := resolvedPlaces([]string{m.o.App}); err == nil {
		f.real = spelled[0]
	}
	return f
}

// checkUnit refuses, before anything changes, a home or service account the
// release's unit does not run Lens with. Step 10 installs that unit unchanged
// (as bootstrap and every update on the new layout do), so a box whose
// LENS_APP_DIR or LENS_APP_USER differs from it would be moved, then left with
// a Lens that cannot start, its legacy home already retired.
func (m *Migrator) checkUnit(path string) error {
	raw, err := readNoFollow(path, maxConfig)
	if err != nil {
		return err
	}
	group := strconv.FormatUint(uint64(m.acct.GID), 10)
	if g, err := user.LookupGroupId(group); err == nil {
		group = g.Name
	}
	want := map[string]string{
		"User": m.o.User, "Group": group, "WorkingDirectory": m.o.App,
		"EnvironmentFile": filepath.Join(m.o.App, ".env"), "ExecStart": filepath.Join(m.o.App, "bin", "lens"),
		"ReadWritePaths": m.o.App + " " + m.o.StateDir,
	}
	got := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if _, asked := want[k]; ok && asked {
			got[k] = v
		}
	}
	if exec, _, _ := strings.Cut(got["ExecStart"], " "); exec != "" {
		got["ExecStart"] = exec
	}
	var bad []string
	for _, k := range []string{"User", "Group", "WorkingDirectory", "EnvironmentFile", "ExecStart", "ReadWritePaths"} {
		if got[k] != want[k] {
			bad = append(bad, fmt.Sprintf("%s=%s, not %s", k, got[k], want[k]))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("the release's unit (deploy/lens-layout2.service) does not run Lens as %s in %s (%s): "+
			"migration, bootstrap and update install it unchanged, so the new layout supports only the home and "+
			"account it names; nothing changed", m.o.User, m.o.App, strings.Join(bad, "; "))
	}
	return nil
}

// checkCarriedEnv reads the legacy .env and .env.shared as the service, with
// the release just staged, and runs step 6's filter on them before anything
// changes: a file that does not parse, a value no form can carry, or a
// database setting migration would leave in a retired tree is refused here,
// while Lens still runs on the old layout and the box can be fixed the
// ordinary way. Step 6 checks again (the service could change its files
// until the stop).
//
// Root neither opens nor stats them here, not even a file root wrote: the
// service still runs and could put a FUSE mount over either at any moment,
// and root reaching it would hang on the service's daemon, outside the
// runner's timeout, before any journal exists. One the service cannot read
// is left to step 6, which reads it as root (R2 exception d) only after
// step 2 has killed the service and detached its mounts.
func (m *Migrator) checkCarriedEnv(newHome, id string) error {
	bin := filepath.Join(newHome, "releases", id, "bin", "lens")
	for _, name := range []string{".env", ".env.shared"} {
		raw, found, _, err := m.exportConfig(filepath.Join(m.o.App, name), bin, newHome)
		if err != nil {
			return fmt.Errorf("reading %s as %s: %w. Nothing changed: if the service has mounted something over the home "+
				"or the file, unmount it (fusermount -u, as %s), then run migrate-layout --tag again",
				filepath.Join(m.o.App, name), m.o.User, err, m.o.User)
		}
		if !found {
			continue // step 6 says what is wrong with it, or reads it as root
		}
		_, ferr := m.envFilter().env(name, raw)
		path := filepath.Join(m.o.App, name)
		var de *dbPathError
		switch {
		case errors.As(ferr, &de):
			return fmt.Errorf("%s: %w. Nothing changed: move that database into %s as %s (it is carried whole), point %s at it "+
				"in %s, restart Lens, and run migrate-layout --tag again",
				path, de, filepath.Join(m.o.App, "managed-files"), m.o.User, de.Key, path)
		case ferr != nil:
			return fmt.Errorf("%s: %w. Nothing changed: fix %s (as %s), restart Lens, and run migrate-layout --tag again",
				path, ferr, path, m.o.User)
		}
	}
	return nil
}

// legacyHome checks the Lens home is the old layout: a real directory the
// service account owns, on its parent's filesystem.
func (m *Migrator) legacyHome() (FileID, error) {
	// Before step 2 the service could mount FUSE over the home at any
	// moment, so this stat must never wait on the service's daemon: statx
	// with AT_STATX_DONT_SYNC answers from the kernel's cache (FUSE sends
	// no request for it), and a mount root is refused by its own flag or
	// device, whatever its daemon would claim.
	var sx unix.Statx_t
	var parent unix.Stat_t
	if err := unix.Statx(unix.AT_FDCWD, m.o.App, unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_DONT_SYNC, unix.STATX_BASIC_STATS, &sx); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return FileID{}, fmt.Errorf("there is no %s to migrate; a fresh box is installed with bootstrap.sh", m.o.App)
		}
		return FileID{}, err
	}
	if err := unix.Stat(m.opt(), &parent); err != nil {
		return FileID{}, err
	}
	st := unix.Stat_t{Dev: unix.Mkdev(sx.Dev_major, sx.Dev_minor), Ino: sx.Ino, Uid: sx.Uid, Mode: uint32(sx.Mode)}
	switch {
	case sx.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT != 0 && sx.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0:
		return FileID{}, fmt.Errorf("%s is a mount point; migration swaps it by rename; nothing changed", m.o.App)
	case st.Mode&unix.S_IFMT != unix.S_IFDIR:
		return FileID{}, fmt.Errorf("%s is not a directory (a symlink or a file); nothing changed", m.o.App)
	case int(st.Uid) == m.h.RootUID():
		return FileID{}, fmt.Errorf("%s is root's: it is already on the new layout (or was made by hand); nothing to migrate", m.o.App)
	case st.Uid != m.acct.UID:
		return FileID{}, fmt.Errorf("%s belongs to uid %d, not the service account %s (uid %d); nothing changed", m.o.App, st.Uid, m.o.User, m.acct.UID)
	case st.Dev != parent.Dev:
		return FileID{}, fmt.Errorf("%s is on another filesystem than %s; migration swaps them by rename; nothing changed", m.o.App, m.opt())
	}
	return FileID{Dev: st.Dev, Ino: st.Ino}, nil
}

// sweep removes what a migration that died before writing its journal left:
// root's own .lens-new-* and .lens-src-new-* folders, which only root could
// make or enter. One that is not root-trusted all the way down stops here.
func (m *Migrator) sweep() error {
	for _, p := range []struct{ dir, prefix string }{{m.opt(), ".lens-new-"}, {filepath.Dir(m.o.Src), ".lens-src-new-"}} {
		entries, err := os.ReadDir(p.dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), p.prefix) {
				continue
			}
			path := filepath.Join(p.dir, e.Name())
			if err := m.h.TrustedTree(path); err != nil {
				return fmt.Errorf("%s is left from an earlier run but is not root's all the way down: %w; look at it and remove it by hand", path, err)
			}
			if err := os.RemoveAll(path); err != nil {
				return err
			}
		}
	}
	return nil
}

// clone makes the fresh root-only clone beside the old one and checks out
// the target: the tag, or with --from-source origin's default branch.
func (m *Migrator) clone() (dir, sha string, err error) {
	dir, err = os.MkdirTemp(filepath.Dir(m.o.Src), ".lens-src-new-")
	if err != nil {
		return "", "", err
	}
	fail := func(e error) (string, string, error) { _ = os.RemoveAll(dir); return "", "", e }
	if _, err := m.h.Git("", "clone", "--quiet", "--", m.o.RepoURL, dir); err != nil {
		return fail(fmt.Errorf("could not clone %s: %w", m.o.RepoURL, err))
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // the root-only clone
		return fail(err)
	}
	if err := m.h.TrustedTree(dir); err != nil {
		return fail(fmt.Errorf("the fresh clone %s is not root-only: %w", dir, err))
	}
	if m.o.Tag != "" {
		sha, err = m.h.Git(dir, "rev-parse", "--verify", "refs/tags/"+m.o.Tag+"^{commit}")
		if err != nil {
			return fail(fmt.Errorf("release tag %s is not in %s: %w", m.o.Tag, m.o.RepoURL, err))
		}
		if _, err := m.h.Git(dir, "checkout", "--quiet", "--detach", "refs/tags/"+m.o.Tag); err != nil {
			return fail(err)
		}
	} else if sha, err = m.h.Git(dir, "rev-parse", "--verify", "HEAD^{commit}"); err != nil {
		return fail(err)
	}
	if !shaPattern.MatchString(sha) {
		return fail(fmt.Errorf("not a commit: %q", sha))
	}
	if err := layoutMarker(dir); err != nil {
		return fail(fmt.Errorf("%s (%s) is not a layout-%s release: %w; nothing changed", m.target(), sha[:12], release.Layout, err))
	}
	return dir, sha, nil
}

func (m *Migrator) target() string {
	if m.o.Tag != "" {
		return m.o.Tag
	}
	return "origin's default branch"
}

// layoutMarker requires dir/deploy/layout to be a regular file saying 2.
func layoutMarker(dir string) error {
	raw, err := readNoFollow(filepath.Join(dir, release.LayoutFile), 64)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(raw)) != release.Layout {
		return fmt.Errorf("%s says %q", release.LayoutFile, strings.TrimSpace(string(raw)))
	}
	return nil
}

// readNoFollow reads a regular file of at most limit bytes without
// following a link or blocking on a FIFO.
func readNoFollow(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) //nolint:gosec // root's own tree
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

// buildHome builds the new home beside the old one: a root-only
// .lens-new-XXXXXX holding one sealed release, current, bin and
// .deployed-revision, then made 0755. With --tag the release's binary is
// this one (the operator verified it), which must say it is that tag's
// commit; with --from-source it is built in the clone.
func (m *Migrator) buildHome(clone, sha string) (home, id string, err error) {
	home, err = os.MkdirTemp(m.opt(), ".lens-new-")
	if err != nil {
		return "", "", err
	}
	fail := func(e error) (string, string, error) { _ = os.RemoveAll(home); return "", "", e }
	rels := filepath.Join(home, "releases")
	if err := os.Mkdir(rels, 0o755); err != nil { //nolint:gosec // a release-folder home: root's, read by all
		return fail(err)
	}
	work, err := os.MkdirTemp(rels, ".build-")
	if err != nil {
		return fail(err)
	}
	var binary string
	if m.o.Tag != "" {
		self, ver, commit, err := m.h.Self()
		if err != nil {
			return fail(err)
		}
		if "v"+ver != m.o.Tag || commit != sha {
			return fail(fmt.Errorf("this binary is %s (%s), not %s (%s): run the binary of the release you are migrating to; nothing changed",
				ver, shortSHA(commit), m.o.Tag, sha[:12]))
		}
		if err := m.h.Trusted(self); err != nil {
			return fail(fmt.Errorf("this binary (%s) is not root-trusted: keep it in a folder only root can write: %w", self, err))
		}
		binary, id = self, m.o.Tag
	} else {
		// The stamp is version.sh's, as bootstrap and update stamp a source
		// build: git describe's own form (v2026.12.21.1, or -3-g<sha> past
		// it) is one lens_release_older does not read as a version, so a
		// later update would skip its downgrade check.
		describe, err := m.h.Describe(clone)
		if err != nil {
			return fail(fmt.Errorf("could not read the clone's build identity; nothing changed: %w", err))
		}
		tree := filepath.Join(work, "tree")
		if err := m.h.Build(clone, tree, sha, describe); err != nil {
			return fail(fmt.Errorf("build failed: %w", err))
		}
		binary, id = filepath.Join(tree, "bin", "lens"), "src-"+sha[:12]+"-"+m.j.Stamp
	}
	if !release.ValidID(id) {
		return fail(fmt.Errorf("not a release id: %q", id))
	}
	if err := m.stage(home, id, clone, sha, binary); err != nil {
		return fail(err)
	}
	if m.o.Tag == "" {
		// Root runs the build only once it is a sealed release that
		// verifies (RunRoot refuses anything else), never from the tree.
		var out bytes.Buffer
		staged := filepath.Join(home, "releases", id, "bin", "lens")
		if err := m.h.RunRoot(&out, io.Discard, staged, "--version"); err != nil || !strings.Contains(out.String(), sha) {
			return fail(fmt.Errorf("the built bin/lens does not report %s (got %q): %w", sha[:12], runner.Sanitize(out.String()), err))
		}
	}
	if err := os.RemoveAll(work); err != nil {
		return fail(err)
	}
	for _, l := range [][2]string{{"releases/" + id, "current"}, {"current/bin", "bin"}} {
		if err := os.Symlink(l[0], filepath.Join(home, l[1])); err != nil {
			return fail(err)
		}
	}
	if err := writeFile(filepath.Join(home, ".deployed-revision"), []byte(sha+"\n"), 0o644); err != nil {
		return fail(err)
	}
	if err := os.Chmod(home, 0o755); err != nil { //nolint:gosec // the Lens home: root's, traversed by the service
		return fail(err)
	}
	return home, id, syncDir(m.opt())
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// stage makes releases/<id> in home: the binary, the clone's scripts/ and
// deploy/ and REVISION in a root-only .incoming-XXXXXX, sealed (internal/
// release refuses setuid files, links, specials and a release not marked
// layout 2), relabelled, renamed into place and verified.
func (m *Migrator) stage(home, id, clone, sha, binary string) error {
	rels := filepath.Join(home, "releases")
	in, err := os.MkdirTemp(rels, ".incoming-")
	if err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(in, "bin"), 0o755); err != nil { //nolint:gosec // a release folder
		return err
	}
	if err := copyFile(binary, filepath.Join(in, "bin", "lens"), 0o755); err != nil {
		return err
	}
	for _, d := range []string{"scripts", "deploy"} {
		if err := copyTree(filepath.Join(clone, d), filepath.Join(in, d)); err != nil {
			return err
		}
	}
	if err := writeFile(filepath.Join(in, "REVISION"), []byte(sha+"\n"), 0o644); err != nil {
		return err
	}
	if err := release.Seal(in); err != nil {
		return err
	}
	if err := m.h.Restorecon(true, in); err != nil {
		return err
	}
	dest := filepath.Join(rels, id)
	if err := os.Rename(in, dest); err != nil {
		return err
	}
	return m.h.VerifyRelease(dest)
}

// copyFile copies a regular file (not following a link) to a new file with
// mode, keeping setuid and setgid bits so the seal sees and refuses them.
func copyFile(src, dst string, mode fs.FileMode) error {
	in, err := os.OpenFile(src, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) //nolint:gosec // root's own trees
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600) //nolint:gosec // a fresh name in root's staging folder
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(mode | fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid))
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// copyTree copies a directory of directories and regular files, keeping
// their permission bits (and setuid/setgid, for the seal to refuse). A
// symlink or a special file stops it.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		fi, err := os.Lstat(path)
		if err != nil {
			return err
		}
		switch {
		case fi.IsDir():
			return os.Mkdir(target, fi.Mode().Perm()|0o700)
		case fi.Mode().IsRegular():
			mode := fi.Mode().Perm()
			if fi.Mode()&fs.ModeSetuid != 0 {
				mode |= fs.ModeSetuid
			}
			if fi.Mode()&fs.ModeSetgid != 0 {
				mode |= fs.ModeSetgid
			}
			return copyFile(path, target, mode)
		}
		return fmt.Errorf("%s is not a directory or a regular file", path)
	})
}

// writeFile writes a new file (O_EXCL) and fsyncs it.
func writeFile(path string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, mode) //nolint:gosec // a fresh name in root's tree
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// replaceFile writes data to a fresh temp name beside path and renames it
// over path, owned by root.
func (m *Migrator) replaceFile(path string, data []byte, mode fs.FileMode) error {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".lens-migrate-"+hex.EncodeToString(suffix[:]))
	if err := writeFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(filepath.Dir(path))
}

// ── step 2: stop and clear ────────────────────────────────────────────────

func (m *Migrator) units() []string {
	return []string{lensUnit, "user@" + strconv.FormatUint(uint64(m.acct.UID), 10) + ".service", "crond.service", "atd.service", firecrawlUnit}
}

func (m *Migrator) userUnit() string {
	return "user@" + strconv.FormatUint(uint64(m.acct.UID), 10) + ".service"
}

// showUnit is a unit's LoadState, ActiveState and UnitFileState.
func (m *Migrator) showUnit(name string) (UnitState, error) {
	out, err := m.h.Systemctl("show", "-p", "LoadState", "-p", "ActiveState", "-p", "UnitFileState", "--", name)
	if err != nil {
		return UnitState{}, err
	}
	u := UnitState{Name: name}
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "LoadState":
			u.Load = v
		case "ActiveState":
			u.Active = v
		case "UnitFileState":
			u.File = v
		}
	}
	if u.Load == "" || u.Active == "" {
		return UnitState{}, fmt.Errorf("systemctl show %s did not say its state", name)
	}
	return u, nil
}

// stopAndClear is step 2. The state it changes is recorded once, before any
// change, so step 10 puts back what was there; everything else is done
// again on every resume (masks and the retired spools survive a reboot, a
// process or a mount does not need to).
func (m *Migrator) stopAndClear() error {
	if len(m.j.Units) == 0 {
		for _, name := range m.units() {
			u, err := m.showUnit(name)
			if err != nil {
				return err
			}
			m.j.Units = append(m.j.Units, u)
		}
		_, err := os.Lstat(filepath.Join(m.o.LingerDir, m.o.User))
		m.j.Linger = err == nil
		for _, u := range m.j.Units {
			if u.Name == m.userUnit() {
				m.j.UserActive = u.Active == "active" || u.Active == "activating" || u.Active == "reloading"
			}
		}
		if err := m.store.save(m.j); err != nil {
			return err
		}
	}
	// The legacy unit (and an old firecrawl.service) in /etc/systemd/system:
	// saved into the journal directory, then removed, so the mask below is a
	// plain /dev/null link there and the legacy unit never starts again.
	for _, name := range []string{lensUnit, firecrawlUnit} {
		if err := m.saveEtcUnit(name); err != nil {
			return err
		}
	}
	for i, u := range m.j.Units {
		if u.Name == firecrawlUnit && u.Load == "not-found" && u.Saved == "" && u.LinkTarget == "" {
			continue // never there: nothing to mask
		}
		if _, err := m.h.Systemctl("mask", "--", u.Name); err != nil {
			return fmt.Errorf("could not mask %s: %w", u.Name, err)
		}
		m.h.Crash("masked " + m.j.Units[i].Name)
	}
	if _, err := m.h.Systemctl("daemon-reload"); err != nil {
		return err
	}
	for _, u := range m.j.Units {
		_, _ = m.h.Systemctl("stop", "--", u.Name)
	}
	for _, u := range m.j.Units {
		now, err := m.showUnit(u.Name)
		if err != nil {
			return err
		}
		if now.Active != "inactive" && now.Active != "failed" {
			return fmt.Errorf("%s is still %s after systemctl stop", u.Name, now.Active)
		}
	}
	// Stopped and masked: now its boot links go, so step 10's unmask leaves
	// nothing to start it at boot before it is healthy.
	if err := m.unlinkEnablement(lensUnit); err != nil {
		return err
	}
	m.h.Crash("unlinked " + lensUnit)
	// Linger off whenever it is on now, not only when the journal says it
	// was at the first run: one turned on since then would start the
	// service's user manager again. Step 10 restores the journal's value.
	lingerFlag := filepath.Join(m.o.LingerDir, m.o.User)
	if _, err := os.Lstat(lingerFlag); err == nil {
		if _, err := m.h.Loginctl("disable-linger", "--", m.o.User); err != nil {
			return fmt.Errorf("could not turn linger off for %s: %w", m.o.User, err)
		}
	}
	if _, err := os.Lstat(lingerFlag); err == nil {
		return fmt.Errorf("linger is still on for %s", m.o.User)
	}
	_, _ = m.h.Loginctl("terminate-user", "--", m.o.User)
	if err := m.killAll(); err != nil {
		return err
	}
	n, err := detachServiceFUSE(m.h.Mountinfo, m.h.Unmount, m.ids)
	if err != nil {
		return err
	}
	if n > 0 {
		m.say("  detached %d FUSE mount(s) of %s", n, m.o.User)
	}
	// A FUSE daemon that died with its mount is gone; anything the detach
	// shook loose is killed too.
	if err := m.killAll(); err != nil {
		return err
	}
	// Only now, with nothing of the service left to run crontab or at
	// (both setuid), is what it queued retired: stopping crond and atd
	// leaves their children and the service's other processes running.
	if err := m.retireSpools(); err != nil {
		return err
	}
	m.j.Cleared = true
	return m.store.save(m.j)
}

// unlinkEnablement removes what starts NAME at boot: its links in
// /etc/systemd/system/*.wants, *.requires and *.upholds (systemctl enable's
// links, wherever the unit file is: /etc, /usr/lib, /usr/local/lib, or
// linked in from elsewhere). The mask hides them, but step 10 unmasks
// lens.service before it is healthy, and unmask removes only links that
// point at the masked path, so one left would start Lens at boot after a
// power loss there, with the journal pending; step 10 enables lens.service
// once it is healthy. They are removed by name, as links in root's own
// folders, never through systemctl disable, which parses the unit file
// (on the old layout a link may lead to a file of the service's, whose
// [Install] Also= would name other units to disable, or a FIFO or FUSE file
// that never answers). Anything else by that name there is refused. It runs
// in step 2, which every --resume before step 10 is done runs again, so the
// link a resumed step 10's own enable left is gone before it unmasks too.
func (m *Migrator) unlinkEnablement(name string) error {
	var dirs []string
	for _, kind := range []string{"wants", "requires", "upholds"} {
		found, err := filepath.Glob(filepath.Join(m.o.EtcUnitDir, "*."+kind))
		if err != nil {
			return err
		}
		dirs = append(dirs, found...)
	}
	for _, dir := range dirs {
		di, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		link := filepath.Join(dir, name)
		fi, err := os.Lstat(link)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !di.IsDir() || fi.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s is not a link in a folder of /etc/systemd/system's; look at it by hand "+
				"(systemd would start %s at boot through it)", link, name)
		}
		if err := os.Remove(link); err != nil {
			return err
		}
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

// saveEtcUnit copies /etc/systemd/system/NAME into the journal directory and
// removes it; a mask (a link to /dev/null) is left. /etc is root's (T).
func (m *Migrator) saveEtcUnit(name string) error {
	path := filepath.Join(m.o.EtcUnitDir, name)
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var u *UnitState
	for i := range m.j.Units {
		if m.j.Units[i].Name == name {
			u = &m.j.Units[i]
		}
	}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			return err
		}
		if target == "/dev/null" {
			return nil
		}
		if u != nil && u.LinkTarget == "" {
			u.LinkTarget = target
		}
	case fi.Mode().IsRegular():
		raw, err := readNoFollow(path, maxConfig)
		if err != nil {
			return err
		}
		saved := name + ".legacy"
		if err := m.replaceFile(filepath.Join(m.store.dir, saved), raw, 0o600); err != nil {
			return err
		}
		if u != nil {
			u.Saved = saved
		}
	default:
		return fmt.Errorf("%s is neither a unit file nor a link; look at it by hand", path)
	}
	if err := m.store.save(m.j); err != nil {
		return err
	}
	m.h.Crash("saved " + name)
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDir(m.o.EtcUnitDir)
}

// retireSpools moves the service's crontab and its queued at jobs into a
// root-only retired folder on their filesystem. They are not restored.
func (m *Migrator) retireSpools() error {
	var moves [][2]string
	cron := filepath.Join(m.o.CronSpool, m.o.User)
	if _, err := os.Lstat(cron); err == nil {
		moves = append(moves, [2]string{cron, "cron-" + m.o.User})
	}
	if entries, err := os.ReadDir(m.o.AtSpool); err == nil {
		for _, e := range entries {
			var st unix.Stat_t
			p := filepath.Join(m.o.AtSpool, e.Name())
			if unix.Lstat(p, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG && st.Uid == m.acct.UID {
				moves = append(moves, [2]string{p, "at-" + e.Name()})
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(moves) == 0 {
		return nil
	}
	dir, err := m.retiredDir(filepath.Dir(m.o.CronSpool))
	if err != nil {
		return err
	}
	for _, mv := range moves {
		if err := os.Rename(mv[0], filepath.Join(dir, mv[1])); err != nil {
			return fmt.Errorf("could not retire %s: %w", mv[0], err)
		}
		m.j.note(fmt.Sprintf("retired %s's %s to %s (not restored)", m.o.User, mv[0], dir))
	}
	_ = syncDir(filepath.Dir(m.o.CronSpool))
	return m.store.save(m.j)
}

// killAll kills every process of the service account and its subordinate
// uids until none is left.
func (m *Migrator) killAll() error {
	for range 100 {
		procs, err := m.h.Processes()
		if err != nil {
			return err
		}
		left := 0
		for _, p := range procs {
			if !m.serviceProc(p) {
				continue
			}
			left++
			if err := m.h.Kill(p); err != nil {
				return fmt.Errorf("could not kill pid %d: %w", p.PID, err)
			}
		}
		if left == 0 {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("processes of %s keep running after SIGKILL", m.o.User)
}

func (m *Migrator) serviceProc(p Proc) bool {
	for _, u := range p.UIDs {
		if m.ids.owns(u) {
			return true
		}
	}
	return false
}

// ── renames ───────────────────────────────────────────────────────────────

// renameOnce journals and makes one rename: the intent (with the inodes it
// moves) fsynced before, the result after. A rename already journaled as done
// is not made again. fromFD and fromName say where the object is (fromFD
// AT_FDCWD with an absolute name, or the pinned legacy home); fromPath is
// the same place spelled for the journal.
func (m *Migrator) renameOnce(label string, fromFD int, fromName, fromPath, to string, exchange bool) error {
	if r := m.j.rename(label); r != nil && r.Done {
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstatat(fromFD, fromName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	rec := Rename{Label: label, From: fromPath, To: to, Moved: FileID{Dev: st.Dev, Ino: st.Ino}}
	flags := uint(unix.RENAME_NOREPLACE)
	if exchange {
		other, err := lstatID(to)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		rec.Exchange, rec.Other, flags = true, &other, unix.RENAME_EXCHANGE
	}
	kept := make([]Rename, 0, len(m.j.Renames)+1)
	for _, r := range m.j.Renames {
		if r.Label != label {
			kept = append(kept, r)
		}
	}
	m.j.Renames = append(kept, rec) //nolint:gocritic // kept is a fresh slice
	if err := m.store.save(m.j); err != nil {
		return err
	}
	m.h.Crash("before " + label)
	if err := unix.Renameat2(fromFD, fromName, unix.AT_FDCWD, to, flags); err != nil {
		return fmt.Errorf("%s: rename %s to %s: %w", label, fromPath, to, err)
	}
	if err := syncDir(filepath.Dir(to)); err != nil {
		return err
	}
	switch {
	case fromFD != unix.AT_FDCWD:
		// The source directory is the pinned legacy home: flush it through
		// the descriptor preflight verified, never by reopening its path.
		if err := unix.Fsync(fromFD); err != nil {
			return err
		}
	case filepath.Dir(fromPath) != filepath.Dir(to):
		if err := syncDir(filepath.Dir(fromPath)); err != nil {
			return err
		}
	}
	m.h.Crash("after " + label)
	m.j.rename(label).Done = true
	return m.store.save(m.j)
}

func (m *Migrator) renamed(label string) bool {
	r := m.j.rename(label)
	return r != nil && r.Done
}

// ── step 3: swap ──────────────────────────────────────────────────────────

// pinLegacy opens the legacy home by descriptor once the swap has started,
// and checks it is the inode preflight found.
func (m *Migrator) pinLegacy() error {
	if m.legacy >= 0 || m.renamed("retire:legacy") {
		return nil
	}
	var path string
	switch {
	case m.renamed("legacy"):
		path = filepath.Join(m.opt(), m.j.Legacy)
	case m.renamed("swap"):
		path = m.j.NewHome
	default:
		return nil // step 3 pins it itself
	}
	return m.openLegacy(path)
}

func (m *Migrator) openLegacy(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("opening the legacy home %s: %w", path, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return err
	}
	if (FileID{Dev: st.Dev, Ino: st.Ino}) != m.j.LegacyID || st.Uid != m.acct.UID {
		_ = unix.Close(fd)
		return fmt.Errorf("%s is not the legacy home preflight found (%s)", path, describeID(m.j.LegacyID))
	}
	m.legacy = fd
	return nil
}

func (m *Migrator) swap() error {
	if !m.renamed("swap") {
		data, err := m.h.Mountinfo()
		if err != nil {
			return err
		}
		mounts, err := parseMountinfo(data)
		if err != nil {
			return err
		}
		resolved, err := resolvedPlaces([]string{m.o.App})
		if err != nil {
			return err
		}
		for _, mt := range mounts {
			if mt.Point == m.o.App || mt.Point == resolved[0] {
				return fmt.Errorf("%s is a mount point (%s); nothing swapped", m.o.App, mt.FSType)
			}
		}
		if _, err := m.legacyHome(); err != nil {
			return err
		}
		if err := m.openLegacy(m.o.App); err != nil {
			return err
		}
		if err := m.renameOnce("swap", unix.AT_FDCWD, m.j.NewHome, m.j.NewHome, m.o.App, true); err != nil {
			return err
		}
	}
	return m.renameOnce("legacy", unix.AT_FDCWD, m.j.NewHome, m.j.NewHome, filepath.Join(m.opt(), m.j.Legacy), false)
}

// ── step 4: root's side final ─────────────────────────────────────────────

func (m *Migrator) releaseDir() string { return filepath.Join(m.o.App, "releases", m.j.Release) }
func (m *Migrator) releaseBin() string { return filepath.Join(m.releaseDir(), "bin", "lens") }

func (m *Migrator) rootFinal() error {
	if err := m.h.VerifyRelease(m.releaseDir()); err != nil {
		return err
	}
	if err := m.installCopy(m.releaseBin(), m.o.CLI, 0o755); err != nil {
		return fmt.Errorf("installing the CLI: %w", err)
	}
	relabel := []string{m.o.CLI}
	if _, err := os.Stat(filepath.Join(m.releaseDir(), "deploy", "motd")); err == nil {
		if err := m.installCopy(filepath.Join(m.releaseDir(), "deploy", "motd"), m.o.Motd, 0o644); err != nil {
			return fmt.Errorf("installing the motd: %w", err)
		}
		relabel = append(relabel, m.o.Motd)
	}
	if err := m.h.Restorecon(false, relabel...); err != nil {
		return err
	}
	m.h.Crash("cli installed")
	// The old clone and every snapshot or staging tree the old update.sh
	// left beside the home: retired by rename, never read.
	var retire []string
	if !m.renamed("clone") {
		if _, err := os.Lstat(m.o.Src); err == nil {
			retire = append(retire, m.o.Src)
		}
	}
	entries, err := os.ReadDir(m.opt())
	if err != nil {
		return err
	}
	base := filepath.Base(m.o.App)
	for _, e := range entries {
		for _, kind := range []string{".rollback.", ".staging.", ".deploybin."} {
			if strings.HasPrefix(e.Name(), base+kind) {
				retire = append(retire, filepath.Join(m.opt(), e.Name()))
			}
		}
	}
	sort.Strings(retire)
	for _, p := range retire {
		dir, err := m.retiredDir(filepath.Dir(p))
		if err != nil {
			return err
		}
		label := "retire:" + filepath.Base(p)
		if p == m.o.Src {
			label = "retire:old-clone"
		}
		if err := m.renameOnce(label, unix.AT_FDCWD, p, p, filepath.Join(dir, filepath.Base(p)), false); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(m.o.Src); err == nil && !m.renamed("clone") {
		return fmt.Errorf("%s is still there after retiring it", m.o.Src)
	}
	return m.renameOnce("clone", unix.AT_FDCWD, m.j.NewSrc, m.j.NewSrc, m.o.Src, false)
}

// installCopy installs a root-owned copy of src at dst: a temp name beside
// dst, renamed over it (a link at dst is replaced, never written through).
func (m *Migrator) installCopy(src, dst string, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil { //nolint:gosec // system directories
		return err
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(dst), "."+filepath.Base(dst)+".lens-migrate-"+hex.EncodeToString(suffix[:]))
	if err := copyFile(src, tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(filepath.Dir(dst))
}

// ── step 5: carry ─────────────────────────────────────────────────────────

func (m *Migrator) carry() error {
	appFD, err := unix.Open(m.o.App, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(appFD) }()
	legacyPath := filepath.Join(m.opt(), m.j.Legacy)
	for _, name := range carried {
		label := "carry:" + name
		if m.renamed(label) {
			continue
		}
		var st unix.Stat_t
		err := unix.Fstatat(m.legacy, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR && st.Uid == m.acct.UID {
			if err := m.renameOnce(label, m.legacy, name, filepath.Join(legacyPath, name), filepath.Join(m.o.App, name), false); err != nil {
				return err
			}
			continue
		}
		kind := "missing"
		switch {
		case err != nil && !errors.Is(err, unix.ENOENT):
			return err
		case err != nil:
		case st.Mode&unix.S_IFMT == unix.S_IFLNK:
			kind = "a symlink"
		case st.Mode&unix.S_IFMT != unix.S_IFDIR:
			kind = "not a directory"
		default:
			kind = fmt.Sprintf("a directory of uid %d, not %s's", st.Uid, m.o.User)
		}
		if err := makeServiceDir(appFD, name, m.acct, m.h.Crash); err != nil {
			return err
		}
		if kind != "missing" {
			m.j.note(fmt.Sprintf("%s in the legacy home was %s: left there (retired with it) and an empty one made", name, kind))
		}
		m.h.Crash("made " + name)
	}
	if err := syncDir(m.o.App); err != nil {
		return err
	}
	// Their modes are the service's to set: as the service, drop group and
	// other write from each.
	return m.service(false, "internal", "service-modes", "--home", m.o.App)
}

// makeServiceDir makes an empty top-level service folder in a directory of
// root's (the home, /var/lib), or leaves the service's own one there. It is
// made under a temporary name, given to the service through a descriptor
// opened without following a link (R2) and only then renamed into place, so
// an interruption never leaves a root-owned folder at the real name: what
// it can leave is the temporary one, empty, which the next run removes.
func makeServiceDir(parent int, name string, acct runner.Account, crash func(string)) error {
	var st unix.Stat_t
	err := unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		if st.Mode&unix.S_IFMT == unix.S_IFDIR && st.Uid == acct.UID {
			return nil
		}
		return fmt.Errorf("%s is there but is not the service's directory", name)
	}
	if !errors.Is(err, unix.ENOENT) {
		return err
	}
	tmp := "." + name + ".lens-new"
	switch err := unix.Fstatat(parent, tmp, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
	case err != nil:
		return err
	case st.Mode&unix.S_IFMT != unix.S_IFDIR || (st.Uid != 0 && st.Uid != acct.UID):
		return fmt.Errorf("%s is left from an earlier run but is not an empty folder of root's or the service's; remove it by hand", tmp)
	default:
		// Only root names things in this directory, and nothing of the
		// service runs (stop and clear): an earlier run's, removed only
		// when empty.
		if err := unix.Unlinkat(parent, tmp, unix.AT_REMOVEDIR); err != nil {
			return fmt.Errorf("removing %s left from an earlier run: %w", tmp, err)
		}
	}
	if err := unix.Mkdirat(parent, tmp, 0o750); err != nil {
		return err
	}
	crash("mkdir " + name)
	fd, err := unix.Openat(parent, tmp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	err = unix.Fchown(fd, int(acct.UID), int(acct.GID))
	_ = unix.Close(fd)
	if err != nil {
		return err
	}
	crash("chown " + name)
	if err := unix.Renameat2(parent, tmp, parent, name, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	return unix.Fsync(parent)
}

// service runs the release's lens as the service through the runner, its
// output passed on as text (R7). optional failures are reported, not fatal.
func (m *Migrator) service(optional bool, args ...string) error {
	code, err := m.h.RunService(context.Background(), m.o.User, m.o.App, runner.Spec{
		Binary: m.releaseBin(), Args: args, Stdout: m.o.Stdout, Stderr: m.o.Stderr, Timeout: 30 * time.Minute,
	})
	if err == nil && code != 0 {
		err = fmt.Errorf("lens %s exited %d as %s", strings.Join(args, " "), code, m.o.User)
	}
	if err != nil && optional {
		m.warn("%v", err)
		m.j.note(err.Error())
		return nil
	}
	return err
}

// envEditCommand is the command that rewrites a carried .env file in the
// new home, root's: lens env edit, which writes it root:lens 0640 by rename
// and drops a byte-order mark. Every problem resume finds in one (a key it
// does not carry, a bare key, a statement not in its form, the mark) is
// fixed in that editor, so the remedy is the same for each.
func envEditCommand(name, dst string) string {
	if name == ".env" {
		return "sudo lens env edit"
	}
	return "sudo lens env edit " + dst
}

// checkWrittenEnv checks a .env or .env.shared already written in the new
// home (by an earlier run, or by the operator after step 6 stopped): it
// parses, and its database settings are what step 6 would have written. A
// path left under the home outside managed-files/ would stay in a retired
// tree, and the legacy default spelled any other way (data/access.db) is
// read by step 8 as a custom path, so the database is never moved to
// /var/lib/lens.
func (m *Migrator) checkWrittenEnv(name, dst string) error {
	how := envEditCommand(name, dst)
	if err := m.checkWrittenOwner(dst, how); err != nil {
		return err
	}
	raw, err := readNoFollow(dst, maxConfig)
	if err != nil {
		return err
	}
	// Lens's dotenv skips a leading byte-order mark; systemd and the access
	// database step read it as part of the first key, which they would then
	// not see (step 8 would move the database and leave the setting).
	if bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")) {
		return fmt.Errorf("%s starts with a byte-order mark, which systemd and the access database step read as part of "+
			"the first key; save it without one with: %s, then run migrate-layout --resume", dst, how)
	}
	pairs, err := parseEnv(raw)
	if err != nil {
		return fmt.Errorf("%s does not parse: %w; fix it with: %s", dst, err, how)
	}
	// Each statement as step 6 writes one: a key Lens's service reads, and
	// the value in a form systemd, the shell and Lens all read as the same
	// bytes (portableStatement). Only the key and line are named: a value
	// may be a secret.
	for _, b := range dotenv.ParseBindings(string(raw)) {
		if b.Key == nil {
			continue
		}
		key, at := safeName(*b.Key), fmt.Sprintf("%s line %d", dst, b.Original.Line)
		switch {
		case !inList(*b.Key, CarriedEnvKeys):
			return fmt.Errorf("%s sets %s, which is not a service setting migration writes; remove it with: %s, "+
				"then run migrate-layout --resume (set it after the migration if Lens needs it)", at, key, how)
		case b.Value == nil:
			return fmt.Errorf("%s: %s has no value (no =); fix it with: %s, then run migrate-layout --resume", at, key, how)
		case name == ".env.shared" && dbKey(*b.Key):
			return fmt.Errorf("%s sets %s, which migration does not write to .env.shared (%s); remove it with: %s, "+
				"then run migrate-layout --resume (set it in %s if Lens needs it)", at, key, sharedDBReason, how,
				filepath.Join(filepath.Dir(dst), ".env"))
		}
		if _, ok := envLine(*b.Key, *b.Value); !ok {
			return fmt.Errorf("%s: %w; change the value with: %s, then run migrate-layout --resume", at, &unwritableError{Key: key}, how)
		}
		if !portableStatement(b.Original.String, *b.Key, *b.Value) {
			return fmt.Errorf("%s: %s is not written the way migration writes it, so systemd, the shell and Lens could each "+
				"read a different value. Write it as %s='value' (%s=\"value\" for a value with a single quote): no spaces "+
				"around =, no export, nothing after the value; fix it with: %s, then run migrate-layout --resume", at, key, key, key, how)
		}
	}
	f := m.envFilter()
	for _, p := range pairs {
		if (p.Key != "LENS_ACCESS_DB" && p.Key != "LENS_API_TOKEN_DB") || p.Value == nil {
			continue
		}
		v, err := f.dbPath(p.Key, *p.Value)
		if err != nil {
			return fmt.Errorf("%s: %w; point it outside the home or into %s (as %s, move the database there first) with: %s, "+
				"then run migrate-layout --resume", dst, err, filepath.Join(m.o.App, "managed-files"), m.o.User, how)
		}
		if v != *p.Value {
			return fmt.Errorf("%s sets %s=%s; write it as %s=%s (the form the access database step reads) with: %s, "+
				"then run migrate-layout --resume", dst, p.Key, *p.Value, p.Key, v, how)
		}
	}
	return nil
}

// checkWrittenOwner holds a configuration file already in the new home to
// the owner and mode step 6 gives the files it writes: a regular file of
// root's (the writer's), in the service's group, 0640, one link. The
// service reads it through its group; anything else could be changed by
// someone else or not read by the service at all.
func (m *Migrator) checkWrittenOwner(dst, how string) error {
	var st unix.Stat_t
	if err := unix.Lstat(dst, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		// lens env edit and lens config edit refuse a link (and read
		// nothing else but a file), so it is moved aside; step 6 then
		// writes the file from the old home's, as on a first run.
		return fmt.Errorf("%s is not a file (a link, folder or other special file), which migration does not write; "+
			"move it aside with: sudo mv -- %s %s.aside, then run migrate-layout --resume", dst, dst, dst)
	}
	if int(st.Uid) != os.Geteuid() || st.Gid != m.acct.GID ||
		st.Mode&0o7777 != 0o640 || st.Nlink != 1 {
		return fmt.Errorf("%s is not a file of root's in group %s with mode 0640 and one link (it is uid %d, gid %d, "+
			"mode %06o, %d links), as migration writes it; write it with: %s (which sets both), then run migrate-layout --resume",
			dst, m.o.User, st.Uid, st.Gid, st.Mode, st.Nlink, how)
	}
	return nil
}

// portableStatement reports whether text, one statement as a .env holds it,
// is written so systemd's EnvironmentFile, POSIX shell words and Lens's
// dotenv read key and value alike: exactly envLine's form, or KEY=value
// unquoted for a value of characters none of them treats specially.
// Leading blank lines and indentation are allowed; nothing may follow the
// value but the line's end.
func portableStatement(text, key, value string) bool {
	text = strings.TrimLeft(text, " \t\n")
	text = strings.TrimSuffix(text, "\n")
	if line, ok := envLine(key, value); ok && text == strings.TrimSuffix(line, "\n") {
		return true
	}
	return text == key+"="+value && strings.Trim(value,
		"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_.,:/@%+=-") == ""
}

// ── step 6: configuration ─────────────────────────────────────────────────

func (m *Migrator) configure() error {
	gid := int(m.acct.GID)
	var rejected []string
	for _, name := range configFiles {
		dst := filepath.Join(m.o.App, name)
		_, statErr := os.Lstat(dst)
		written := statErr == nil
		raw, found, why, err := m.readLegacyConfig(name)
		if err != nil {
			return err
		}
		// What the legacy file held is listed whether or not it is written
		// now, so a resume after a crash lists it again.
		var f filtered
		var ferr error
		switch {
		case found && name == "config.json":
			f, ferr = configJSON(raw)
		case found:
			f, ferr = m.envFilter().env(name, raw)
		case why != "missing":
			rejected = append(rejected, name+": the whole file ("+why+")")
		}
		var de *dbPathError
		switch {
		case ferr == nil:
			rejected = append(rejected, f.rejected...)
		case errors.As(ferr, &de) && written:
			rejected = append(rejected, name+": the whole file ("+de.Key+" pointed into the legacy home; "+dst+" was written by hand)")
		case written:
			rejected = append(rejected, name+": the whole file ("+safeName(ferr.Error())+"; "+dst+" was written by hand)")
		case name == ".env.shared" && !errors.As(ferr, &de):
			// Preflight refused this; the service changed the file after.
			// .env.shared is optional: rather than stop on it (it can no
			// longer be fixed where it is read from), it is not carried.
			rejected = append(rejected, name+": the whole file ("+safeName(ferr.Error())+")")
			m.j.note(name + " was not carried (" + safeName(ferr.Error()) + "); if Lens needs its settings, write " + dst +
				" with: " + envEditCommand(name, dst))
			ferr, found = nil, false
		}
		if written {
			// Written by an earlier run, or by the operator (lens env edit,
			// lens config edit) after one stopped here: never rewritten,
			// but held to what step 6 would have written.
			if name == "config.json" {
				if err := m.checkWrittenOwner(dst, "sudo lens config edit"); err != nil {
					return err
				}
			} else if err := m.checkWrittenEnv(name, dst); err != nil {
				return err
			}
			continue
		}
		if !found {
			if name == ".env" {
				return fmt.Errorf("no usable .env to carry from the legacy home (%s); write one with: sudo lens env edit", why)
			}
			continue
		}
		if errors.As(ferr, &de) {
			// Past the swap the legacy file can no longer be fixed where it
			// is read from: the database moves as the service into the
			// carried managed-files/, and the operator writes the new file.
			// It is where step 5 left it: data/, .local/, .config/ and
			// .cache/ were carried into the new home, the rest stayed in the
			// legacy one.
			rel, _ := filepath.Rel(m.o.App, de.Resolved)
			from := filepath.Join(m.opt(), m.j.Legacy, rel)
			if top, _, _ := strings.Cut(rel, string(filepath.Separator)); slices.Contains(carried, top) {
				from = filepath.Join(m.o.App, rel)
			}
			into := filepath.Join(m.o.App, "managed-files")
			how := envEditCommand(name, dst)
			return fmt.Errorf("%w. Move it as %s (sudo -u %s mv %s %s/), write %s with %s pointing there (%s), "+
				"and run migrate-layout --resume", de, m.o.User, m.o.User, from, into, dst, de.Key, how)
		}
		if ferr != nil {
			if name == ".env" {
				return fmt.Errorf("%w; write one with: sudo lens env edit", ferr)
			}
			return ferr
		}
		if name == "config.json" && len(f.data) <= 3 {
			continue // nothing carried: the defaults
		}
		if err := m.writeConfig(dst, f.data, gid); err != nil {
			return fmt.Errorf("writing %s: %w", dst, err)
		}
		m.h.Crash("wrote " + name)
	}
	if len(rejected) > 0 {
		text := "# What lens migrate-layout did not carry from the legacy home (" + m.j.Legacy + ", retired in " +
			filepath.Join(m.opt(), ".lens-retired", m.j.Stamp) + "). For review; nothing reads this file.\n" +
			strings.Join(rejected, "\n") + "\n"
		if err := m.replaceFile(filepath.Join(m.o.App, ".env.rejected"), []byte(text), 0o600); err != nil {
			return err
		}
		m.j.note(fmt.Sprintf("%d setting(s) were not carried; see %s", len(rejected), filepath.Join(m.o.App, ".env.rejected")))
	}
	return nil
}

// readLegacyConfig reads one legacy configuration file as data. A file root
// wrote (a regular file owned by root, one link, no group or other write) is
// read through the pinned legacy home (R2 exception d); any other is read by
// the service itself through the runner (lens internal export-config). found
// is false when there is nothing usable, with why.
func (m *Migrator) readLegacyConfig(name string) (data []byte, found bool, why string, err error) {
	return m.readConfigAt(m.legacy, filepath.Join(m.opt(), m.j.Legacy), name, m.releaseBin(), m.o.App)
}

// readConfigAt reads dir/name, dir being the legacy home pinned as dirFD:
// root itself for a file root wrote (exception d), else the service through
// the runner, running bin with home as its Lens home. Only step 6 calls it,
// once step 2 has killed the service and detached its FUSE mounts; before
// that every read goes through exportConfig.
func (m *Migrator) readConfigAt(dirFD int, dir, name, bin, home string) (data []byte, found bool, why string, err error) {
	var st unix.Stat_t
	err = unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil, false, "missing", nil
	}
	if err != nil {
		return nil, false, "", err
	}
	if rootWritten(st, m.h.RootUID()) {
		fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, false, "", err
		}
		f := os.NewFile(uintptr(fd), name)
		defer func() { _ = f.Close() }()
		var again unix.Stat_t
		if err := unix.Fstat(fd, &again); err != nil {
			return nil, false, "", err
		}
		if !rootWritten(again, m.h.RootUID()) || again.Ino != st.Ino || again.Dev != st.Dev {
			return nil, false, "it changed while being read", nil
		}
		// A FUSE file can claim any owner (the service's daemon would be
		// answering): never root-written.
		var fs unix.Statfs_t
		if err := unix.Fstatfs(fd, &fs); err != nil {
			return nil, false, "", err
		}
		if fs.Type == unix.FUSE_SUPER_MAGIC {
			return nil, false, "it is on FUSE", nil
		}
		raw, err := io.ReadAll(io.LimitReader(f, maxConfig+1))
		if err != nil {
			return nil, false, "", err
		}
		if len(raw) > maxConfig {
			return nil, false, "larger than 1 MiB", nil
		}
		return raw, true, "", nil
	}
	return m.exportConfig(filepath.Join(dir, name), bin, home)
}

// exportConfig reads path as the service, through the runner (lens internal
// export-config, running bin with home as its Lens home): root touches
// nothing at path. found is false when there is nothing usable, with why.
func (m *Migrator) exportConfig(path, bin, home string) (data []byte, found bool, why string, err error) {
	name := filepath.Base(path)
	var out, errb bytes.Buffer
	code, err := m.h.RunService(context.Background(), m.o.User, home, runner.Spec{
		Binary: bin, Args: []string{"internal", "export-config", "--", path},
		Stdout: &out, Stderr: &errb, Timeout: 2 * time.Minute, MaxOutput: 4 * maxConfig,
	})
	if err != nil {
		return nil, false, "", err
	}
	if code != 0 {
		return nil, false, "", fmt.Errorf("lens internal export-config %s exited %d: %s", name, code, strings.TrimSpace(errb.String()))
	}
	var ex Exported
	if err := json.Unmarshal(out.Bytes(), &ex); err != nil {
		return nil, false, "", fmt.Errorf("lens internal export-config %s printed no JSON: %w", name, err)
	}
	switch ex.State {
	case "ok":
		raw, err := base64.StdEncoding.DecodeString(ex.Data)
		if err != nil || len(raw) > maxConfig {
			return nil, false, "its export did not decode", nil
		}
		return raw, true, "", nil
	case "missing":
		return nil, false, "missing", nil
	default:
		return nil, false, "refused: " + safeName(ex.Reason), nil
	}
}

// rootWritten is a file root wrote: regular, owned by root, one link, no
// group or other write.
func rootWritten(st unix.Stat_t, rootUID int) bool {
	return st.Mode&unix.S_IFMT == unix.S_IFREG && int(st.Uid) == rootUID && st.Nlink == 1 && st.Mode&0o022 == 0
}

// Exported is what `lens internal export-config` prints: the file's bytes
// base64-encoded (so the runner's control-character filter cannot change
// them; root drops values with control characters itself), or why not.
type Exported struct {
	State  string `json:"state"` // ok, missing or refused
	Reason string `json:"reason,omitempty"`
	Data   string `json:"data,omitempty"`
}

// ── step 7: CLI files ─────────────────────────────────────────────────────

func (m *Migrator) cliFiles() error {
	return m.service(true, "internal", "copy-legacy-cli", "--from", filepath.Join(m.opt(), m.j.Legacy),
		"--to", filepath.Join(m.o.App, "managed-files", "legacy-cli"))
}

// ── step 8: access database ───────────────────────────────────────────────

func (m *Migrator) accessDB() error {
	parent := filepath.Dir(m.o.StateDir)
	if err := m.h.Trusted(parent); err != nil {
		return err
	}
	keep, err := m.stateDir("Lens stays stopped and masked", "--resume")
	switch {
	case err != nil:
		return err
	case !keep:
		dir, err := m.retiredDir(parent)
		if err != nil {
			return err
		}
		if err := m.renameOnce("retire:state", unix.AT_FDCWD, m.o.StateDir, m.o.StateDir, filepath.Join(dir, filepath.Base(m.o.StateDir)), false); err != nil {
			return err
		}
		m.j.note(fmt.Sprintf("%s was not a directory: retired to %s and a fresh one made", m.o.StateDir, dir))
	}
	pfd, err := unix.Open(parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(pfd) }()
	if err := makeServiceDir(pfd, filepath.Base(m.o.StateDir), m.acct, m.h.Crash); err != nil {
		return err
	}
	return m.h.RunRoot(m.o.Stdout, m.o.Stderr, m.releaseBin(), "internal", "migrate-access-db",
		"--app-dir", m.o.App, "--state-dir", m.o.StateDir, "--user", m.o.User)
}

// stateDir says what step 8 does with what is at the state directory's
// path: keep is true when there is nothing there or it is the service's own
// directory, false for a stray non-directory, which step 8 retires. A
// directory or a symbolic link that is not the service's own is an error:
// Lens's live access database may be in it (a box whose database already
// moved there, its owner changed since, say by podman unshare), and
// replacing it would have migrate-access-db seed the new one from the old
// home's copy, an older allowlist. stopped says what state the box is left
// in, and again how to carry on. The look is a statx that sends a FUSE
// daemon nothing, as legacyHome's: preflight runs it while the service is
// still up.
func (m *Migrator) stateDir(stopped, again string) (keep bool, err error) {
	var sx unix.Statx_t
	err = unix.Statx(unix.AT_FDCWD, m.o.StateDir, unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_DONT_SYNC,
		unix.STATX_TYPE|unix.STATX_UID, &sx)
	switch {
	case errors.Is(err, unix.ENOENT):
		return true, nil
	case err != nil:
		return false, err
	}
	switch uint32(sx.Mode) & unix.S_IFMT {
	case unix.S_IFDIR:
		if sx.Uid == m.acct.UID {
			return true, nil
		}
		return false, fmt.Errorf("%s is a directory owned by uid %d, not %s's, and may hold Lens's live access database, "+
			"so migration will not replace it. %s. Look at what it holds (sudo ls -la %s): if it is Lens's, give it to "+
			"the service (sudo chown -hR %s: %s; -h and -R follow no link); if nothing in it is Lens's, move it aside "+
			"(sudo mv %s %s.old). Then run migrate-layout %s",
			m.o.StateDir, sx.Uid, m.o.User, stopped, m.o.StateDir, m.o.User, m.o.StateDir, m.o.StateDir, m.o.StateDir, again)
	case unix.S_IFLNK:
		return false, fmt.Errorf("%s is a symbolic link and may lead to Lens's live access database, so migration will not "+
			"replace it. %s. Put the directory it names there instead (as %s's), or remove the link if nothing behind it "+
			"is Lens's, then run migrate-layout %s", m.o.StateDir, stopped, m.o.User, again)
	}
	return false, nil
}

// ── step 9: retire the legacy home ────────────────────────────────────────

func (m *Migrator) retireLegacy() error {
	dir, err := m.retiredDir(m.opt())
	if err != nil {
		return err
	}
	if m.legacy >= 0 {
		_ = unix.Close(m.legacy)
		m.legacy = -1
	}
	from := filepath.Join(m.opt(), m.j.Legacy)
	return m.renameOnce("retire:legacy", unix.AT_FDCWD, from, from, filepath.Join(dir, m.j.Legacy), false)
}

// ── step 10: start ────────────────────────────────────────────────────────

func (m *Migrator) start() error {
	if err := m.h.VerifyRelease(m.releaseDir()); err != nil {
		return err
	}
	unit := filepath.Join(m.o.UnitDir, lensUnit)
	if err := m.installCopy(filepath.Join(m.releaseDir(), "deploy", "lens-layout2.service"), unit, 0o644); err != nil {
		return fmt.Errorf("installing the unit: %w", err)
	}
	if err := m.h.Restorecon(false, unit); err != nil {
		return err
	}
	// From the first unmask on, a failure stops lens.service and masks it
	// again: until the journal is retired neither a reboot nor lens start
	// may bring up a Lens the migration has not finished with. Resume masks
	// and unmasks the rest again.
	fail := func(err error) error {
		_, _ = m.h.Systemctl("stop", "--", lensUnit)
		if _, merr := m.h.Systemctl("mask", "--", lensUnit); merr != nil {
			err = fmt.Errorf("%w; masking lens.service again failed too: %w", err, merr)
		}
		_, _ = m.h.Systemctl("daemon-reload")
		return err
	}
	// Undo the stop and clear as recorded: unmask what was not masked
	// before (firecrawl, retired from Lens, stays masked), linger, crond and
	// atd, the user manager, and podman's migration, all while lens.service
	// stays masked, so an interruption here (podman can take minutes) leaves
	// nothing that starts Lens.
	for _, u := range m.j.Units {
		if u.Name == firecrawlUnit || u.Name == lensUnit || u.File == "masked" {
			continue
		}
		if _, err := m.h.Systemctl("unmask", "--", u.Name); err != nil {
			return fail(fmt.Errorf("could not unmask %s: %w", u.Name, err))
		}
	}
	if _, err := m.h.Systemctl("daemon-reload"); err != nil {
		return fail(err)
	}
	if m.j.Linger {
		if _, err := m.h.Loginctl("enable-linger", "--", m.o.User); err != nil {
			m.warn("could not turn linger back on for %s: %v", m.o.User, err)
		}
	}
	for _, u := range m.j.Units {
		if (u.Name == "crond.service" || u.Name == "atd.service") && u.Active == "active" {
			if _, err := m.h.Systemctl("start", "--", u.Name); err != nil {
				m.warn("could not start %s again: %v", u.Name, err)
			}
		}
	}
	if m.j.UserActive || m.j.Linger {
		if _, err := m.h.Systemctl("start", "--", m.userUnit()); err != nil {
			m.warn("could not start %s: %v", m.userUnit(), err)
		}
	}
	switch ready, err := m.podmanReady(); {
	case err != nil:
		m.warn("podman system migrate as %s: %v", m.o.User, err)
	case ready:
		if err := m.podmanMigrate(); err != nil {
			m.warn("podman system migrate as %s: %v", m.o.User, err)
		}
		// What the retired Firecrawl stack left in the service's podman
		// storage came along with .local; remove it as the service.
		if err := m.removeFirecrawl(); err != nil {
			m.warn("removing the retired Firecrawl stack's containers, volumes, networks and images as %s: %v "+
				"(lens update tries again)", m.o.User, err)
		}
	}
	// Only now lens.service is unmasked, started and health-checked, and
	// enabled once healthy. Ctrl-C, a dropped SSH session (SIGHUP) or
	// SIGTERM from here on stops and masks it again like any failure,
	// instead of leaving it unmasked with the journal pending.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	interrupted := func() error {
		return fail(errors.New("interrupted; lens.service is stopped and masked again"))
	}
	if _, err := m.h.Systemctl("unmask", "--", lensUnit); err != nil {
		return fail(fmt.Errorf("could not unmask %s: %w", lensUnit, err))
	}
	if _, err := m.h.Systemctl("daemon-reload"); err != nil {
		return fail(err)
	}
	if _, err := m.h.Systemctl("start", "--", lensUnit); err != nil {
		return fail(fmt.Errorf("lens.service did not start: %w", err))
	}
	healthy := m.h.Health(ctx)
	if ctx.Err() != nil {
		return interrupted()
	}
	if !healthy {
		return fail(errors.New("lens.service did not answer /health; it is stopped and masked again (lens logs)"))
	}
	if _, err := m.h.Systemctl("enable", "--", lensUnit); err != nil {
		return fail(err)
	}
	if ctx.Err() != nil {
		return interrupted()
	}
	return nil
}

// podmanPath is where podmanReady looks for podman (the runner's own
// path; a variable so a test can point it at a path that cannot be read).
var podmanPath = runner.PodmanPath

// podmanReady reports whether podman can run for the service: podman is
// installed, the service has subordinate uids and gids, and its user
// manager runs (so /run/user/<uid> exists). A podman root cannot check is
// an error, never taken for absent.
func (m *Migrator) podmanReady() (bool, error) {
	subuid, subgid, err := m.h.SubIDs(m.acct.Name, m.acct.UID)
	if err != nil || len(subuid) == 0 || len(subgid) == 0 {
		return false, err
	}
	switch _, err := os.Stat(podmanPath); {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil // no podman: nothing to do
	case err != nil:
		return false, fmt.Errorf("checking for podman at %s: %w", podmanPath, err)
	}
	u, err := m.showUnit(m.userUnit())
	if err != nil || u.Active != "active" {
		return false, err
	}
	return true, nil
}

// podmanMigrate runs `podman system migrate` as the service through the
// runner (once podmanReady).
func (m *Migrator) podmanMigrate() error {
	return m.h.RunRoot(m.o.Stdout, m.o.Stderr, m.releaseBin(), "internal", "podman", "--app-dir", m.o.App,
		"--user", m.o.User, "--", "system", "migrate")
}

// removeFirecrawl removes, as the service through the runner (lens
// internal firecrawl), the containers, volumes, networks and images the
// retired Firecrawl stack left in the service's podman storage (once
// podmanReady). Root reads none of it.
func (m *Migrator) removeFirecrawl() error {
	return m.h.RunRoot(m.o.Stdout, m.o.Stderr, m.releaseBin(), "internal", "firecrawl", "--app-dir", m.o.App,
		"--user", m.o.User)
}

// finish retires the journal, now that Lens is healthy on the new layout.
func (m *Migrator) finish() error {
	dir, err := m.retiredDir(m.opt())
	if err != nil {
		return err
	}
	if err := os.Rename(m.store.dir, filepath.Join(dir, "lens-migrate")); err != nil {
		return err
	}
	_ = syncDir(m.opt())
	m.say("")
	m.say("✓ %s is on the new layout: releases/%s, healthy", m.o.App, m.j.Release)
	m.say("  The legacy home and everything retired are in %s (kept for a look; nothing reads them).", dir)
	for _, n := range m.j.Notes {
		m.say("  • %s", n)
	}
	return nil
}

// lockDeploy takes the deploy lock (<dir>/deploy.lock, which flock(1) in the
// deploy scripts takes too), in root's own 0700 directory.
func lockDeploy(dir string, uid int) (func(), error) {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != uid {
		return nil, fmt.Errorf("%s is not a directory this user owns", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // root's own lock directory
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "deploy.lock"), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, 0o600) //nolint:gosec // root's 0700 directory
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("another deploy (an update, a bootstrap or a migration) is running")
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
