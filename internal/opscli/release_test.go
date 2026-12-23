// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package opscli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ElcanoTek/lens/internal/release"
	"github.com/ElcanoTek/lens/internal/runner/runnertest"
	"github.com/ElcanoTek/lens/internal/trust"
)

// unreadableClone is a source clone the caller cannot look into, as root's
// 0700 /opt/lens-src is to an operator.
func unreadableClone(t *testing.T) string {
	t.Helper()
	parent := filepath.Join(t.TempDir(), "closed")
	src := filepath.Join(parent, "lens-src")
	if err := os.MkdirAll(filepath.Join(src, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	if _, err := os.Stat(filepath.Join(src, ".git")); err == nil {
		t.Skip("the test user can read any directory (root)")
	}
	return src
}

// On the new layout an operator's `lens update` re-runs itself as root
// before it touches anything: the clone is root's 0700 /opt/lens-src, which
// the operator cannot even stat.
func TestNewLayoutUpdateAsAnOperatorReexecsAsRootFirst(t *testing.T) {
	src := unreadableClone(t)
	for _, cmd := range []string{"update", "rebuild", "rollback", "host"} {
		h := newHarness(t, 1000, map[string]string{"LENS_SRC_DIR": src})
		h.trusted["/opt/lens"] = true
		if code := h.Main(cmd, []string{"--yes"}); code != 0 {
			t.Fatalf("%s: exit %d: %s", cmd, code, h.stderr.String())
		}
		if got, want := strings.Join(h.lastExec(t).argv, " "), sudoPrefix+" /opt/lens/bin/lens "+cmd+" --yes"; got != want {
			t.Errorf("%s:\n got %s\nwant %s", cmd, got, want)
		}
	}
}

// As root on the new layout, update, rebuild, host and rollback run the
// current release's own script from its verified releases/<id> folder, told
// the clone with --repo for update; never a script from the clone.
func TestNewLayoutRootRunsTheCurrentReleasesScripts(t *testing.T) {
	cur := "/opt/lens/releases/v2026.12.20.1/scripts/"
	for _, tc := range []struct {
		cmd, script, want string
	}{
		{"update", "update.sh", "env bash " + cur + "update.sh --repo /opt/lens-src --yes"},
		{"rebuild", "update.sh", "env LENS_UPDATE_NO_PULL=1 LENS_UPDATE_YES=1 bash " + cur + "update.sh --repo /opt/lens-src --yes"},
		{"host", "host.sh", "env bash " + cur + "host.sh --yes"},
		{"rollback", "rollback.sh", "env bash " + cur + "rollback.sh --yes"},
	} {
		h := newHarness(t, 0, nil)
		h.trusted["/opt/lens"] = true
		if code := h.Main(tc.cmd, []string{"--yes"}); code != 0 {
			t.Fatalf("%s: exit %d: %s", tc.cmd, code, h.stderr.String())
		}
		if got := strings.Join(h.lastExec(t).argv, " "); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.cmd, got, tc.want)
		}

		// A current release that does not verify runs nothing.
		h = newHarness(t, 0, nil)
		h.trusted["/opt/lens"] = true
		h.unverified = true
		if code := h.Main(tc.cmd, nil); code != 1 || len(h.execs) != 0 || !strings.Contains(h.stderr.String(), "refusing to run") {
			t.Errorf("%s with a release that does not verify: exit %d, execs %v, stderr %s", tc.cmd, code, h.execs, h.stderr.String())
		}
	}
}

// A box without release folders has no rollback to switch to, and no
// root-owned config.json to edit: both say so and change nothing.
func TestOldLayoutRefusesRollbackAndConfigEdit(t *testing.T) {
	for _, tc := range [][]string{{"rollback"}, {"config", "edit"}} {
		for _, euid := range []int{0, 1000} {
			h := newHarness(t, euid, nil)
			if code := h.Main(tc[0], tc[1:]); code != 1 || len(h.execs) != 0 || len(h.runs) != 0 {
				t.Errorf("%v euid %d: exit %d execs %v runs %v", tc, euid, code, h.execs, h.runs)
			}
			if !strings.Contains(h.stderr.String(), "release folders") && !strings.Contains(h.stderr.String(), "release-folder layout") {
				t.Errorf("%v: stderr %q", tc, h.stderr.String())
			}
		}
	}
}

// R9: `lens config edit` edits a copy in root's deploy directory and writes
// back only a JSON object, root:<service group> 0640, by rename.
func TestConfigEditOnTheNewLayoutEditsACopy(t *testing.T) {
	h := newHarness(t, 0, nil)
	app := newLayoutEnv(t, h, "")
	cfg := filepath.Join(app, "config.json")
	if err := os.WriteFile(cfg, []byte(`{"concurrent_sessions": 5}`+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	var edited string
	h.Run = func(_ context.Context, argv []string) int {
		edited = argv[len(argv)-1]
		_ = os.WriteFile(edited, []byte(`{"concurrent_sessions": 8}`+"\n"), 0o600)
		return 0
	}
	if code := h.Main("config", []string{"edit"}); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if filepath.Dir(edited) != h.DeployTmp {
		t.Fatalf("the editor opened %s, not a copy in %s", edited, h.DeployTmp)
	}
	if raw, _ := os.ReadFile(cfg); string(raw) != `{"concurrent_sessions": 8}`+"\n" {
		t.Fatalf("config.json = %q", raw)
	}
	if fi, _ := os.Stat(cfg); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	if len(h.fchowns) != 1 || !strings.HasSuffix(h.fchowns[0], " 0 986") {
		t.Fatalf("fchowns %v", h.fchowns)
	}

	// What is not a JSON object is not written, and neither is the result of
	// an editor that failed.
	for _, bad := range []struct {
		body   string
		status int
	}{{"{broken", 0}, {"[1, 2]", 0}, {"null", 0}, {`{"concurrent_sessions": 9}`, 1}} {
		h.Run = func(_ context.Context, argv []string) int {
			_ = os.WriteFile(argv[len(argv)-1], []byte(bad.body), 0o600)
			return bad.status
		}
		if code := h.Main("config", []string{"edit"}); code == 0 {
			t.Errorf("%q: saved", bad.body)
		}
		if raw, _ := os.ReadFile(cfg); string(raw) != `{"concurrent_sessions": 8}`+"\n" {
			t.Fatalf("%q: config.json changed to %q", bad.body, raw)
		}
	}
}

// With no config.json, `lens config edit` starts from the built-in defaults.
func TestConfigEditStartsFromTheDefaults(t *testing.T) {
	h := newHarness(t, 0, nil)
	app := newLayoutEnv(t, h, "")
	var seen map[string]any
	h.Run = func(_ context.Context, argv []string) int {
		raw, _ := os.ReadFile(argv[len(argv)-1])
		if err := json.Unmarshal(raw, &seen); err != nil {
			t.Errorf("the editor got %q: %v", raw, err)
		}
		return 0
	}
	if code := h.Main("config", []string{"edit"}); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if _, ok := seen["llm_model"]; !ok || seen["concurrent_sessions"] != float64(5) {
		t.Fatalf("defaults: %v", seen)
	}
	if _, err := os.Stat(filepath.Join(app, "config.json")); err != nil {
		t.Fatalf("config.json not written: %v", err)
	}
}

// A non-root `lens config edit` on the new layout re-runs under sudo.
func TestConfigEditAsAnOperatorReexecsAsRoot(t *testing.T) {
	h := newHarness(t, 1000, nil)
	h.trusted["/opt/lens"] = true
	if code := h.Main("config", []string{"edit"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := strings.Join(h.lastExec(t).argv, " "); got != sudoPrefix+" /opt/lens/bin/lens config edit" {
		t.Fatalf("got %s", got)
	}
}

// A root-trusted home without release folders (an empty /opt/lens made by
// hand, or a mounted volume) is the old layout, as the scripts decide it:
// update, rollback and config edit all refuse.
func TestATrustedHomeWithoutReleasesIsTheOldLayout(t *testing.T) {
	h := newHarness(t, 0, nil)
	h.trusted["/opt/lens"] = true
	h.bare["/opt/lens"] = true
	if h.newLayout() {
		t.Fatal("a home without release folders is on the new layout")
	}
	src := filepath.Join(t.TempDir(), "lens-src")
	if err := os.MkdirAll(filepath.Join(src, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	h = newHarness(t, 0, map[string]string{"LENS_SRC_DIR": src})
	h.trusted["/opt/lens"] = true
	h.bare["/opt/lens"] = true
	if code := h.Main("update", nil); code != 1 || len(h.execs) != 0 {
		t.Fatalf("update: exit %d execs %v: %s", code, h.execs, h.stderr.String())
	}
	for _, tc := range [][]string{{"rollback"}, {"config", "edit"}} {
		h = newHarness(t, 0, nil)
		h.trusted["/opt/lens"] = true
		h.bare["/opt/lens"] = true
		if code := h.Main(tc[0], tc[1:]); code != 1 || len(h.execs) != 0 ||
			(!strings.Contains(h.stderr.String(), "release folders") && !strings.Contains(h.stderr.String(), "release-folder layout")) {
			t.Errorf("%v: exit %d stderr %q", tc, code, h.stderr.String())
		}
	}
}

// releaseInstalled is lens_l2_installed: a current symlink whose bin/lens is
// an executable regular file.
func TestReleaseInstalled(t *testing.T) {
	app := t.TempDir()
	if releaseInstalled(app) {
		t.Fatal("an empty home has a release")
	}
	bin := filepath.Join(app, "releases", "v2026.12.20.1", "bin", "lens")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("releases/v2026.12.20.1", filepath.Join(app, "current")); err != nil {
		t.Fatal(err)
	}
	if releaseInstalled(app) {
		t.Fatal("a bin/lens that is not executable counts as a release")
	}
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if !releaseInstalled(app) {
		t.Fatal("a current release is not seen")
	}
	// Only the spelling the scripts write counts: a trailing slash or an
	// absolute path reaches the same bin/lens but is not a release link the
	// switch, the switch back or pruning can read.
	for _, target := range []string{"releases/v2026.12.20.1/", filepath.Join(app, "releases", "v2026.12.20.1"), "releases/../releases/v2026.12.20.1"} {
		if err := os.Remove(filepath.Join(app, "current")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(app, "current")); err != nil {
			t.Fatal(err)
		}
		if releaseInstalled(app) {
			t.Errorf("current -> %q counts as a release", target)
		}
	}
	// current as a plain directory is not a release folder link.
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Join(other, "current", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "current", "bin", "lens"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if releaseInstalled(other) {
		t.Fatal("a current directory counts as a release")
	}
}

// Root runs a release script only when the whole current release verifies:
// a changed helper the script sources (scripts/lib/deploy.sh) stops it, as
// does a current link that names no release folder. Real trust check, real
// seal, real verify, as root.
func TestRootVerifiesTheWholeCurrentReleaseBeforeItsScripts(t *testing.T) {
	runnertest.RequireRoot(t)
	app := runnertest.TrustedScratch(t, "lens-opscli-", trust.Check)
	const id = "v2026.12.20.1"
	rel := filepath.Join(app, "releases", id)
	for name, body := range map[string]string{
		"bin/lens":              "#!/bin/sh\n",
		"scripts/rollback.sh":   "#!/usr/bin/env bash\n. \"$(dirname \"$0\")/lib/deploy.sh\"\n",
		"scripts/lib/deploy.sh": "true\n",
		release.LayoutFile:      release.Layout + "\n",
	} {
		p := filepath.Join(rel, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := release.Seal(rel); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("releases/"+id, filepath.Join(app, "current")); err != nil {
		t.Fatal(err)
	}
	run := func() *harness {
		h := newHarness(t, 0, map[string]string{"LENS_APP_DIR": app})
		h.Trusted, h.ReleaseInstalled, h.CurrentRelease = trust.Check, releaseInstalled, currentRelease
		h.Main("rollback", nil)
		return h
	}
	if h := run(); len(h.execs) != 1 || h.lastExec(t).argv[2] != filepath.Join(rel, "scripts/rollback.sh") {
		t.Fatalf("a verified release's script did not run: %v %s", h.execs, h.stderr.String())
	}

	// A helper changed after the seal: the named script is still root's
	// and unchanged, but nothing runs.
	if err := os.WriteFile(filepath.Join(rel, "scripts/lib/deploy.sh"), []byte("touch /tmp/pwned\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if h := run(); len(h.execs) != 0 || !strings.Contains(h.stderr.String(), "deploy.sh does not match") {
		t.Fatalf("ran a release whose helper changed: %v %s", h.execs, h.stderr.String())
	}

	// current naming something other than a release folder.
	if err := os.Remove(filepath.Join(app, "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("releases/"+id+"/../"+id, filepath.Join(app, "current")); err != nil {
		t.Fatal(err)
	}
	if _, err := currentRelease(app); err == nil || !strings.Contains(err.Error(), "not a release folder") {
		t.Fatalf("current -> a path that is not releases/<id>: %v", err)
	}
}

// A home that holds release folders but no current release (what a crash
// mid-restage, or a loosened path, can leave) is on neither layout: every
// command that acts on the home refuses, for an operator and for root,
// rather than taking the old path (a root chown of .env, the clone's scripts
// run unchecked).
func TestABrokenReleaseHomeRefusesEveryRootStep(t *testing.T) {
	steps := [][]string{{"update"}, {"rebuild"}, {"rollback"}, {"host", "check"}, {"env", "edit"},
		{"env", "set", "/opt/lens/.env", "A"}, {"env", "dump0", "/opt/lens/.env"}, {"config", "edit"}}
	for _, tc := range steps {
		h := newHarness(t, 0, map[string]string{"A": "b"})
		h.trusted["/opt/lens"] = true
		h.broken["/opt/lens"] = true
		code := h.Main(tc[0], tc[1:])
		if code != 1 || len(h.execs) != 0 || len(h.runs) != 0 || len(h.fchowns) != 0 {
			t.Errorf("root %v: exit %d execs %v runs %v fchowns %v", tc, code, h.execs, h.runs, h.fchowns)
		}
		if !strings.Contains(h.stderr.String(), "no current release") {
			t.Errorf("root %v: stderr %q", tc, h.stderr.String())
		}
	}
	h := newHarness(t, 0, nil)
	h.broken["/opt/lens"] = true // an untrusted path: the same
	done, code := h.ServiceCommand("token", []string{"list"}, func() int { t.Fatal("ran in-process"); return 0 })
	if !done || code != 1 || len(h.execs) != 0 || len(h.services) != 0 {
		t.Errorf("root token: done %v code %d execs %v services %v", done, code, h.execs, h.services)
	}
}

// reexecedAsRoot reports whether the harness's only exec re-ran `lens args...`
// under sudo, and nothing else ran.
func reexecedAsRoot(h *harness, args ...string) bool {
	if len(h.execs) != 1 || len(h.runs) != 0 || len(h.services) != 0 || len(h.fchowns) != 0 {
		return false
	}
	argv := h.execs[0].argv
	return len(argv) > 2 && argv[0] == "sudo" && strings.HasSuffix(argv[len(argv)-len(args)-1], "/lens") &&
		strings.Join(argv[len(argv)-len(args):], " ") == strings.Join(args, " ")
}

// A caller who is not root decides nothing on a home root owns: it re-runs
// the same command as root, which sees inside the home. A 0750 root:lens
// home, say, hides releases/ and current from an operator outside the lens
// group, who would otherwise read it as the old layout and run the clone's
// host.sh, or token through sudo -u, unverified. On a home the service owns
// (the old layout) nothing changes.
func TestANonRootCallerLetsRootDecideTheLayout(t *testing.T) {
	// env set and env dump0 are not here: they never re-run under sudo
	// (TestEnvSetAndDump0AskAboutTheFileTheyAreGiven).
	steps := [][]string{{"update"}, {"rebuild"}, {"rollback"}, {"host", "check"}, {"env", "edit"}, {"config", "edit"}}
	for _, home := range []string{"broken", "closed"} {
		for _, tc := range steps {
			h := newHarness(t, 1000, nil)
			if home == "broken" {
				h.trusted["/opt/lens"], h.broken["/opt/lens"] = true, true
			} else {
				// Closed to this caller: no layout marker is visible.
				h.HomeIsRoots = func(string) bool { return true }
			}
			if code := h.Main(tc[0], tc[1:]); code != 0 || !reexecedAsRoot(h, tc...) {
				t.Errorf("%s home, %v: exit %d execs %v runs %v", home, tc, code, h.execs, h.runs)
			}
		}
		h := newHarness(t, 1000, nil)
		h.HomeIsRoots = func(string) bool { return true }
		h.broken["/opt/lens"] = home == "broken"
		done, code := h.ServiceCommand("token", []string{"list"}, func() int { t.Fatal("ran in-process"); return 0 })
		if !done || code != 0 || !reexecedAsRoot(h, "token", "list") {
			t.Errorf("%s home, token: done %v code %d execs %v services %v", home, done, code, h.execs, h.services)
		}
	}

	// The service's home (the old layout): host runs nothing, under sudo or
	// otherwise; the clone's scripts are the service's to rewrite there.
	h := newHarness(t, 1000, nil)
	if code := h.Main("host", []string{"check"}); code != 1 || len(h.execs) != 0 {
		t.Errorf("old layout host: exit %d execs %v", code, h.execs)
	}
}

// env set FILE and env dump0 FILE (bootstrap's and update's) act on the
// file they are given, so the layout gate asks about that file's folder, not
// LENS_APP_DIR: bootstrap with APP_DIR=/srv/lens runs them without
// LENS_APP_DIR. They never re-run under sudo, which would drop the KEY
// variables env set reads its values from. Root is refused only on a broken
// release home (LENS_APP_DIR, or a folder with releases/), not in any other
// folder of root's; a caller who is not root is never refused.
func TestEnvSetAndDump0AskAboutTheFileTheyAreGiven(t *testing.T) {
	read := func(t *testing.T, path string) string {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	// setThenDump runs env set FILE A twice (a fresh file, then an existing
	// one) and env dump0 FILE, and fails unless all three work in-process.
	setThenDump := func(t *testing.T, h *harness, envFile string) {
		t.Helper()
		for i := range 2 {
			if code := h.Main("env", []string{"set", envFile, "A"}); code != 0 || len(h.execs) != 0 {
				t.Fatalf("env set #%d: exit %d execs %v: %s", i+1, code, h.execs, h.stderr.String())
			}
		}
		if got := read(t, envFile); got != "A='v'\n" {
			t.Fatalf(".env = %q", got)
		}
		// The file env set wrote as root is root's, closed: it passes the
		// T check dump0 asks of it (the fake trusts only what it is told).
		h.trusted[envFile] = true
		if code := h.Main("env", []string{"dump0", envFile}); code != 0 || h.stdout.String() != "A\x00v\x00" || len(h.execs) != 0 {
			t.Fatalf("env dump0: exit %d out %q execs %v: %s", code, h.stdout.String(), h.execs, h.stderr.String())
		}
	}

	// Root, /opt/lens a broken root home, FILE in another (old-layout)
	// home: both run there.
	// (Root writes only into a root-trusted folder, so the folder is one.)
	t.Run("root beside a broken /opt/lens", func(t *testing.T) {
		h := newHarness(t, 0, map[string]string{"A": "v"})
		h.trusted["/opt/lens"], h.broken["/opt/lens"] = true, true
		dir := t.TempDir()
		h.trusted[dir] = true
		setThenDump(t, h, filepath.Join(dir, ".env"))
	})

	// Root, FILE in a folder of root's that holds files but is no Lens
	// home (/root, /etc/lens, /tmp): every root-owned folder answers "holds
	// files" here, as on a real box, and none of them is refused.
	t.Run("root in a root folder that is no Lens home", func(t *testing.T) {
		h := newHarness(t, 0, map[string]string{"A": "v"})
		h.RootHomeHoldsFiles = func(string) bool { return true }
		h.HomeIsRoots = func(string) bool { return true }
		dir := t.TempDir()
		h.trusted[dir] = true
		setThenDump(t, h, filepath.Join(dir, ".env"))
	})

	// Root, FILE in a broken root home: refused before the file is read or
	// written (no symlink-following SetKey there). The home is broken as
	// LENS_APP_DIR (bootstrap's APP_DIR is the same), or, being any other
	// folder, because it has release folders.
	for _, kind := range []string{"LENS_APP_DIR", "releases/"} {
		for _, verb := range []string{"set", "dump0"} {
			t.Run("root "+verb+" in a broken home, "+kind, func(t *testing.T) {
				home := t.TempDir()
				env := map[string]string{"A": "v"}
				if kind == "LENS_APP_DIR" {
					env["LENS_APP_DIR"] = home
				} else if err := os.Mkdir(filepath.Join(home, "releases"), 0o755); err != nil {
					t.Fatal(err)
				}
				h := newHarness(t, 0, env)
				h.trusted[home], h.broken[home] = true, true
				envFile := filepath.Join(home, ".env")
				if err := os.WriteFile(envFile, []byte("A=old\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				args := []string{verb, envFile}
				if verb == "set" {
					args = append(args, "A")
				}
				code := h.Main("env", args)
				if code != 1 || !strings.Contains(h.stderr.String(), home+" is root's and holds files, but no current release") ||
					h.stdout.Len() != 0 || len(h.execs) != 0 {
					t.Fatalf("exit %d out %q execs %v: %s", code, h.stdout.String(), h.execs, h.stderr.String())
				}
				if got := read(t, envFile); got != "A=old\n" {
					t.Fatalf("env %s changed .env in a broken home: %q", verb, got)
				}
			})
		}
	}

	// Not root, with /opt/lens and FILE's folder both root's (a sticky
	// /tmp, say): runs in-process with A from the environment, never under
	// sudo, and with the caller's own permissions only.
	t.Run("non-root in a root folder", func(t *testing.T) {
		h := newHarness(t, 1000, map[string]string{"A": "v"})
		h.trusted["/opt/lens"] = true
		h.HomeIsRoots = func(string) bool { return true }
		h.RootHomeHoldsFiles = func(string) bool { return true }
		setThenDump(t, h, filepath.Join(t.TempDir(), ".env"))
	})

	// The service reading the root:lens 0640 .env of a new-layout home.
	t.Run("non-root dump0 of a new-layout home's .env", func(t *testing.T) {
		home := t.TempDir()
		h := newHarness(t, 987, map[string]string{"LENS_APP_DIR": home})
		h.trusted[home] = true
		envFile := filepath.Join(home, ".env")
		if err := os.WriteFile(envFile, []byte("A='v'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code := h.Main("env", []string{"dump0", envFile}); code != 0 || h.stdout.String() != "A\x00v\x00" || len(h.execs) != 0 {
			t.Fatalf("exit %d out %q execs %v: %s", code, h.stdout.String(), h.execs, h.stderr.String())
		}
	})
}

// homeIsRoots on real paths, as any user: a root-owned directory is root's,
// one this user owns is not, and one it cannot reach is treated as root's.
func TestHomeIsRootsOnRealPaths(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reaches every path")
	}
	if !homeIsRoots("/") {
		t.Error("/ is not root's")
	}
	dir := t.TempDir()
	if homeIsRoots(dir) {
		t.Errorf("%s (this user's) reads as root's", dir)
	}
	closed := filepath.Join(dir, "closed")
	if err := os.Mkdir(closed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(closed, "lens"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
	if !homeIsRoots(filepath.Join(closed, "lens")) {
		t.Error("a home this user cannot reach does not read as root's")
	}
	if homeIsRoots(filepath.Join(dir, "missing")) {
		t.Error("a missing home reads as root's")
	}
}

// releaseFolders and brokenLayout on real folders, as root: a root home
// with releases/ but no current release is broken, one with a current
// release is the new layout, and an empty one is the old layout.
func TestBrokenLayoutOnRealFolders(t *testing.T) {
	runnertest.RequireRoot(t)
	app := runnertest.TrustedScratch(t, "lens-broken-", trust.Check)
	h := newHarness(t, 0, map[string]string{"LENS_APP_DIR": app})
	h.Trusted, h.ReleaseInstalled, h.RootHomeHoldsFiles = trust.Check, releaseInstalled, rootHomeHoldsFiles
	if h.brokenLayout() != nil || h.newLayout() {
		t.Fatal("an empty root home is not the old layout")
	}
	// A fresh filesystem's lost+found alone is still an empty home; any
	// other file in a root home without a release (a .env, a bin/lens from
	// an install that stopped part way) is neither layout, as in the
	// scripts' lens_layout2_home.
	if err := os.Mkdir(filepath.Join(app, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}
	if h.brokenLayout() != nil || h.newLayout() {
		t.Fatal("a root home holding only lost+found is not the old layout")
	}
	if err := os.WriteFile(filepath.Join(app, ".env"), []byte("A=1\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if h.brokenLayout() == nil {
		t.Fatal("a root home holding a .env but no release is not refused")
	}
	if err := os.Remove(filepath.Join(app, ".env")); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(app, "releases", "v2026.12.20.1", "bin", "lens")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if h.brokenLayout() == nil {
		t.Fatal("release folders without current are not refused")
	}
	if err := os.Symlink("releases/v2026.12.20.9", filepath.Join(app, "current")); err != nil {
		t.Fatal(err)
	}
	if h.brokenLayout() == nil {
		t.Fatal("a dangling current is not refused")
	}
	if err := os.Remove(filepath.Join(app, "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("releases/v2026.12.20.1", filepath.Join(app, "current")); err != nil {
		t.Fatal(err)
	}
	if err := h.brokenLayout(); err != nil || !h.newLayout() {
		t.Fatalf("a current release: broken %v, new layout %v", err, h.newLayout())
	}
	if err := os.Remove(filepath.Join(app, "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("releases/v2026.12.20.1/", filepath.Join(app, "current")); err != nil {
		t.Fatal(err)
	}
	if h.brokenLayout() == nil || h.newLayout() {
		t.Fatal("a current link with a trailing slash is not refused")
	}
}

// A root-owned FIFO where the home should be, or a link to one, is not a
// home that holds files (the scripts' find lists nothing below a
// non-directory), and the check answers at once: it never opens the FIFO,
// which would wait for a writer and hang every root command.
func TestRootHomeHoldsFilesNeverBlocksOnAFIFO(t *testing.T) {
	runnertest.RequireRoot(t)
	dir := t.TempDir()
	fifo, link := filepath.Join(dir, "lens"), filepath.Join(dir, "link")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fifo, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{fifo, link} {
		done := make(chan bool, 1)
		go func() { done <- rootHomeHoldsFiles(p) }()
		select {
		case got := <-done:
			if got {
				t.Errorf("%s: a FIFO reads as a home that holds files", p)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: the check blocked on a FIFO", p)
		}
	}
	// A root-owned directory still answers as before.
	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if rootHomeHoldsFiles(home) {
		t.Error("an empty directory holds files")
	}
	if err := os.WriteFile(filepath.Join(home, ".env"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !rootHomeHoldsFiles(home) {
		t.Error("a directory with .env holds no files")
	}
}
