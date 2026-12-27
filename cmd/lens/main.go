// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Command lens is the single Lens binary: the pipeline (`lens run`), the
// dashboard/API/MCP server (`lens serve`) and every operator command.
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ElcanoTek/lens/internal/apitoken"
	"github.com/ElcanoTek/lens/internal/auth"
	"github.com/ElcanoTek/lens/internal/config"
	"github.com/ElcanoTek/lens/internal/deployfiles"
	"github.com/ElcanoTek/lens/internal/doctor"
	"github.com/ElcanoTek/lens/internal/dotenv"
	"github.com/ElcanoTek/lens/internal/migrate"
	"github.com/ElcanoTek/lens/internal/opscli"
	"github.com/ElcanoTek/lens/internal/pipeline"
	"github.com/ElcanoTek/lens/internal/prune"
	"github.com/ElcanoTek/lens/internal/submit"
	"github.com/ElcanoTek/lens/internal/trust"
	"github.com/ElcanoTek/lens/internal/version"
	"github.com/ElcanoTek/lens/internal/web"
)

func main() {
	setRootUmask(os.Geteuid, syscall.Umask)
	os.Exit(run(os.Args[1:]))
}

// setRootUmask gives every command root runs the same umask, 022, whatever
// the caller's shell had: under Fedora's 0002 a directory root creates would
// be group-writable (and so not root-trusted), and under 077 the service could
// not read a release root installed. Commands that need a tighter mode set it
// on the file they create.
func setRootUmask(geteuid func() int, umask func(int) int) {
	if geteuid() == 0 {
		umask(0o022)
	}
}

func run(args []string) int {
	if len(args) == 0 {
		opscli.Help(os.Stdout)
		return 0
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "--version", "-V", "version":
		// Deploy scripts compare this with the commit they built; it must
		// not depend on .env or config.json.
		fmt.Println(version.String())
		return 0
	case "help", "-h", "--help":
		opscli.Help(os.Stdout)
		return 0

	case "run":
		if refuseRootPipeline(cmd) {
			return 2
		}
		config.LoadDotenv()
		return pipeline.RunMain(rest)
	case "serve":
		// The dashboard reads and writes the service's files (managed-files,
		// the auth databases) and starts `lens run` for every job: the
		// service's work, never root's on the new layout.
		if refuseRootPipeline(cmd) {
			return 2
		}
		config.LoadDotenv()
		return web.Main(rest)
	case "manage":
		if refuseRootPipeline(cmd) {
			return 2
		}
		config.LoadDotenv()
		return pipeline.ManageMain(rest)

	case "token", "access", "prune":
		// The databases and managed-files belong to the service user, so these run as it,
		// from the app directory, where .env supplies LENS_API_TOKEN_DB /
		// LENS_ACCESS_DB / LENS_PUBLIC_URL. On the new layout root starts
		// them through the runner (`lens internal token|access|prune`); elsewhere
		// they run only as that account itself.
		inProcess := func() int { return serviceCommand(cmd, rest) }
		if done, code := opscli.ServiceCommand(cmd, rest, inProcess); done {
			return code
		}
		if done, code := opscli.AsServiceUser(args); done {
			return code
		}
		return inProcess()
	case "submit":
		// submit does its own root phase (spool entry) and hand-off. Like
		// the operator commands, a caller who is not root decides nothing
		// about a root-owned home (it may not even see inside one that is
		// 0750 root:lens): submit re-runs under sudo, and the check runs
		// there.
		if !opscli.RootDecides() && refuseBrokenHome(cmd) {
			return 1
		}
		return submit.Main(rest)
	case "migrate-access-db":
		// Only root is stopped, and always: a caller who is not root (the
		// service half lens internal migrate-access-db runs, or an operator
		// outside the group of a 0750 home) acts on nothing of root's, and
		// may not even see inside the home it would ask about.
		if refuseRootMigrate() {
			return 1
		}
		return auth.MigrateAccessDBMain(rest)

	case "internal":
		return internalMain(rest)

	case "extract-deploy":
		// The unit, proxy configs and operator scripts this binary carries,
		// for a release folder or a fresh box (internal/deployfiles).
		return deployfiles.Main(rest, os.Stdout, os.Stderr)

	case "migrate-layout":
		// The one-time move of an old-layout box to the new layout
		// (internal/migrate): root only, from a verified release binary,
		// never reading .env into its own environment.
		return migrate.Main(rest, os.Stdout, os.Stderr, opscli.WriteRootConfig)

	case "doctor", "start", "stop", "restart", "status", "logs", "update", "rebuild", "rollback", "host", "env", "config", "tls":
		return opscli.Main(cmd, rest)
	}
	fmt.Fprintf(os.Stderr, "unknown command: %s (try lens --help)\n", cmd)
	return 2
}

// refuseRootPipeline refuses `lens run`, `lens manage` and `lens serve` as
// root when a Lens home they would use is on the new layout (F-127 redesign,
// R5), or is not root-trusted (R1): LENS_APP_DIR, and the home they really
// work in, LENS_HOME or the working directory (serve's home; run's and
// manage's files). The pipeline fetches what input lists name and parses
// what comes back, which root never does, and its files belong in the
// service's managed-files, not root's home; in a folder that is not
// root-trusted (an old-layout /opt/lens the service owns, /tmp) it would
// also load a .env and config.json someone else wrote into root's process.
// Root may still run it in a root-trusted folder that is no Lens home.
func refuseRootPipeline(cmd string) bool {
	if os.Geteuid() != 0 {
		return false
	}
	wd, _ := os.Getwd()
	home := os.Getenv("LENS_HOME")
	err := opscli.RootRefusal(home, wd)
	if err == nil {
		err = untrustedHome(trust.Check, home, wd)
	}
	return refuseRoot(cmd, err,
		fmt.Sprintf("run it as the service account (sudo -u %s lens %s ...)", opscli.ServiceUser(), cmd))
}

// untrustedHome is the first of dirs (made absolute; empty ones skipped)
// that check finds not root-trusted, as an error naming it.
func untrustedHome(check func(string) error, dirs ...string) error {
	for _, d := range dirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		if err := check(d); err != nil {
			return fmt.Errorf("%s is not root-trusted, so root does not load its .env or config.json: %w", d, err)
		}
	}
	return nil
}

// refuseRootMigrate refuses `lens migrate-access-db` as root, always: it
// reads and writes the service's database files by path, following what
// the service left there, and rewrites .env. Root's form is `lens internal
// migrate-access-db`, which update.sh and bootstrap run and which runs the
// migration as the service through the runner (R6). Only the old layout's
// update ran it as root, and that path is gone (an unmigrated box's update
// stops before it, at the layout check).
func refuseRootMigrate() bool {
	if os.Geteuid() != 0 {
		return false
	}
	return refuseRoot("migrate-access-db", errors.New("it acts on the service's files"),
		fmt.Sprintf("lens update runs it as the service (lens internal migrate-access-db --app-dir %s --state-dir /var/lib/lens --user %s)",
			opscli.AppDir(), opscli.ServiceUser()))
}

// refuseRoot prints why root may not run cmd in-process (err, from
// opscli.RootRefusal) and what to do instead, and reports whether to stop.
func refuseRoot(cmd string, err error, instead string) bool {
	if err == nil {
		return false
	}
	fmt.Fprintf(os.Stderr, "lens %s does not run as root on this box (%v); %s\n", cmd, err, instead)
	return true
}

// refuseBrokenHome stops a command that acts on the Lens home when the home
// holds release folders but is on neither layout (opscli.BrokenLayout): the
// old path would act as root on what is root's, the new one needs a current
// release.
func refuseBrokenHome(cmd string) bool {
	err := opscli.BrokenLayout()
	if err == nil {
		return false
	}
	fmt.Fprintf(os.Stderr, "lens %s: %v\n", cmd, err)
	return true
}

// loadInstanceEnv loads the instance's .env for the service-user commands:
// LENS_HOME's (the re-exec sets it to the app dir), else the app dir's
// (LENS_APP_DIR, default /opt/lens), as the bash CLI read $APP_DIR/.env.
// Only when neither has one does it fall back to the nearest .env above the
// working directory, which for an operator who is already the service user
// (or whose sudo kept a cwd outside the app dir) is the wrong file or none.
func loadInstanceEnv() {
	for _, dir := range []string{os.Getenv("LENS_HOME"), opscli.AppDir()} {
		if dir = strings.TrimSpace(dir); dir == "" {
			continue
		}
		path := filepath.Join(dir, ".env")
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() { //nolint:gosec // G703: the operator-configured Lens home, not request input
			_ = dotenv.Load(path, false)
			return
		}
	}
	config.LoadDotenv()
}

// serviceCommand runs lens token, lens access or lens prune in this process,
// which is the service account's.
func serviceCommand(cmd string, args []string) int {
	loadInstanceEnv()
	switch cmd {
	case "token":
		return apitoken.Main(args)
	case "prune":
		return prune.Main(args)
	}
	return auth.AccessMain(args)
}

// internalMain runs `lens internal <verb>`: helpers the deploy scripts and
// the runner call, not operator commands, so they are not in the help text.
// They never elevate.
//
//	lens internal token|access|prune ARGS...
//	    the service half of lens token / access / prune on the new layout,
//	    started as the service by the runner; refused as root.
//	lens internal submit-open --home APP [--categories PATH] [--] FILE
//	    lens submit's opener, started as the caller (internal/submit).
//	lens internal submit-service --input NAME [options]
//	    lens submit's service half, started as the service by the runner.
//	lens internal doctor-service --home DIR [--new-layout] [--main-pid N] [--image=IMAGE]
//	    lens doctor's service half, started as the service by the runner:
//	    checks the service's files with the service's rights and prints
//	    JSON for root (internal/doctor); refused as root.
//	lens internal migrate-access-db --app-dir DIR --state-dir DIR
//	    root's side of the access database migration on the new layout
//	    (internalmigrate.go); retires the legacy data folder once nothing
//	    names a database in it.
//	lens internal purge-retired --app-dir DIR --state-dir DIR [--user USER]
//	    delete retired trees older than 14 days from the root-only
//	    .lens-retired folders, by descriptor (migrate.Purge).
//
//	lens internal release-seal|release-verify [--] DIR
//	    seal a release folder, or verify a sealed one (internal/release).
//	lens internal service-dirs --app-dir DIR [--user USER]
//	    make the service's empty top-level folders in a new-layout home.
//	lens internal podman --app-dir DIR [--user USER] -- ARGS...
//	    podman ARGS as the service, through the runner.
//	lens internal firecrawl --app-dir DIR [--user USER]
//	    remove what the retired Firecrawl stack left in the service's
//	    Podman storage: runs firecrawl-service as the service, through the
//	    runner (internalfirecrawl.go).
//	lens internal firecrawl-service
//	    its service half; refused as root.
//	lens internal export-config [--] FILE
//	lens internal copy-legacy-cli --from DIR --to DIR
//	lens internal service-modes --home DIR
//	    lens migrate-layout's service-side steps, started as the service by
//	    the runner (internallegacy.go); refused as root.
//
//	lens internal check-trusted [--] PATH...
//	lens internal check-trusted-tree [--] PATH...
//	    exit 0 when every PATH is root-trusted (internal/trust), 1 with the
//	    reason on stderr when one is not (or cannot be checked), 2 on misuse.
//	    check-trusted-tree also checks everything below each PATH
//	    (trust.CheckTree), the check a source checkout must pass before root
//	    runs git in it.
//
// The verbs take no options, so every argument after an optional leading
// "--" is a path: one that looks like an option is a relative path, and
// untrusted, and can never change how the others are checked.
func internalMain(args []string) int {
	if len(args) > 0 {
		switch verb, rest := args[0], args[1:]; verb {
		case "token", "access", "prune":
			if os.Geteuid() == 0 {
				fmt.Fprintf(os.Stderr, "lens internal %s runs as the service account, not root\n", verb)
				return 2
			}
			return serviceCommand(verb, rest)
		case "submit-open":
			return submit.OpenMain(rest, os.Stdout, os.Stderr)
		case "submit-service":
			if os.Geteuid() == 0 {
				fmt.Fprintln(os.Stderr, "lens internal submit-service runs as the service account, not root")
				return 2
			}
			loadInstanceEnv()
			return submit.NewRunner().ServiceMain(rest, os.Stdin)
		case "migrate-access-db":
			return migrateAccessDBAsService(rest)
		case "data-in-use":
			return dataInUseMain(rest, os.Stdout, os.Stderr)
		case "purge-retired":
			return migrate.PurgeMain(rest, os.Stdout, os.Stderr)
		case "doctor-service":
			if os.Geteuid() == 0 {
				fmt.Fprintln(os.Stderr, "lens internal doctor-service runs as the service account, not root")
				return 2
			}
			return doctor.ServiceMain(rest, os.Stdout, os.Stderr)
		case "release-seal", "release-verify":
			return releaseVerb(verb, rest, os.Stderr)
		case "service-dirs":
			return realHomeDeps().serviceDirsMain(rest)
		case "podman":
			return realHomeDeps().podmanMain(rest)
		case "firecrawl":
			return realHomeDeps().firecrawlMain(rest)
		case "firecrawl-service":
			return firecrawlServiceMain(rest, os.Stdout, os.Stderr)
		case "export-config":
			return exportConfigMain(rest, os.Stdout, os.Stderr)
		case "copy-legacy-cli":
			return copyLegacyCLIMain(rest, os.Stdout, os.Stderr)
		case "service-modes":
			return serviceModesMain(rest, os.Stdout, os.Stderr)
		}
	}
	const usage = "usage: lens internal check-trusted|check-trusted-tree [--] PATH..."
	checks := map[string]func(string) error{"check-trusted": trust.Check, "check-trusted-tree": trust.CheckTree}
	var check func(string) error
	if len(args) > 0 {
		check = checks[args[0]]
	}
	if check == nil {
		if len(args) > 0 {
			fmt.Fprintf(os.Stderr, "unknown internal command: %q\n", args[0])
		}
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	paths := args[1:]
	if len(paths) > 0 && paths[0] == "--" {
		paths = paths[1:]
	}
	if len(paths) == 0 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	for _, p := range paths {
		if err := check(p); err != nil {
			fmt.Fprintf(os.Stderr, "lens: %v\n", err)
			return 1
		}
	}
	return 0
}
