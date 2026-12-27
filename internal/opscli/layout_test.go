// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package opscli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// On the new layout a non-root `lens token` re-runs under sudo, root runs
// `lens internal token` as the service through the runner (never runuser or
// sudo -u with the operator's terminal), and the service account itself runs
// in-process.
func TestNewLayoutTokenGoesThroughTheRunner(t *testing.T) {
	args := []string{"create", "--label", "fleet"}

	h := newHarness(t, 1000, nil)
	h.trusted["/opt/lens"] = true
	inProcess := false
	done, code := h.ServiceCommand("token", args, func() int { inProcess = true; return 0 })
	if !done || code != 0 || inProcess || len(h.services) != 0 {
		t.Fatalf("non-root: done %v code %d inProcess %v services %v", done, code, inProcess, h.services)
	}
	if got := strings.Join(h.lastExec(t).argv, " "); got != sudoPrefix+" /opt/lens/bin/lens token create --label fleet" {
		t.Fatalf("non-root re-run: %s", got)
	}

	h = newHarness(t, 0, nil)
	h.trusted["/opt/lens"] = true
	done, code = h.ServiceCommand("token", args, func() int { inProcess = true; return 0 })
	if !done || code != 0 || inProcess || len(h.execs) != 0 || len(h.services) != 1 {
		t.Fatalf("root: done %v code %d inProcess %v execs %v services %v", done, code, inProcess, h.execs, h.services)
	}
	spec := h.services[0]
	if spec.Binary != "/opt/lens/bin/lens" || !slices.Equal(spec.Args, []string{"internal", "token", "create", "--label", "fleet"}) {
		t.Fatalf("runner spec: %s %v", spec.Binary, spec.Args)
	}
	if spec.Stdin != nil {
		t.Fatal("the service step reads the operator's stdin")
	}

	h = newHarness(t, 987, nil) // the service account
	h.trusted["/opt/lens"] = true
	done, _ = h.ServiceCommand("access", []string{"list"}, func() int { inProcess = true; return 0 })
	if !done || !inProcess || len(h.execs) != 0 || len(h.services) != 0 {
		t.Fatalf("service account: done %v inProcess %v", done, inProcess)
	}
}

// A box not on the new layout keeps the old path (AsServiceUser).
func TestOldLayoutTokenKeepsTheOldPath(t *testing.T) {
	for _, euid := range []int{0, 1000, 987} {
		h := newHarness(t, euid, nil)
		if done, _ := h.ServiceCommand("token", []string{"list"}, func() int { t.Fatal("ran in-process"); return 0 }); done {
			t.Fatalf("euid %d: took the new path on an old layout", euid)
		}
		if len(h.execs) != 0 || len(h.services) != 0 {
			t.Fatalf("euid %d: execs %v services %v", euid, h.execs, h.services)
		}
	}
}

// newLayoutEnv is a Lens home the fake T check passes, holding .env.
func newLayoutEnv(t *testing.T, h *harness, body string) string {
	t.Helper()
	app := t.TempDir()
	h.trusted[app] = true
	h.Getenv = func(k string) string {
		if k == "LENS_APP_DIR" {
			return app
		}
		return ""
	}
	if body != "" {
		if err := os.WriteFile(filepath.Join(app, ".env"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return app
}

// R9: `lens env set` into a root-trusted directory writes the merged file
// once, root:<service group> 0640, by rename: a symlink the service planted
// at .env is replaced, never written through.
func TestEnvSetOnTheNewLayoutWritesRootsFileByRename(t *testing.T) {
	h := newHarness(t, 0, nil)
	app := newLayoutEnv(t, h, "")
	victim := filepath.Join(t.TempDir(), "shadow")
	if err := os.WriteFile(victim, []byte("root:secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(app, ".env")
	if err := os.Symlink(victim, envFile); err != nil {
		t.Fatal(err)
	}
	h.LookupEnv = func(k string) (string, bool) {
		return map[string]string{"AUTH_SIGNING_PUBKEY": "pk", "OPENROUTER_API_KEY": "sk"}[k], true
	}
	// A symlink is refused as input: nothing of its target is read or kept.
	if code := h.Main("env", []string{"set", envFile, "AUTH_SIGNING_PUBKEY"}); code != 1 {
		t.Fatalf("set through a symlink: exit %d", code)
	}
	if raw, _ := os.ReadFile(victim); string(raw) != "root:secret\n" {
		t.Fatalf("symlink target changed: %q", raw)
	}
	if err := os.Remove(envFile); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envFile, []byte("# kept\nOTHER=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := h.Main("env", []string{"set", envFile, "AUTH_SIGNING_PUBKEY", "OPENROUTER_API_KEY"}); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	raw, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "# kept\nOTHER=1\nAUTH_SIGNING_PUBKEY='pk'\nOPENROUTER_API_KEY='sk'\n" {
		t.Fatalf(".env = %q", raw)
	}
	if fi, _ := os.Stat(envFile); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v, want 0640", fi.Mode().Perm())
	}
	if len(h.fchowns) != 1 || !strings.HasSuffix(h.fchowns[0], " 0 986") {
		t.Fatalf("fchowns %v, want one root:<lens gid>", h.fchowns)
	}
	if left, _ := filepath.Glob(filepath.Join(app, ".*.tmp-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// The writer refuses a directory root does not trust: on the old layout
// `lens env set` keeps its old path, and writeRootConfig never runs there.
func TestWriteRootConfigRefusesAnUntrustedDirectory(t *testing.T) {
	h := newHarness(t, 0, nil)
	dir := t.TempDir()
	if err := h.writeRootConfig(filepath.Join(dir, ".env"), []byte("X=1\n"), 986); err == nil {
		t.Fatal("wrote into an untrusted directory")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left %v", entries)
	}
}

// R9: `lens env edit` on the new layout runs the editor on a copy in root's
// deploy directory, never on .env, and writes the result back by rename.
func TestEnvEditOnTheNewLayoutEditsACopy(t *testing.T) {
	h := newHarness(t, 0, nil)
	app := newLayoutEnv(t, h, "A=1\n")
	envFile := filepath.Join(app, ".env")
	var edited string
	h.Run = func(_ context.Context, argv []string) int {
		edited = argv[len(argv)-1]
		raw, _ := os.ReadFile(edited)
		_ = os.WriteFile(edited, append(raw, "B=2\n"...), 0o600)
		return 0
	}
	if code := h.Main("env", []string{"edit"}); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if filepath.Dir(edited) != h.DeployTmp {
		t.Fatalf("the editor opened %s, not a copy in %s", edited, h.DeployTmp)
	}
	if raw, _ := os.ReadFile(envFile); string(raw) != "A=1\nB=2\n" {
		t.Fatalf(".env = %q", raw)
	}
	if fi, _ := os.Stat(envFile); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(h.DeployTmp); fi.Mode().Perm() != 0o700 {
		t.Fatalf("deploy dir mode %v", fi.Mode().Perm())
	}
	if _, err := os.Stat(edited); !os.IsNotExist(err) {
		t.Fatal("the copy was left behind")
	}

	// An editor that fails leaves .env alone.
	h.Run = func(_ context.Context, argv []string) int {
		_ = os.WriteFile(argv[len(argv)-1], []byte("BROKEN"), 0o600)
		return 1
	}
	if code := h.Main("env", []string{"edit"}); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if raw, _ := os.ReadFile(envFile); string(raw) != "A=1\nB=2\n" {
		t.Fatalf(".env changed after a failed edit: %q", raw)
	}
}

// `lens env edit FILE` edits the Lens home's .env.shared the way it edits
// .env (lens migrate-layout prints it when a resume stops on that file),
// and drops a leading byte-order mark both from the copy the editor opens
// and from what it saves: vim keeps a mark it read, and only Lens's dotenv
// skips one, so a file that kept it would stop the resume again.
func TestEnvEditFileEditsTheEnvSharedAndDropsAByteOrderMark(t *testing.T) {
	h := newHarness(t, 0, nil)
	app := newLayoutEnv(t, h, "")
	shared := filepath.Join(app, ".env.shared")
	if err := os.WriteFile(shared, []byte("\xef\xbb\xbfNO_PROXY='a'\nLENS_APP_USER='x'\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	var seen string
	h.Run = func(_ context.Context, argv []string) int {
		raw, _ := os.ReadFile(argv[len(argv)-1])
		seen = string(raw)
		// The operator deletes the line; the editor puts a mark back.
		_ = os.WriteFile(argv[len(argv)-1], []byte("\xef\xbb\xbfNO_PROXY='a'\n"), 0o600)
		return 0
	}
	if code := h.Main("env", []string{"edit", shared}); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if seen != "NO_PROXY='a'\nLENS_APP_USER='x'\n" {
		t.Fatalf("the editor got %q", seen)
	}
	if raw, _ := os.ReadFile(shared); string(raw) != "NO_PROXY='a'\n" {
		t.Fatalf(".env.shared = %q", raw)
	}
	if fi, _ := os.Stat(shared); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	if raw, err := os.ReadFile(filepath.Join(app, ".env")); err == nil {
		t.Fatalf(".env written: %q", raw)
	}

	// Saving .env unchanged in an editor drops its mark too.
	if err := os.WriteFile(filepath.Join(app, ".env"), []byte("\xef\xbb\xbfA='1'\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	h.Run = func(context.Context, []string) int { return 0 }
	if code := h.Main("env", []string{"edit"}); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if raw, _ := os.ReadFile(filepath.Join(app, ".env")); string(raw) != "A='1'\n" {
		t.Fatalf(".env = %q", raw)
	}
}

// `lens env edit FILE` acts on the home's .env and .env.shared only, and
// only on the new layout; as an operator it re-runs under sudo with FILE.
func TestEnvEditFileRefusesOtherFilesAndTheOldLayout(t *testing.T) {
	h := newHarness(t, 0, nil)
	app := newLayoutEnv(t, h, "")
	h.Run = func(_ context.Context, argv []string) int {
		t.Errorf("the editor ran on %v", argv)
		return 0
	}
	for _, f := range []string{filepath.Join(app, "config.json"), filepath.Join(t.TempDir(), ".env.shared"), "/etc/shadow"} {
		if code := h.Main("env", []string{"edit", f}); code != 1 {
			t.Errorf("edit %s: exit %d", f, code)
		}
	}
	if code := h.Main("env", []string{"edit", "a", "b"}); code != 2 {
		t.Errorf("two files: exit %d", code)
	}
	old := newHarness(t, 0, nil)
	old.Run = h.Run
	if code := old.Main("env", []string{"edit", "/opt/lens/.env.shared"}); code != 1 ||
		!strings.Contains(old.stderr.String(), "not on the release-folder layout") {
		t.Errorf("old layout: exit %d, %q", code, old.stderr.String())
	}

	op := newHarness(t, 1000, nil)
	op.trusted["/opt/lens"] = true
	if code := op.Main("env", []string{"edit", "/opt/lens/.env.shared"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := strings.Join(op.lastExec(t).argv, " "); got != sudoPrefix+" /opt/lens/bin/lens env edit /opt/lens/.env.shared" {
		t.Fatalf("got %s", got)
	}
}

// On the new layout `lens env set` refuses a value systemd and Lens's dotenv
// would read differently (a ${...} dotenv expands, a backslash it
// decodes), writing nothing, instead of falling back to dotenv's escapes.
func TestEnvSetOnTheNewLayoutRefusesAValueTheReadersDisagreeOn(t *testing.T) {
	h := newHarness(t, 0, nil)
	app := newLayoutEnv(t, h, "OPENROUTER_API_KEY='sk'\n")
	envFile := filepath.Join(app, ".env")
	for _, v := range []string{`/var/lib/lens/${USER}.db`, `a\b`, `it's "q"`} {
		h.stderr.Reset()
		h.LookupEnv = func(k string) (string, bool) {
			return map[string]string{"OPENROUTER_API_KEY": "sk2", "LENS_ACCESS_DB": v}[k], true
		}
		if code := h.Main("env", []string{"set", envFile, "OPENROUTER_API_KEY", "LENS_ACCESS_DB"}); code != 1 ||
			!strings.Contains(h.stderr.String(), "LENS_ACCESS_DB's value has") {
			t.Errorf("%q: exit %d, %q", v, code, h.stderr.String())
		}
		if raw, _ := os.ReadFile(envFile); string(raw) != "OPENROUTER_API_KEY='sk'\n" {
			t.Errorf("%q: .env = %q", v, raw)
		}
	}
}

// With no .env, `lens env edit` on the new layout starts from a template.
func TestEnvEditOnTheNewLayoutStartsFromATemplate(t *testing.T) {
	h := newHarness(t, 0, nil)
	app := newLayoutEnv(t, h, "")
	var seen string
	h.Run = func(_ context.Context, argv []string) int {
		raw, _ := os.ReadFile(argv[len(argv)-1])
		seen = string(raw)
		_ = os.WriteFile(argv[len(argv)-1], []byte("AUTH_SIGNING_PUBKEY=pk\n"), 0o600)
		return 0
	}
	if code := h.Main("env", []string{"edit"}); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if seen != envTemplate {
		t.Fatalf("editor started from %q", seen)
	}
	if raw, _ := os.ReadFile(filepath.Join(app, ".env")); string(raw) != "AUTH_SIGNING_PUBKEY=pk\n" {
		t.Fatalf(".env = %q", raw)
	}
}

// `lens env show` on the new layout never follows a symlink at .env.
func TestEnvShowOnTheNewLayoutRefusesASymlink(t *testing.T) {
	h := newHarness(t, 0, nil)
	app := newLayoutEnv(t, h, "")
	victim := filepath.Join(t.TempDir(), "victim")
	_ = os.WriteFile(victim, []byte("SECRET_LOOKING=visible\nPLAIN=shown\n"), 0o600)
	if err := os.Symlink(victim, filepath.Join(app, ".env")); err != nil {
		t.Fatal(err)
	}
	if code := h.Main("env", []string{"show"}); code != 1 || strings.Contains(h.stdout.String(), "PLAIN") {
		t.Fatalf("exit %d, stdout %q", code, h.stdout.String())
	}
}

// The selected service account (the scripts' APP_USER, which they pass as
// LENS_APP_USER, or internal migrate-access-db's --user) owns .env's group,
// not the default lens account.
func TestRootEnvWritesUseTheSelectedServiceAccount(t *testing.T) {
	h := newHarness(t, 0, nil)
	h.LookupUser = func(name string) (int, int, error) {
		switch name {
		case "custom":
			return 1500, 1501, nil
		case "lens":
			return 987, 986, nil
		}
		return 0, 0, errors.New("unknown user")
	}
	app := newLayoutEnv(t, h, "")
	appDir := h.Getenv
	h.Getenv = func(k string) string {
		if k == "LENS_APP_USER" {
			return "custom"
		}
		return appDir(k)
	}
	envFile := filepath.Join(app, ".env")
	h.LookupEnv = func(k string) (string, bool) { return map[string]string{"A": "1"}[k], k == "A" }
	if code := h.Main("env", []string{"set", envFile, "A"}); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if len(h.fchowns) != 1 || !strings.HasSuffix(h.fchowns[0], " 0 1501") {
		t.Fatalf("env set fchowns %v, want root:<custom gid>", h.fchowns)
	}

	// SetRootEnv's account wins over LENS_APP_USER and the default.
	h.fchowns = nil
	if err := h.setRootEnvAs(envFile, "lens", [][2]string{{"B", "2"}}); err != nil {
		t.Fatal(err)
	}
	if len(h.fchowns) != 1 || !strings.HasSuffix(h.fchowns[0], " 0 986") {
		t.Fatalf("SetRootEnv fchowns %v, want root:<lens gid>", h.fchowns)
	}
	if err := h.setRootEnvAs(envFile, "absent", [][2]string{{"B", "3"}}); err == nil || !strings.Contains(err.Error(), `"absent"`) {
		t.Fatalf("an unknown account: %v", err)
	}
}

// LENS_APP_USER survives the sudo re-run, so it can name root. Root is never
// the service account on the new layout: root's `lens token` / `lens access`
// must not take the service account's in-process path because the account it
// was given is uid 0 (the runner refuses a uid-0 account the same way).
func TestNewLayoutRefusesARootServiceAccount(t *testing.T) {
	h := newHarness(t, 0, map[string]string{"LENS_APP_USER": "root"})
	h.LookupUser = func(name string) (int, int, error) {
		if name == "root" {
			return 0, 0, nil
		}
		return 0, 0, errors.New("unknown user")
	}
	h.trusted["/opt/lens"] = true
	inProcess := false
	done, code := h.ServiceCommand("token", []string{"create", "--label", "x"}, func() int { inProcess = true; return 0 })
	if !done || code == 0 || inProcess || len(h.services) != 0 || len(h.execs) != 0 {
		t.Fatalf("done %v code %d inProcess %v services %v execs %v", done, code, inProcess, h.services, h.execs)
	}
	if !strings.Contains(h.stderr.String(), "root") {
		t.Fatalf("stderr does not say why: %q", h.stderr.String())
	}
}

// lens prune deletes the service's files, so root only ever starts it as the
// service, as with lens token.
func TestPruneGoesThroughTheRunner(t *testing.T) {
	never := func() int { t.Fatal("ran in-process"); return 0 }
	h := newHarness(t, 1000, nil)
	h.trusted["/opt/lens"] = true
	if done, _ := h.ServiceCommand("prune", []string{"--yes"}, never); !done {
		t.Fatal("not handled")
	}
	if got := strings.Join(h.lastExec(t).argv, " "); got != sudoPrefix+" /opt/lens/bin/lens prune --yes" {
		t.Fatalf("non-root re-run: %s", got)
	}
	h = newHarness(t, 0, nil)
	h.trusted["/opt/lens"] = true
	if done, code := h.ServiceCommand("prune", []string{"--yes"}, never); !done || code != 0 || len(h.execs) != 0 || len(h.services) != 1 ||
		!slices.Equal(h.services[0].Args, []string{"internal", "prune", "--yes"}) {
		t.Fatalf("root: done %v code %d execs %v services %v", done, code, h.execs, h.services)
	}
	// Off the new layout root is refused.
	h = newHarness(t, 0, nil)
	if done, code := h.AsServiceUser([]string{"prune", "--yes"}); !done || code != 1 || len(h.execs) != 0 {
		t.Fatalf("old layout, root: done %v code %d", done, code)
	}
}
