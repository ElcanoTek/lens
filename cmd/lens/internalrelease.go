// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/ElcanoTek/lens/internal/opscli"
	"github.com/ElcanoTek/lens/internal/release"
	"github.com/ElcanoTek/lens/internal/runner"
	"github.com/ElcanoTek/lens/internal/trust"
)

// serviceDirs are the service's top-level folders in a new-layout Lens home
// (set S): its jobs, uploads and spool, and rootless podman's storage and
// configuration under HOME=<home>. Root makes each one empty when missing and
// never goes below it (R2).
var serviceDirs = []string{"managed-files", ".local", ".config", ".cache"}

// releaseVerb runs `lens internal release-seal DIR` or `release-verify DIR`
// (internal/release): exit 0 when it holds, 1 with the reason on stderr.
func releaseVerb(verb string, args []string, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) != 1 || !filepath.IsAbs(args[0]) {
		fmt.Fprintf(stderr, "usage: lens internal %s [--] /ABSOLUTE/DIR\n", verb)
		return 2
	}
	check := release.Verify
	if verb == "release-seal" {
		check = release.Seal
	}
	if err := check(args[0]); err != nil {
		fmt.Fprintf(stderr, "lens: %v\n", err)
		return 1
	}
	return 0
}

// homeDeps are the side effects of service-dirs, podman and firecrawl; tests replace
// them.
type homeDeps struct {
	geteuid func() int
	trusted func(string) error
	lookup  func(string) (runner.Account, error)
	run     func(ctx context.Context, user, home string, spec runner.Spec) (int, error)
	// executable is this binary's resolved path, which the runner accepts
	// only as a release's (or the home's) bin/lens.
	executable     func() (string, error)
	stdout, stderr io.Writer
}

func realHomeDeps() homeDeps {
	return homeDeps{
		geteuid: os.Geteuid, trusted: trust.Check, lookup: runner.LookupAccount,
		run: func(ctx context.Context, user, home string, spec runner.Spec) (int, error) {
			return runner.New(user, home).Run(ctx, spec)
		},
		executable: func() (string, error) {
			exe, err := os.Executable()
			if err != nil {
				return "", err
			}
			return filepath.EvalSymlinks(exe)
		},
		stdout: os.Stdout, stderr: os.Stderr,
	}
}

// homeFlags parses --app-dir and --user for a verb that acts on a
// new-layout home as root, and checks both.
func (d homeDeps) homeFlags(verb string, args []string) (app string, acct runner.Account, rest []string, code int) {
	fs := flag.NewFlagSet("lens internal "+verb, flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	appDir := fs.String("app-dir", "", "the Lens home (root-trusted)")
	user := fs.String("user", opscli.ServiceUser(), "the service account")
	if err := fs.Parse(args); err != nil || *appDir == "" || !filepath.IsAbs(*appDir) {
		fmt.Fprintf(d.stderr, "usage: lens internal %s --app-dir /DIR [--user USER] ...\n", verb)
		return "", acct, nil, 2
	}
	fail := func(format string, a ...any) (string, runner.Account, []string, int) {
		fmt.Fprintf(d.stderr, "lens internal %s: "+format+"\n", append([]any{verb}, a...)...)
		return "", acct, nil, 1
	}
	if d.geteuid() != 0 {
		return fail("needs root")
	}
	app = filepath.Clean(*appDir)
	if err := d.trusted(app); err != nil {
		return fail("%s is not on the new layout: %v", app, err)
	}
	acct, err := d.lookup(*user)
	if err != nil {
		return fail("service account %q missing: %v", *user, err)
	}
	if acct.UID == 0 {
		return fail("the service account is root")
	}
	return app, acct, fs.Args(), 0
}

// serviceDirsMain is `lens internal service-dirs --app-dir DIR [--user
// USER]`: make each of the service's top-level folders in the new-layout home
// that is missing, empty and the service's (mkdirat, then fchown through a
// descriptor), and leave one that exists alone when it is the service's own
// directory. Root never looks below them (R2).
func (d homeDeps) serviceDirsMain(args []string) int {
	app, acct, rest, code := d.homeFlags("service-dirs", args)
	if code != 0 {
		return code
	}
	if len(rest) != 0 {
		fmt.Fprintln(d.stderr, "usage: lens internal service-dirs --app-dir /DIR [--user USER]")
		return 2
	}
	for _, name := range serviceDirs {
		if err := makeStateDir(filepath.Join(app, name), acct); err != nil {
			fmt.Fprintf(d.stderr, "lens internal service-dirs: %v\n", err)
			return 1
		}
	}
	return 0
}

// podmanTimeout bounds one podman step (a first pull of the deep-scrape
// image is about 1 GB).
const podmanTimeout = 30 * time.Minute

// podmanMain is `lens internal podman --app-dir DIR [--user USER] -- ARGS...`:
// podman ARGS run as the service through the runner (R6), with HOME the Lens
// home, so it uses the service's own rootless storage. The runner refuses it
// unless the service's /run/user/<uid> exists.
func (d homeDeps) podmanMain(args []string) int {
	app, acct, rest, code := d.homeFlags("podman", args)
	if code != 0 {
		return code
	}
	if len(rest) == 0 {
		fmt.Fprintln(d.stderr, "usage: lens internal podman --app-dir /DIR [--user USER] -- ARGS...")
		return 2
	}
	code, err := d.run(context.Background(), acct.Name, app, runner.Spec{
		Binary: runner.PodmanPath, Args: rest, Stdout: d.stdout, Stderr: d.stderr, Timeout: podmanTimeout,
	})
	if err != nil {
		fmt.Fprintf(d.stderr, "lens internal podman: %v\n", err)
		return 1
	}
	return code
}
