// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ElcanoTek/lens/internal/migrate"
)

// The scripts' side of lens migrate-layout (F-127 redesign, PR 5): the
// procedure update.sh and bootstrap.sh print on an old box, the layout marker
// release.yml reads, and bootstrap's refusal of an old-layout home.

// The procedure the scripts print is the one migrate-layout prints.
func TestMigrateProcedureMatchesTheGoText(t *testing.T) {
	r := runCmd(t, []string{bashPath(t), "-c", `. "$1"; lens_migrate_procedure`, "test", lib(t)})
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if got := strings.TrimSuffix(r.stdout, "\n"); got != migrate.Procedure {
		t.Fatalf("scripts/lib/deploy.sh:\n%s\n\ninternal/migrate:\n%s", got, migrate.Procedure)
	}
}

// The repository says layout 2: every release from this commit on is one.
func TestRepositoryIsMarkedLayout2(t *testing.T) {
	if got := strings.TrimSpace(read(t, "deploy/layout")); got != "2" {
		t.Fatalf("deploy/layout = %q", got)
	}
}

// release-layout.sh answers for the commit it is given, from git objects:
// 2 only for a regular deploy/layout saying 2, nothing for a commit without
// one (an older commit released by hand), one saying something else, a
// symlink or a directory, whatever the checkout holds.
func TestReleaseLayoutReadsTheCommitsOwnMarker(t *testing.T) {
	requireTools(t, "git")
	dir := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	commit := func(msg string, setup func()) string {
		_ = os.RemoveAll(filepath.Join(dir, "deploy"))
		if err := os.MkdirAll(filepath.Join(dir, "deploy"), 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "deploy", "lens.service"), msg, 0o644)
		setup()
		git("add", "-A")
		git("commit", "-q", "-m", msg)
		return git("rev-parse", "HEAD")
	}
	none := commit("before the release folders", func() {})
	two := commit("layout 2", func() { write(t, filepath.Join(dir, "deploy", "layout"), "2\n", 0o644) })
	one := commit("layout 1", func() { write(t, filepath.Join(dir, "deploy", "layout"), "1\n", 0o644) })
	exe := commit("executable", func() { write(t, filepath.Join(dir, "deploy", "layout"), "2", 0o755) })
	link := commit("symlink", func() {
		write(t, filepath.Join(dir, "deploy", "two"), "2\n", 0o644)
		if err := os.Symlink("two", filepath.Join(dir, "deploy", "layout")); err != nil {
			t.Fatal(err)
		}
	})
	sub := commit("directory", func() { write(t, filepath.Join(dir, "deploy", "layout", "x"), "2\n", 0o644) })
	twenty := commit("22", func() { write(t, filepath.Join(dir, "deploy", "layout"), "22\n", 0o644) })
	// The checkout itself says 2: only the commit asked about counts.
	write(t, filepath.Join(dir, "deploy", "layout"), "2\n", 0o644)
	// release.yml runs it from dist/ inside the checkout: the answer is the
	// commit's, wherever in the work tree it is asked.
	dist := filepath.Join(dir, "dist")
	if err := os.Mkdir(dist, 0o755); err != nil {
		t.Fatal(err)
	}

	script := filepath.Join(repo(t), "scripts", "release-layout.sh")
	for name, tc := range map[string]struct{ commit, want string }{
		"no marker": {none, ""}, "layout 2": {two, "2"}, "layout 1": {one, ""}, "executable": {exe, "2"},
		"symlink": {link, ""}, "directory": {sub, ""}, "22": {twenty, ""},
	} {
		for _, cwd := range []string{dir, dist} {
			cmd := exec.Command(script, tc.commit)
			cmd.Dir = cwd
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
			out, err := cmd.Output()
			if err != nil || strings.TrimSpace(string(out)) != tc.want {
				t.Errorf("%s from %s: %q %v, want %q", name, cwd, out, err, tc.want)
			}
		}
	}
	for _, bad := range []string{"", "HEAD", "main", strings.Repeat("f", 40)} {
		cmd := exec.Command(script, bad)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Errorf("%q accepted: %s", bad, out)
		}
	}
}

// release.yml labels release.json from the published commit's own marker,
// read through release-layout.sh, and only when it says 2.
func TestReleaseWorkflowLabelsTheLayoutFromTheCommit(t *testing.T) {
	wf := read(t, ".github/workflows/release.yml")
	for _, want := range []string{
		`layout="$("${repo_root}/scripts/release-layout.sh" "${HEAD_SHA}")"`,
		`--arg layout "${layout}"`,
		`+ (if $layout == "2" then {layout: 2} else {} end)`,
	} {
		if !strings.Contains(wf, want) {
			t.Errorf("release.yml lacks %q", want)
		}
	}
	// What a box checks (lens_release_layout_ok) accepts what jq writes.
	for json, ok := range map[string]bool{
		`{"schema":1,"tag":"v2026.12.21.1","layout":2,"binaries":{}}`: true,
		`{"schema":1,"tag":"v2026.12.21.1","binaries":{}}`:            false,
		`{"schema":1,"layout":22}`:                                    false,
	} {
		f := filepath.Join(t.TempDir(), "release.json")
		write(t, f, json, 0o644)
		r := runCmd(t, []string{bashPath(t), "-c", `. "$1"; . "$2"; lens_release_layout_ok v2026.12.21.1 "$3"`, "test",
			lib(t), filepath.Join(repo(t), "scripts/lib/release.sh"), f}, extend("LENS_RELEASE_NEED_LAYOUT2=1"))
		if (r.code == 0) != ok {
			t.Errorf("%s: exit %d %s", json, r.code, r.stderr)
		}
	}
}

// bootstrap.sh installs only release folders: on a home the service owns
// (a Go install on the old layout, or a Python-era one) it stops before any
// step and prints the out-of-band migration, leaving the home as it was.
func TestBootstrapRefusesAnOldLayoutHome(t *testing.T) {
	requireTools(t, "git", "flock")
	for name, files := range map[string]map[string]string{
		"Go release":     {"bin/lens": "#!/bin/sh\necho ran >> RAN\n", ".env": "OPENROUTER_API_KEY=k\n", "managed-files/x": "x"},
		"Python release": {"web_service.py": "python", ".venv/bin/python": "python", ".env": "OPENROUTER_API_KEY=k\n"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src, app := filepath.Join(dir, "src"), filepath.Join(dir, "lens")
			for _, rel := range []string{"scripts/bootstrap.sh", "scripts/lib/deploy.sh", "scripts/lib/release.sh",
				"scripts/lib/layout2.sh", "scripts/lib/hostname.sh", "scripts/lib/caddy-site.sh", "scripts/lib/dnscheck.sh",
				"scripts/version.sh", "deploy/layout", "go.mod"} {
				write(t, filepath.Join(src, rel), read(t, rel), 0o755)
			}
			write(t, filepath.Join(src, "cmd/lens/main.go"), "package main\n", 0o644)
			tree(t, app, files)
			giveOldHomeToService(t, app)
			stubs := filepath.Join(dir, "stubs")
			log := filepath.Join(dir, "calls.log")
			for _, tool := range []string{"systemctl", "dnf", "useradd", "chown", "rsync", "git", "curl", "make", "go"} {
				stub(t, stubs, tool, `echo "`+tool+` $*" >> "`+log+`"`)
			}
			r := runCmd(t, []string{bashPath(t), filepath.Join(src, "scripts/bootstrap.sh")}, extend(
				"PATH="+stubs+":"+os.Getenv("PATH"), "LENS_UPDATE_TEST_NONROOT=1", "APP_DIR="+app,
				"LENS_SRC_DIR="+filepath.Join(dir, "lens-src"), "LENS_DEPLOY_TMP="+filepath.Join(dir, "deploy-tmp"),
				"LENS_BOOTSTRAP_NON_INTERACTIVE=1", "TERM=dumb", "TMPDIR="+filepath.Join(dir, "no-shared-tmp")))
			if r.code == 0 || !strings.Contains(r.stderr, "migrate-layout --tag <that tag>") ||
				!strings.Contains(r.stderr, "is on the old layout; nothing changed") {
				t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
			}
			if exists(log) {
				t.Fatalf("bootstrap ran tools before refusing:\n%s", readFile(t, log))
			}
			for rel, body := range files {
				if readFile(t, filepath.Join(app, rel)) != body {
					t.Fatalf("%s changed", rel)
				}
			}
			if exists(filepath.Join(app, "RAN")) || exists(filepath.Join(dir, "lens-src")) {
				t.Fatal("bootstrap acted on the old home")
			}
		})
	}
}

// While lens migrate-layout is part way (its journal is beside the home),
// every release switch refuses before it changes anything: an update or a
// rollback in between could prune or replace the release the journal names,
// and only migrate-layout --resume carries on from it.
func TestEveryReleaseSwitchRefusesWhileAMigrationIsPartWay(t *testing.T) {
	requireTools(t, "git", "flock")
	plant := func(t *testing.T, app string) {
		t.Helper()
		write(t, filepath.Join(filepath.Dir(app), ".lens-migrate", "state.json"), `{"version":1}`, 0o600)
	}
	wantRefusal := func(t *testing.T, r result) {
		t.Helper()
		if r.code == 0 || !strings.Contains(r.stderr, "lens migrate-layout has not finished on") ||
			!strings.Contains(r.stderr, "migrate-layout --resume") {
			t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
		}
		if strings.Contains(r.stdout, "▸") {
			t.Fatalf("a step started:\n%s", r.stdout)
		}
	}
	t.Run("update", func(t *testing.T) {
		b := newUpdateBox(t)
		plant(t, b.app)
		wantRefusal(t, b.run(t))
		for _, log := range []string{b.systemctlLog, b.migrateLog, b.caddyLog} {
			if exists(log) {
				t.Fatalf("%s was called:\n%s", filepath.Base(log), readFile(t, log))
			}
		}
	})
	t.Run("rollback", func(t *testing.T) {
		dir := t.TempDir()
		app := filepath.Join(dir, "lens")
		tree(t, app, map[string]string{"releases/r1/bin/lens": "x", "releases/r2/bin/lens": "y"})
		plant(t, app)
		r := runCmd(t, []string{bashPath(t), filepath.Join(repo(t), "scripts/rollback.sh")}, extend(
			"APP_DIR="+app, "LENS_UPDATE_TEST_NONROOT=1", "LENS_DEPLOY_TMP="+filepath.Join(dir, "deploy-tmp"),
			"TERM=dumb", "TMPDIR="+filepath.Join(dir, "no-shared-tmp")))
		wantRefusal(t, r)
	})
	t.Run("bootstrap", func(t *testing.T) {
		dir := t.TempDir()
		src, app := filepath.Join(dir, "src"), filepath.Join(dir, "lens")
		for _, rel := range []string{"scripts/bootstrap.sh", "scripts/lib/deploy.sh", "scripts/lib/release.sh",
			"scripts/lib/layout2.sh", "scripts/lib/hostname.sh", "scripts/lib/caddy-site.sh", "scripts/lib/dnscheck.sh",
			"scripts/version.sh", "deploy/layout", "go.mod"} {
			write(t, filepath.Join(src, rel), read(t, rel), 0o755)
		}
		tree(t, app, map[string]string{"releases/r1/bin/lens": "x"})
		plant(t, app)
		stubs := filepath.Join(dir, "stubs")
		log := filepath.Join(dir, "calls.log")
		for _, tool := range []string{"systemctl", "dnf", "useradd", "chown", "rsync", "git", "curl", "make", "go"} {
			stub(t, stubs, tool, `echo "`+tool+` $*" >> "`+log+`"`)
		}
		r := runCmd(t, []string{bashPath(t), filepath.Join(src, "scripts/bootstrap.sh")}, extend(
			"PATH="+stubs+":"+os.Getenv("PATH"), "LENS_UPDATE_TEST_NONROOT=1", "APP_DIR="+app,
			"LENS_SRC_DIR="+filepath.Join(dir, "lens-src"), "LENS_DEPLOY_TMP="+filepath.Join(dir, "deploy-tmp"),
			"LENS_BOOTSTRAP_NON_INTERACTIVE=1", "TERM=dumb", "TMPDIR="+filepath.Join(dir, "no-shared-tmp")))
		wantRefusal(t, r)
		if exists(log) {
			t.Fatalf("bootstrap ran tools before refusing:\n%s", readFile(t, log))
		}
	})
	t.Run("lens_l2_activate", func(t *testing.T) {
		dir := t.TempDir()
		app := filepath.Join(dir, "lens")
		tree(t, app, map[string]string{"releases/v2026.12.21.1/bin/lens": "x"})
		plant(t, app)
		r := runCmd(t, []string{bashPath(t), "-c", `. "$1"; . "$2"; lens_l2_activate /bin/true "$3" v2026.12.21.1 deploy`, "test",
			lib(t), filepath.Join(repo(t), "scripts/lib/layout2.sh"), app}, extend("TERM=dumb"))
		wantRefusal(t, r)
	})
}

// The migration procedure an operator follows by hand names only signature
// bundles release.yml publishes, and checks SHA256SUMS (which lists both
// architectures) with --ignore-missing, so a box that downloaded one
// architecture can follow it as written.
func TestMigrateProcedureNamesOnlyWhatTheReleaseSigns(t *testing.T) {
	signLoop := regexp.MustCompile(`(?m)^\s*for f in ([^;]+); do\n\s*"\$\{repo_root\}/scripts/retry-transient.sh" cosign sign-blob`).
		FindStringSubmatch(read(t, ".github/workflows/release.yml"))
	if signLoop == nil {
		t.Fatal("release.yml has no sign-blob loop")
	}
	signed := strings.Fields(signLoop[1])
	procedure := migrate.Procedure
	bundles := regexp.MustCompile(`([A-Za-z0-9<>_.-]+)\.sigstore\.json`).FindAllStringSubmatch(procedure, -1)
	if len(bundles) == 0 {
		t.Fatal("the procedure names no bundle")
	}
	for _, b := range bundles {
		name := b[1]
		if name == "FILE" {
			continue
		}
		if !slices.Contains(signed, strings.ReplaceAll(name, "<arch>", "amd64")) {
			t.Errorf("the procedure names %s.sigstore.json, which release.yml does not publish (it signs %v)", name, signed)
		}
	}
	for _, want := range []string{"sha256sum -c --ignore-missing SHA256SUMS", "lens-linux-<arch>.sigstore.json", "SHA256SUMS.sigstore.json"} {
		if !strings.Contains(procedure, want) {
			t.Errorf("the procedure lacks %q", want)
		}
	}
	if strings.Contains(procedure, "sha256sum -c SHA256SUMS") {
		t.Error("sha256sum -c without --ignore-missing fails when one architecture was downloaded")
	}
}
