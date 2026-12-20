// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package release

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// trusting stands in for trust.CheckTree: the tests build trees the test
// user owns.
var trusting = Tree{CheckTree: func(string) error { return nil }}

// incoming builds an unsealed release folder the way update.sh assembles
// one: a binary, scripts, the unit and the layout marker.
func incoming(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), ".incoming-x")
	files := map[string]struct {
		body string
		mode os.FileMode
	}{
		"bin/lens":                    {"#!/bin/sh\n", 0o700},
		"scripts/update.sh":           {"#!/bin/bash\n", 0o775},
		"scripts/lib/deploy.sh":       {"# lib\n", 0o664},
		"deploy/lens-layout2.service": {"[Unit]\n", 0o600},
		LayoutFile:                    {"2\n", 0o644},
		"REVISION":                    {"abc\n", 0o644},
	}
	for rel, f := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o775); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(f.body), f.mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, f.mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
}

func TestSealNormalisesModesAndWritesTheManifestLast(t *testing.T) {
	dir := incoming(t)
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]os.FileMode{
		".": 0o755, "bin": 0o755, "scripts/lib": 0o755,
		"bin/lens": 0o755, "scripts/update.sh": 0o755, "scripts/lib/deploy.sh": 0o644,
		"deploy/lens-layout2.service": 0o644, ManifestName: 0o644,
	} {
		if got := mode(t, filepath.Join(dir, rel)); got != want {
			t.Errorf("%s: mode %04o, want %04o", rel, got, want)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 6 || !strings.HasSuffix(lines[0], " 0644 REVISION") || !strings.HasSuffix(lines[5], " 0755 scripts/update.sh") {
		t.Fatalf("manifest:\n%s", raw)
	}
	if err := trusting.Verify(dir); err != nil {
		t.Fatalf("a freshly sealed release does not verify: %v", err)
	}
}

// A setuid or setgid file fails the build: nothing root installs may carry
// either bit, and Seal must not quietly clear one either.
func TestSealRefusesASetuidOrSetgidFile(t *testing.T) {
	for _, bit := range []os.FileMode{os.ModeSetuid, os.ModeSetgid} {
		dir := incoming(t)
		bin := filepath.Join(dir, "bin", "lens")
		if err := os.Chmod(bin, 0o755|bit); err != nil {
			t.Fatal(err)
		}
		if mode(t, bin)&bit == 0 {
			t.Skipf("this filesystem does not keep the %v bit", bit)
		}
		err := Seal(dir)
		if err == nil || !strings.Contains(err.Error(), "setuid or setgid") {
			t.Fatalf("%v: Seal = %v", bit, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, ManifestName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("a refused release has a MANIFEST")
		}
		if mode(t, bin)&bit == 0 {
			t.Fatal("Seal cleared the bit instead of refusing")
		}
	}
}

func TestSealRefusesWhatNoReleaseHolds(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, dir string){
		"symlink": func(t *testing.T, dir string) {
			if err := os.Symlink("/etc/shadow", filepath.Join(dir, "scripts", "x")); err != nil {
				t.Fatal(err)
			}
		},
		"fifo": func(t *testing.T, dir string) {
			if err := syscall.Mkfifo(filepath.Join(dir, "deploy", "fifo"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"hard link": func(t *testing.T, dir string) {
			if err := os.Link(filepath.Join(dir, "REVISION"), filepath.Join(dir, "deploy", "again")); err != nil {
				t.Fatal(err)
			}
		},
		"control character": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "deploy", "a\nb"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"manifest": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, ManifestName), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"no layout marker": func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, LayoutFile)); err != nil {
				t.Fatal(err)
			}
		},
		"layout 1": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, LayoutFile), []byte("1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := incoming(t)
			plant(t, dir)
			if err := Seal(dir); err == nil {
				t.Fatal("sealed")
			}
		})
	}
}

func TestVerifyRefusesAnyChangeAfterTheSeal(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, dir string){
		"changed byte": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "bin", "lens"), []byte("#!/bin/sh\nevil\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"extra file": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "scripts", "extra.sh"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"missing file": func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "scripts", "update.sh")); err != nil {
				t.Fatal(err)
			}
		},
		"mode": func(t *testing.T, dir string) {
			if err := os.Chmod(filepath.Join(dir, "scripts", "lib", "deploy.sh"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"no manifest": func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, ManifestName)); err != nil {
				t.Fatal(err)
			}
		},
		"malformed manifest": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, ManifestName), []byte("nope\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"escaping manifest path": func(t *testing.T, dir string) {
			raw, _ := os.ReadFile(filepath.Join(dir, ManifestName))
			raw = append(raw, []byte(strings.Repeat("a", 64)+" 0644 ../x\n")...)
			if err := os.WriteFile(filepath.Join(dir, ManifestName), raw, 0o644); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := incoming(t)
			if err := Seal(dir); err != nil {
				t.Fatal(err)
			}
			change(t, dir)
			if err := trusting.Verify(dir); err == nil {
				t.Fatal("verified")
			}
		})
	}
}

// Verify asks the root-trusted tree check first, and a tree it refuses
// never verifies, whatever its MANIFEST says.
func TestVerifyNeedsARootTrustedTree(t *testing.T) {
	dir := incoming(t)
	if err := Seal(dir); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("not root's")
	if err := (Tree{CheckTree: func(string) error { return refused }}).Verify(dir); !errors.Is(err, refused) {
		t.Fatalf("Verify = %v", err)
	}
	if os.Geteuid() != 0 {
		if err := Verify(dir); err == nil {
			t.Fatal("a tree the test user owns passed the real check")
		}
	}
}

// ValidID accepts exactly the ids the scripts make (lens_l2_valid_id): a
// release tag or a source id, never anything that could leave releases/.
func TestValidID(t *testing.T) {
	for id, want := range map[string]bool{
		"v2026.12.20.1":                     true,
		"v2026.12.20.12":                    true,
		"src-0123456789ab-20261220T061055Z": true,
		"v2026.12.20.0":                     false,
		"v2026.12.20":                       false,
		"src-0123456789AB-20261220T061055Z": false,
		"src-0123456789ab-20261220T061055":  false,
		"..":                                false,
		"v2026.12.20.1/../x":                false,
		"":                                  false,
	} {
		if got := ValidID(id); got != want {
			t.Errorf("ValidID(%q) = %v, want %v", id, got, want)
		}
	}
}
