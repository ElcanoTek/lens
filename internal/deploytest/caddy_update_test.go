// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The update's Caddy step (ensure_caddy_global in scripts/update.sh): it
// turns Caddy's admin API off on a box bootstrapped before lens#111, before
// Lens is stopped, and never leaves Caddy on a file it has not validated.
// These run on a release-folder box, the only layout update.sh installs
// (root, like every new-layout test).

// newL2CaddyBox is a release-folder box bootstrapped on release 1, with
// release 2 committed for the update to install and the bootstrap's
// systemctl and caddy calls forgotten.
func newL2CaddyBox(t *testing.T) *l2Box {
	t.Helper()
	b := newL2Box(t)
	b.sha1 = b.git(t, b.origin, "rev-parse", "HEAD")
	mustOK(t, "bootstrap", b.bootstrap(t, b.origin))
	b.r1 = b.link(t, "current")
	b.commit(t, "release 2")
	for _, log := range []string{b.systemctlLog, b.caddyLog} {
		if err := os.Remove(log); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	return b
}

// caddyUpdate is lens update with the Caddy step on, against b's Caddyfile.
func (b *l2Box) caddyUpdate(t *testing.T, kv ...string) result {
	t.Helper()
	return b.update(t, append([]string{"LENS_UPDATE_SKIP_CADDY=0", "LENS_CADDYFILE=" + b.caddyfile(),
		"LENS_CADDY_SETTLE_SECONDS=0"}, kv...)...)
}

// assertUntouched checks the box is still on release 1, as bootstrapped.
func (b *l2Box) assertUntouched(t *testing.T) {
	t.Helper()
	b.assertOn(t, b.r1, b.sha1)
}

// sites is the rest of a bootstrapped Caddyfile: Fedora's stock site and the
// import of Lens's site file.
const sites = "http:// {\n\troot * /usr/share/caddy\n\tfile_server\n}\n\nimport Caddyfile.d/*.caddyfile\n"

// preAdminCaddyfile is what bootstrap wrote before lens#111: a global block
// with the ACME email and HTTP/3 off, but Caddy's admin API still on.
const preAdminCaddyfile = "{\n\temail ops@example.org\n\tservers {\n\t\tprotocols h1 h2\n\t}\n}\n\n" + sites

// adminOffCaddyfile is preAdminCaddyfile after the update's one edit.
const adminOffCaddyfile = "{\n\temail ops@example.org\n\tservers {\n\t\tprotocols h1 h2\n\t}\n\tadmin off\n}\n\n" + sites

// caddyfile is where the update looks for /etc/caddy/Caddyfile.
func (b *l2Box) caddyfile() string { return filepath.Join(b.dir, "caddy", "Caddyfile") }

// caddyState is where the systemctl stub keeps the state Caddy's last
// restart left it in (outside the Caddyfile's directory).
func (b *l2Box) caddyState() string { return filepath.Join(b.dir, "caddy-state") }

// withCaddyfile gives the box a Caddyfile (root:caddy 0640 on a real box).
func (b *l2Box) withCaddyfile(t *testing.T, body string) {
	t.Helper()
	write(t, b.caddyfile(), body, 0o640)
}

// assertCaddyfile checks the Caddyfile reads want, kept its 0640 mode, and
// left no copy of itself behind.
func (b *l2Box) assertCaddyfile(t *testing.T, want string) {
	t.Helper()
	if got := readFile(t, b.caddyfile()); got != want {
		t.Fatalf("Caddyfile:\n%s\nwant:\n%s", got, want)
	}
	if fi, err := os.Stat(b.caddyfile()); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("Caddyfile mode changed: %v %v", fi.Mode(), err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(b.caddyfile()), ".Caddyfile*")); len(left) != 0 {
		t.Fatalf("temporary Caddyfile copies left behind: %v", left)
	}
}

// logOf returns what a stub logged, or "" when it was never called.
func logOf(t *testing.T, path string) string {
	t.Helper()
	if !exists(path) {
		return ""
	}
	return readFile(t, path)
}

// A box bootstrapped before lens#111 has no `admin off`; its first update
// adds it (with bootstrap's HTTP/3 setting) once, validates the file and
// restarts Caddy before Lens is stopped. A second update finds nothing to
// change and neither validates nor restarts.
func TestUpdateTurnsCaddysAdminAPIOffOnce(t *testing.T) {
	b := newL2CaddyBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	r := b.caddyUpdate(t)
	if r.code != 0 {
		t.Fatalf("update failed (%d):\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	want := adminOffCaddyfile
	b.assertCaddyfile(t, want)
	if c := strings.Count(readFile(t, b.caddyfile()), "admin off"); c != 1 {
		t.Fatalf("admin off written %d times", c)
	}
	// Caddy validated the edited copy beside the Caddyfile, before it was
	// renamed in.
	got := logOf(t, b.caddyLog)
	if !strings.HasPrefix(got, "validate --config "+filepath.Join(filepath.Dir(b.caddyfile()), ".Caddyfile.lens-update.")) ||
		!strings.HasSuffix(got, " --adapter caddyfile\n(validated: admin off)\n") || strings.Count(got, "validate") != 2 {
		t.Fatalf("caddy calls: %q", got)
	}
	calls := logOf(t, b.systemctlLog)
	restart := strings.Index(calls, "restart caddy.service")
	if restart < 0 || strings.Count(calls, "restart caddy.service") != 1 || restart > strings.Index(calls, "stop lens.service") {
		t.Fatalf("Caddy must be restarted once, before Lens is stopped:\n%s", calls)
	}

	for _, log := range []string{b.caddyLog, b.systemctlLog} {
		if err := os.Remove(log); err != nil {
			t.Fatal(err)
		}
	}
	b.commit(t, "release 3")
	if r := b.caddyUpdate(t); r.code != 0 {
		t.Fatalf("second update failed (%d):\n%s", r.code, r.stderr)
	}
	b.assertCaddyfile(t, want)
	if got := logOf(t, b.caddyLog); got != "" {
		t.Fatalf("an unchanged Caddyfile was validated again: %q", got)
	}
	if calls := logOf(t, b.systemctlLog); strings.Contains(calls, "caddy") {
		t.Fatalf("an unchanged Caddyfile restarted Caddy:\n%s", calls)
	}
}

// An admin option the operator wrote is theirs: the update never adds
// `admin off` beside it.
func TestUpdateKeepsAnAdminOptionAlreadyInTheCaddyfile(t *testing.T) {
	const handAdmin = "{\n\tadmin localhost:2020\n"
	for _, tc := range []struct {
		name, before, after string
		restarted           bool
	}{
		{"everything already set", handAdmin + "\tservers {\n\t\tprotocols h1 h2\n\t}\n}\n\n" + sites,
			handAdmin + "\tservers {\n\t\tprotocols h1 h2\n\t}\n}\n\n" + sites, false},
		{"HTTP/3 still on", handAdmin + "}\n\n" + sites,
			handAdmin + "\tservers {\n\t\tprotocols h1 h2\n\t}\n}\n\n" + sites, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newL2CaddyBox(t)
			b.withCaddyfile(t, tc.before)
			if r := b.caddyUpdate(t); r.code != 0 {
				t.Fatalf("update failed (%d):\n%s", r.code, r.stderr)
			}
			b.assertCaddyfile(t, tc.after)
			if got := strings.Contains(logOf(t, b.systemctlLog), "restart caddy.service"); got != tc.restarted {
				t.Fatalf("Caddy restarted = %v, want %v", got, tc.restarted)
			}
		})
	}
}

// A Caddyfile that does not validate once the options are added is put back
// byte for byte, Caddy keeps running on it, and the update stops before
// anything of Lens is touched.
func TestUpdateRestoresACaddyfileThatDoesNotValidate(t *testing.T) {
	b := newL2CaddyBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	r := b.caddyUpdate(t, "STUB_CADDY_INVALID=1")
	if r.code == 0 {
		t.Fatal("an invalid Caddyfile must stop the update")
	}
	for _, want := range []string{"does not validate", "it is unchanged", "live install untouched",
		"    adapting config using caddyfile: Caddyfile:3: unrecognized global option: bogus\n", "LENS_UPDATE_SKIP_CADDY=1"} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, r.stderr)
		}
	}
	b.assertCaddyfile(t, preAdminCaddyfile)
	if calls := logOf(t, b.systemctlLog); strings.Contains(calls, "restart caddy") || strings.Contains(calls, "stop") {
		t.Fatalf("a failed Caddy step restarted or stopped something:\n%s", calls)
	}
	b.assertUntouched(t)
}

// A Caddy that will not restart on the new file, or that reports a start
// and then exits, gets the previous file back (and a restart on it), and
// the update stops with Lens untouched.
func TestUpdateRestoresTheCaddyfileWhenCaddyWillNotRestart(t *testing.T) {
	for _, failure := range []string{"STUB_CADDY_RESTART_FAIL=1", "STUB_CADDY_DIES=1"} {
		t.Run(failure, func(t *testing.T) {
			b := newL2CaddyBox(t)
			b.withCaddyfile(t, preAdminCaddyfile)
			r := b.caddyUpdate(t, failure)
			if r.code == 0 || !strings.Contains(r.stderr, "Caddy did not restart") || !strings.Contains(r.stderr, "live install untouched") {
				t.Fatalf("code=%d stderr=%s", r.code, r.stderr)
			}
			b.assertCaddyfile(t, preAdminCaddyfile)
			calls := logOf(t, b.systemctlLog)
			if strings.Count(calls, "restart caddy.service") != 2 || strings.Contains(calls, "stop lens.service") {
				t.Fatalf("want a restart on the new file and one on the restored file, and Lens left running:\n%s", calls)
			}
			b.assertUntouched(t)
		})
	}
}

// A stopped Caddy gets the file but is not started by an update.
func TestUpdateLeavesAStoppedCaddyStopped(t *testing.T) {
	b := newL2CaddyBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	if r := b.caddyUpdate(t, "STUB_CADDY_INACTIVE=1"); r.code != 0 {
		t.Fatalf("update failed (%d):\n%s", r.code, r.stderr)
	}
	b.assertCaddyfile(t, adminOffCaddyfile)
	if calls := logOf(t, b.systemctlLog); strings.Contains(calls, "restart caddy") {
		t.Fatalf("a stopped Caddy was started:\n%s", calls)
	}
}

// A box without Caddy (no hostname at bootstrap, or nginx in front) and an
// operator who skips the step: Caddy is never called.
func TestUpdateWithoutACaddyfileOrSkippedLeavesCaddyAlone(t *testing.T) {
	for _, tc := range []struct {
		name      string
		caddyfile bool
		env       []string
	}{
		{"no Caddyfile", false, nil},
		{"LENS_UPDATE_SKIP_CADDY=1", true, []string{"LENS_UPDATE_SKIP_CADDY=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newL2CaddyBox(t)
			if tc.caddyfile {
				b.withCaddyfile(t, preAdminCaddyfile)
			}
			if r := b.caddyUpdate(t, tc.env...); r.code != 0 {
				t.Fatalf("update failed (%d):\n%s", r.code, r.stderr)
			}
			if tc.caddyfile {
				b.assertCaddyfile(t, preAdminCaddyfile)
			}
			if got := logOf(t, b.caddyLog); got != "" {
				t.Fatalf("caddy called: %q", got)
			}
			if strings.Contains(logOf(t, b.systemctlLog), "caddy") {
				t.Fatal("Caddy restarted")
			}
		})
	}
}

// An update killed while Caddy restarts (Ctrl-C, SIGTERM, a dropped SSH
// session) puts the previous Caddyfile back, so the retry sees the change
// again, validates it and restarts Caddy instead of finding identical bytes
// and leaving an unvalidated file for Caddy's next start.
func TestUpdateInterruptedInTheCaddyStepPutsTheCaddyfileBack(t *testing.T) {
	b := newL2CaddyBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	if r := b.caddyUpdate(t, "STUB_KILL_ON_CADDY_RESTART=1"); r.code == 0 {
		t.Fatal("a killed update reported success")
	}
	b.assertCaddyfile(t, preAdminCaddyfile)
	b.assertUntouched(t)

	for _, log := range []string{b.caddyLog, b.systemctlLog} {
		if err := os.Remove(log); err != nil {
			t.Fatal(err)
		}
	}
	if r := b.caddyUpdate(t); r.code != 0 {
		t.Fatalf("retry failed (%d):\n%s", r.code, r.stderr)
	}
	b.assertCaddyfile(t, adminOffCaddyfile)
	if !strings.Contains(logOf(t, b.caddyLog), "validate") || !strings.Contains(logOf(t, b.systemctlLog), "restart caddy.service") {
		t.Fatalf("the retry did not validate and restart:\n%s\n%s", logOf(t, b.caddyLog), logOf(t, b.systemctlLog))
	}
}

// When systemctl cannot say whether Caddy runs (systemd's bus drops during
// a dnf upgrade), that is not "Caddy is stopped": the update stops with the
// Caddyfile unchanged, rather than editing it, skipping the restart and
// leaving every later update to find nothing to do.
func TestUpdateStopsWhenItCannotAskWhetherCaddyRuns(t *testing.T) {
	b := newL2CaddyBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	r := b.caddyUpdate(t, "STUB_SYSTEMD_BUS_DOWN=1")
	if r.code == 0 || !strings.Contains(r.stderr, "could not tell whether Caddy is running") || !strings.Contains(r.stderr, "live install untouched") {
		t.Fatalf("code=%d stderr=%s", r.code, r.stderr)
	}
	b.assertCaddyfile(t, preAdminCaddyfile)
	if strings.Contains(logOf(t, b.systemctlLog), "restart caddy") {
		t.Fatal("Caddy restarted")
	}
	b.assertUntouched(t)
}

// A checksum that cannot be taken is not "the file did not change": the
// update stops with the Caddyfile unchanged instead of skipping validation.
func TestUpdateStopsWhenItCannotChecksumTheCaddyfile(t *testing.T) {
	b := newL2CaddyBox(t)
	requireTools(t, "sha256sum")
	b.withCaddyfile(t, preAdminCaddyfile)
	r := b.caddyUpdate(t, "STUB_SHA256_FAIL=1")
	if r.code == 0 || !strings.Contains(r.stderr, "could not compare") {
		t.Fatalf("code=%d stderr=%s", r.code, r.stderr)
	}
	b.assertCaddyfile(t, preAdminCaddyfile)
	b.assertUntouched(t)
}

// A Caddyfile whose SELinux label cannot be restored after the swap is not
// left in place for Caddy (running or stopped) to fail to read: the previous
// file goes back, the update stops, and a label that cannot be restored on
// the previous file either is reported with the command that fixes it.
func TestUpdateStopsWhenTheCaddyfilesLabelCannotBeRestored(t *testing.T) {
	for _, tc := range []struct{ name, env string }{
		{"Caddy running", ""},
		{"Caddy stopped", "STUB_CADDY_INACTIVE=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newL2CaddyBox(t)
			b.withCaddyfile(t, preAdminCaddyfile)
			r := b.caddyUpdate(t, "STUB_RESTORECON_FAIL=1", tc.env)
			if r.code == 0 {
				t.Fatal("an unlabelled Caddyfile must stop the update")
			}
			for _, want := range []string{"SELinux label", "live install untouched", "restorecon -v " + b.caddyfile()} {
				if !strings.Contains(r.stderr, want) {
					t.Errorf("stderr lacks %q:\n%s", want, r.stderr)
				}
			}
			b.assertCaddyfile(t, preAdminCaddyfile)
			if strings.Contains(logOf(t, b.systemctlLog), "restart caddy") {
				t.Fatal("Caddy restarted on an unlabelled file")
			}
			b.assertUntouched(t)
		})
	}
}

// Caddy fails to come up on the new file and the update is killed before
// its failure path runs: the exit handler puts the previous Caddyfile back
// and, because Caddy was running before the update, restarts it on that
// file, so the box is not left without a web server.
func TestUpdateInterruptedAfterAFailedCaddyRestartBringsCaddyBack(t *testing.T) {
	b := newL2CaddyBox(t)
	b.withCaddyfile(t, preAdminCaddyfile)
	r := b.caddyUpdate(t, "STUB_CADDY_DIES=1", "STUB_KILL_ON_CADDY_RESTART=1")
	if r.code == 0 {
		t.Fatal("a killed update reported success")
	}
	b.assertCaddyfile(t, preAdminCaddyfile)
	if got := strings.TrimSpace(readFile(t, b.caddyState())); got != "active" {
		t.Fatalf("Caddy ended %s, want active on the previous file:\n%s", got, r.stderr)
	}
	if calls := logOf(t, b.systemctlLog); strings.Count(calls, "restart caddy.service") != 2 {
		t.Fatalf("want a restart on the new file and one on the restored file:\n%s", calls)
	}
	b.assertUntouched(t)
}
