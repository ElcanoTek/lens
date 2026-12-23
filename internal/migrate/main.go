// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ElcanoTek/lens/internal/opscli"
)

// DefaultRepoURL is where the root-only clone comes from.
const DefaultRepoURL = "https://github.com/ElcanoTek/lens.git"

// Procedure is the out-of-band migration, as update.sh, bootstrap.sh and
// the operator CLI print it (opscli.MigrateProcedure, which owns the text so
// the CLI can print it without importing this package).
const Procedure = opscli.MigrateProcedure

// Main is `lens migrate-layout [--tag TAG | --from-source] [--resume]
// [--repo-url URL]`, as root.
func Main(args []string, stdout, stderr io.Writer, writeConfig func(path string, data []byte, gid int) error) int {
	fs := flag.NewFlagSet("lens migrate-layout", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tag := fs.String("tag", "", "the release to migrate to (vYYYY.MM.DD.N); run that release's binary")
	fromSource := fs.Bool("from-source", false, "build origin's default branch in the root-only clone instead")
	resume := fs.Bool("resume", false, "carry on with the migration the journal records")
	repo := fs.String("repo-url", DefaultRepoURL, "where to clone from (offline tests)")
	usage := func(w io.Writer) {
		fmt.Fprintln(w, "usage: lens migrate-layout --tag vYYYY.MM.DD.N | --from-source | --resume")
		fmt.Fprintln(w, "")
		fmt.Fprintln(w, Procedure)
	}
	// Parse reports a bad flag itself; --help is answered below, on stdout.
	fs.Usage = func() {}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			usage(stdout)
			return 0
		}
		usage(stderr)
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "lens migrate-layout: unexpected argument %q (it takes only flags; see lens migrate-layout --help)\n", fs.Arg(0))
		return 2
	}
	if *resume && (*tag != "" || *fromSource) {
		fmt.Fprintln(stderr, "lens migrate-layout: --resume takes the target from the journal; give it alone")
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(stderr, "lens migrate-layout: run as root (it moves /opt/lens; see lens migrate-layout --help)")
		return 2
	}
	o, err := OptionsFromEnv(os.Getenv)
	if err != nil {
		fmt.Fprintf(stderr, "lens migrate-layout: %v\n", err)
		return 2
	}
	o.Tag, o.FromSource, o.Resume, o.RepoURL = *tag, *fromSource, *resume, *repo
	o.Stdout, o.Stderr = stdout, stderr
	h := realHost{stdout: stdout, stderr: stderr, fileProtocol: os.Getenv("LENS_GIT_TEST_FILE_PROTOCOL") == "1"}
	if err := New(o, h, writeConfig).Run(); err != nil {
		fmt.Fprintf(stderr, "✗ lens migrate-layout: %v\n", err)
		return 1
	}
	return 0
}

// OptionsFromEnv is root's paths: the defaults, or the operator's own
// environment (never a .env), each absolute and spelled clean.
func OptionsFromEnv(getenv func(string) string) (Options, error) {
	pick := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}
	o := Options{
		App:        pick("LENS_APP_DIR", "/opt/lens"),
		Src:        pick("LENS_SRC_DIR", "/opt/lens-src"),
		StateDir:   pick("LENS_STATE_DIR", "/var/lib/lens"),
		User:       pick("LENS_APP_USER", "lens"),
		CLI:        pick("LENS_CLI_TARGET", "/usr/local/bin/lens"),
		Motd:       pick("LENS_MOTD_FILE", "/etc/motd"),
		UnitDir:    pick("LENS_L2_UNIT_DIR", "/usr/local/lib/systemd/system"),
		EtcUnitDir: pick("LENS_ETC_UNIT_DIR", "/etc/systemd/system"),
		LingerDir:  pick("LENS_LINGER_DIR", "/var/lib/systemd/linger"),
		CronSpool:  pick("LENS_CRON_SPOOL", "/var/spool/cron"),
		AtSpool:    pick("LENS_AT_SPOOL", "/var/spool/at"),
		DeployTmp:  pick("LENS_DEPLOY_TMP", "/run/lens-deploy"),
	}
	for _, p := range []*string{&o.App, &o.Src, &o.StateDir, &o.CLI, &o.Motd, &o.UnitDir, &o.EtcUnitDir,
		&o.LingerDir, &o.CronSpool, &o.AtSpool, &o.DeployTmp} {
		if !filepath.IsAbs(*p) {
			return o, fmt.Errorf("%q is not an absolute path", *p)
		}
		*p = filepath.Clean(*p)
	}
	if strings.ContainsAny(o.User, "/:\n") || o.User == "" {
		return o, fmt.Errorf("%q is not an account name", o.User)
	}
	return o, nil
}
