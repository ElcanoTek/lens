// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package firecrawl

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// fakePodman answers listings from a table keyed by the joined arguments
// and records every call; fail names calls that exit non-zero.
type fakePodman struct {
	out   map[string]string
	fail  map[string]bool
	calls []string
}

func (f *fakePodman) run(_ context.Context, args ...string) (string, error) {
	call := strings.Join(args, " ")
	f.calls = append(f.calls, call)
	if f.fail[call] {
		return "", errors.New("exit status 125")
	}
	return f.out[call], nil
}

const (
	psPodman = "ps -a --filter label=io.podman.compose.project=elcano-firecrawl --format {{.ID}} {{.Names}}"
	psDocker = "ps -a --filter label=com.docker.compose.project=elcano-firecrawl --format {{.ID}} {{.Names}}"
	volLs    = "volume ls --format {{.Name}}"
	netLs    = "network ls --format {{.Name}}"
	imgLs    = "images --format {{.ID}} {{.Repository}}:{{.Tag}}"
)

// A box that ran the stack: what the retired stack made is found, and only
// that: another project's container labelled like it but not named after
// it, other volumes and networks, the deep-scrape image and an option-like
// name are left alone.
func leftoverBox() *fakePodman {
	return &fakePodman{out: map[string]string{
		psPodman: "aaa111 elcano-firecrawl_api_1\nbbb222 elcano-firecrawl-worker-1\nccc333 someone-else\n",
		psDocker: "aaa111 elcano-firecrawl_api_1\nddd444 elcano-firecrawl_redis_1\n-x elcano-firecrawl_bad\n",
		volLs:    "elcano-firecrawl_nuq-postgres-data\nclient-data\n",
		netLs:    "podman\nelcano-firecrawl_backend\nelcano-firecrawl_default\n",
		imgLs: "i1 ghcr.io/firecrawl/firecrawl:latest\ni2 docker.io/library/redis:alpine\n" +
			"i3 docker.io/selenium/standalone-chrome:latest\ni4 ghcr.io/firecrawl/playwright-service:<none>\n" +
			"i5 docker.io/library/redis:7\n",
	}}
}

func TestFindListsOnlyTheRetiredStack(t *testing.T) {
	got, err := Find(context.Background(), leftoverBox().run)
	if err != nil {
		t.Fatal(err)
	}
	want := Leftovers{
		Containers: []string{"aaa111", "bbb222", "ddd444"},
		Volumes:    []string{"elcano-firecrawl_nuq-postgres-data"},
		Networks:   []string{"elcano-firecrawl_backend", "elcano-firecrawl_default"},
		Images:     []string{"ghcr.io/firecrawl/firecrawl:latest", "docker.io/library/redis:alpine", "i4"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("found %+v\nwant %+v", got, want)
	}
	if got.String() != "3 containers, 1 volume, 2 networks, 3 images" {
		t.Errorf("String() = %q", got.String())
	}
}

func TestFindOnACleanBoxFindsNothing(t *testing.T) {
	got, err := Find(context.Background(), (&fakePodman{}).run)
	if err != nil || !got.Empty() || got.String() != "nothing" {
		t.Fatalf("Find = %+v (%q), %v", got, got.String(), err)
	}
}

// A listing that fails is an error, never read as nothing left (doctor
// would then report a clean box it could not check).
func TestFindReportsAListingThatFails(t *testing.T) {
	for _, call := range []string{psPodman, psDocker, volLs, netLs, imgLs} {
		f := leftoverBox()
		f.fail = map[string]bool{call: true}
		if _, err := Find(context.Background(), f.run); err == nil {
			t.Errorf("a failing %q was not reported", call)
		}
	}
}

// Containers go first (with their anonymous volumes), then volumes,
// networks and images, then dangling layers; a step that fails does not
// stop the rest and is reported.
func TestRemoveRemovesInOrderAndReportsFailures(t *testing.T) {
	l, err := Find(context.Background(), leftoverBox().run)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakePodman{fail: map[string]bool{"rmi docker.io/library/redis:alpine": true}}
	err = Remove(context.Background(), f.run, l)
	want := []string{
		"rm -f -v aaa111", "rm -f -v bbb222", "rm -f -v ddd444",
		"volume rm elcano-firecrawl_nuq-postgres-data",
		"network rm elcano-firecrawl_backend", "network rm elcano-firecrawl_default",
		"rmi ghcr.io/firecrawl/firecrawl:latest", "rmi docker.io/library/redis:alpine", "rmi i4",
		"image prune -f",
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
	if err == nil || !strings.Contains(err.Error(), "podman rmi docker.io/library/redis:alpine") {
		t.Fatalf("Remove = %v, want the failed rmi reported", err)
	}
}

func TestRemoveOfNothingRunsNothing(t *testing.T) {
	f := &fakePodman{}
	if err := Remove(context.Background(), f.run, Leftovers{}); err != nil || len(f.calls) != 0 {
		t.Fatalf("Remove(nothing) = %v, calls %v", err, f.calls)
	}
}
