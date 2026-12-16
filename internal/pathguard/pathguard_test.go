// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package pathguard

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// nobodyElse guards against an account that owns nothing and writes only
// world-writable directories, so the test's own temp dirs are safe.
func nobodyElse() Other {
	return Other{
		Owns:     func(Info) bool { return false },
		CanWrite: func(fi Info) bool { return fi.Mode.Perm()&0o002 != 0 },
	}
}

func TestResolveFollowsLinksTheWayTheKernelDoes(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "a", "b")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	// rel -> a/b (relative), abs -> base/rel (absolute, through rel), up -> a/b/..
	if err := os.Symlink("a/b", filepath.Join(base, "rel")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "rel"), filepath.Join(base, "abs")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		filepath.Join(base, "abs"):         target,
		base + "/rel/..":                   filepath.Join(base, "a"),
		filepath.Join(base, "a", ".", "b"): target,
	} {
		resolved, found, err := Resolve(path, nobodyElse())
		if err != nil || found != "" || resolved != want {
			t.Errorf("Resolve(%s) = %q, %q, %v; want %q", path, resolved, found, err, want)
		}
	}
	loop := filepath.Join(base, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Resolve(loop, nobodyElse()); err == nil || !strings.Contains(err.Error(), "too many levels") {
		t.Fatalf("a link loop: %v", err)
	}
}

func TestResolveStopsAtTheFirstStepAnotherAccountCanChange(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	open := filepath.Join(base, "open")
	if err := os.MkdirAll(filepath.Join(open, "deep", "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	// Reached through a link whose target passes the world-writable dir.
	if err := os.Symlink(filepath.Join(open, "deep"), filepath.Join(base, "via")); err != nil {
		t.Fatal(err)
	}
	if _, found, err := Resolve(filepath.Join(base, "via", "dir"), nobodyElse()); err != nil || found != open {
		t.Fatalf("found %q, %v; want %s", found, err, open)
	}
	// A sticky world-writable directory is fine unless the other owns the entry.
	if err := os.Chmod(open, os.ModeSticky|0o777); err != nil {
		t.Fatal(err)
	}
	if _, found, err := Resolve(filepath.Join(base, "via", "dir"), nobodyElse()); err != nil || found != "" {
		t.Fatalf("sticky: found %q, %v", found, err)
	}
	// But an entry the other owns in a sticky directory is one it may remove
	// and replace: here the test's account owns open/deep.
	me := os.Getuid()
	owner := Other{
		Owns:     func(fi Info) bool { return fi.UID == me && fi.Mode&os.ModeSticky == 0 },
		CanWrite: func(fi Info) bool { return fi.Mode.Perm()&0o002 != 0 },
	}
	if _, found, err := Resolve(filepath.Join(open, "deep", "dir"), owner); err != nil || found == "" {
		t.Fatalf("an entry the other owns in a sticky dir: found %q, %v", found, err)
	}
}

func TestOpenRegularRefusesLinksFIFOsAndDirectories(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if raw, err := ReadRegular(file, 4); err != nil || string(raw) != "data" {
		t.Fatalf("regular file: %q %v", raw, err)
	}
	if _, err := ReadRegular(file, 3); err == nil {
		t.Fatal("read past the limit")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRegular(link); !errors.Is(err, ErrLink) {
		t.Fatalf("link: %v", err)
	}
	if _, err := OpenRegular(dir); err == nil {
		t.Fatal("opened a directory")
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("fixture: mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() { _, err := OpenRegular(fifo); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("opened a FIFO")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("blocked on a FIFO")
	}
}

func TestOthersCanReplace(t *testing.T) {
	dir := t.TempDir()
	if found, err := OthersCanReplace(dir); err != nil || found != "" {
		t.Fatalf("own dir: %q %v", found, err)
	}
	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	if found, err := OthersCanReplace(dir); err != nil || found != dir {
		t.Fatalf("group-writable dir: %q %v", found, err)
	}
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OthersCanReplace(file); err == nil {
		t.Fatal("accepted a file as a directory")
	}
}
