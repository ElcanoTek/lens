// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ElcanoTek/lens/internal/migrate"
	"github.com/ElcanoTek/lens/internal/runner"
)

type migrateHarness struct {
	migrateDeps
	app, state string
	runs       []runner.Spec
	// checks counts the data-in-use questions, which inUse answers.
	checks    int
	inUse     func(spec runner.Spec) (int, error)
	envWrites [][2]string
	staged    bool
	cleaned   bool
	out, err  bytes.Buffer
}

func newMigrateHarness(t *testing.T, env string) *migrateHarness {
	t.Helper()
	h := &migrateHarness{app: t.TempDir()}
	h.state = filepath.Join(t.TempDir(), "lens")
	if err := os.WriteFile(filepath.Join(h.app, ".env"), []byte(env), 0o640); err != nil {
		t.Fatal(err)
	}
	me := serviceAccount()
	h.migrateDeps = migrateDeps{
		geteuid: func() int { return 0 },
		trusted: func(string) error { return nil },
		lookup:  func(string) (runner.Account, error) { return me, nil },
		stage: func() (string, func(), error) {
			h.staged = true
			return "/run/lens-runner/lens-test", func() { h.cleaned = true }, nil
		},
		run: func(_ context.Context, user, home string, spec runner.Spec) (int, error) {
			if user != "lens" || home != h.app {
				t.Fatalf("runner for %s in %s", user, home)
			}
			if len(spec.Args) > 1 && spec.Args[0] == "internal" && spec.Args[1] == "data-in-use" {
				h.checks++
				return h.inUse(spec)
			}
			h.runs = append(h.runs, spec)
			return 0, nil
		},
		setEnv: func(_, user string, v [][2]string) error {
			if user != "lens" {
				t.Fatalf(".env written for %q, want the selected account", user)
			}
			h.envWrites = append(h.envWrites, v...)
			return nil
		},
		retireData: func(app, state string, stdout io.Writer) error {
			return migrate.RetireData(app, state, uint32(os.Geteuid()), time.Now().UTC(), stdout)
		},
	}
	// The service's answer, from the same code the service runs, with the
	// defaults in this test's state directory.
	h.inUse = func(spec runner.Spec) (int, error) {
		why, err := migrate.DataInUse(h.app, map[string]string{
			"LENS_ACCESS_DB": filepath.Join(h.state, "access.db"), "LENS_API_TOKEN_DB": filepath.Join(h.state, "api_tokens.db"),
		})
		if err != nil {
			return 1, nil
		}
		if why != "" {
			_, _ = io.WriteString(spec.Stdout, why+"\n")
			return dataInUseExit, nil
		}
		return 0, nil
	}
	h.stdout, h.stderr = &h.out, &h.err
	return h
}

func (h *migrateHarness) migrate() int {
	return h.migrateDeps.migrate([]string{"--app-dir", h.app, "--state-dir", h.state, "--user", "lens"})
}

// Root makes /var/lib/lens (the unit no longer has systemd do it), runs the
// migration as the service from a staged copy of itself, and writes the
// constant target into its own .env only when .env named the legacy default.
func TestInternalMigrateRunsAsTheServiceAndRewritesEnvItself(t *testing.T) {
	h := newMigrateHarness(t, "")
	h.stdout = &h.out
	legacy := filepath.Join(h.app, "data", "access.db")
	if err := os.WriteFile(filepath.Join(h.app, ".env"), []byte(`LENS_ACCESS_DB="`+legacy+"\"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if code := h.migrate(); code != 0 {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	fi, err := os.Lstat(h.state)
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o750 {
		t.Fatalf("state dir: %v %v", fi, err)
	}
	if !h.staged || !h.cleaned || len(h.runs) != 1 {
		t.Fatalf("staged %v cleaned %v runs %v", h.staged, h.cleaned, h.runs)
	}
	spec := h.runs[0]
	want := []string{"migrate-access-db", "--legacy", legacy, "--target", filepath.Join(h.state, "access.db"),
		"--env-file", filepath.Join(h.app, ".env"), "--owner", "lens", "--keep-env"}
	if spec.Binary != "/run/lens-runner/lens-test" || !slices.Equal(spec.Args, want) {
		t.Fatalf("service step %s %v", spec.Binary, spec.Args)
	}
	if len(h.envWrites) != 1 || h.envWrites[0] != [2]string{"LENS_ACCESS_DB", filepath.Join(h.state, "access.db")} {
		t.Fatalf("env writes %v", h.envWrites)
	}

	// A custom path, or none, is left alone; an existing state dir is kept.
	for _, env := range []string{"", "LENS_ACCESS_DB=/srv/custom.db\n"} {
		h2 := newMigrateHarness(t, env)
		if err := os.Mkdir(h2.state, 0o700); err != nil {
			t.Fatal(err)
		}
		ownByService(t, h2.state)
		if code := h2.migrate(); code != 0 || len(h2.envWrites) != 0 {
			t.Fatalf("env %q: exit %d, writes %v: %s", env, code, h2.envWrites, h2.err.String())
		}
		if fi, _ := os.Stat(h2.state); fi.Mode().Perm() != 0o700 {
			t.Fatal("root changed an existing state directory's mode")
		}
	}
}

// Once the access database lives in the state directory (the service step
// succeeded and .env names no database in data/), the legacy data folder is
// retired into the home's root-only .lens-retired, where a later update
// purges it; while the step fails, or .env still names it, data stays.
func TestInternalMigrateRetiresTheLegacyDataFolder(t *testing.T) {
	h := newMigrateHarness(t, "")
	target := filepath.Join(h.state, "access.db")
	if err := os.WriteFile(filepath.Join(h.app, ".env"), []byte(`LENS_ACCESS_DB="`+target+"\"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(h.app, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.app, "data", "access.db"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	failing := *h
	failing.run = func(context.Context, string, string, runner.Spec) (int, error) { return 1, nil }
	if code := failing.migrateDeps.migrate([]string{"--app-dir", h.app, "--state-dir", h.state, "--user", "lens"}); code == 0 {
		t.Fatal("a failed service step exited 0")
	}
	if _, err := os.Lstat(filepath.Join(h.app, "data", "access.db")); err != nil {
		t.Fatalf("data was retired although the service step failed: %v", err)
	}

	if code := h.migrate(); code != 0 {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	if _, err := os.Lstat(filepath.Join(h.app, "data")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("data is still in the home: %v", err)
	}
	if m, _ := filepath.Glob(filepath.Join(h.app, ".lens-retired", "*", "data", "access.db")); len(m) != 1 {
		t.Fatalf("retired data: %v; stdout %s", m, h.out.String())
	}
	if !strings.Contains(h.out.String(), "retired "+filepath.Join(h.app, "data")) {
		t.Errorf("stdout does not say data was retired: %s", h.out.String())
	}
}

// Root retires data only on the service's clean "no": when the service
// says a database resolves into data (a link in its state directory, which
// only the service may follow), or cannot be asked, data stays and the step
// still succeeds.
func TestInternalMigrateKeepsDataTheServiceStillResolvesInto(t *testing.T) {
	for name, answer := range map[string]func(runner.Spec) (int, error){
		"in use": func(s runner.Spec) (int, error) {
			_, _ = io.WriteString(s.Stdout, "LENS_API_TOKEN_DB resolves into data\n")
			return dataInUseExit, nil
		},
		"error":       func(runner.Spec) (int, error) { return 1, nil },
		"runner fail": func(runner.Spec) (int, error) { return 0, errors.New("timed out") },
	} {
		h := newMigrateHarness(t, "LENS_ACCESS_DB='/var/lib/lens/access.db'\n")
		h.inUse = answer
		if err := os.MkdirAll(filepath.Join(h.app, "data"), 0o700); err != nil {
			t.Fatal(err)
		}
		if code := h.migrate(); code != 0 {
			t.Fatalf("%s: exit %d: %s", name, code, h.err.String())
		}
		if h.checks != 1 {
			t.Fatalf("%s: the service was asked %d times", name, h.checks)
		}
		if _, err := os.Lstat(filepath.Join(h.app, "data")); err != nil {
			t.Errorf("%s: data was retired: %v", name, err)
		}
		if !strings.Contains(h.out.String(), "kept "+filepath.Join(h.app, "data")) {
			t.Errorf("%s: stdout does not say data was kept: %s", name, h.out.String())
		}
	}
}

// A state directory whose parent is reached through a symlink root owns
// (/var/lib on other storage) is made in the link's target: the parent passed
// the root-trusted check, which follows only root's links.
func TestInternalMigrateMakesTheStateDirBehindARootLinkedParent(t *testing.T) {
	h := newMigrateHarness(t, "")
	storage := t.TempDir()
	link := filepath.Join(t.TempDir(), "lib")
	if err := os.Symlink(storage, link); err != nil {
		t.Fatal(err)
	}
	h.state = filepath.Join(link, "lens")
	if code := h.migrate(); code != 0 {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	fi, err := os.Lstat(filepath.Join(storage, "lens"))
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o750 {
		t.Fatalf("state dir in the link's target: %v %v", fi, err)
	}
	if len(h.runs) != 1 {
		t.Fatalf("runs %v", h.runs)
	}
}

func TestInternalMigrateRefusals(t *testing.T) {
	for name, tweak := range map[string]func(h *migrateHarness){
		"not root":   func(h *migrateHarness) { h.geteuid = func() int { return 1000 } },
		"old layout": func(h *migrateHarness) { h.trusted = func(string) error { return errors.New("owned by uid 990") } },
		"root as service": func(h *migrateHarness) {
			h.lookup = func(string) (runner.Account, error) { return runner.Account{}, nil }
		},
		"state is a link":  func(h *migrateHarness) { _ = os.Symlink(h.app, h.state) },
		"state is a file":  func(h *migrateHarness) { _ = os.WriteFile(h.state, nil, 0o600) },
		"state is foreign": func(h *migrateHarness) { _ = os.Mkdir(h.state, 0o750); h.lookup = otherOwner },
	} {
		h := newMigrateHarness(t, "")
		tweak(h)
		if code := h.migrate(); code != 1 || len(h.runs) != 0 || len(h.envWrites) != 0 {
			t.Errorf("%s: exit %d, runs %v, writes %v", name, code, h.runs, h.envWrites)
		}
		if name == "state is a link" {
			if fi, _ := os.Lstat(h.state); fi.Mode()&os.ModeSymlink == 0 {
				t.Errorf("%s: the link was replaced", name)
			}
		}
		if !strings.Contains(h.err.String(), "migrate-access-db") {
			t.Errorf("%s: stderr %q", name, h.err.String())
		}
	}
	// A failed service step is passed on, and .env is not touched.
	h := newMigrateHarness(t, `LENS_ACCESS_DB="`+"x"+"\"\n")
	h.run = func(context.Context, string, string, runner.Spec) (int, error) { return 3, nil }
	if code := h.migrate(); code != 3 || len(h.envWrites) != 0 {
		t.Fatalf("failed step: exit %d, writes %v", code, h.envWrites)
	}
}

// serviceAccount is the account the harness's lookup returns: the test user,
// or under root a non-root uid (every service step refuses uid 0).
func serviceAccount() runner.Account {
	if os.Getuid() == 0 {
		return runner.Account{Name: "lens", UID: 65534, GID: 65534}
	}
	return runner.Account{Name: "lens", UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
}

// ownByService gives path to serviceAccount under root.
func ownByService(t *testing.T, path string) {
	t.Helper()
	if os.Getuid() == 0 {
		if err := os.Chown(path, 65534, 65534); err != nil {
			t.Fatal(err)
		}
	}
}

func otherOwner(string) (runner.Account, error) {
	return runner.Account{Name: "lens", UID: serviceAccount().UID + 1, GID: 1}, nil
}
