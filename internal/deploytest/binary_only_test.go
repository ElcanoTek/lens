// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A box runs signed releases only: bootstrap, update and install.sh take
// everything, their own scripts included, from the release the binary came
// with, and never need a source checkout, git, Go or Node. These drive that
// end to end on the scratch box of layout2_test.go, and the way an existing
// box, updated from a clone until now, gets there.

func (b *l2Box) stops(t *testing.T) int {
	t.Helper()
	return strings.Count(readFileOr(b.systemctlLog), "stop lens.service")
}

// assertNothingLeft: no download, work or staging folder outlives a run.
func (b *l2Box) assertNothingLeft(t *testing.T) {
	t.Helper()
	left, _ := filepath.Glob(filepath.Join(b.dir, "deploy-tmp", "*"))
	for _, p := range left {
		if name := filepath.Base(p); name != "deploy.lock" {
			t.Errorf("left in the deploy folder: %s", name)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(b.app, "releases", ".*")); len(left) != 0 {
		t.Errorf("left in releases/: %v", left)
	}
}

// A fresh install: bootstrap downloads and verifies the latest release, runs
// that release's own bootstrap.sh from the files its binary carries, and
// installs root's home with it current; the unit, CLI, scripts and motd come
// from that release, and the real binary's trust and seal checks pass on
// everything root left. No source checkout is made. A re-run takes the latest
// release again.
func TestBootstrapInstallsReleaseFolders(t *testing.T) {
	b := newL2Box(t)
	r := b.bootstrap(t)
	mustOK(t, "bootstrap", r)
	if !strings.Contains(r.stdout, "verified "+b.tag) {
		t.Errorf("bootstrap did not say what it verified:\n%s", r.stdout)
	}
	b.assertOn(t, b.tag, b.head)
	b.assertNothingLeft(t)
	if b.link(t, "previous") != "" {
		t.Error("a fresh install has a previous release")
	}
	if exists(b.src) {
		t.Error("bootstrap made a source checkout")
	}
	b.assertMigrateCalls(t, "bootstrap")
	// Doctor's root half passes what bootstrap installed, and is no
	// rubber stamp: a .env other accounts can read fails it.
	b.assertDoctorRootHalf(t, "bootstrap")
	envFile := filepath.Join(b.app, ".env")
	if err := os.Chmod(envFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := b.rootDoctor(t)["env-permissions"]; !strings.HasPrefix(got, "fail: ") {
		t.Errorf("doctor passed a world-readable .env: %q", got)
	}
	if err := os.Chmod(envFile, 0o640); err != nil {
		t.Fatal(err)
	}
	if log := readFile(t, b.systemctlLog); !strings.Contains(log, "enable lens.service\nstart lens.service") {
		t.Errorf("the service was not enabled and started:\n%s", log)
	}
	if exists(filepath.Join(b.etcUnits, "lens.service")) {
		t.Error("the unit went to the directory kept free for a mask")
	}

	// The re-run starts from the installed release's scripts and runs the
	// newest release's bootstrap.sh, not its own.
	const marker = "bootstrap of release 2"
	boot := filepath.Join(b.origin, "scripts/bootstrap.sh")
	was := readFile(t, boot)
	write(t, boot, strings.Replace(was, "\nset -euo pipefail\n", "\nset -euo pipefail\necho \""+marker+"\"\n", 1), 0o755)
	sha2 := b.commit(t, "release 2")
	write(t, boot, was, 0o755)
	r = runCmd(t, []string{bashPath(t), filepath.Join(b.lib, "bootstrap.sh")}, env(b.env()...))
	mustOK(t, "bootstrap re-run", r)
	if !strings.Contains(r.stdout, marker) {
		t.Errorf("the re-run did not run release 2's bootstrap.sh:\n%s", r.stdout)
	}
	b.assertOn(t, b.tag, sha2)
	b.assertDoctorRootHalf(t, "a bootstrap re-run")
	b.assertNothingLeft(t)
}

// The second half of bootstrap runs only as the copy in the work folder it
// is handed, and verifies the release in there itself.
func TestBootstrapDoesNotTakeAHandoverItCannotVerify(t *testing.T) {
	b := newL2Box(t)
	r := b.bootstrap(t, "LENS_BOOTSTRAP_WORK="+filepath.Join(b.dir, "deploy-tmp", "x"))
	if r.code == 0 || !strings.Contains(r.stderr, "is not the bootstrap.sh in it") {
		t.Fatalf("a handover to another copy: exit %d\n%s", r.code, r.stderr)
	}
	work := filepath.Join(b.dir, "work")
	if err := os.MkdirAll(filepath.Join(work, "release"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(work, 0o700); err != nil {
		t.Fatal(err)
	}
	mustOK(t, "copy", runCmd(t, []string{"cp", "-R", b.origin, filepath.Join(work, "tree")}))
	r = runCmd(t, []string{bashPath(t), filepath.Join(work, "tree/scripts/bootstrap.sh")},
		env(b.env("LENS_BOOTSTRAP_WORK="+work, "LENS_UPDATE_TAG="+b.tag)...))
	if r.code == 0 || !strings.Contains(r.stderr, "signed release verification failed") {
		t.Fatalf("a handover without a release: exit %d\n%s", r.code, r.stderr)
	}
	if exists(b.app) || exists(b.cli) {
		t.Fatal("the refused bootstrap changed the box")
	}
}

// installScript is install.sh with the fixture's cosign pinned.
func (b *l2Box) installScript(t *testing.T) string {
	t.Helper()
	digest := regexp.MustCompile(`(?m)^linux/amd64 (\S+)$`).FindStringSubmatch(readFile(t, filepath.Join(b.origin, "scripts/cosign.lock")))[1]
	src := regexp.MustCompile(`(cosign_(?:amd64|arm64)=)[0-9a-f]{64}`).ReplaceAllString(read(t, "install.sh"), "${1}"+digest)
	if strings.Count(src, digest) != 2 {
		t.Fatal("install.sh does not pin cosign for both architectures")
	}
	path := filepath.Join(b.dir, "install.sh")
	write(t, path, src, 0o755)
	return path
}

// install.sh, piped into bash as the README has it, installs the latest
// signed release on a fresh box, refuses one it cannot verify before any of
// it runs, and refuses a box that has an install.
func TestInstallScriptInstallsTheLatestSignedRelease(t *testing.T) {
	b := newL2Box(t)
	script := readFile(t, b.installScript(t))
	install := func(args ...string) result {
		return runCmd(t, append([]string{bashPath(t), "-s", "--"}, args...), env(b.env()...), stdin(script))
	}
	for _, tc := range []struct {
		name string
		set  func(f *releaseFixture, on bool)
		want string
	}{
		{"tampered binary", func(f *releaseFixture, on bool) { f.tamperBin = on }, "does not match the signed SHA256SUMS"},
		{"tampered release.json", func(f *releaseFixture, on bool) { f.tamperJSON = on }, "release.json does not match"},
		{"bad signature", func(f *releaseFixture, on bool) { f.failVerify = on }, "signature verification FAILED"},
		{"another tag's files", func(f *releaseFixture, on bool) { f.wrongTag = on }, "does not name " + b.tag},
		{"before the release folders", func(f *releaseFixture, on bool) { f.layout = map[bool]int{true: 0, false: 2}[on] }, "predates the release folders"},
	} {
		b.f.update(func(f *releaseFixture) { tc.set(f, true) })
		r := install()
		b.f.update(func(f *releaseFixture) { tc.set(f, false) })
		if r.code == 0 || !strings.Contains(r.stderr, tc.want) {
			t.Fatalf("%s: exit %d\n%s\n%s", tc.name, r.code, r.stdout, r.stderr)
		}
		if exists(b.app) || exists(b.cli) || exists(b.lib) {
			t.Fatalf("%s: the refused install changed the box", tc.name)
		}
		b.assertNothingLeft(t)
	}

	tag1, sha1 := b.tag, b.head
	b.commit(t, "release 2")
	mustOK(t, "install.sh --tag", install("--tag", tag1))
	b.assertOn(t, tag1, sha1)
	b.assertNothingLeft(t)
	if exists(b.src) {
		t.Error("install.sh made a source checkout")
	}
	if r := install(); r.code == 0 || !strings.Contains(r.stderr, "lens update") {
		t.Fatalf("install.sh on an installed box: exit %d\n%s", r.code, r.stderr)
	}
	b.assertOn(t, tag1, sha1)
}

// install.sh runs before any file of Lens's is on the box, so it carries its
// own copy of the pins and names scripts/lib/release.sh checks with.
func TestInstallScriptPinsWhatTheRepositoryPins(t *testing.T) {
	src := read(t, "install.sh")
	lock := read(t, "scripts/cosign.lock")
	for name, re := range map[string]string{"cosign_version": `(?m)^version (\S+)$`, "cosign_amd64": `(?m)^linux/amd64 (\S+)$`, "cosign_arm64": `(?m)^linux/arm64 (\S+)$`} {
		m := regexp.MustCompile(re).FindStringSubmatch(lock)
		if m == nil {
			t.Fatalf("cosign.lock has no %s", re)
		}
		if !regexp.MustCompile(name + `=["']?` + regexp.QuoteMeta(m[1]) + `\b`).MatchString(src) {
			t.Errorf("install.sh does not set %s to cosign.lock's %s", name, m[1])
		}
	}
	lib := read(t, "scripts/lib/release.sh")
	for _, name := range []string{"LENS_RELEASE_IDENTITY", "LENS_RELEASE_ISSUER"} {
		m := regexp.MustCompile(name + `:-([^}]+)\}`).FindStringSubmatch(lib)
		if m == nil || !strings.Contains(src, m[1]) {
			t.Errorf("install.sh does not check the %s release.sh does (%v)", name, m)
		}
	}
}

// An update whose release fails any check stops with the box as it was: the
// service never stops and nothing is staged.
func TestUpdateRefusesAReleaseItCannotVerify(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t))
	tag1, sha1 := b.tag, b.head
	b.seedInstanceData(t)
	b.commit(t, "release 2")
	body := b.f.binaryBody
	refused := func(name, want string, kv ...string) {
		t.Helper()
		stops := b.stops(t)
		r := b.update(t, kv...)
		if r.code == 0 || !strings.Contains(r.stderr, want) || !strings.Contains(r.stderr, "live install untouched") {
			t.Fatalf("%s: exit %d\n%s\n%s", name, r.code, r.stdout, r.stderr)
		}
		if b.stops(t) != stops || len(b.releases(t)) != 1 {
			t.Fatalf("%s: the refused update changed the box", name)
		}
		b.assertOn(t, tag1, sha1)
		b.assertInstanceData(t, name)
		b.assertNothingLeft(t)
	}
	for _, tc := range []struct {
		name, want string
		set        func(f *releaseFixture)
	}{
		{"tampered binary", "does not match the signed SHA256SUMS", func(f *releaseFixture) { f.tamperBin = true }},
		{"tampered release.json", "release.json does not match", func(f *releaseFixture) { f.tamperJSON = true }},
		{"bad signature", "signature verification FAILED", func(f *releaseFixture) { f.failVerify = true }},
		{"another tag's files", "release.json does not name", func(f *releaseFixture) { f.wrongTag = true }},
		{"a commit the binary does not report", "does not report", func(f *releaseFixture) { f.wrongSHA = true }},
		{"before the release folders", "predates the layout-2 release folders", func(f *releaseFixture) { f.layout = 0 }},
		{"before binaries carried their deploy files", "a release from before Lens was binary-only", func(f *releaseFixture) {
			f.binaryBody = b.binary(f.tag, f.commit, "")
		}},
		{"a binary that writes no deploy files", "could not stage", func(f *releaseFixture) {
			f.binaryBody = []byte(strings.Replace(string(body), "mkdir -p \"$2\" &&", "mkdir -p \"$2/deploy\"; exit 0;", 1))
		}},
	} {
		b.f.update(tc.set)
		refused(tc.name, tc.want)
		b.f.update(func(f *releaseFixture) {
			f.tamperBin, f.tamperJSON, f.failVerify, f.wrongTag, f.wrongSHA, f.layout, f.binaryBody = false, false, false, false, false, 2, body
		})
	}
	refused("a tag GitHub does not have", "signed release verification failed", "LENS_UPDATE_TAG=v2026.12.25.9")
	refused("not a tag", "invalid release tag", "LENS_UPDATE_TAG=main")
	refused("GitHub down", "could not determine the latest published release", "LENS_RELEASE_LATEST_URL="+b.f.server.URL+"/nothing")
	mustOK(t, "the same update once it verifies", b.update(t))
	b.assertOn(t, b.tag, b.head)
}

// An automatic update or bootstrap re-run never goes back to an older
// release; naming it with --tag, or --allow-downgrade, does.
func TestOnlyANamedReleaseGoesBack(t *testing.T) {
	b := newL2Box(t)
	tag1, sha1, body1 := b.tag, b.head, b.f.binaryBody
	sha2 := b.commit(t, "release 2")
	tag2 := b.tag
	mustOK(t, "bootstrap", b.bootstrap(t))
	b.assertOn(t, tag2, sha2)
	b.f.publish(tag1, sha1, body1) // GitHub's latest is release 1 again

	stops := b.stops(t)
	for name, r := range map[string]result{"update": b.update(t), "bootstrap": b.bootstrap(t)} {
		if r.code == 0 || !strings.Contains(r.stderr, "refusing automatic downgrade from "+strings.TrimPrefix(tag2, "v")+" to older release "+tag1) {
			t.Fatalf("%s: exit %d\n%s\n%s", name, r.code, r.stdout, r.stderr)
		}
	}
	if b.stops(t) != stops {
		t.Fatal("a refused downgrade stopped the service")
	}
	b.assertOn(t, tag2, sha2)

	mustOK(t, "update --tag", b.update(t, "LENS_UPDATE_TAG="+tag1))
	b.assertOn(t, tag1, sha1)
	mustOK(t, "update --tag forward", b.update(t, "LENS_UPDATE_TAG="+tag2))
	b.assertOn(t, tag2, sha2)
	mustOK(t, "update --allow-downgrade", b.update(t, "LENS_ALLOW_DOWNGRADE=1"))
	b.assertOn(t, tag1, sha1)
}

// Being on the latest release is "nothing to update" only when the install is
// whole: a missing bin link, .deployed-revision or script, an edited script,
// or a current pointed back by hand is put right by the next update, which
// leaves previous alone.
func TestUpdateIsNothingToDoOnlyOnAWholeInstall(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t))
	r1 := b.tag
	sha2 := b.commit(t, "release 2")
	mustOK(t, "update", b.update(t))
	noop := func() {
		t.Helper()
		stops := b.stops(t)
		r := b.update(t)
		mustOK(t, "the same release again", r)
		if !strings.Contains(r.stdout, "already on "+b.tag+" — nothing to update") || b.stops(t) != stops {
			t.Fatalf("an update to the release the box runs was not a no-op:\n%s", r.stdout)
		}
	}
	noop()
	rm := func(names ...string) func() error {
		return func() error {
			for _, n := range names {
				if err := os.RemoveAll(n); err != nil {
					return err
				}
			}
			return nil
		}
	}
	bin, rev := filepath.Join(b.app, "bin"), filepath.Join(b.app, ".deployed-revision")
	for name, damage := range map[string]func() error{
		"bin gone":                        rm(bin),
		"bin and .deployed-revision gone": rm(bin, rev),
		"scripts gone":                    rm(b.lib),
		"one script gone":                 rm(filepath.Join(b.lib, "lib/release.sh")),
		"a script changed": func() error {
			return os.WriteFile(filepath.Join(b.lib, "update.sh"), []byte("echo changed\n"), 0o755)
		},
		"current pointed back": func() error { return replaceLink(filepath.Join(b.app, "current"), "releases/"+r1) },
	} {
		if err := damage(); err != nil {
			t.Fatal(err)
		}
		r := b.update(t)
		mustOK(t, name, r)
		if strings.Contains(r.stdout, "nothing to update") {
			t.Fatalf("%s: update said nothing to update", name)
		}
		b.assertOn(t, b.tag, sha2)
		if b.link(t, "previous") != r1 {
			t.Fatalf("%s: previous is %q, want %q", name, b.link(t, "previous"), r1)
		}
		noop()
	}
}

// A release an earlier Lens built on the box (releases/src-…) moves to the
// signed release with one update, which says the old checkout can go; with it
// gone the next update works. Building is refused, with the reason, by every
// way of asking for it.
func TestASourceBuiltBoxMovesToTheSignedRelease(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t))
	src := b.sourceBuilt(t)
	for name, r := range map[string]result{
		"update --from-source": runCmd(t, []string{bashPath(t), filepath.Join(b.app, "current/scripts/update.sh"), "--from-source"}, env(b.env()...)),
		"LENS_FROM_SOURCE=1":   b.update(t, "LENS_FROM_SOURCE=1"),
		"bootstrap":            b.bootstrap(t, "LENS_FROM_SOURCE=1"),
	} {
		if r.code == 0 || !strings.Contains(r.stderr, "Lens installs signed CI releases only") {
			t.Errorf("%s: exit %d\n%s", name, r.code, r.stderr)
		}
	}
	if r := b.update(t, "LENS_UPDATE_NO_PULL=1"); r.code == 0 || !strings.Contains(r.stderr, "was built on this box, which Lens no longer does; run: lens update") {
		t.Errorf("rebuild of a source build: exit %d\n%s", r.code, r.stderr)
	}
	if b.link(t, "current") != src {
		t.Fatal("a refused command moved current")
	}

	// The same commit, signed: not "already there".
	r := b.update(t)
	mustOK(t, "update", r)
	b.assertOn(t, b.tag, b.head)
	if got := b.releases(t); len(got) != 1 || got[0] != b.tag {
		t.Errorf("releases after the update: %v, want the signed one alone (the build was of the same commit)", got)
	}
	if !strings.Contains(r.stderr, "Delete it: sudo rm -rf "+b.src) {
		t.Errorf("the update did not say the checkout can go:\n%s", r.stderr)
	}
	if err := os.RemoveAll(b.src); err != nil {
		t.Fatal(err)
	}
	sha := b.commit(t, "release 2")
	r = b.update(t)
	mustOK(t, "update without the checkout", r)
	b.assertOn(t, b.tag, sha)
	if strings.Contains(r.stderr, b.src) || exists(b.src) {
		t.Errorf("the update still speaks of the checkout, or made it:\n%s", r.stderr)
	}
}

// The boxes in production run the last release that updated from a clone
// (testdata/clone-release is its update.sh, version.sh and lib/, verbatim).
// Their next `lens update` runs that update.sh, which stages this release from
// the clone and hands over to its update.sh; that one update leaves the box
// binary-only, so the clone can be deleted at once. lens rollback returns to
// the old release, whose own update.sh needs the clone, so the scripts
// installed in /usr/local/lib/lens stay the newer ones and lead forward again.
func TestOneUpdateFromACloneMakesTheBoxBinaryOnly(t *testing.T) {
	b := newL2Box(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("needs git")
	}
	mustOK(t, "bootstrap", b.bootstrap(t))
	b.seedInstanceData(t)

	// The old release's source: this one's files, with the old scripts.
	const oldTag, newTag = "v2026.12.20.2", "v2026.12.20.3"
	work := filepath.Join(b.dir, "work")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command(realGit, append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	mustOK(t, "copy", runCmd(t, []string{"cp", "-R", b.origin, work}))
	old := filepath.Join(repo(t), "internal/deploytest/testdata/clone-release")
	mustOK(t, "old scripts", runCmd(t, []string{"cp", "-R", old + "/.", filepath.Join(work, "scripts")}))
	if err := os.Chmod(filepath.Join(work, "scripts/update.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	git(work, "init", "-q", "-b", "main")
	git(work, "add", "-A")
	git(work, "commit", "-q", "-m", "the last release with a clone")
	oldSHA := git(work, "rev-parse", "HEAD")
	git(work, "tag", "-a", oldTag, "-m", oldTag)

	// The box on it, as its last update left it: the release from the
	// clone, no /usr/local/lib/lens, the clone root's and detached at the tag.
	rel := filepath.Join(b.app, "releases", oldTag)
	if err := os.MkdirAll(filepath.Join(rel, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustOK(t, "old release", runCmd(t, []string{"cp", "-R", filepath.Join(work, "scripts"), filepath.Join(work, "deploy"), rel + "/"}))
	oldBin := b.binary(oldTag, oldSHA, "")
	write(t, filepath.Join(rel, "bin/lens"), string(oldBin), 0o755)
	write(t, filepath.Join(rel, "REVISION"), oldSHA+"\n", 0o644)
	mustOK(t, "seal", runCmd(t, []string{b.real, "internal", "release-seal", rel}))
	if err := replaceLink(filepath.Join(b.app, "current"), "releases/"+oldTag); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(b.app, ".deployed-revision"), oldSHA+"\n", 0o644)
	write(t, b.cli, string(oldBin), 0o755)
	if err := os.RemoveAll(b.lib); err != nil {
		t.Fatal(err)
	}

	// This release, on top.
	mustOK(t, "this release's files", runCmd(t, []string{bashPath(t), "-c", `rm -r "$1/scripts" "$1/deploy" && cp -R "$2/scripts" "$2/deploy" "$1/"`, "x", work, b.origin}))
	git(work, "add", "-A")
	git(work, "commit", "-q", "-m", "binary-only")
	newSHA := git(work, "rev-parse", "HEAD")
	git(work, "tag", "-a", newTag, "-m", newTag)
	mustOK(t, "clone", runCmd(t, []string{realGit, "clone", "-q", "file://" + work, b.src}))
	git(b.src, "checkout", "-q", "--detach", oldTag)
	if err := os.Chmod(b.src, 0o700); err != nil {
		t.Fatal(err)
	}
	b.f.publish(oldTag, oldSHA, oldBin)
	b.f.publish(newTag, newSHA, b.binary(newTag, newSHA, b.origin))

	// lens update of the old CLI: the old update.sh, told the clone, with git.
	gitStub := readFile(t, filepath.Join(b.stubs, "git"))
	if err := replaceLink(filepath.Join(b.stubs, "git"), realGit); err != nil {
		t.Fatal(err)
	}
	r := runCmd(t, []string{bashPath(t), filepath.Join(rel, "scripts/update.sh"), "--repo", b.src},
		env(b.env("LENS_GIT_TEST_FILE_PROTOCOL=1", "LENS_BUILD_CACHE="+filepath.Join(b.dir, "cache"))...))
	mustOK(t, "the old release's update", r)
	b.assertOn(t, newTag, newSHA)
	b.assertInstanceData(t, "the old release's update")
	if b.link(t, "previous") != oldTag {
		t.Fatalf("previous is %q, want %q", b.link(t, "previous"), oldTag)
	}
	if !strings.Contains(r.stderr, "Delete it: sudo rm -rf "+b.src) {
		t.Errorf("the update did not say the clone can go:\n%s", r.stderr)
	}

	// The clone goes, and git with it.
	if err := os.RemoveAll(b.src); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(b.stubs, "git")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(b.stubs, "git"), gitStub, 0o755)
	r = b.update(t)
	mustOK(t, "update without the clone", r)
	if !strings.Contains(r.stdout, "already on "+newTag) {
		t.Fatalf("the box is not wholly on %s:\n%s", newTag, r.stdout)
	}

	mustOK(t, "rollback to the old release", b.rollback(t))
	if b.link(t, "current") != oldTag {
		t.Fatalf("current is %q after the rollback", b.link(t, "current"))
	}
	assertCLICopy(t, b.cli, filepath.Join(rel, "bin/lens"))
	b.assertLib(t, newTag)
	b.assertInstanceData(t, "the rollback")
	mustOK(t, "the installed update.sh after the rollback", runCmd(t, []string{bashPath(t), filepath.Join(b.lib, "update.sh")}, env(b.env()...)))
	b.assertOn(t, newTag, newSHA)
	b.assertInstanceData(t, "the way forward")
}

// Someone else's files where the scripts go stop a switch in its preflight,
// with the service running and the files kept.
func TestASwitchKeepsSomeoneElsesLibFolder(t *testing.T) {
	b := newL2Box(t)
	mustOK(t, "bootstrap", b.bootstrap(t))
	r1 := b.tag
	sha2 := b.commit(t, "release 2")
	if err := os.RemoveAll(b.lib); err != nil {
		t.Fatal(err)
	}
	theirs := filepath.Join(b.lib, "theirs.txt")
	write(t, theirs, "theirs", 0o644)
	stops := b.stops(t)
	r := b.update(t)
	if r.code == 0 || !strings.Contains(r.stderr, b.lib+" holds files that are not Lens's scripts") {
		t.Fatalf("exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if readFile(t, theirs) != "theirs" || b.stops(t) != stops || b.link(t, "current") != r1 {
		t.Fatal("the refused switch changed the box")
	}
	if err := os.RemoveAll(b.lib); err != nil {
		t.Fatal(err)
	}
	mustOK(t, "update once they are gone", b.update(t))
	b.assertOn(t, b.tag, sha2)
}

// No script a box runs calls git, Go, make, rsync or Node.
func TestDeployScriptsUseNoBuildTools(t *testing.T) {
	call := regexp.MustCompile(`(^|[;&|(!{]|\bthen|\bdo|\belse|\bexec|\bcommand|\benv)\s*(git|go|make|rsync|node|npm|npx)\s+[^)]`)
	for _, script := range []string{"install.sh", "scripts/bootstrap.sh", "scripts/update.sh", "scripts/rollback.sh", "scripts/host.sh",
		"scripts/lib/caddy-site.sh", "scripts/lib/deploy.sh", "scripts/lib/dnscheck.sh", "scripts/lib/hostname.sh",
		"scripts/lib/layout2.sh", "scripts/lib/release.sh"} {
		for i, line := range strings.Split(read(t, script), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") {
				continue
			}
			if call.MatchString(code) {
				t.Errorf("%s:%d calls a build tool: %s", script, i+1, code)
			}
		}
	}
	for _, control := range []string{"git fetch origin", "if ! git diff x; then", "x=$(git rev-parse HEAD)", "exec make build"} {
		if !call.MatchString(control) {
			t.Fatalf("the check misses %q", control)
		}
	}
}
