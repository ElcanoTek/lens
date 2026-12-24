// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deployfiles

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"

	lens "github.com/ElcanoTek/lens"
)

func files(t *testing.T, dir string) map[string]fs.FileMode {
	t.Helper()
	out := map[string]fs.FileMode{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out[rel] = fi.Mode()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// What a box gets is what the repository has, byte for byte: every file in
// deploy/ and scripts/lib/, and the scripts a box runs. The modes are fixed,
// whatever the umask.
func TestExtractWritesTheRepositorysDeployFiles(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	repo := filepath.Join("..", "..")
	dir := filepath.Join(t.TempDir(), "out")
	if err := Extract(dir); err != nil {
		t.Fatal(err)
	}
	got := files(t, dir)
	for name, mode := range got {
		if mode.IsDir() {
			if mode.Perm() != 0o755 {
				t.Errorf("%s: %v, want 0755", name, mode)
			}
			continue
		}
		want := fs.FileMode(0o644)
		if filepath.Dir(name) == "scripts" && strings.HasSuffix(name, ".sh") {
			want = 0o755
		}
		if mode != want {
			t.Errorf("%s: %v, want %v", name, mode, want)
		}
		a, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(repo, name))
		if err != nil || !bytes.Equal(a, b) {
			t.Errorf("%s is not the repository's (%v)", name, err)
		}
	}
	// A new file in deploy/ or scripts/lib/ is carried without being named.
	var want []string
	for _, top := range []string{"deploy", "scripts/lib"} {
		for name, mode := range files(t, filepath.Join(repo, top)) {
			if mode.IsRegular() {
				want = append(want, filepath.Join(top, name))
			}
		}
	}
	want = append(want, "scripts/update.sh", "scripts/rollback.sh", "scripts/bootstrap.sh", "scripts/host.sh", "scripts/cosign.lock")
	for _, name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("the binary does not carry %s", name)
		}
	}
}

func TestExtractRefusesLinksTraversalAndExistingFolders(t *testing.T) {
	base := t.TempDir()
	at := func(p ...string) string { return filepath.Join(append([]string{base}, p...)...) }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(at("real"), 0o755))
	must(os.Symlink("real", at("link")))
	must(os.Symlink("nowhere", at("dangling")))
	must(os.WriteFile(at("file"), []byte("x"), 0o644))
	must(os.MkdirAll(at("has-scripts", "scripts"), 0o755))
	must(os.WriteFile(at("has-scripts", "scripts", "mine"), []byte("x"), 0o644))
	must(os.Mkdir(at("has-link"), 0o755))
	must(os.Symlink(at("real"), at("has-link", "deploy")))
	for name, dir := range map[string]string{
		"empty": "", "symlink": at("link"), "symlink with a slash": at("link") + "/", "dangling symlink": at("dangling"),
		"a file": at("file"), "dot dot": at("real") + "/../real", "relative dot dot": "../x",
		"no parent": at("missing", "x"), "scripts/ exists": at("has-scripts"), "deploy is a link": at("has-link"),
	} {
		if err := Extract(dir); err == nil {
			t.Errorf("%s: Extract(%q) succeeded", name, dir)
		}
	}
	if left := files(t, at("real")); len(left) != 1 {
		t.Errorf("written through a refused path: %v", left)
	}
	if _, err := os.Lstat(at("nowhere")); err == nil {
		t.Error("a dangling link's target was made")
	}
	// What was there stays; what the failed call made goes.
	if left := files(t, at("has-scripts")); len(left) != 3 || !left[filepath.Join("scripts", "mine")].IsRegular() {
		t.Errorf("after the refusal: %v", left)
	}
	must(Extract(at("real"))) // an existing empty folder is fine
	if err := Extract(at("real")); err == nil {
		t.Error("a second extract overwrote the first")
	}
}

// An embedded tree that fails part way leaves nothing of its own behind.
func TestExtractCleansUpAfterAnError(t *testing.T) {
	dir := t.TempDir()
	src := fstest.MapFS{
		"deploy/a":     {Data: []byte("a")},
		"scripts/b.sh": {Data: []byte("b")},
		"scripts/l":    {Data: []byte("x"), Mode: fs.ModeSymlink},
	}
	if err := extract(src, dir); err == nil {
		t.Fatal("an embedded symlink was accepted")
	}
	if left := files(t, dir); len(left) != 1 {
		t.Errorf("left behind: %v", left)
	}
}

func TestExtractDeployCommand(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	var out, errb bytes.Buffer
	for _, args := range [][]string{nil, {"a", "b"}, {"--force", dir}, {"--"}} {
		if got := Main(args, &out, &errb); got != 2 {
			t.Errorf("%v = %d, want 2", args, got)
		}
	}
	if got := Main([]string{"--help"}, &out, &errb); got != 0 || !strings.Contains(out.String(), "usage: lens extract-deploy DIR") {
		t.Errorf("--help = %d %q", got, out.String())
	}
	if got := Main([]string{dir}, &out, &errb); got != 0 {
		t.Fatalf("extract = %d: %s", got, errb.String())
	}
	if got := Main([]string{dir}, &out, &errb); got != 1 {
		t.Errorf("extract again = %d, want 1", got)
	}
	top, err := fs.ReadDir(lens.DeployFiles, ".")
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(top))
	for _, e := range top {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, tops) {
		t.Errorf("the binary embeds %v, Extract writes %v", names, tops)
	}
}
