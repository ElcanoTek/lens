// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package firecrawl finds and removes what the Firecrawl stack, which Lens
// ran until it was retired (lens#57), left in the service's rootless Podman
// storage: its containers, volumes, networks and images, which carry over
// in the service's .local when a box moves to the new layout. It runs as
// the service (lens internal firecrawl, started by root through the runner,
// and lens doctor's service half), never as root: everything it reads is
// the service's own.
package firecrawl

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Podman runs podman with args as the service and returns its standard
// output; a podman that fails is an error.
type Podman func(ctx context.Context, args ...string) (string, error)

// The stack's compose project, and the volumes and networks it made: only
// its own are removed, never a volume or network of the same kind that
// something else made.
var (
	projectLabels = []string{"io.podman.compose.project", "com.docker.compose.project"}
	containerName = regexp.MustCompile(`^elcano-firecrawl[_-]`)
	volumes       = []string{"elcano-firecrawl_nuq-postgres-data"}
	networks      = []string{"elcano-firecrawl_backend", "elcano-firecrawl_default"}
	sideImages    = []string{"docker.io/library/redis:alpine", "docker.io/library/rabbitmq:3-alpine"}
)

// Leftovers is what is left of the stack, by podman ID or name.
type Leftovers struct {
	Containers, Volumes, Networks, Images []string
}

// Empty reports whether nothing is left.
func (l Leftovers) Empty() bool {
	return len(l.Containers)+len(l.Volumes)+len(l.Networks)+len(l.Images) == 0
}

// String counts what is left: "2 containers, 1 volume, 3 images".
func (l Leftovers) String() string {
	var parts []string
	for _, c := range []struct {
		n    int
		name string
	}{{len(l.Containers), "container"}, {len(l.Volumes), "volume"}, {len(l.Networks), "network"}, {len(l.Images), "image"}} {
		switch {
		case c.n == 1:
			parts = append(parts, "1 "+c.name)
		case c.n > 1:
			parts = append(parts, fmt.Sprintf("%d %ss", c.n, c.name))
		}
	}
	if len(parts) == 0 {
		return "nothing"
	}
	return strings.Join(parts, ", ")
}

// Find lists what is left of the stack: containers of its compose project
// named after it, its own volumes and networks, and the images it ran
// (ghcr.io/firecrawl/*, and the redis and rabbitmq tags it pulled). A
// listing that fails is an error, never read as nothing left.
func Find(ctx context.Context, pod Podman) (Leftovers, error) {
	var l Leftovers
	seen := map[string]bool{}
	for _, label := range projectLabels {
		out, err := pod(ctx, "ps", "-a", "--filter", "label="+label+"=elcano-firecrawl", "--format", "{{.ID}} {{.Names}}")
		if err != nil {
			return l, fmt.Errorf("listing containers: %w", err)
		}
		for _, line := range lines(out) {
			id, name, _ := strings.Cut(line, " ")
			if containerName.MatchString(name) && plain(id) && !seen[id] {
				seen[id] = true
				l.Containers = append(l.Containers, id)
			}
		}
	}
	out, err := pod(ctx, "volume", "ls", "--format", "{{.Name}}")
	if err != nil {
		return l, fmt.Errorf("listing volumes: %w", err)
	}
	l.Volumes = known(out, volumes)
	out, err = pod(ctx, "network", "ls", "--format", "{{.Name}}")
	if err != nil {
		return l, fmt.Errorf("listing networks: %w", err)
	}
	l.Networks = known(out, networks)
	out, err = pod(ctx, "images", "--format", "{{.ID}} {{.Repository}}:{{.Tag}}")
	if err != nil {
		return l, fmt.Errorf("listing images: %w", err)
	}
	for _, line := range lines(out) {
		id, ref, _ := strings.Cut(line, " ")
		if !strings.HasPrefix(ref, "ghcr.io/firecrawl/") && !contains(sideImages, ref) {
			continue
		}
		// An untagged image is removed by its ID.
		if strings.HasSuffix(ref, ":<none>") {
			ref = id
		}
		if plain(ref) && !seen[ref] {
			seen[ref] = true
			l.Images = append(l.Images, ref)
		}
	}
	return l, nil
}

// Remove removes l: containers (with their anonymous volumes) first, then
// the volumes, networks and images, then the dangling layers. It carries on
// past a failure (an image another container still uses is kept) and
// returns every failure.
func Remove(ctx context.Context, pod Podman, l Leftovers) error {
	var errs []error
	run := func(args ...string) {
		if _, err := pod(ctx, args...); err != nil {
			errs = append(errs, fmt.Errorf("podman %s: %w", strings.Join(args, " "), err))
		}
	}
	for _, id := range l.Containers {
		run("rm", "-f", "-v", id)
	}
	for _, v := range l.Volumes {
		run("volume", "rm", v)
	}
	for _, n := range l.Networks {
		run("network", "rm", n)
	}
	for _, i := range l.Images {
		run("rmi", i)
	}
	if !l.Empty() {
		run("image", "prune", "-f")
	}
	return errors.Join(errs...)
}

func lines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// known is the names in list that podman's output names.
func known(out string, list []string) []string {
	var got []string
	for _, name := range lines(out) {
		if contains(list, name) && !contains(got, name) {
			got = append(got, name)
		}
	}
	return got
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// plain is a podman ID or reference that cannot be read as an option.
func plain(s string) bool { return s != "" && !strings.HasPrefix(s, "-") }
