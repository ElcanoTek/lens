// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ElcanoTek/lens/internal/migrate"
)

// The service-side steps of lens migrate-layout (internal/migrate/service.go).
// Root starts each through the runner, as the service account; each refuses
// root.

func refuseRootVerb(verb string, stderr io.Writer) bool {
	if os.Geteuid() == 0 {
		fmt.Fprintf(stderr, "lens internal %s runs as the service account, not root\n", verb)
		return true
	}
	return false
}

// exportConfigMain is `lens internal export-config [--] FILE`: FILE as
// migrate.Exported JSON on stdout.
func exportConfigMain(args []string, stdout, stderr io.Writer) int {
	if refuseRootVerb("export-config", stderr) {
		return 2
	}
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) != 1 || !filepath.IsAbs(args[0]) {
		fmt.Fprintln(stderr, "usage: lens internal export-config [--] /ABSOLUTE/FILE")
		return 2
	}
	if err := json.NewEncoder(stdout).Encode(migrate.ExportConfig(args[0])); err != nil {
		fmt.Fprintf(stderr, "lens internal export-config: %v\n", err)
		return 1
	}
	return 0
}

// copyLegacyCLIMain is `lens internal copy-legacy-cli --from DIR --to DIR`
// (migrate.CopyLegacyCLI).
func copyLegacyCLIMain(args []string, stdout, stderr io.Writer) int {
	if refuseRootVerb("copy-legacy-cli", stderr) {
		return 2
	}
	fs := flag.NewFlagSet("lens internal copy-legacy-cli", flag.ContinueOnError)
	fs.SetOutput(stderr)
	from := fs.String("from", "", "the legacy home")
	to := fs.String("to", "", "where the copies go")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !filepath.IsAbs(*from) || !filepath.IsAbs(*to) {
		fmt.Fprintln(stderr, "usage: lens internal copy-legacy-cli --from /DIR --to /DIR")
		return 2
	}
	if err := migrate.CopyLegacyCLI(*from, *to, stdout); err != nil {
		fmt.Fprintf(stderr, "lens internal copy-legacy-cli: %v\n", err)
		return 1
	}
	return 0
}

// serviceModesMain is `lens internal service-modes --home DIR`
// (migrate.ServiceModes).
func serviceModesMain(args []string, stdout, stderr io.Writer) int {
	if refuseRootVerb("service-modes", stderr) {
		return 2
	}
	fs := flag.NewFlagSet("lens internal service-modes", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "the Lens home")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !filepath.IsAbs(*home) {
		fmt.Fprintln(stderr, "usage: lens internal service-modes --home /DIR")
		return 2
	}
	return migrate.ServiceModes(*home, uint32(os.Geteuid()), stdout, stderr) //nolint:gosec // a uid
}
