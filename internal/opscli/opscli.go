// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package opscli is the operator half of the lens binary: the commands the
// Python release shipped as the bash script deploy/lens-cli
// (/usr/local/bin/lens), now subcommands of the one Go binary that
// /usr/local/bin/lens links to.
//
//	lens start|stop|restart|status|logs   systemd / journald for lens.service
//	lens update|rebuild|host               exec the current release's scripts/{update,host}.sh
//	lens rollback                          switch back to the previous release
//	lens env show|edit                     redacted view / safe edit of /opt/lens/.env
//	lens config edit                       safe edit of /opt/lens/config.json
//	lens tls status|reload|restart         Caddy controls
//	lens doctor                            read-only diagnostics (internal/doctor)
//
// Commands that need root re-run themselves (or the script they hand off to)
// under sudo with a fixed --preserve-env list, exactly as the bash CLI did,
// so an operator never has to remember which verbs need sudo. Commands that
// must run as the service user (lens token, lens submit, lens access) call
// AsServiceUser first.
//
// Every process and filesystem side effect goes through CLI's function fields
// so the dispatch is testable without root, systemd or sudo.
package opscli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/ElcanoTek/lens/internal/doctor"
	"github.com/ElcanoTek/lens/internal/runner"
	"github.com/ElcanoTek/lens/internal/trust"
)

// Service is the systemd unit the operator commands drive.
const Service = "lens.service"

// preserveEnv is what crosses sudo. The first ones are the bash CLI's list
// (update.sh reads them); LENS_APP_USER and LENS_HOME are added because the
// Go CLI re-executes itself under sudo, and the re-run must see the same
// install the operator pointed it at.
var preserveEnv = []string{
	"LENS_SRC_DIR", "LENS_APP_DIR", "LENS_UPDATE_YES",
	"LENS_UPDATE_SKIP_DEEP", "LENS_KEEP_ROLLBACKS", "EDITOR",
	"LENS_APP_USER", "LENS_HOME", "LENS_FROM_SOURCE", "LENS_UPDATE_TAG", "LENS_ALLOW_DOWNGRADE",
	"LENS_UPDATE_SKIP_CADDY",
	// Optional: releases are public, but a token raises GitHub's API limit.
	"GITHUB_TOKEN", "GH_TOKEN",
}

// CLI holds every side effect of the operator commands. New fills each field
// with the real implementation; tests replace them.
type CLI struct {
	Getenv     func(string) string
	LookupEnv  func(string) (string, bool)
	Geteuid    func() int
	LookupUser func(name string) (uid, gid int, err error)
	Executable func() (string, error)
	// Exec replaces the current process with argv (resolved on PATH), after
	// changing to dir when dir is not empty. It returns only on failure.
	Exec func(argv, env []string, dir string) error
	// Run runs argv to completion with the CLI's stdio and returns its exit
	// status (127 when it cannot start).
	Run      func(ctx context.Context, argv []string) int
	LookPath func(string) (string, error)
	Doctor   func(args []string) int
	// Trusted is the root-trusted path check (trust.Check); a Lens home it
	// passes that also has a release installed is on the new layout.
	Trusted func(path string) error
	// ReleaseInstalled reports whether a Lens home has a current release.
	ReleaseInstalled func(app string) bool
	// RootHomeHoldsFiles reports whether a Lens home is root's and holds
	// anything besides lost+found (BrokenLayout).
	RootHomeHoldsFiles func(app string) bool
	// HomeIsRoots reports whether a Lens home is root's, or closed to this
	// caller: either way only root can tell its layout (rootDecides).
	HomeIsRoots func(app string) bool
	// CurrentRelease resolves app/current to its releases/<id> folder and
	// verifies all of it (release.Verify) before root runs any of its
	// scripts.
	CurrentRelease func(app string) (string, error)
	// Fchown changes an open file's owner (root's configuration writes).
	Fchown func(f *os.File, uid, gid int) error
	// RunAsService runs a step as the service account (the runner, R6).
	RunAsService func(ctx context.Context, spec runner.Spec) (int, error)
	// DeployTmp is root's private temp directory (/run/lens-deploy).
	DeployTmp string
	// Root prefixes fixed host paths (/etc/caddy/...) for tests.
	Root string

	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// New returns a CLI wired to the real machine.
func New() *CLI {
	c := &CLI{
		Getenv:             os.Getenv,
		LookupEnv:          os.LookupEnv,
		Geteuid:            os.Geteuid,
		LookupUser:         lookupUser,
		Executable:         executable,
		Exec:               execReplace,
		LookPath:           exec.LookPath,
		Doctor:             doctor.Main,
		Trusted:            trust.Check,
		ReleaseInstalled:   releaseInstalled,
		RootHomeHoldsFiles: rootHomeHoldsFiles,
		HomeIsRoots:        homeIsRoots,
		CurrentRelease:     currentRelease,
		Fchown:             func(f *os.File, uid, gid int) error { return f.Chown(uid, gid) },
		DeployTmp:          "/run/lens-deploy",
		Stdin:              os.Stdin,
		Stdout:             os.Stdout,
		Stderr:             os.Stderr,
	}
	c.Run = c.runChild
	c.RunAsService = c.runAsService
	return c
}

// Main runs operator command cmd with args against the real machine and
// returns the process exit status. cmd is one of start, stop, restart,
// status, logs, update, rebuild, rollback, host, env, config, tls, doctor or
// help.
func Main(cmd string, args []string) int { return New().Main(cmd, args) }

// AsServiceUser makes sure the current lens invocation runs as the service
// account. When the caller already is that account it returns (false, 0) and
// the command proceeds in-process. Otherwise it re-executes
// `<this binary> args...` as the service user (runuser when root, sudo -u
// otherwise) from the Lens home, and only returns — (true, status) — when
// that fails. args are os.Args[1:], i.e. they start with the subcommand.
//
// The re-run's working directory is the app dir and LENS_HOME is set to it,
// because runuser keeps the caller's cwd (often /root, unreadable to the
// service user) and the Lens home defaults to the working directory. Resolve
// relative file arguments to absolute paths before calling.
func AsServiceUser(args []string) (done bool, code int) { return New().AsServiceUser(args) }

// AppDir is the Lens home the operator commands act on (LENS_APP_DIR,
// default /opt/lens).
func AppDir() string { return New().appDir() }

// ServiceUser is the service account (LENS_APP_USER, default lens).
func ServiceUser() string { return New().serviceUser() }

// appDir is cleaned (no trailing slash, no "//" or "."), the one spelling the deploy scripts use too: /opt/lens/ must name the same
// tree as /opt/lens, and ${APP_DIR}.staging.* must sit beside it, not in it.
func (c *CLI) appDir() string {
	return filepath.Clean(firstNonEmpty(c.Getenv("LENS_APP_DIR"), "/opt/lens"))
}
func (c *CLI) envFile() string { return filepath.Join(c.appDir(), ".env") }
func (c *CLI) serviceUser() string {
	return firstNonEmpty(c.Getenv("LENS_APP_USER"), "lens")
}

func (c *CLI) hostPath(p string) string {
	if c.Root == "" {
		return p
	}
	return filepath.Join(c.Root, p)
}

// Main dispatches one operator command.
func (c *CLI) Main(cmd string, args []string) int {
	switch cmd {
	case "update", "rebuild", "rollback", "host", "env", "config":
		// env set FILE and env dump0 FILE act on the file they are given,
		// which need not be in LENS_APP_DIR (bootstrap's APP_DIR): c.env
		// asks about that file's home instead.
		if cmd == "env" && envNamesFile(args) {
			break
		}
		if c.rootDecides() {
			return c.reexecAsRoot(cmd, args)
		}
		if c.refuseBroken(cmd) {
			return 1
		}
	}
	switch cmd {
	case "start", "stop", "restart", "status":
		return c.execAsRoot("systemctl", cmd, Service)
	case "logs":
		if len(args) > 0 {
			return c.execAsRoot(append([]string{"journalctl", "-u", Service}, args...)...)
		}
		return c.execAsRoot("journalctl", "-fu", Service)
	case "update", "rebuild", "rollback", "host":
		// Each runs the current release's own script (R5). A home not on
		// the release-folder layout has none root may run: on the old one
		// the scripts are the service's to rewrite.
		if !c.newLayout() {
			return c.refuseOldLayout(cmd)
		}
		switch cmd {
		case "update":
			return c.releaseScript(cmd, "update.sh", nil, args)
		case "rebuild":
			// Deploy the current release again, from its signed files.
			return c.releaseScript(cmd, "update.sh", []string{"LENS_UPDATE_NO_PULL=1", "LENS_UPDATE_YES=1"}, args)
		case "rollback":
			return c.releaseScript(cmd, "rollback.sh", nil, args)
		}
		return c.releaseScript(cmd, "host.sh", nil, args)
	case "config":
		return c.config(args)
	case "doctor":
		// Doctor's root half reads root-only state (sshd -T, root's
		// configuration on the new layout), and only root can start its
		// service half as the service through the runner, so it runs as
		// root like the bash CLI's `sudo scripts/doctor.sh`.
		if c.Geteuid() != 0 {
			return c.reexecAsRoot("doctor", args)
		}
		return c.Doctor(args)
	case "env":
		return c.env(args)
	case "tls":
		return c.tls(args)
	case "help", "-h", "--help", "":
		Help(c.Stdout)
		return 0
	default:
		fmt.Fprintf(c.Stderr, "unknown command: %s\n", cmd)
		return 2
	}
}

// releaseScript runs scripts/<script> from the current release on the new
// layout (F-127 redesign, R5). A caller who is not root re-runs `lens cmd
// args...` under sudo before touching anything. As root, this binary (the
// root-owned CLI) first verifies the whole current release: every file the
// script sources (scripts/lib/*.sh) runs as root too, so checking the named
// script alone is not enough. The script then runs from the verified
// releases/<id> folder; the same scripts are in /usr/local/lib/lens for a box
// whose current release cannot run its own.
func (c *CLI) releaseScript(cmd, script string, env, args []string) int {
	if c.Geteuid() != 0 {
		return c.reexecAsRoot(cmd, args)
	}
	dir, err := c.CurrentRelease(c.appDir())
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens %s: refusing to run the current release's %s: %v\n", cmd, script, err)
		return 1
	}
	path := filepath.Join(dir, "scripts", script)
	argv := append([]string{"env"}, env...)
	argv = append(argv, "bash", path)
	return c.exec(append(argv, args...), "")
}

// MigrateProcedure is the out-of-band migration of an old-layout box, as
// update.sh, bootstrap.sh (lens_migrate_procedure, kept equal by
// TestMigrateProcedureMatchesTheGoText) and the root commands here print it.
const MigrateProcedure = `This box is on the old layout: /opt/lens belongs to the lens service account.
Releases from now on install only on the new layout, so it is migrated once,
out of band. Until then do not run lens update, lens rebuild, lens doctor or
bootstrap.sh on it: each of them runs /opt/lens/bin/lens as root.
As root, in a new folder only root can enter (mkdir -m 0700 /root/lens-migrate):
  1. Download lens-linux-<arch>, lens-linux-<arch>.sigstore.json, SHA256SUMS,
     SHA256SUMS.sigstore.json and release.json from the release you migrate
     to, and the cosign release that release's scripts/cosign.lock names.
  2. Check cosign's sha256 against cosign.lock.
  3. Verify the downloads: cosign verify-blob --bundle FILE.sigstore.json FILE
     for SHA256SUMS and lens-linux-<arch> (identity
     https://github.com/ElcanoTek/lens/.github/workflows/release.yml@refs/heads/main,
     issuer https://token.actions.githubusercontent.com), then
     sha256sum -c --ignore-missing SHA256SUMS (lens-linux-<arch> and
     release.json must both say OK), and check release.json says "layout": 2.
  4. chmod 0755 lens-linux-<arch> && ./lens-linux-<arch> migrate-layout --tag <that tag>
If it stops, fix what it says and run the same binary again as root:
  ./lens-linux-<arch> migrate-layout --resume
See docs/DEPLOYMENT.md, "Migrating a box to the new layout".`

// refuseOldLayout refuses a root operator command on a home that is not on
// the release-folder layout, the only one this release acts on as root
// (F-127 redesign). A home the service owns is an old-layout install, which
// moves once by lens migrate-layout: the procedure is printed for it.
func (c *CLI) refuseOldLayout(cmd string) int {
	fmt.Fprintf(c.Stderr, "lens %s: %s is not on the release-folder layout, the only one this release runs as root; nothing changed\n",
		cmd, c.appDir())
	if c.oldLayoutHome() {
		fmt.Fprintln(c.Stderr, MigrateProcedure)
	}
	return 1
}

// oldLayoutHome reports whether the Lens home is a directory someone other
// than root owns: an install from before the release folders.
func (c *CLI) oldLayoutHome() bool {
	fi, err := os.Lstat(c.appDir())
	return err == nil && fi.IsDir() && !c.HomeIsRoots(c.appDir())
}

// sudoPrefix is empty for root and the sudo invocation otherwise.
func (c *CLI) sudoPrefix() []string {
	if c.Geteuid() == 0 {
		return nil
	}
	return []string{"sudo", "--preserve-env=" + strings.Join(preserveEnv, ",")}
}

// execAsRoot replaces this process with argv, through sudo unless already
// root.
func (c *CLI) execAsRoot(argv ...string) int {
	return c.exec(append(c.sudoPrefix(), argv...), "")
}

// reexecAsRoot re-runs `lens <cmd> args...` under sudo.
func (c *CLI) reexecAsRoot(cmd string, args []string) int {
	exe, err := c.Executable()
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens: cannot locate this binary: %v\n", err)
		return 1
	}
	return c.exec(append(append(c.sudoPrefix(), exe, cmd), args...), "")
}

func (c *CLI) exec(argv []string, dir string) int {
	if err := c.Exec(argv, os.Environ(), dir); err != nil {
		fmt.Fprintf(c.Stderr, "lens: %s: %v\n", argv[0], err)
		return 127
	}
	return 0
}

// AsServiceUser is the method form of the package-level AsServiceUser.
// Only the service account itself carries on (done is false): on the
// release-folder layout every other caller went through ServiceCommand and
// the runner, and on any other home root never acts for the service (no
// runuser or sudo -u with the caller's terminal, R6).
func (c *CLI) AsServiceUser(args []string) (done bool, code int) {
	name := c.serviceUser()
	uid, _, err := c.LookupUser(name)
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens: service account %q missing — run bootstrap.sh\n", name)
		return true, 1
	}
	cmd := "command"
	if len(args) > 0 {
		cmd = args[0]
	}
	// Root is never the service account: LENS_APP_USER crosses the sudo
	// re-run, so the account named may be root itself, and matching uids
	// would then let root open the service's .env and databases.
	if uid == 0 {
		fmt.Fprintf(c.Stderr, "lens %s: the service account %q is root; set LENS_APP_USER to the service account; nothing changed\n", cmd, name)
		return true, 1
	}
	if c.Geteuid() == uid {
		return false, 0
	}
	fmt.Fprintf(c.Stderr, "lens %s: %s is not on the release-folder layout, so this runs only as the service account %s itself; nothing changed\n",
		cmd, c.appDir(), name)
	if c.oldLayoutHome() {
		fmt.Fprintln(c.Stderr, MigrateProcedure)
	}
	return true, 1
}

// Help prints the operator help text.
func Help(w io.Writer) {
	fmt.Fprint(w, `lens — Elcano Lens: domain/app analysis service and its operator CLI

Service
  lens start | stop | restart | status
  lens logs [journalctl args...]
  lens serve [--addr 127.0.0.1:8808]   run the dashboard/API/MCP server (systemd does this)

Deploy and maintain
  lens update [--yes] [--tag vYYYY.MM.DD.N] [--allow-downgrade]
                                download + verify the latest signed release (or --tag) + restart;
                                switch back on failure (unattended: LENS_UPDATE_YES=1 lens update)
  lens rebuild                  deploy the current release again from its signed files + restart
  lens rollback                 switch back to the previous release folder and restart
  lens migrate-layout --tag vYYYY.MM.DD.N | --resume
                                move a box installed before release folders to them, once,
                                from that release's verified binary (lens migrate-layout --help)
  lens doctor [--json] [--strict] [--public-url https://HOST]
                                read-only diagnostics (including auth + runtime)
  lens host check|update|upgrade [--yes] [--dry-run]
                                packages, stable Fedora
  lens extract-deploy DIR       write the unit, proxy configs and operator scripts this
                                binary carries into DIR (deploys use it)
  lens env [show]               print /opt/lens/.env (secrets redacted)
  lens env edit [FILE]          edit /opt/lens/.env in $EDITOR, then: lens restart
                                (FILE: /opt/lens/.env.shared, on boxes with release folders)
  lens config edit              edit /opt/lens/config.json in $EDITOR (boxes with release
                                folders), then: lens restart
  lens tls status|reload|restart   Caddy controls (if installed)

Access and jobs
  lens access grant <email>     allow a central-auth account on this Lens instance
  lens access revoke <email>    revoke access and every local Lens session
  lens access list              list enabled central-auth accounts
  lens submit FILE [options]    queue a dashboard run from a file on this host
                                (--name, --categories JSON, --ctv, model overrides)
  lens prune [--older-than 90d] [--keep-recent N] [--if-over-gb GB] [--include-inputs] [--yes]
                                delete old finished runs, orphaned outputs and expired cache
                                rows; a dry run without --yes (more: lens prune --help)
  lens token create --label NAME [--scope jobs:read|jobs:run]...
                                mint a scoped API token for Fleet (shown once)
  lens token list | revoke ID   show tokens (never secrets) / revoke one

Pipeline
  lens run [flags...]           run the analysis pipeline on input.csv (see lens run --help)
  lens manage setup|validate|progress|reset|reset-failed|stats|sample

  lens --version                print the build version and revision
`)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func lookupUser(name string) (uid, gid int, err error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, err
	}
	if uid, err = strconv.Atoi(u.Uid); err != nil {
		return 0, 0, err
	}
	if gid, err = strconv.Atoi(u.Gid); err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}

// executable is the binary's real path, for re-executions. Deploys install
// /usr/local/bin/lens as a root-owned copy (never a link into the
// service-owned /opt/lens), so this is normally that copy itself.
func executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved, nil
	}
	return exe, nil
}

// execReplace is the production Exec: resolve argv[0] on PATH, change to dir
// (falling back to / when the caller cannot enter it), then execve.
func execReplace(argv, env []string, dir string) error {
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	if dir != "" {
		if err := os.Chdir(dir); err != nil {
			_ = os.Chdir("/")
		}
	}
	return syscall.Exec(path, argv, env) //nolint:gosec // operator command dispatch; argv, never a shell
}

func (c *CLI) runChild(ctx context.Context, argv []string) int {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // operator-chosen editor / fixed tools
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(c.Stderr, "lens: %s: %v\n", argv[0], err)
		return 127
	}
	return 0
}
