// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestVersionScript(t *testing.T) {
	requireTools(t, "git", "awk", "sort")
	dir := t.TempDir()
	script := filepath.Join(dir, "scripts/version.sh")
	write(t, script, read(t, "scripts/version.sh"), 0o755)

	gitIn := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	gitIn("init", "-q")
	write(t, filepath.Join(dir, "README.md"), "one\n", 0o644)
	gitIn("add", "-A")
	gitIn("commit", "-q", "-m", "initial")
	sha1 := gitIn("rev-parse", "HEAD")

	// Before any tag exists: next on a fixed date is .1, current is dev, released-at is empty, describe is dev+g<sha>.
	r := runCmd(t, []string{bashPath(t), script, "next", "2026.11.07"}, func(c *exec.Cmd) { c.Dir = dir })
	if r.code != 0 || strings.TrimSpace(r.stdout) != "v2026.11.07.1" {
		t.Fatalf("next = (%d, %q, %q)", r.code, r.stdout, r.stderr)
	}
	r = runCmd(t, []string{bashPath(t), script, "current"}, func(c *exec.Cmd) { c.Dir = dir })
	if r.code != 0 || strings.TrimSpace(r.stdout) != "dev" {
		t.Fatalf("current on untagged commit = (%d, %q)", r.code, r.stdout)
	}
	r = runCmd(t, []string{bashPath(t), script, "released-at", sha1}, func(c *exec.Cmd) { c.Dir = dir })
	if r.code != 0 || strings.TrimSpace(r.stdout) != "" {
		t.Fatalf("released-at on untagged commit = (%d, %q)", r.code, r.stdout)
	}
	r = runCmd(t, []string{bashPath(t), script, "describe"}, func(c *exec.Cmd) { c.Dir = dir })
	if r.code != 0 || !strings.HasPrefix(strings.TrimSpace(r.stdout), "dev+g") {
		t.Fatalf("describe untagged = (%d, %q)", r.code, r.stdout)
	}

	// A malformed tag is ignored by released-at and current.
	gitIn("tag", "v2026.11.07.99oops")
	r = runCmd(t, []string{bashPath(t), script, "released-at", sha1}, func(c *exec.Cmd) { c.Dir = dir })
	if r.code != 0 || strings.TrimSpace(r.stdout) != "" {
		t.Fatalf("released-at with malformed tag = (%d, %q)", r.code, r.stdout)
	}
	gitIn("tag", "-d", "v2026.11.07.99oops")

	// Tag HEAD as v2026.11.07.1.
	gitIn("tag", "-a", "v2026.11.07.1", "-m", "release")
	r = runCmd(t, []string{bashPath(t), script, "current"}, func(c *exec.Cmd) { c.Dir = dir })
	if r.code != 0 || strings.TrimSpace(r.stdout) != "2026.11.07.1" {
		t.Fatalf("current = (%d, %q)", r.code, r.stdout)
	}
	r = runCmd(t, []string{bashPath(t), script, "released-at", sha1}, func(c *exec.Cmd) { c.Dir = dir })
	if r.code != 0 || strings.TrimSpace(r.stdout) != "v2026.11.07.1" {
		t.Fatalf("released-at = (%d, %q)", r.code, r.stdout)
	}
	r = runCmd(t, []string{bashPath(t), script, "describe"}, func(c *exec.Cmd) { c.Dir = dir })
	if r.code != 0 || strings.TrimSpace(r.stdout) != "2026.11.07.1" {
		t.Fatalf("describe = (%d, %q)", r.code, r.stdout)
	}
	// A malformed leading-zero tag is ignored by next (never parsed as octal) and by released-at/current.
	gitIn("tag", "v2026.11.07.08")
	r = runCmd(t, []string{bashPath(t), script, "next", "2026.11.07"}, func(c *exec.Cmd) { c.Dir = dir })
	if r.code != 0 || strings.TrimSpace(r.stdout) != "v2026.11.07.2" {
		t.Fatalf("next with leading-zero tag = (%d, %q, %q)", r.code, r.stdout, r.stderr)
	}
	r = runCmd(t, []string{bashPath(t), script, "released-at", sha1}, func(c *exec.Cmd) { c.Dir = dir })
	if r.code != 0 || strings.TrimSpace(r.stdout) != "v2026.11.07.1" {
		t.Fatalf("released-at with co-located malformed tag = (%d, %q)", r.code, r.stdout)
	}
	gitIn("tag", "-d", "v2026.11.07.08")

	// A nearer malformed tag on a child commit never masks an ancestor valid release tag in describe.
	write(t, filepath.Join(dir, "README.md"), "two\n", 0o644)
	gitIn("add", "-A")
	gitIn("commit", "-q", "-m", "second")
	gitIn("tag", "v2026.11.08.2oops")
	r = runCmd(t, []string{bashPath(t), script, "describe"}, func(c *exec.Cmd) { c.Dir = dir })
	if r.code != 0 || !strings.HasPrefix(strings.TrimSpace(r.stdout), "2026.11.07.1+1.g") {
		t.Fatalf("describe with nearer malformed tag = (%d, %q)", r.code, r.stdout)
	}
	gitIn("tag", "-d", "v2026.11.08.2oops")

	// filter keeps only valid release tags and sorts them chronologically.
	r = runCmd(t, []string{bashPath(t), script, "filter"},
		stdin("v2026.11.07.10\nv2026.11.07.2\nv2026.11.07.0\nbogus\nv2026.11.06.3\n"))
	want := "v2026.11.06.3\nv2026.11.07.2\nv2026.11.07.10"
	if r.code != 0 || strings.TrimSpace(r.stdout) != want {
		t.Fatalf("filter = (%d, %q), want %q", r.code, strings.TrimSpace(r.stdout), want)
	}
}

func TestRetryTransientAndPushRejectionScripts(t *testing.T) {
	retryScript := filepath.Join(repo(t), "scripts/retry-transient.sh")
	rejectScript := filepath.Join(repo(t), "scripts/release-push-rejection.sh")

	dir := t.TempDir()
	counter := filepath.Join(dir, "count")
	flaky := filepath.Join(dir, "flaky.sh")
	write(t, flaky, fmt.Sprintf(`#!/bin/sh
n=$(cat %q 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > %q
if [ "$n" -lt 3 ]; then
  echo "503 Service Unavailable" >&2
  exit 1
fi
`, counter, counter), 0o755)

	stub(t, dir, "sleep", "exit 0")
	r := runCmd(t, []string{bashPath(t), retryScript, flaky},
		extend("PATH="+dir+":"+os.Getenv("PATH"), "RETRY_MAX_ATTEMPTS=4", "RETRY_BASE_SLEEP=0"))
	if r.code != 0 || strings.TrimSpace(readFile(t, counter)) != "3" {
		t.Fatalf("retry-transient = (%d, count=%q, stderr=%s)", r.code, readFile(t, counter), r.stderr)
	}

	cases := []struct {
		log, want string
	}{
		{"! [rejected] v2026.11.07.1 -> v2026.11.07.1 (already exists)\n", "contention"},
		{"! [rejected] v2026.11.07.1 -> v2026.11.07.1 (non-fast-forward)\n", "contention"},
		{"! [remote rejected] (refusing to allow a GitHub App to create or update workflow `.github/workflows/release.yml` without `workflows` permission)\n", "workflow-permission"},
		{"fatal: Authentication failed\n", "other"},
	}
	for _, tc := range cases {
		logFile := filepath.Join(dir, "push.log")
		write(t, logFile, tc.log, 0o600)
		res := runCmd(t, []string{bashPath(t), rejectScript, logFile})
		if res.code != 0 || strings.TrimSpace(res.stdout) != tc.want {
			t.Fatalf("log %q -> (%d, %q), want %q", tc.log, res.code, res.stdout, tc.want)
		}
	}
}

// releaseFixture sets up a local httptest server serving a fake cosign binary
// and signed release artifacts for tag at commit.
type releaseFixture struct {
	mu         sync.Mutex
	root       string
	cache      string
	tmp        string // LENS_DEPLOY_TMP: root's deploy temp dir, here the test user's
	lib        string // sources deploy.sh then release.sh, as update.sh does
	tag        string
	commit     string
	binaryBody []byte
	server     *httptest.Server
	tamperBin  bool
	tamperJSON bool
	wrongTag   bool
	wrongSHA   bool
	failVerify bool
	// layout, when non-zero, is the "layout" release.json declares.
	layout int
	// older are the releases published before tag, still served.
	older map[string]olderRelease
	// fetched is every release file served, as TAG/NAME.
	fetched []string
}

type olderRelease struct {
	commit string
	body   []byte
	layout int
}

// publish makes tag the latest release, built from commit, and keeps
// serving the one that was.
func (f *releaseFixture) publish(tag, commit string, body []byte) {
	f.update(func(f *releaseFixture) {
		if f.older == nil {
			f.older = map[string]olderRelease{}
		}
		f.older[f.tag] = olderRelease{f.commit, f.binaryBody, f.layout}
		delete(f.older, tag)
		f.tag, f.commit, f.layout, f.binaryBody = tag, commit, 2, body
	})
}

func (f *releaseFixture) update(fn func(*releaseFixture)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func newReleaseFixture(t *testing.T, tag, commit string) *releaseFixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "repo")
	cache := filepath.Join(dir, "cosign-cache")
	write(t, filepath.Join(root, "scripts/lib/release.sh"), read(t, "scripts/lib/release.sh"), 0o755)
	// release.sh makes its temp dirs with deploy.sh's lens_mktemp.
	write(t, filepath.Join(root, "scripts/lib/deploy.sh"), read(t, "scripts/lib/deploy.sh"), 0o755)
	lib := filepath.Join(root, "scripts/lib/libs.sh")
	write(t, lib, ". \"${BASH_SOURCE%/*}/deploy.sh\"\n. \"${BASH_SOURCE%/*}/release.sh\"\n", 0o644)

	// Fake cosign binary whose SHA-256 is pinned in root/scripts/cosign.lock.
	cosignScript := []byte(`#!/bin/sh
if [ "${FAIL_COSIGN_VERIFY:-0}" = "1" ]; then
  exit 1
fi
for arg in "$@"; do
  last="$arg"
done
case "$1" in
  verify-blob)
    grep -q "^valid-bundle-for:$(basename "$last")$" "${last}.sigstore.json"
    ;;
  *)
    exit 1
    ;;
esac
`)
	cosignDigest := sha256Hex(cosignScript)
	lockBody := fmt.Sprintf("version v3.1.4\nlinux/amd64 %s\nlinux/arm64 %s\n", cosignDigest, cosignDigest)
	write(t, filepath.Join(root, "scripts/cosign.lock"), lockBody, 0o644)

	binBody := []byte(fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n  --version) echo \"lens %s (%s)\" ;;\n  migrate-access-db) shift; [ -n \"${MIGRATE_LOG:-}\" ] && echo \"$*\" >> \"$MIGRATE_LOG\" ;;\n  internal) exit 1 ;;\nesac\n", strings.TrimPrefix(tag, "v"), commit))

	f := &releaseFixture{
		root:       root,
		cache:      cache,
		tmp:        filepath.Join(dir, "deploy-tmp"),
		lib:        lib,
		tag:        tag,
		commit:     commit,
		binaryBody: binBody,
	}

	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		latest := f.tag
		tagVal, commit, body, layoutVal := f.tag, f.commit, f.binaryBody, f.layout
		if rest, ok := strings.CutPrefix(r.URL.Path, "/releases/"); ok {
			f.fetched = append(f.fetched, rest)
			asked, _, _ := strings.Cut(rest, "/")
			if o, ok := f.older[asked]; ok {
				tagVal, commit, body, layoutVal = asked, o.commit, o.body, o.layout
			}
		}
		relTag := tagVal
		if f.wrongTag {
			relTag = "v2026.01.01.1"
		}
		relCommit := commit
		if f.wrongSHA {
			relCommit = strings.Repeat("f", 40)
		}
		binBytes := append([]byte(nil), body...)
		tamperBin := f.tamperBin
		tamperJSON := f.tamperJSON
		failVerify := f.failVerify
		layout := ""
		if layoutVal != 0 {
			layout = fmt.Sprintf(`,"layout":%d`, layoutVal)
		}
		f.mu.Unlock()

		binDigest := sha256Hex(binBytes)
		relJSON := []byte(fmt.Sprintf(`{"schema":1,"tag":%q,"version":%q,"commit":%q,"built_at":"2026-11-07T00:00:00Z"%s,"binaries":{"lens-linux-amd64":%q,"lens-linux-arm64":%q}}`+"\n",
			relTag, strings.TrimPrefix(relTag, "v"), relCommit, layout, binDigest, binDigest))
		jsonDigest := sha256Hex(relJSON)
		sums := []byte(fmt.Sprintf("%s  lens-linux-amd64\n%s  lens-linux-arm64\n%s  release.json\n",
			binDigest, binDigest, jsonDigest))

		switch r.URL.Path {
		case "/latest":
			_, _ = fmt.Fprintf(w, `{"tag_name":%q}`, latest)
		case "/cosign/cosign-linux-amd64", "/cosign/cosign-linux-arm64":
			_, _ = w.Write(cosignScript)
		case "/releases/" + tagVal + "/SHA256SUMS":
			_, _ = w.Write(sums)
		case "/releases/" + tagVal + "/SHA256SUMS.sigstore.json":
			if failVerify {
				_, _ = w.Write([]byte("invalid-bundle\n"))
				return
			}
			_, _ = w.Write([]byte("valid-bundle-for:SHA256SUMS\n"))
		case "/releases/" + tagVal + "/release.json":
			if tamperJSON {
				_, _ = w.Write(append(relJSON, ' '))
				return
			}
			_, _ = w.Write(relJSON)
		case "/releases/" + tagVal + "/lens-linux-amd64", "/releases/" + tagVal + "/lens-linux-arm64":
			if tamperBin {
				_, _ = w.Write(append(binBytes, []byte("# tampered\n")...))
				return
			}
			_, _ = w.Write(binBytes)
		case "/releases/" + tagVal + "/lens-linux-amd64.sigstore.json":
			if failVerify {
				_, _ = w.Write([]byte("invalid-bundle\n"))
				return
			}
			_, _ = w.Write([]byte("valid-bundle-for:lens-linux-amd64\n"))
		case "/releases/" + tagVal + "/lens-linux-arm64.sigstore.json":
			if failVerify {
				_, _ = w.Write([]byte("invalid-bundle\n"))
				return
			}
			_, _ = w.Write([]byte("valid-bundle-for:lens-linux-arm64\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *releaseFixture) env() []string {
	return []string{
		"LENS_COSIGN_URL=" + f.server.URL + "/cosign",
		"LENS_RELEASE_BASE_URL=" + f.server.URL + "/releases",
		"LENS_RELEASE_LATEST_URL=" + f.server.URL + "/latest",
		"LENS_COSIGN_CACHE=" + f.cache,
		"LENS_DEPLOY_TMP=" + f.tmp,
		// Temp dirs go to LENS_DEPLOY_TMP: one in the shared temp dir
		// would fail here.
		"TMPDIR=" + filepath.Join(f.tmp, "..", "no-shared-tmp"),
	}
}

func TestReleaseVerifyAndFetchContract(t *testing.T) {
	requireTools(t, "curl", "sha256sum", "awk")
	tag := "v2026.11.07.1"
	commit := strings.Repeat("ab", 20)
	f := newReleaseFixture(t, tag, commit)
	outDir := filepath.Join(filepath.Dir(f.root), "staged")

	f.update(func(f *releaseFixture) { f.layout = 2 })
	call := fmt.Sprintf(`. %q
tag="$(lens_release_latest_tag)"
[ "$tag" = %q ]
bin="$(lens_release_fetch "$tag" %q %q)"
[ "$(lens_release_commit %q)" = %q ]
"$bin" --version
lens_release_verify_dir "$tag" %q %q
`, f.lib, tag, outDir, f.cache, outDir, commit, outDir, f.cache)

	r := bash(t, call, nil, extend(f.env()...))
	if r.code != 0 || !strings.Contains(r.stdout, commit) {
		t.Fatalf("release verify+fetch failed (%d):\nstdout=%s\nstderr=%s", r.code, r.stdout, r.stderr)
	}

	// A file changed after the download fails the check bootstrap.sh makes
	// again when it is handed the folder.
	bin := filepath.Join(outDir, "lens-linux-amd64")
	if !exists(bin) {
		bin = filepath.Join(outDir, "lens-linux-arm64")
	}
	write(t, bin, readFile(t, bin)+"# changed\n", 0o755)
	r = bash(t, fmt.Sprintf(`. %q && lens_release_verify_dir %q %q %q`, f.lib, tag, outDir, f.cache), nil, extend(f.env()...))
	if r.code == 0 || !strings.Contains(r.stderr, "does not match the signed SHA256SUMS") {
		t.Fatalf("a file changed after the download passed: (%d, %s)", r.code, r.stderr)
	}

	for _, c := range []struct {
		name string
		set  func(f *releaseFixture, on bool)
		want string
	}{
		{"tampered binary", func(f *releaseFixture, on bool) { f.tamperBin = on }, "does not match the signed SHA256SUMS"},
		{"tampered release.json", func(f *releaseFixture, on bool) { f.tamperJSON = on }, "release.json does not match the signed SHA256SUMS"},
		{"wrong tag in release.json", func(f *releaseFixture, on bool) { f.wrongTag = on }, "release.json does not name " + tag},
		{"invalid signature", func(f *releaseFixture, on bool) { f.failVerify = on }, "signature verification FAILED"},
	} {
		f.update(func(f *releaseFixture) { c.set(f, true) })
		bad := filepath.Join(filepath.Dir(f.root), "bad")
		r = bash(t, fmt.Sprintf(`. %q && lens_release_fetch %q %q %q`, f.lib, tag, bad, f.cache), nil, extend(f.env()...))
		f.update(func(f *releaseFixture) { c.set(f, false) })
		if r.code == 0 || !strings.Contains(r.stderr, c.want) {
			t.Errorf("%s was not rejected: (%d, %s)", c.name, r.code, r.stderr)
		}
		if left, _ := os.ReadDir(bad); len(left) != 0 || strings.TrimSpace(r.stdout) != "" {
			t.Errorf("%s: files or a path came out: %v %q", c.name, left, r.stdout)
		}
	}
	if left, _ := os.ReadDir(f.tmp); len(left) != 0 {
		t.Errorf("temp folders left in the deploy folder: %v", left)
	}

	// Tampered cosign binary is rejected when cosign.lock does not match.
	write(t, filepath.Join(f.root, "scripts/cosign.lock"),
		"version v3.1.4\nlinux/amd64 "+strings.Repeat("0", 64)+"\nlinux/arm64 "+strings.Repeat("0", 64)+"\n", 0o644)
	r = bash(t, fmt.Sprintf(`. %q && lens_release_cosign %q`,
		f.lib, filepath.Join(filepath.Dir(f.root), "bad-cosign")),
		nil, extend(f.env()...))
	if r.code == 0 || !strings.Contains(r.stderr, "does not match the digest pinned in cosign.lock") {
		t.Fatalf("tampered cosign was not rejected: (%d, %s)", r.code, r.stderr)
	}
}

// Releases are public: no token is needed. One that is set goes only to
// api.github.com, on curl's stdin (argv is world-readable in ps), and one
// GitHub refuses does not stop the update.
func TestReleaseAPITokenIsOptionalAndNeverInArgv(t *testing.T) {
	const token = "ghp_testtoken123"
	const api = "https://api.github.com/repos/ElcanoTek/lens/releases/latest"
	for _, c := range []struct {
		name, url string
		env       []string
		refuse    bool
		withToken string // requests made with the token, then without
	}{
		{"no token", api, nil, false, "no"},
		{"GITHUB_TOKEN", api, []string{"GITHUB_TOKEN=" + token}, false, "yes"},
		{"GH_TOKEN", api, []string{"GH_TOKEN=" + token}, false, "yes"},
		{"refused token", api, []string{"GITHUB_TOKEN=" + token}, true, "yes no"},
		{"another host", "https://mirror.example/latest", []string{"GITHUB_TOKEN=" + token}, false, "no"},
		{"a token that is a curl option", api, []string{"GITHUB_TOKEN=x\"\nurl = \"https://evil.example"}, false, "no"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			argv, got := filepath.Join(dir, "argv"), filepath.Join(dir, "got")
			refuse := ""
			if c.refuse {
				refuse = "exit 22"
			}
			stub(t, dir, "curl", `echo "$*" >> "`+argv+`"
case "$*" in
  *"--config -"*) cat >> "`+dir+`/stdin"; echo yes >> "`+got+`"; `+refuse+` ;;
  *) echo no >> "`+got+`" ;;
esac
echo '{"tag_name": "v2026.12.20.1"}'`)
			r := bash(t, `. "$1"; lens_release_latest_tag`, []string{filepath.Join(repo(t), "scripts/lib/release.sh")},
				extend(append([]string{"PATH=" + dir + ":" + os.Getenv("PATH"), "GITHUB_TOKEN=", "GH_TOKEN=",
					"LENS_RELEASE_LATEST_URL=" + c.url}, c.env...)...))
			if r.code != 0 || r.stdout != "v2026.12.20.1" {
				t.Fatalf("exit %d %q %s", r.code, r.stdout, r.stderr)
			}
			if g := strings.Join(strings.Fields(readFile(t, got)), " "); g != c.withToken {
				t.Errorf("requests with a token: %q, want %q", g, c.withToken)
			}
			if a := readFile(t, argv); strings.Contains(a, token) || strings.Contains(a, "Bearer") {
				t.Errorf("the token is in curl's argv: %s", a)
			}
			if strings.HasPrefix(c.withToken, "yes") && readFile(t, filepath.Join(dir, "stdin")) != "header = \"Authorization: Bearer "+token+"\"\n" {
				t.Errorf("curl's stdin: %q", readFile(t, filepath.Join(dir, "stdin")))
			}
			if strings.Contains(r.stderr, token) {
				t.Errorf("the token was printed: %s", r.stderr)
			}

			// install.sh asks the same way; it stops here, at a name that is
			// no release tag.
			for _, f := range []string{"argv", "got", "stdin"} {
				_ = os.Remove(filepath.Join(dir, f))
			}
			stub(t, dir, "curl", strings.ReplaceAll(readFile(t, filepath.Join(dir, "curl")), "v2026.12.20.1", "main"))
			stub(t, dir, "dnf", "exit 0")
			r = runCmd(t, []string{bashPath(t), filepath.Join(repo(t), "install.sh")}, env(append([]string{
				"PATH=" + dir + ":" + os.Getenv("PATH"), "GITHUB_TOKEN=", "GH_TOKEN=", "LENS_RELEASE_LATEST_URL=" + c.url,
				"LENS_UPDATE_TEST_NONROOT=1", "LENS_APP_DIR=" + filepath.Join(dir, "app"), "LENS_RELEASE_ARCH=amd64",
				"LENS_DEPLOY_TMP=" + filepath.Join(dir, "tmp"), "LENS_COSIGN_CACHE=" + filepath.Join(dir, "cosign"),
			}, c.env...)...))
			if r.code == 0 || !strings.Contains(r.stderr, "not a release tag: main") {
				t.Fatalf("install.sh: exit %d %s", r.code, r.stderr)
			}
			if g := strings.Join(strings.Fields(readFile(t, got)), " "); g != c.withToken {
				t.Errorf("install.sh's requests with a token: %q, want %q", g, c.withToken)
			}
			if out := readFile(t, argv) + r.stdout + r.stderr; strings.Contains(out, token) {
				t.Errorf("install.sh shows the token: %s", out)
			}
		})
	}
}

// TestLensReleaseOlder: update's automatic downgrade check. TAG is older
// than the VERSION a lens binary reports; a source build past a tag
// (<version>+<n>.g<sha>, scripts/version.sh describe) is newer than that
// tag, and an unstamped version (dev, test, git describe's own form)
// compares as nothing, so it is never a downgrade.
func TestLensReleaseOlder(t *testing.T) {
	requireTools(t, "sort")
	cases := []struct {
		tag, version string
		older        bool
	}{
		{"v2026.12.20.1", "2026.12.20.2", true},
		{"v2026.12.19.9", "2026.12.20.1", true},
		{"v2026.12.20.9", "2026.12.20.10", true},
		{"v2026.12.20.1", "2026.12.20.1+2.gdeadbeef0000", true},
		{"v2026.12.20.1", "2026.12.20.1", false},
		{"v2026.12.20.2", "2026.12.20.1", false},
		{"v2026.12.20.10", "2026.12.20.9", false},
		{"v2026.12.20.2", "2026.12.20.1+3.gdeadbeef0000", false},
		{"v2026.12.20.1", "2026.12.20.1+0.gdeadbeef0000", false},
		{"v2026.12.20.1", "dev+gdeadbeef0000", false},
		{"v2026.12.20.1", "test", false},
		{"v2026.12.20.1", "v2026.12.20.1-2-gdeadbeef0000", false},
	}
	for _, c := range cases {
		r := bash(t, `. "$1"; lens_release_older "$2" "$3"`, []string{filepath.Join(repo(t), "scripts/lib/release.sh"), c.tag, c.version})
		if got := r.code == 0; got != c.older {
			t.Errorf("lens_release_older %s %s = %v, want %v (%s)", c.tag, c.version, got, c.older, r.stderr)
		}
	}
}

func TestReleaseWorkflowContract(t *testing.T) {
	wf := read(t, ".github/workflows/release.yml")
	for _, want := range []string{
		"workflow_run:",
		"workflow_dispatch:",
		"scripts/version.sh next",
		"scripts/version.sh released-at",
		"scripts/version.sh filter",
		"scripts/release-push-rejection.sh",
		"scripts/release-newer-published.sh",
		"scripts/retry-transient.sh",
		"scripts/cosign.lock",
		"CGO_ENABLED=0 GOOS=linux GOARCH=\"${ARCH}\"",
		"-X github.com/ElcanoTek/lens/internal/version.Version=${TAG#v}",
		"-X github.com/ElcanoTek/lens/internal/version.Commit=${HEAD_SHA}",
		"https://github.com/ElcanoTek/lens/.github/workflows/release.yml@refs/heads/main",
		"https://token.actions.githubusercontent.com",
		"cosign sign-blob --yes --bundle",
		"cosign verify-blob --bundle",
		"RETAIN=20",
	} {
		if !strings.Contains(wf, want) {
			t.Errorf(".github/workflows/release.yml missing %q", want)
		}
	}
	if strings.Contains(wf, "--cleanup-tag") {
		t.Fatal("release.yml must never delete git tags when pruning old releases")
	}
	// Every uses: line must pin a full 40-char commit SHA.
	usesRe := regexp.MustCompile(`(?m)^\s*-?\s*uses:\s*([^\s#]+)`)
	shaRe := regexp.MustCompile(`^[^@]+@[0-9a-f]{40}$`)
	for _, m := range usesRe.FindAllStringSubmatch(wf, -1) {
		if !shaRe.MatchString(m[1]) {
			t.Errorf("unpinned action in release.yml: %s", m[1])
		}
	}
}
