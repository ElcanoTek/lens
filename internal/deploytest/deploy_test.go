// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBootstrapOptionalSecretPrompt(t *testing.T) {
	src := read(t, "scripts/bootstrap.sh")
	fn := between(t, src, "prompt_secret() {", "genbase64()")
	cases := []struct {
		nonInteractive, key, optional, input string
		success                              bool
		want                                 string
	}{
		{"1", "", "optional", "", true, ""},
		{"1", "preset-secret", "optional", "", true, "preset-secret"},
		{"0", "", "optional", "\n", true, ""},
		{"0", "", "optional", "typed-secret\n", true, "typed-secret"},
		{"1", "", "", "", false, ""},
		{"0", "", "", "\n", false, ""},
	}
	for _, tc := range cases {
		r := bash(t, `die() { echo "$*" >&2; exit 1; }; ask() { echo "$*" >&2; }; `+fn+
			"\nNON_INTERACTIVE=\"$1\"; TEST_KEY=\"$2\"; prompt_secret TEST_KEY \"Test key\" \"$3\"",
			[]string{tc.nonInteractive, tc.key, tc.optional}, stdin(tc.input))
		if (r.code == 0) != tc.success {
			t.Fatalf("%+v: code %d stderr %s", tc, r.code, r.stderr)
		}
		if tc.success && r.stdout != tc.want {
			t.Fatalf("%+v: stdout %q", tc, r.stdout)
		}
		if strings.Contains(r.stderr, "preset-secret") || strings.Contains(r.stderr, "typed-secret") {
			t.Fatalf("%+v: secret echoed to stderr", tc)
		}
	}
}

// The summary names the auth host this box signs in through, not Elcano's.
func TestBootstrapSummaryNamesTheConfiguredAuthHost(t *testing.T) {
	src := read(t, "scripts/bootstrap.sh")
	fn := between(t, src, "signin_target() {", "\n}\n") + "\n}\n"
	cases := []struct{ mode, issuer, login, want string }{
		{"central", "https://auth.basisvic.com", "", "central Auth at https://auth.basisvic.com"},
		{"central", "", "", "central Auth at (AUTH_ISSUER_URL unset)"},
		{"elcano", "", "", "the auth service at https://auth.elcanotek.com"},
		{"elcano", "", "https://auth.example.com", "the auth service at https://auth.example.com"},
	}
	for _, tc := range cases {
		r := bash(t, fn+`LENS_AUTH_MODE="$1" AUTH_ISSUER_URL="$2" AUTH_LOGIN_URL="$3" signin_target`,
			[]string{tc.mode, tc.issuer, tc.login})
		if r.code != 0 || r.stdout != tc.want {
			t.Fatalf("%+v: code %d stdout %q stderr %s", tc, r.code, r.stdout, r.stderr)
		}
	}
	if strings.Contains(between(t, src, "✓ Lens installed", "AUTH_SIGNING_PUBKEY is unset"), "auth.elcanotek.com") {
		t.Fatal("the install summary names a fixed auth host")
	}
}

// Root never hands a step to the service with runuser or sudo -u (R6): the
// service's steps run through internal/runner (lens internal ...), which
// gives them a new session, a fixed environment and the home as cwd.
func TestRootScriptsNeverRunuserTheService(t *testing.T) {
	for _, script := range []string{"scripts/bootstrap.sh", "scripts/update.sh", "scripts/rollback.sh", "scripts/lib/deploy.sh", "scripts/lib/layout2.sh"} {
		for i, line := range strings.Split(read(t, script), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") {
				continue
			}
			if strings.Contains(code, "runuser") || strings.Contains(code, "sudo -u") {
				t.Errorf("%s:%d runs a step as the service without the runner: %s", script, i+1, code)
			}
		}
	}
}

// /usr/local/bin/lens is a copy of bin/lens and root runs it for every
// operator command, so bin/ must never belong to the service account.
func TestReleaseBinaryIsNeverOwnedByTheServiceUser(t *testing.T) {
	for _, script := range []string{"scripts/bootstrap.sh", "scripts/update.sh"} {
		for _, line := range strings.Split(read(t, script), "\n") {
			if strings.Contains(line, "chown") && strings.Contains(line, "/bin") && strings.Contains(line, "APP_USER") {
				t.Errorf("%s hands bin/ to the service user: %s", script, strings.TrimSpace(line))
			}
		}
	}
}

// tree populates dir with files (name → content).
func tree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		write(t, filepath.Join(dir, name), body, 0o644)
	}
}

func TestLensBuildUsesRootOwnedCachesAndStampsTheRevision(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	log := filepath.Join(dir, "make.log")
	stub(t, bin, "make", `{
  printf 'args=%s\n' "$*"
  for v in GOTOOLCHAIN GOENV GOPATH GOMODCACHE GOCACHE HOME; do eval "printf '%s=%s\n' $v \"\$$v\""; done
} > "`+log+`"
[ "${STUB_FAIL:-0}" = 1 ] && exit 2
mkdir -p "$2/bin" && printf '#!/bin/sh\n' > "$2/bin/lens" && chmod 755 "$2/bin/lens"`)
	stage := filepath.Join(dir, "stage")
	if err := os.MkdirAll(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(dir, "cache")
	script := `source "$1"; lens_build "$2" 0123abc v1.2.3`
	r := bash(t, script, []string{lib(t), stage}, extend("PATH="+bin+":"+os.Getenv("PATH"), "LENS_BUILD_CACHE="+cache, "GOTOOLCHAIN="))
	if r.code != 0 {
		t.Fatalf("lens_build: %s", r.stderr)
	}
	got := readFile(t, log)
	for _, want := range []string{
		"args=-C " + stage + " --no-print-directory build COMMIT=0123abc VERSION=v1.2.3",
		"GOTOOLCHAIN=auto", "GOENV=off", "GOPATH=" + cache + "/gopath", "GOMODCACHE=" + cache + "/gomod",
		"GOCACHE=" + cache + "/gocache", "HOME=" + cache,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("make saw:\n%s\nmissing %q", got, want)
		}
	}
	if fi, err := os.Stat(cache); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("cache dir: %v %v", fi, err)
	}
	r = bash(t, script, []string{lib(t), filepath.Join(dir, "stage2")},
		extend("PATH="+bin+":"+os.Getenv("PATH"), "LENS_BUILD_CACHE="+cache, "STUB_FAIL=1"))
	if r.code == 0 {
		t.Fatal("a failed make must fail lens_build")
	}
}

func TestFedoraLatestExcludesBetaRawhideAndFailsClosed(t *testing.T) {
	requireTools(t, "jq")
	feed, _ := json.Marshal([]map[string]string{{"version": "43"}, {"version": "44"}, {"version": "45 Beta"}, {"version": "rawhide"}})
	r := bash(t, `source "$1"; lens_latest_fedora`, []string{lib(t)}, stdin(string(feed)))
	if r.code != 0 || strings.TrimSpace(r.stdout) != "44" {
		t.Fatalf("got %d %q %s", r.code, r.stdout, r.stderr)
	}
	r = bash(t, `source "$1"; lens_latest_fedora`, []string{lib(t)}, stdin(`[{"version":"45 Beta"}]`))
	if r.code == 0 {
		t.Fatal("no stable release must fail")
	}
}

func TestHostDryRunNeverInvokesPackageManager(t *testing.T) {
	bin := t.TempDir()
	stub(t, bin, "dnf", "echo MUTATED >&2\nexit 99")
	for _, cmd := range []string{"update", "tools"} {
		r := runCmd(t, []string{bashPath(t), filepath.Join(repo(t), "scripts/host.sh"), cmd, "--dry-run", "--yes"},
			extend("PATH="+bin+":"+os.Getenv("PATH")))
		if r.code != 0 || strings.Contains(r.stderr, "MUTATED") || !strings.Contains(r.stdout, "dnf --refresh") {
			t.Fatalf("%s: %+v", cmd, r)
		}
	}
}

func TestHostCheckDistinguishesUpdatesFromDNFFailure(t *testing.T) {
	for code, want := range map[int]int{0: 0, 100: 0, 1: 1} {
		bin := t.TempDir()
		stub(t, bin, "dnf", fmt.Sprintf("exit %d", code))
		r := runCmd(t, []string{bashPath(t), filepath.Join(repo(t), "scripts/host.sh"), "check"},
			extend("PATH="+bin+":"+os.Getenv("PATH")))
		if r.code != want {
			t.Fatalf("dnf exit %d: host check exit %d", code, r.code)
		}
	}
}

func TestDeployGitNeedsNoHomeOrGlobalTrustConfig(t *testing.T) {
	requireTools(t, "git")
	src := filepath.Join(t.TempDir(), "source")
	if r := runCmd(t, []string{"git", "init", "-q", src}); r.code != 0 {
		t.Fatal(r.stderr)
	}
	var base []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			base = append(base, kv)
		}
	}
	base = append(base, "GIT_TEST_ASSUME_DIFFERENT_OWNER=1", "GIT_CONFIG_NOSYSTEM=1")
	if r := runCmd(t, []string{"git", "-C", src, "status", "--porcelain"}, env(base...)); r.code == 0 {
		t.Skip("this git does not honour GIT_TEST_ASSUME_DIFFERENT_OWNER")
	}
	if r := bash(t, `source "$1"; lens_git "$2" status --porcelain`, []string{lib(t), src}, env(base...)); r.code != 0 {
		t.Fatal(r.stderr)
	}
	if exists(filepath.Join(src, ".gitconfig")) {
		t.Fatal("lens_git wrote a config file")
	}
}

// cockpitUninstall runs lens_cockpit_uninstall with stub rpm/dnf.
func cockpitUninstall(t *testing.T, withRPM bool, kv ...string) (out, calls string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	log := filepath.Join(dir, "calls.log")
	if withRPM {
		stub(t, bin, "rpm", `echo "rpm $*" >> "$STUB_LOG"; [ "${STUB_INSTALLED:-0}" = 1 ]`)
	}
	stub(t, bin, "dnf", `echo "dnf $*" >> "$STUB_LOG"; [ "${STUB_FAIL:-0}" != 1 ]`)
	r := runCmd(t, []string{bashPath(t), "-c", `set -euo pipefail; . "$1"; info() { echo "INFO $*"; }; ok() { echo "OK $*"; }; ` +
		`warn() { echo "WARN $*"; }; lens_cockpit_uninstall; echo "RC=$?"`, "test", lib(t)},
		env(append([]string{"PATH=" + bin, "STUB_LOG=" + log}, kv...)...))
	if r.code != 0 || !strings.Contains(r.stdout, "RC=0") {
		t.Fatalf("%+v", r)
	}
	if exists(log) {
		calls = readFile(t, log)
	}
	return r.stdout, calls
}

func TestCockpitUninstall(t *testing.T) {
	out, calls := cockpitUninstall(t, true, "STUB_INSTALLED=1")
	if !strings.Contains(calls, "dnf -y remove cockpit*") || !strings.Contains(out, "OK removed Cockpit") {
		t.Fatalf("out=%q calls=%q", out, calls)
	}
	for _, tc := range []struct {
		rpm bool
		kv  []string
	}{
		{true, nil},
		{false, []string{"STUB_INSTALLED=1"}},
		{true, []string{"STUB_INSTALLED=1", "LENS_KEEP_COCKPIT=1"}},
		{true, []string{"STUB_INSTALLED=1", "DRY_RUN=1"}},
	} {
		out, calls := cockpitUninstall(t, tc.rpm, tc.kv...)
		if strings.Contains(calls, "dnf") {
			t.Fatalf("%+v: dnf ran: %s", tc, out)
		}
		if strings.Contains(strings.Join(tc.kv, " "), "DRY_RUN") && !strings.Contains(out, "[dry-run] dnf -y remove 'cockpit*'") {
			t.Fatalf("dry run output %q", out)
		}
	}
	out, _ = cockpitUninstall(t, true, "STUB_INSTALLED=1", "STUB_FAIL=1")
	if !strings.Contains(out, "WARN could not remove Cockpit") {
		t.Fatalf("out = %q", out)
	}
}

func TestBootstrapOnlyHostMutations(t *testing.T) {
	boot, update := read(t, "scripts/bootstrap.sh"), read(t, "scripts/update.sh")
	for _, fn := range []string{"\nlens_cockpit_uninstall\n", "\nlens_ssh_key_only\n"} {
		if !strings.Contains(boot, fn) {
			t.Errorf("bootstrap no longer calls %q", strings.TrimSpace(fn))
		}
	}
	if !strings.Contains(boot, "lens_set_hostname") {
		t.Error("bootstrap no longer names the box")
	}
	for _, forbidden := range []string{"set_hostname", "cockpit", "ssh_key_only"} {
		if strings.Contains(update, forbidden) {
			t.Errorf("update.sh mentions %q; only bootstrap may", forbidden)
		}
	}
}

const keyOnlyConf = "# Key-only SSH: no passwords, root by key only. Sorts before cloud-init's\n" +
	"# 50-cloud-init.conf so it wins (sshd keeps the first value it reads).\n" +
	"PasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin prohibit-password\n"

type sshBox struct {
	root, bin, log, conf string
}

func newSSHBox(t *testing.T, keys int) sshBox {
	t.Helper()
	dir := t.TempDir()
	b := sshBox{root: filepath.Join(dir, "root"), bin: filepath.Join(dir, "bin"), log: filepath.Join(dir, "calls.log")}
	if err := os.MkdirAll(filepath.Join(b.root, "etc/ssh/sshd_config.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(b.root, "home/ops/.ssh/authorized_keys"), strings.Repeat("ssh-ed25519 AAAA ops\n", keys), 0o600)
	stub(t, b.bin, "sshd", `echo "sshd $*" >> "$STUB_LOG"
case "$1" in -t) [ "${STUB_T_FAIL:-0}" != 1 ];; -T) echo "authorizedkeysfile .ssh/authorized_keys"; `+
		`echo "passwordauthentication ${STUB_PA:-no}"; echo "pubkeyauthentication ${STUB_PK:-yes}";; esac`)
	stub(t, b.bin, "systemctl", `echo "systemctl $*" >> "$STUB_LOG"; true`)
	// A minimal RHEL has no diffutils: cmp fails as a missing command does.
	stub(t, b.bin, "cmp", `echo "cmp $*" >> "$STUB_LOG"; echo "cmp: command not found" >&2; exit 127`)
	b.conf = filepath.Join(b.root, "etc/ssh/sshd_config.d/01-no-password-login.conf")
	return b
}

func (b sshBox) run(t *testing.T, kv ...string) (string, string) {
	t.Helper()
	r := runCmd(t, []string{bashPath(t), "-c", `set -euo pipefail; . "$1"; info() { echo "INFO $*"; }; ok() { echo "OK $*"; }; ` +
		`warn() { echo "WARN $*"; }; lens_ssh_key_only; echo "RC=$?"`, "test", lib(t)},
		env(append([]string{"PATH=" + b.bin + ":/usr/bin:/bin", "STUB_LOG=" + b.log, "SSH_KEY_ONLY_ROOT=" + b.root,
			"LENS_DEPLOY_TMP=" + filepath.Join(filepath.Dir(b.root), "deploy-tmp")}, kv...)...))
	if r.code != 0 || !strings.Contains(r.stdout, "RC=0") {
		t.Fatalf("%+v", r)
	}
	calls := ""
	if exists(b.log) {
		calls = readFile(t, b.log)
	}
	return r.stdout, calls
}

func TestSSHKeyOnlyWritesValidatesAndReloads(t *testing.T) {
	b := newSSHBox(t, 1)
	out, calls := b.run(t)
	if readFile(t, b.conf) != keyOnlyConf {
		t.Fatal("drop-in content")
	}
	if fi, _ := os.Stat(b.conf); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if !strings.Contains(calls, "sshd -t") || !strings.Contains(calls, "systemctl reload sshd") ||
		!strings.Contains(out, "OK SSH is key-only") || strings.Contains(out, "WARN") {
		t.Fatalf("out=%q calls=%q", out, calls)
	}
	// Idempotent: a second run touches nothing.
	write(t, b.log, "", 0o644)
	out, calls = b.run(t)
	if strings.TrimSpace(out) != "RC=0" || calls != "" || readFile(t, b.conf) != keyOnlyConf {
		t.Fatalf("second run: out=%q calls=%q", out, calls)
	}
}

func TestSSHKeyOnlyLeavesSSHDAlone(t *testing.T) {
	for _, tc := range []struct {
		keys   int
		kv     []string
		expect string
	}{
		{0, nil, "WARN no SSH authorized keys found"},
		{1, []string{"LENS_KEEP_SSH_PASSWORDS=1"}, "INFO LENS_KEEP_SSH_PASSWORDS=1"},
		{1, []string{"DRY_RUN=1"}, "INFO [dry-run] would write"},
		{1, []string{"STUB_T_FAIL=1"}, "WARN sshd -t rejected"},
		{1, []string{"STUB_PK=no"}, "WARN sshd does not accept public keys"},
	} {
		b := newSSHBox(t, tc.keys)
		out, calls := b.run(t, tc.kv...)
		if !strings.Contains(out, tc.expect) || exists(b.conf) || strings.Contains(calls, "reload") {
			t.Fatalf("%+v: out=%q calls=%q", tc, out, calls)
		}
	}
}

func TestSSHKeyOnlyWarnsWhenAnEarlierDirectiveWins(t *testing.T) {
	b := newSSHBox(t, 1)
	out, _ := b.run(t, "STUB_PA=yes")
	if !exists(b.conf) || !strings.Contains(out, "WARN sshd still accepts passwords") {
		t.Fatalf("out=%q", out)
	}
}

func TestSSHKeyOnlyPutsBackAHandMadeDropInWhenSSHDTFails(t *testing.T) {
	b := newSSHBox(t, 1)
	write(t, b.conf, "PasswordAuthentication no\n", 0o600)
	out, _ := b.run(t, "STUB_T_FAIL=1")
	if !strings.Contains(out, "WARN sshd -t rejected") || readFile(t, b.conf) != "PasswordAuthentication no\n" {
		t.Fatalf("out=%q conf=%q", out, readFile(t, b.conf))
	}
}

// The update path an unmigrated box takes: its OLD update.sh (Python era or
// Go) fetches, sees update.sh changed and re-execs this one with
// LENS_UPDATE_NO_PULL, LENS_UPDATE_REEXEC and LENS_UPDATE_BASE_SHA inside
// the lock it holds. This one stops at the layout check, before it builds,
// stages, stops or writes anything, and prints the migration procedure.
// On the new layout the release is staged before the service stops, and
// retired trees are purged only after the switch.
func TestUpdateScriptMigrationContract(t *testing.T) {
	src := read(t, "scripts/update.sh")
	for _, want := range []string{
		`LENS_UPDATE_NO_PULL:-0`, `LENS_UPDATE_BASE_SHA:-$after_sha`, `LENS_UPDATE_YES:-0`, `--yes|-y) export LENS_UPDATE_YES=1`,
		`lens_lock "$@"`, `lens_ensure_go`, `lens_migration_pending "$APP_DIR"`, `lens_migrate_procedure >&2`,
		`lens_l2_stage "$staged_bin"`, `lens_l2_activate "$CUR_BIN"`, `internal purge-retired --app-dir "$APP_DIR"`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("update.sh lost %q", want)
		}
	}
	gate := strings.Index(src, `lens_migrate_procedure >&2`)
	for _, step := range []string{`lens_ensure_go`, `lens_build `, `lens_l2_stage "`, `lens_l2_activate "`, `mktemp`, `git fetch`, `fetch --quiet`} {
		if i := strings.Index(src, step); i >= 0 && i < gate {
			t.Errorf("update.sh runs %q before an old-layout box is refused", step)
		}
	}
	if strings.Index(src, `lens_l2_stage "$staged_bin"`) > strings.Index(src, `lens_l2_activate "$CUR_BIN"`) {
		t.Error("the release must be staged before the switch stops the service")
	}
	if strings.Index(src, `internal purge-retired`) < strings.Index(src, `lens_l2_activate "$CUR_BIN"`) {
		t.Error("retired trees are purged only after a healthy switch")
	}
	for _, old := range []string{"python", " uv ", ".venv", "lens.rollback.", "ensure_rootless_podman", "remove_firecrawl", "BIN_OWNER", "chown"} {
		for i, line := range strings.Split(src, "\n") {
			if code := strings.TrimSpace(line); !strings.HasPrefix(code, "#") && strings.Contains(code, old) {
				t.Errorf("update.sh:%d keeps the old layout's %q: %s", i+1, old, code)
			}
		}
	}
	excl := read(t, "scripts/lib/deploy.sh")
	for _, want := range []string{"'/.venv'", "'/.env*'", "'/config.json'", "'/managed-files'", "'/data'", "'/.local'", "'/.config'", "'/.cache'"} {
		if !strings.Contains(excl, want) {
			t.Errorf("LENS_STATE_EXCLUDES lost %s", want)
		}
	}
}

func TestUnitRunsTheGoBinary(t *testing.T) {
	unit := read(t, "deploy/lens-layout2.service")
	for _, want := range []string{"ExecStart=/opt/lens/bin/lens serve --addr 127.0.0.1:8808", "WorkingDirectory=/opt/lens",
		"EnvironmentFile=/opt/lens/.env", "ProtectSystem=full", "ReadWritePaths=/opt/lens /var/lib/lens",
		"NoNewPrivileges=true        blocks"} {
		if !strings.Contains(unit, want) {
			t.Errorf("lens-layout2.service lost %q", want)
		}
	}
	for _, line := range strings.Split(unit, "\n") {
		for _, d := range []string{"NoNewPrivileges=", "ProtectControlGroups=", "ProtectKernelTunables=", "PrivateTmp=", "ProtectHome="} {
			if strings.HasPrefix(line, d) {
				t.Errorf("%s breaks rootless podman and must stay absent", d)
			}
		}
	}
}

// Root never installs a system file (unit, motd, Caddy site) from the
// service-owned $APP_DIR or the service-owned staging tree.
func TestRootInstallsNoFileFromServiceOwnedTrees(t *testing.T) {
	for _, script := range []string{"scripts/bootstrap.sh", "scripts/update.sh"} {
		for i, line := range strings.Split(read(t, script), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") {
				continue
			}
			if strings.Contains(code, `"$APP_DIR/deploy/`) || (strings.Contains(code, `"$STAGING/deploy/`) && !strings.Contains(code, `"$PRIV_DIR/deploy/"`)) {
				t.Errorf("%s:%d installs from a service-owned tree: %s", script, i+1, code)
			}
		}
	}
}
