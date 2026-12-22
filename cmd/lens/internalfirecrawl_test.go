// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `lens internal firecrawl` runs this release's binary, and only its
// firecrawl-service verb, as the service through the runner: root itself
// never runs podman or reads the service's storage.
func TestInternalFirecrawlRunsItsServiceHalfAsTheService(t *testing.T) {
	f := newFakeHome(0, true, lensAcct)
	self := "/opt/lens/releases/r1/bin/lens"
	f.deps.executable = func() (string, error) { return self, nil }
	if code := f.deps.firecrawlMain([]string{"--app-dir", "/opt/lens/", "--user", "lens"}); code != 0 {
		t.Fatalf("exit %d: %s", code, f.stderr.String())
	}
	if len(f.runs) != 1 || f.runs[0].Binary != self || strings.Join(f.runs[0].Args, " ") != "internal firecrawl-service" ||
		f.runs[0].Timeout != firecrawlTimeout || f.users[0] != "lens /opt/lens" {
		t.Fatalf("runs %+v users %v", f.runs, f.users)
	}
}

func TestInternalFirecrawlRefuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		f       *fakeHome
		args    []string
		code    int
		message string
	}{
		{"not root", newFakeHome(1000, true, lensAcct), []string{"--app-dir", "/opt/lens"}, 1, "needs root"},
		{"untrusted", newFakeHome(0, false, lensAcct), []string{"--app-dir", "/opt/lens"}, 1, "not on the new layout"},
		{"extra argument", newFakeHome(0, true, lensAcct), []string{"--app-dir", "/opt/lens", "ps"}, 2, "usage"},
	} {
		tc.f.deps.executable = func() (string, error) { return "/opt/lens/releases/r1/bin/lens", nil }
		if code := tc.f.deps.firecrawlMain(tc.args); code != tc.code || !strings.Contains(tc.f.stderr.String(), tc.message) || len(tc.f.runs) != 0 {
			t.Errorf("%s: exit %d, runs %v, stderr %q", tc.name, code, tc.f.runs, tc.f.stderr.String())
		}
	}
	f := newFakeHome(0, true, lensAcct)
	f.deps.executable = func() (string, error) { return "", errors.New("no /proc") }
	if code := f.deps.firecrawlMain([]string{"--app-dir", "/opt/lens"}); code != 1 || len(f.runs) != 0 {
		t.Errorf("unknown executable: exit %d, runs %v", code, f.runs)
	}
}

// The service half removes what it finds and says so; does nothing on a
// clean box or one without podman; and never starts podman without the
// service's runtime directory or reads a failed listing as a clean box.
func TestFirecrawlServiceHalf(t *testing.T) {
	dir := t.TempDir()
	podman := filepath.Join(dir, "podman")
	if err := os.WriteFile(podman, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	leftover := func(_ context.Context, args ...string) (string, error) {
		if strings.Join(args, " ") == "volume ls --format {{.Name}}" {
			return "elcano-firecrawl_nuq-postgres-data\n", nil
		}
		return "", nil
	}
	var calls []string
	recording := func(ctx context.Context, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		return leftover(ctx, args...)
	}
	var out, errOut bytes.Buffer
	if code := firecrawlService(context.Background(), podman, "/run/user/987", recording, &out, &errOut); code != 0 ||
		out.String() != "removed the retired Firecrawl stack's 1 volume\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
	if !strings.Contains(strings.Join(calls, "\n"), "volume rm elcano-firecrawl_nuq-postgres-data") {
		t.Fatalf("the volume was not removed: %v", calls)
	}

	never := func(context.Context, ...string) (string, error) {
		t.Fatal("podman ran")
		return "", nil
	}
	out.Reset()
	if code := firecrawlService(context.Background(), filepath.Join(dir, "missing"), "/run/user/987", never, &out, &errOut); code != 0 || out.Len() != 0 {
		t.Errorf("no podman: exit %d, stdout %q", code, out.String())
	}
	errOut.Reset()
	if code := firecrawlService(context.Background(), podman, "", never, &out, &errOut); code != 1 ||
		!strings.Contains(errOut.String(), "no runtime directory") {
		t.Errorf("no runtime directory: exit %d, stderr %q", code, errOut.String())
	}
	errOut.Reset()
	failing := func(context.Context, ...string) (string, error) { return "", errors.New("exit status 125") }
	if code := firecrawlService(context.Background(), podman, "/run/user/987", failing, &out, &errOut); code != 1 ||
		!strings.Contains(errOut.String(), "listing containers") {
		t.Errorf("failed listing: exit %d, stderr %q", code, errOut.String())
	}
	out.Reset()
	clean := func(context.Context, ...string) (string, error) { return "", nil }
	if code := firecrawlService(context.Background(), podman, "/run/user/987", clean, &out, &errOut); code != 0 || out.Len() != 0 {
		t.Errorf("clean box: exit %d, stdout %q", code, out.String())
	}
}
