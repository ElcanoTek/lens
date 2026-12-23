// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// rootGate runs scripts/root-gate.sh over dir.
func rootGate(t *testing.T, dir string) result {
	t.Helper()
	return runCmd(t, []string{bashPath(t), filepath.Join(repo(t), "scripts", "root-gate.sh"), dir})
}

// The checkout passes the gate: no root script or unit has a shape the
// F-127 redesign forbids.
func TestRootGatePassesTheCheckout(t *testing.T) {
	if r := rootGate(t, repo(t)); r.code != 0 {
		t.Fatalf("exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
}

// Each forbidden shape, planted in a root script or a unit, fails the gate
// and is named; the allowed shape beside it passes. Comment lines never
// count, and a continued line is read whole.
func TestRootGateFailsEachForbiddenShape(t *testing.T) {
	for _, tc := range []struct {
		file, bad, rule, good string
	}{
		{"scripts/update.sh", `chown -R "$APP_USER:$APP_USER" "$APP_DIR"`, "chown -R", `chown root:root "$CLI_TARGET.new"`},
		{"scripts/lib/deploy.sh", `chown --recursive lens "$STAGING"`, "chown -R", `chown --reference="$file" -- "$out"`},
		{"scripts/bootstrap.sh", `chown "$APP_USER:$APP_USER" "$ENV_FILE"`, "chown of .env", `"$LENS_BIN" env set "$ENV_FILE" A`},
		{"scripts/update.sh", `printf 'A=%s\n' "$a" >> "$APP_DIR/.env"`, "shell redirection into .env", `printf '%s\n' "$a" > "$tmp"`},
		{"scripts/update.sh", `echo x >"$APP_DIR"/.env`, "shell redirection into .env", `echo x 2>/dev/null`},
		{"install.sh", `printf '%s' "$k" | tee "$APP_DIR/.env.shared"`, "tee into .env", `printf '%s' "$k" | tee "$log"`},
		{"scripts/bootstrap.sh", "rsync -a --delete \\\n  \"$SRC/\" \"$APP_DIR/\"", "rsync into $APP_DIR", `rsync -a "$SRC/" "$WORK/tree/"`},
		{"scripts/update.sh", `rsync -a "$STAGING/" /opt/lens/`, "rsync into $APP_DIR", `rsync -a "$SRC/" "$WORK/tree/"`},
		{"deploy/lens.service", `StateDirectory=lens`, "*Directory= in a unit", `ReadWritePaths=/opt/lens /var/lib/lens`},
		{"deploy/lens-layout2.service", `CacheDirectory=lens`, "*Directory= in a unit", `WorkingDirectory=/opt/lens`},
		{"scripts/update.sh", `cp -a "$APP_DIR/managed-files" "$BACKUP/"`, "cp on an S path", `cp -p -- "$CADDYFILE" "$SAVED"`},
		{"scripts/lib/layout2.sh", `cp "$STATE_DIR/access.db" "$tmp"`, "cp on an S path", `cp -R --preserve=mode -- "$src/deploy" "$rel/deploy"`},
		{"scripts/lib/deploy.sh", `rm -rf "$APP_DIR/data"`, "rm -r on an S path", `rm -rf -- "$incoming"`},
		{"scripts/update.sh", `rm -fr /var/lib/lens/.cache`, "rm -r on an S path", `rm -f "$prev"`},
		{"scripts/bootstrap.sh", `tmp="$(mktemp)"`, "mktemp without a T parent", `tmp="$(lens_mktemp)"`},
		{"scripts/bootstrap.sh", `d="$(mktemp -d)"`, "mktemp without a T parent", `d="$(lens_mktemp -d)"`},
		{"scripts/update.sh", `d="$(mktemp -d /tmp/lens.XXXXXX)"`, "mktemp in /tmp or $TMPDIR", `d="$(mktemp -d "$APP_DIR/releases/.build-XXXXXX")"`},
		{"scripts/update.sh", `d="$(mktemp -d -t lens.XXXXXX)"`, "mktemp in /tmp or $TMPDIR", `d="$(mktemp -d "$(dirname -- "$APP_DIR")/.lens-new-XXXXXX")"`},
		{"scripts/update.sh", `d="$(mktemp -d lens.XXXXXX)"`, "mktemp outside a named folder", `d="$(mktemp -d "$base/x-XXXXXX")"`},
		{"scripts/update.sh", `d="$(mktemp -p "$APP_DIR" x.XXXXXX)"`, "mktemp -p outside lens_mktemp", `d="$(mktemp "$dir/.Caddyfile.XXXXXX")"`},
		{"deploy/lens-layout2.service", `RuntimeDirectory=lens`, "*Directory= in a unit", `PrivateTmp=no`},
		{"scripts/lib/deploy.sh", `rm -f -r "$APP_DIR/data"`, "rm -r on an S path", `rm -f -- "$APP_DIR/.env.tmp"`},
		{"scripts/lib/deploy.sh", `rm -f "$STATE_DIR/x" -r`, "rm -r on an S path", `rm -f -r "$incoming"`},
		{"scripts/update.sh", `rm --force --recursive /var/lib/lens/x`, "rm -r on an S path", `rm --force -- "$prev"`},
		{"scripts/update.sh", `d="$(mktemp -d "lens.XXXXXX")"`, "mktemp outside a named folder", `d="$(mktemp -d "$base/x-XXXXXX")"`},
		{"scripts/update.sh", `d="$(mktemp -d 'lens.XXXXXX')"`, "mktemp outside a named folder", `d="$(mktemp -d '/opt/.x-XXXXXX')"`},
		{"scripts/update.sh", `d="$(mktemp --directory)"`, "mktemp without a T parent", `d="$(lens_mktemp --directory)"`},
		{"scripts/update.sh", `d="$(mktemp --suffix=.json -q)"`, "mktemp without a T parent", `d="$(mktemp --suffix=.json "$dir/x.XXXXXX")"`},
		{"scripts/update.sh", `d="$(mktemp -d "$STATE_DIR/x.XXXXXX")"`, "mktemp in an S path", `d="$(mktemp -d "$APP_DIR/releases/.build-XXXXXX")"`},
		{"scripts/update.sh", `d="$(mktemp "$APP_DIR/managed-files/x.XXXXXX")"`, "mktemp in an S path", `d="$(mktemp "$APP_DIR/.env.XXXXXX")"`},
	} {
		t.Run(tc.rule+" in "+tc.file, func(t *testing.T) {
			dir := t.TempDir()
			bad := strings.Split(tc.bad, "\n")
			body := "#!/usr/bin/env bash\n# " + strings.Join(bad, "\n# ") + "\n" + tc.good + "\n"
			at := strconv.Itoa(len(bad) + 3)
			write(t, filepath.Join(dir, tc.file), body, 0o755)
			if r := rootGate(t, dir); r.code != 0 {
				t.Fatalf("the allowed shape (or a comment) fails: %s", r.stderr)
			}
			write(t, filepath.Join(dir, tc.file), body+tc.bad+"\n", 0o755)
			r := rootGate(t, dir)
			if r.code == 0 || !strings.Contains(r.stderr, "root-gate: "+tc.rule+": "+tc.file+":"+at+":") {
				t.Fatalf("exit %d, want rule %q at %s:%s\n%s", r.code, tc.rule, tc.file, at, r.stderr)
			}
		})
	}
}

// lens_mktemp's own definition is the one mktemp -p the gate allows; the
// CI-only helpers are not gated.
func TestRootGateAllowsLensMktempAndSkipsCIHelpers(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "scripts/lib/deploy.sh"), "lens_mktemp() {\n  mktemp -p \"$LENS_DEPLOY_TMP\" \"$@\"\n}\n", 0o755)
	write(t, filepath.Join(dir, "scripts/retry-transient.sh"), "out=\"$(mktemp)\"\n", 0o755)
	if r := rootGate(t, dir); r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	write(t, filepath.Join(dir, "scripts/lib/layout2.sh"), "x=\"$(mktemp -p \"$LENS_DEPLOY_TMP\" \"$@\")\"\n", 0o755)
	if r := rootGate(t, dir); r.code == 0 {
		t.Fatal("mktemp -p outside deploy.sh's lens_mktemp passed")
	}
}

// A rule grep could not evaluate (a bad pattern, a failing grep) stops the
// gate: only grep's "no match" counts as nothing found, so a broken check
// never passes. Here grep is a stub that fails as a bad pattern does.
func TestRootGateFailsWhenGrepFails(t *testing.T) {
	stubs := t.TempDir()
	write(t, filepath.Join(stubs, "grep"), "#!/bin/sh\necho 'grep: Unmatched ( or \\(' >&2\nexit 2\n", 0o755)
	r := runCmd(t, []string{bashPath(t), filepath.Join(repo(t), "scripts", "root-gate.sh"), repo(t)},
		extend("PATH="+stubs+string(filepath.ListSeparator)+"/usr/bin:/bin"))
	if r.code == 0 || !strings.Contains(r.stderr, "grep failed (exit 2) on rule: chown -R") {
		t.Fatalf("exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
}
