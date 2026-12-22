// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/ElcanoTek/lens/internal/firecrawl"
	"github.com/ElcanoTek/lens/internal/runner"
)

// firecrawlTimeout bounds the whole cleanup: a few listings and removals,
// image layers included.
const firecrawlTimeout = 10 * time.Minute

// firecrawlMain is `lens internal firecrawl --app-dir DIR [--user USER]`:
// root runs this binary's `internal firecrawl-service` as the service
// through the runner (R6), which removes what the retired Firecrawl stack
// left in the service's rootless Podman storage. Root reads none of that
// storage and acts on none of the service's output (R7): it is passed
// through, sanitised by the runner. lens migrate-layout and every
// new-layout update and bootstrap run it; it does nothing once the stack is
// gone.
func (d homeDeps) firecrawlMain(args []string) int {
	app, acct, rest, code := d.homeFlags("firecrawl", args)
	if code != 0 {
		return code
	}
	if len(rest) != 0 {
		fmt.Fprintln(d.stderr, "usage: lens internal firecrawl --app-dir /DIR [--user USER]")
		return 2
	}
	self, err := d.executable()
	if err != nil {
		fmt.Fprintf(d.stderr, "lens internal firecrawl: %v\n", err)
		return 1
	}
	code, err = d.run(context.Background(), acct.Name, app, runner.Spec{
		Binary: self, Args: []string{"internal", "firecrawl-service"},
		Stdout: d.stdout, Stderr: d.stderr, Timeout: firecrawlTimeout,
	})
	if err != nil {
		fmt.Fprintf(d.stderr, "lens internal firecrawl: %v\n", err)
		return 1
	}
	return code
}

// firecrawlServiceMain is `lens internal firecrawl-service`, the service
// half: find and remove the stack's leftovers with the service's own
// podman (firecrawl.Find, firecrawl.Remove). Refused as root. No podman
// installed means nothing to remove; a podman without the service's
// runtime directory is not started (it would record a run root under /tmp
// that breaks every later call) and is an error.
func firecrawlServiceMain(args []string, stdout, stderr io.Writer) int {
	if refuseRootVerb("firecrawl-service", stderr) {
		return 2
	}
	if len(args) != 0 {
		fmt.Fprintln(stderr, "usage: lens internal firecrawl-service")
		return 2
	}
	return firecrawlService(context.Background(), runner.PodmanPath, os.Getenv("XDG_RUNTIME_DIR"), execPodman, stdout, stderr)
}

func firecrawlService(ctx context.Context, podmanPath, runtimeDir string, pod firecrawl.Podman, stdout, stderr io.Writer) int {
	switch _, err := os.Stat(podmanPath); {
	case errors.Is(err, fs.ErrNotExist):
		return 0
	case err != nil:
		fmt.Fprintf(stderr, "lens internal firecrawl-service: checking for podman: %v\n", err)
		return 1
	}
	if runtimeDir == "" {
		fmt.Fprintln(stderr, "lens internal firecrawl-service: the service has no runtime directory (/run/user/<uid>), so podman cannot run for it")
		return 1
	}
	ctx, cancel := context.WithTimeout(ctx, firecrawlTimeout)
	defer cancel()
	l, err := firecrawl.Find(ctx, pod)
	if err != nil {
		fmt.Fprintf(stderr, "lens internal firecrawl-service: %v\n", err)
		return 1
	}
	if l.Empty() {
		return 0
	}
	if err := firecrawl.Remove(ctx, pod, l); err != nil {
		fmt.Fprintf(stderr, "lens internal firecrawl-service: could not remove all of the retired Firecrawl stack's %s "+
			"(an image another container uses is kept): %v\n", l, err)
		return 1
	}
	fmt.Fprintf(stdout, "removed the retired Firecrawl stack's %s\n", l)
	return 0
}

// execPodman runs the system podman (runner.PodmanPath) with the service's
// own environment (the runner's) and returns its standard output; a
// failure carries podman's first stderr line.
func execPodman(ctx context.Context, args ...string) (string, error) {
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, runner.PodmanPath, args...) //nolint:gosec // the system podman; argv, never a shell
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		line, _, _ := strings.Cut(strings.TrimSpace(errOut.String()), "\n")
		if line != "" {
			return "", fmt.Errorf("%w: %s", err, line)
		}
		return "", err
	}
	return out.String(), nil
}
