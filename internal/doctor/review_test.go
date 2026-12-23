// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package doctor

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func serviceChecksFor(t *testing.T, o serviceOptions, root string) map[string]Check {
	t.Helper()
	h := (&fakeHost{}).host(root)
	h.Geteuid = os.Geteuid // the service half runs as the test's own user
	return byName(serviceDiagnose(context.Background(), o, h.withDefaults()))
}

// A database the service cannot even look at (a directory on its path it
// cannot search, or a file where a directory should be) is never "not used"
// or "no tokens yet": the service cannot use it either.
func TestDatabasesTheServiceCannotReachAreNotReportedMissing(t *testing.T) {
	expectUnreachable := func(t *testing.T, c Check, why string) {
		t.Helper()
		if c.Status != StatusFail || !strings.Contains(c.Detail, "cannot be checked") || !strings.Contains(c.Detail, why) {
			t.Errorf("%s = %+v, want a failure that says why (%s)", c.Name, c, why)
		}
	}
	// A file where a directory should be: ENOTDIR, for root as for anyone.
	t.Run("not a directory on the way", func(t *testing.T) {
		app := t.TempDir()
		writeFile(t, filepath.Join(app, ".env"), "LENS_ACCESS_DB=.env/access.db\nLENS_API_TOKEN_DB=.env/api_tokens.db\n", 0o600)
		checks := serviceChecksFor(t, serviceOptions{Home: app}, t.TempDir())
		expectUnreachable(t, checks["access-db"], "not a directory")
		expectUnreachable(t, checks["token-db"], "not a directory")
	})
	// A directory the service cannot search: EACCES.
	t.Run("an unsearchable directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root searches a mode-0000 directory")
		}
		app := t.TempDir()
		writeFile(t, filepath.Join(app, "locked/api_tokens.db"), "", 0o600)
		writeFile(t, filepath.Join(app, "locked/access.db"), "", 0o600)
		writeFile(t, filepath.Join(app, ".env"), "LENS_ACCESS_DB=locked/access.db\nLENS_API_TOKEN_DB=locked/api_tokens.db\n", 0o600)
		if err := os.Chmod(filepath.Join(app, "locked"), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(app, "locked"), 0o700) })
		checks := serviceChecksFor(t, serviceOptions{Home: app}, t.TempDir())
		expectUnreachable(t, checks["access-db"], "permission denied")
		expectUnreachable(t, checks["token-db"], "permission denied")
	})
}

// A symlink anywhere in the service's part of a database path is reported,
// not followed: each link here leads to a private database the service owns,
// which would pass if it were followed.
func TestDatabaseLinksOnTheWayAreNotFollowed(t *testing.T) {
	elsewhere := t.TempDir()
	writeFile(t, filepath.Join(elsewhere, "access.db"), "", 0o600)
	writeFile(t, filepath.Join(elsewhere, "api_tokens.db"), "", 0o600)

	app, root := t.TempDir(), t.TempDir()
	symlink(t, elsewhere, filepath.Join(app, "data"))          // LENS_ACCESS_DB=data/access.db
	symlink(t, elsewhere, filepath.Join(root, "var/lib/lens")) // the default token database's directory
	writeFile(t, filepath.Join(app, ".env"), "LENS_AUTH_MODE=central\nLENS_ACCESS_DB=data/access.db\n", 0o600)
	checks := serviceChecksFor(t, serviceOptions{Home: app}, root)
	for _, name := range []string{"access-db", "token-db"} {
		if c := checks[name]; c.Status != StatusFail || !strings.Contains(c.Detail, "symlink") {
			t.Errorf("%s = %+v, want the link on its path reported", name, c)
		}
	}
}

// managed-files: a missing one on the new layout is a failure the service
// cannot fix (lens serve does not start without it), a bad one on the new
// layout needs root, and a subdirectory the service cannot look at is not
// "missing".
func TestManagedFilesRemediesFitTheLayout(t *testing.T) {
	t.Run("missing on the new layout", func(t *testing.T) {
		c := serviceChecksFor(t, serviceOptions{Home: t.TempDir(), NewLayout: true, User: "lens"}, t.TempDir())["managed-files"]
		if c.Status != StatusFail || strings.Contains(c.Detail, "lens restart") || !strings.Contains(c.Detail, "As root, make an empty managed-files") ||
			!strings.Contains(c.Detail, "lens:lens") {
			t.Fatalf("managed-files = %+v", c)
		}
	})
	t.Run("missing on the old layout", func(t *testing.T) {
		c := serviceChecksFor(t, serviceOptions{Home: t.TempDir()}, t.TempDir())["managed-files"]
		if c.Status != StatusWarn || !strings.Contains(c.Detail, "lens restart") {
			t.Fatalf("managed-files = %+v", c)
		}
	})
	t.Run("a link on the new layout", func(t *testing.T) {
		app := t.TempDir()
		symlink(t, t.TempDir(), filepath.Join(app, "managed-files"))
		c := serviceChecksFor(t, serviceOptions{Home: app, NewLayout: true}, t.TempDir())["managed-files"]
		if c.Status != StatusFail || strings.Contains(c.Detail, "Move it aside as the service account") ||
			!strings.Contains(c.Detail, "stop lens, then as root move it aside") {
			t.Fatalf("managed-files = %+v", c)
		}
	})
	t.Run("subdirectories it cannot look at", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root searches a mode-0000 directory")
		}
		app := t.TempDir()
		if err := os.MkdirAll(filepath.Join(app, "managed-files/inputs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(app, "managed-files"), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(app, "managed-files"), 0o755) })
		c := serviceChecksFor(t, serviceOptions{Home: app}, t.TempDir())["managed-files"]
		if c.Status != StatusFail || strings.Contains(c.Detail, "Missing") || !strings.Contains(c.Detail, "permission denied") {
			t.Fatalf("managed-files = %+v", c)
		}
	})
}

// On the new layout root compares the running process with bin/lens only
// when bin/lens is root's: a link another account made to the running
// process would otherwise pass.
func TestRunningBinaryNeedsARootBinary(t *testing.T) {
	app, root := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "proc/42"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "running"), "", 0o755)
	symlink(t, filepath.Join(root, "running"), filepath.Join(root, "proc/42/exe"))
	symlink(t, filepath.Join(root, "proc/42/exe"), filepath.Join(app, "bin/lens")) // planted
	trusted := trustUnder(app)
	f := &fakeHost{trusted: func(p string) error {
		if p == filepath.Join(app, "bin/lens") {
			return os.ErrPermission
		}
		return trusted(p)
	}}
	f.run = func(_ RunOptions, argv []string) (int, string) {
		if argv[0] == "systemctl" && contains(argv, "--property=MainPID") {
			return 0, "42"
		}
		return 127, ""
	}
	if c := diagnose(f, app, root)["running-binary"]; c.Status != StatusFail || !strings.Contains(c.Detail, "not a binary only root can change") {
		t.Fatalf("running-binary = %+v", c)
	}
}

// envChecksFor runs the old layout's service half on a Lens home holding
// .env with body and mode, as a service account whose uid is svcUID.
func envChecksFor(t *testing.T, body string, mode os.FileMode, svcUID int) map[string]Check {
	t.Helper()
	app := t.TempDir()
	writeFile(t, filepath.Join(app, ".env"), body, mode)
	h := (&fakeHost{}).host(t.TempDir())
	h.Geteuid = func() int { return svcUID }
	return byName(serviceDiagnose(context.Background(), serviceOptions{Home: app}, h.withDefaults()))
}

// The old layout's env-permissions names the problem the file has, and its
// remedy is one that works: a .env another account owns (root, after a
// root edit) is fixed by putting ownership back, which the service account
// cannot do itself, and a service-owned .env with a mode that is not 0600
// or 0640 says what the mode is instead of always calling it readable by
// other accounts.
func TestEnvPermissionsRemedyFitsTheOwnerAndTheMode(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	env := "OPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY=" + key + "\n"
	self := os.Geteuid()

	t.Run("another account's world-readable .env", func(t *testing.T) {
		checks := envChecksFor(t, env, 0o644, self+1)
		for _, name := range []string{"env-readable", "configuration"} {
			if checks[name].Status != StatusOK {
				t.Fatalf("%s = %+v, want ok (the file is world-readable)", name, checks[name])
			}
		}
		c := checks["env-permissions"]
		if c.Status != StatusFail || !strings.Contains(c.Detail, "not the service account's") ||
			!strings.Contains(c.Detail, "lens migrate-layout") || strings.Contains(c.Detail, "sudo lens env edit") ||
			strings.Contains(c.Detail, "as the service account, chmod") {
			t.Fatalf("env-permissions = %+v, want ownership named and fixed by migrating (lens env edit refuses the old layout)", c)
		}
	})
	t.Run("another account's private .env", func(t *testing.T) {
		c := envChecksFor(t, env, 0o600, self+1)["env-permissions"]
		if c.Status != StatusFail || !strings.Contains(c.Detail, "lens migrate-layout") || strings.Contains(c.Detail, "sudo lens env edit") ||
			strings.Contains(c.Detail, "chmod") {
			t.Fatalf("env-permissions = %+v", c)
		}
	})
	for _, mode := range []os.FileMode{0o400, 0o000, 0o200} {
		t.Run(fmt.Sprintf("the service's %04o .env", mode), func(t *testing.T) {
			c := envChecksFor(t, env, mode, self)["env-permissions"]
			if c.Status != StatusFail || strings.Contains(c.Detail, "readable by other accounts") ||
				!strings.Contains(c.Detail, fmt.Sprintf("%04o", mode)) || !strings.Contains(c.Detail, "chmod 600 .env") {
				t.Fatalf("env-permissions = %+v, want the mode named, not other accounts", c)
			}
		})
	}
	for _, mode := range []os.FileMode{0o644, 0o604, 0o660} {
		t.Run(fmt.Sprintf("the service's %04o .env", mode), func(t *testing.T) {
			c := envChecksFor(t, env, mode, self)["env-permissions"]
			if c.Status != StatusFail || !strings.Contains(c.Detail, "other accounts") ||
				!strings.Contains(c.Detail, fmt.Sprintf("%04o", mode)) || !strings.Contains(c.Detail, "chmod 600 .env") {
				t.Fatalf("env-permissions = %+v", c)
			}
		})
	}
	for _, mode := range []os.FileMode{0o600, 0o640} {
		t.Run(fmt.Sprintf("the service's %04o .env", mode), func(t *testing.T) {
			if c := envChecksFor(t, env, mode, self)["env-permissions"]; c.Status != StatusOK {
				t.Fatalf("env-permissions = %+v, want ok", c)
			}
		})
	}
}

// A .env the service can read but whose contents dotenv refuses (bytes
// that are not UTF-8, here in a comment) passes env-readable: only
// configuration fails, with the parse error, not a file ownership remedy.
func TestEnvTheServiceReadsButCannotParseFailsOnlyConfiguration(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	env := "# caf\xe9\nOPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY=" + key + "\n"
	for _, layout := range []bool{false, true} {
		t.Run(fmt.Sprintf("new layout %v", layout), func(t *testing.T) {
			app := t.TempDir()
			writeFile(t, filepath.Join(app, ".env"), env, 0o600)
			checks := serviceChecksFor(t, serviceOptions{Home: app, NewLayout: layout}, t.TempDir())
			if c := checks["env-readable"]; c.Status != StatusOK {
				t.Fatalf("env-readable = %+v, want ok (the service reads the file)", c)
			}
			c := checks["configuration"]
			if c.Status != StatusFail || !strings.Contains(c.Detail, "not valid UTF-8") || strings.Contains(c.Detail, "ownership") {
				t.Fatalf("configuration = %+v, want the parse error", c)
			}
			// The remedy is one that runs on this layout: lens env edit
			// refuses an old-layout home.
			if got := strings.Contains(c.Detail, "sudo lens env edit"); got != layout {
				t.Fatalf("configuration = %+v: names sudo lens env edit %v, want %v", c, got, layout)
			}
		})
	}
}

// On an old-layout box lens update, rebuild, host, env edit and bootstrap
// refuse (they act only on the release-folder layout), so no remedy doctor
// prints there may send the operator to one of them without saying to
// migrate first. Both halves are driven into as many failures as a fake
// host allows, and every remedy that names such a command is checked.
func TestOldLayoutRemediesNameTheMigration(t *testing.T) {
	refused := regexp.MustCompile(`lens (update|rebuild|host|env edit)|\bbootstrap\b`)
	check := func(t *testing.T, checks []Check, footer string) int {
		t.Helper()
		named := 0
		for _, c := range append(checks, Check{Name: "footer", Status: StatusWarn, Detail: footer}) {
			if c.Status == StatusOK || !refused.MatchString(c.Detail) {
				continue
			}
			named++
			if !strings.Contains(c.Detail, "lens migrate-layout") {
				t.Errorf("%s: %q names a command the old layout refuses without the migration", c.Name, c.Detail)
			}
		}
		return named
	}
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))
	for name, setup := range map[string]func(t *testing.T, app, root string){
		"empty home": func(*testing.T, string, string) {},
		"broken home": func(t *testing.T, app, root string) {
			writeFile(t, filepath.Join(app, ".env"), "LENS_AUTH_MODE=central\nOPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY="+key+"\n", 0o600)
			writeFile(t, filepath.Join(app, "bin", "lens"), "not a binary", 0o600)
			if err := os.MkdirAll(filepath.Join(app, ".venv"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(root, "etc", "caddy", "Caddyfile"), "{\n}\n", 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			app := filepath.Join(root, "opt", "lens")
			if err := os.MkdirAll(app, 0o755); err != nil {
				t.Fatal(err)
			}
			setup(t, app, root)
			// Untrusted home: the old layout. Nothing installed, no
			// service account, podman present without its prerequisites.
			f := &fakeHost{look: map[string]bool{"podman": true, "caddy": true, "go": true, "node": true}}
			checks := Diagnose(context.Background(), Options{App: app, User: "lens"}, f.host(root))
			if c := byName(checks)["layout"]; c.Status == StatusOK {
				t.Fatalf("layout = %+v, want the old layout", c)
			}
			footer := "Host packages: " + whenMigrated(false, "lens host check | lens host update")
			if n := check(t, checks, footer); n < 5 {
				t.Fatalf("only %d remedies name a refused command; the fake host no longer drives enough failures: %+v", n, checks)
			}
		})
	}
	// The service half alone, as the service account runs it on the old
	// layout: a missing runtime directory and a central home without its
	// access database.
	app := t.TempDir()
	writeFile(t, filepath.Join(app, ".env"), "LENS_AUTH_MODE=central\nOPENROUTER_API_KEY=a\nAUTH_SIGNING_PUBKEY="+key+
		"\nLENS_ACCESS_DB="+filepath.Join(app, "nope", "access.db")+"\n", 0o600)
	h := (&fakeHost{look: map[string]bool{"podman": true}}).host(t.TempDir())
	h.Geteuid = os.Geteuid
	checks := serviceDiagnose(context.Background(), serviceOptions{Home: app}, h.withDefaults())
	if n := check(t, checks, ""); n < 3 {
		t.Fatalf("only %d service remedies name a refused command: %+v", n, checks)
	}
}
