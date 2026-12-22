// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ElcanoTek/lens/internal/apitoken"
	"github.com/ElcanoTek/lens/internal/auth"
	"github.com/ElcanoTek/lens/internal/migrate"
	"github.com/ElcanoTek/lens/internal/opscli"
	"github.com/ElcanoTek/lens/internal/runner"
	"github.com/ElcanoTek/lens/internal/trust"
)

// migrateDeps are the side effects of `lens internal migrate-access-db`;
// tests replace them.
type migrateDeps struct {
	geteuid func() int
	trusted func(string) error
	lookup  func(string) (runner.Account, error)
	// stage copies this verified binary where the service can execute it.
	stage func() (string, func(), error)
	run   func(ctx context.Context, user, home string, spec runner.Spec) (int, error)
	// setEnv writes root's .env (opscli.SetRootEnv).
	setEnv func(path, user string, values [][2]string) error
	// retireData retires <app>/data once .env names no database in it
	// (migrate.RetireData).
	retireData     func(app, state string, stdout io.Writer) error
	stdout, stderr io.Writer
}

func realMigrateDeps() migrateDeps {
	return migrateDeps{
		geteuid: os.Geteuid, trusted: trust.Check, lookup: runner.LookupAccount, stage: runner.StageSelf,
		run: func(ctx context.Context, user, home string, spec runner.Spec) (int, error) {
			return runner.New(user, home).Run(ctx, spec)
		},
		setEnv: opscli.SetRootEnv,
		retireData: func(app, state string, stdout io.Writer) error {
			return migrate.RetireData(app, state, 0, time.Now().UTC(), stdout)
		},
		stdout: os.Stdout, stderr: os.Stderr,
	}
}

func migrateAccessDBAsService(args []string) int {
	return realMigrateDeps().migrate(args)
}

// migrate is `lens internal migrate-access-db --app-dir DIR --state-dir DIR
// [--user USER]`, root's side of the access database migration on the new
// layout (F-127 redesign, R2, R6, R7). update.sh and bootstrap.sh call it
// from the binary they just verified or built, with the service stopped.
//
//   - Root makes the state directory (/var/lib/lens) when it is missing,
//     with mkdirat and fchown and nothing more, because the unit no longer
//     has systemd make it (no StateDirectory=). One that exists must be the
//     service's own directory; root never looks inside it.
//   - `lens migrate-access-db --keep-env` runs as the service through the
//     runner, from a copy of this binary in /run/lens-runner, so the
//     databases are opened, copied and checked with the service's rights.
//   - Root then reads .env itself (root's file on the new layout) and, when
//     it names the legacy default, writes its own constant target there. The
//     service's output is only passed on as text (R7).
//   - Last, the legacy data folder (<home>/data, where the access database
//     lived before /var/lib/lens) is retired into the home's root-only
//     .lens-retired once .env names no database in it: the database the
//     service uses is in the state directory by now. A later update purges
//     it after 14 days (migrate.RetireData, migrate.Purge).
func (d migrateDeps) migrate(args []string) int {
	fs := flag.NewFlagSet("lens internal migrate-access-db", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	appDir := fs.String("app-dir", "", "the Lens home (root-trusted)")
	stateDir := fs.String("state-dir", "", "the service's state directory (/var/lib/lens)")
	user := fs.String("user", opscli.ServiceUser(), "the service account")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *appDir == "" || *stateDir == "" {
		fmt.Fprintln(d.stderr, "usage: lens internal migrate-access-db --app-dir DIR --state-dir DIR [--user USER]")
		return 2
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(d.stderr, "lens internal migrate-access-db: "+format+"\n", a...)
		return 1
	}
	if d.geteuid() != 0 {
		return fail("needs root")
	}
	app, state := filepath.Clean(*appDir), filepath.Clean(*stateDir)
	if err := d.trusted(app); err != nil {
		return fail("%s is not on the new layout: %v", app, err)
	}
	if err := d.trusted(filepath.Dir(state)); err != nil {
		return fail("%v", err)
	}
	acct, err := d.lookup(*user)
	if err != nil {
		return fail("service account %q missing: %v", *user, err)
	}
	if acct.UID == 0 {
		return fail("the service account is root")
	}
	if err := makeStateDir(state, acct); err != nil {
		return fail("%v", err)
	}
	bin, cleanup, err := d.stage()
	if err != nil {
		return fail("cannot stage this binary for the service: %v", err)
	}
	defer cleanup()
	legacy, target, envFile := filepath.Join(app, "data", "access.db"), filepath.Join(state, "access.db"), filepath.Join(app, ".env")
	code, err := d.run(context.Background(), *user, app, runner.Spec{
		Binary: bin,
		Args: []string{"migrate-access-db", "--legacy", legacy, "--target", target,
			"--env-file", envFile, "--owner", *user, "--keep-env"},
		Stdout: d.stdout, Stderr: d.stderr, Timeout: 15 * time.Minute,
	})
	if err != nil {
		return fail("%v", err)
	}
	if code != 0 {
		return code
	}
	configured, found, err := auth.ConfiguredAccessPath(envFile)
	if err != nil {
		return fail("%v", err)
	}
	if found && configured == legacy {
		if err := d.setEnv(envFile, *user, [][2]string{{"LENS_ACCESS_DB", target}}); err != nil {
			return fail("%v", err)
		}
		fmt.Fprintf(d.stdout, "updated LENS_ACCESS_DB in %s\n", envFile)
	}
	if why, ok := d.confirmDataUnused(bin, *user, app); !ok {
		fmt.Fprintf(d.stdout, "kept %s: %s\n", filepath.Join(app, "data"), why)
		return 0
	}
	if err := d.retireData(app, state, d.stdout); err != nil {
		return fail("%v", err)
	}
	return 0
}

// dataInUseExit is `lens internal data-in-use`'s exit status for "a
// database is in the data folder".
const dataInUseExit = 3

// confirmDataUnused asks the service, through the runner, whether a
// database it would open resolves into <app>/data (dataInUseMain): the
// paths pass through what the service owns, so only the service resolves
// them (R6, R7). ok only on a clean "no"; anything else, a failure to ask
// included, keeps data, which costs nothing but disk.
func (d migrateDeps) confirmDataUnused(bin, user, app string) (why string, ok bool) {
	var out strings.Builder
	code, err := d.run(context.Background(), user, app, runner.Spec{
		Binary: bin, Args: []string{"internal", "data-in-use", "--app-dir", app},
		Stdout: &out, Stderr: d.stderr, Timeout: time.Minute, MaxOutput: 4096,
	})
	switch {
	case err != nil:
		return "could not ask the service where its databases are: " + err.Error(), false
	case code == dataInUseExit:
		return "the service says " + strings.TrimSpace(out.String()), false
	case code != 0:
		return fmt.Sprintf("could not ask the service where its databases are (exit %d)", code), false
	}
	return "", true
}

// dataInUseMain is `lens internal data-in-use --app-dir DIR`, run only as
// the service: exit 0 when no database Lens would open (LENS_ACCESS_DB,
// LENS_API_TOKEN_DB, or their defaults) resolves into DIR/data, 3 with the
// reason on stdout when one does, 1 on an error (migrate.DataInUse).
func dataInUseMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("lens internal data-in-use", flag.ContinueOnError)
	fs.SetOutput(stderr)
	appDir := fs.String("app-dir", "", "the Lens home")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *appDir == "" {
		fmt.Fprintln(stderr, "usage: lens internal data-in-use --app-dir DIR")
		return 2
	}
	if os.Geteuid() == 0 {
		fmt.Fprintln(stderr, "lens internal data-in-use runs as the service account, not root")
		return 2
	}
	why, err := migrate.DataInUse(filepath.Clean(*appDir), map[string]string{
		"LENS_ACCESS_DB": auth.DefaultAccessDBPath, "LENS_API_TOKEN_DB": apitoken.DefaultDBPath,
	})
	if err != nil {
		fmt.Fprintf(stderr, "lens internal data-in-use: %v\n", err)
		return 1
	}
	if why != "" {
		fmt.Fprintln(stdout, why)
		return dataInUseExit
	}
	return 0
}

// makeStateDir makes the service's state directory when it is missing:
// mkdirat in its root-trusted parent, then fchown of the new directory
// through a descriptor opened without following links, and nothing more (the
// service sets its mode). One that exists must be a real directory the
// service account owns; root never goes below it (R2). The parent has passed
// the root-trusted check, which follows only symlinks root owns, so its path
// is opened following links (/var/lib may be root's link to other storage):
// nobody but root can change where it leads.
func makeStateDir(path string, acct runner.Account) error {
	parent, err := unix.Open(filepath.Dir(path), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parent) }()
	name := filepath.Base(path)
	var st unix.Stat_t
	err = unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	switch {
	case err == nil:
		if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != acct.UID {
			return fmt.Errorf("%s exists but is not a directory the service account (uid %d) owns; move it aside first", path, acct.UID)
		}
		return nil
	case !errors.Is(err, unix.ENOENT):
		return err
	}
	if err := unix.Mkdirat(parent, name, 0o750); err != nil {
		return err
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	return unix.Fchown(fd, int(acct.UID), int(acct.GID))
}
