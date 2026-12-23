// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// purgeNow is the purge's clock in these tests.
var purgeNow = time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC)

func mkdirMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// skipUnlessMountRequired handles a failed tmpfs mount: a root that may not
// mount (EPERM, as in an unprivileged container) skips, unless
// LENS_TEST_REQUIRE_MOUNT is set (CI's root run sets it); any other error
// fails, so a broken fixture never passes as a skip.
func skipUnlessMountRequired(t *testing.T, err error) {
	t.Helper()
	if errors.Is(err, unix.EPERM) && os.Getenv("LENS_TEST_REQUIRE_MOUNT") == "" {
		t.Skipf("cannot mount here: %v", err)
	}
	t.Fatalf("mount: %v", err)
}

func writeTestFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func purgeOpts(dirs ...string) (PurgeOptions, *bytes.Buffer, *bytes.Buffer) {
	var out, errb bytes.Buffer
	euid := uint32(os.Geteuid())
	return PurgeOptions{
		Dirs: dirs, Keep: RetiredKeep, Now: purgeNow, RootUID: euid,
		Stdout: &out, Stderr: &errb,
	}, &out, &errb
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// A retired tree older than 14 days is deleted, everything below it
// included, while a symlink planted inside it is removed as a link: the
// directory and file it names, outside the retired folder, are untouched. A
// FIFO is unlinked without being opened (opening one with no writer would
// block the purge). A younger tree and a name that is not a stamp stay.
func TestPurgeDeletesOldRetiredTreesWithoutFollowingLinks(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, ".lens-retired")
	mkdirMode(t, base, 0o700)

	outside := filepath.Join(root, "outside")
	writeTestFile(t, filepath.Join(outside, "canary"), "keep me")
	writeTestFile(t, filepath.Join(root, "canary-file"), "keep me too")

	old := filepath.Join(base, "20261201T100000Z")
	mkdirMode(t, old, 0o700)
	legacy := filepath.Join(old, "lens.legacy-20261201T100000Z")
	writeTestFile(t, filepath.Join(legacy, "managed-files", "outputs", "a.csv"), "x")
	writeTestFile(t, filepath.Join(legacy, ".env"), "OPENROUTER_API_KEY=x\n")
	if err := os.Symlink(outside, filepath.Join(legacy, "managed-files", "evil-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "canary-file"), filepath.Join(legacy, "evil-file")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(legacy, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A suffixed stamp, as the deploy scripts name theirs.
	oldSuffixed := filepath.Join(base, "20261130T000000Z-abc123")
	writeTestFile(t, filepath.Join(oldSuffixed, "lens-src", "README"), "x")
	if err := os.Chmod(oldSuffixed, 0o700); err != nil {
		t.Fatal(err)
	}

	young := filepath.Join(base, "20270110T000000Z")
	writeTestFile(t, filepath.Join(young, "x"), "x")
	if err := os.Chmod(young, 0o700); err != nil {
		t.Fatal(err)
	}
	notOurs := filepath.Join(base, "keep-me")
	writeTestFile(t, filepath.Join(notOurs, "x"), "x")

	o, out, errb := purgeOpts(base)
	if err := Purge(o); err != nil {
		t.Fatalf("Purge: %v\nstderr: %s", err, errb)
	}
	for _, gone := range []string{old, oldSuffixed} {
		if exists(gone) {
			t.Errorf("%s is still there", gone)
		}
	}
	for _, kept := range []string{young, notOurs, filepath.Join(outside, "canary"), filepath.Join(root, "canary-file")} {
		if !exists(kept) {
			t.Errorf("%s was deleted", kept)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(outside, "canary")); string(b) != "keep me" {
		t.Errorf("the canary behind the planted link changed: %q", b)
	}
	if !strings.Contains(out.String(), "purged "+old) {
		t.Errorf("stdout does not report the purge: %s", out)
	}
}

// Whose entries a retired tree holds does not matter: everything in it is
// unlinked by name in root's 0700 folders, which changes nothing a name
// pointed at, so an entry of another owner (an operator's old clone, carried
// into a retired tree) goes too instead of keeping the tree, and warning,
// on every update. Root only: the test gives a file another owner.
func TestPurgeDeletesEntriesOfAnyOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to give a file another owner")
	}
	root := t.TempDir()
	base := filepath.Join(root, ".lens-retired")
	mkdirMode(t, base, 0o700)
	old := filepath.Join(base, "20261201T000000Z")
	foreign := filepath.Join(old, "lens-src", "foreign")
	writeTestFile(t, foreign, "x")
	for _, p := range []string{foreign, filepath.Dir(foreign)} {
		if err := os.Lchown(p, 4242, 4242); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(old, 0o700); err != nil {
		t.Fatal(err)
	}
	o, _, errb := purgeOpts(base)
	if err := Purge(o); err != nil {
		t.Fatalf("Purge: %v\n%s", err, errb)
	}
	if exists(old) {
		t.Error("a retired tree with another owner's entries was left")
	}
}

// A tree the purge cannot empty (here a mount inside it) is left with the
// folders above it, reported, and the purge fails so the update warns; the
// rest of it and the other trees still go. Root only: it mounts a tmpfs.
func TestPurgeLeavesWhatItMayNotDelete(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to mount")
	}
	root := t.TempDir()
	base := filepath.Join(root, ".lens-retired")
	mkdirMode(t, base, 0o700)
	stuck := filepath.Join(base, "20261201T000000Z")
	mnt := filepath.Join(stuck, "a", "mnt")
	if err := os.MkdirAll(mnt, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(stuck, "b", "mine"), "x")
	if err := unix.Mount("tmpfs", mnt, "tmpfs", 0, ""); err != nil {
		skipUnlessMountRequired(t, err)
	}
	t.Cleanup(func() { _ = unix.Unmount(mnt, unix.MNT_DETACH) })
	writeTestFile(t, filepath.Join(mnt, "inside"), "x")
	if err := os.Chmod(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "20261202T000000Z")
	writeTestFile(t, filepath.Join(other, "mine"), "x")
	if err := os.Chmod(other, 0o700); err != nil {
		t.Fatal(err)
	}

	o, _, errb := purgeOpts(base)
	err := Purge(o)
	if err == nil || !strings.Contains(err.Error(), "1 retired folder") {
		t.Fatalf("Purge = %v, want one folder left", err)
	}
	if !exists(filepath.Join(mnt, "inside")) || !exists(stuck) {
		t.Error("the folder with a mount in it was not left in place")
	}
	if exists(filepath.Join(stuck, "b")) {
		t.Error("the deletable part of the stuck tree was not purged")
	}
	if exists(other) {
		t.Error("the other old tree was not purged")
	}
	if !strings.Contains(errb.String(), "left "+mnt) {
		t.Errorf("stderr does not report the mount: %s", errb)
	}
}

// The folder above a .lens-retired is trust-checked before the purge looks
// at anything in it: on an untrusted or FUSE parent even an lstat of the
// .lens-retired name would be answered by whoever controls that folder.
func TestPurgeChecksTheParentBeforeLookingInIt(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, ".lens-retired")
	mkdirMode(t, base, 0o700)
	old := filepath.Join(base, "20261201T000000Z")
	writeTestFile(t, filepath.Join(old, "x"), "x")
	if err := os.Chmod(old, 0o700); err != nil {
		t.Fatal(err)
	}
	var asked []string
	o, _, errb := purgeOpts(base)
	o.Trusted = func(p string) error {
		asked = append(asked, p)
		if p == root {
			return errors.New("untrusted")
		}
		return nil
	}
	if err := Purge(o); err == nil {
		t.Fatal("Purge under an untrusted parent succeeded")
	}
	if strings.Join(asked, " ") != root {
		t.Errorf("Trusted was asked %v, want only the parent %s first", asked, root)
	}
	if !exists(old) {
		t.Error("a tree under an untrusted parent was deleted")
	}
	if !strings.Contains(errb.String(), "untrusted") {
		t.Errorf("stderr: %s", errb)
	}
}

// The .lens-retired folder itself must be root's and closed: one the
// service could write (or anyone) is refused whole.
func TestPurgeRefusesAnOpenRetiredFolder(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, ".lens-retired")
	mkdirMode(t, base, 0o755)
	old := filepath.Join(base, "20261201T000000Z")
	writeTestFile(t, filepath.Join(old, "x"), "x")
	if err := os.Chmod(old, 0o700); err != nil {
		t.Fatal(err)
	}
	o, _, errb := purgeOpts(base)
	if err := Purge(o); err == nil {
		t.Fatal("Purge of a 0755 .lens-retired succeeded")
	}
	if !exists(old) {
		t.Error("a tree in a refused folder was deleted")
	}
	if !strings.Contains(errb.String(), "not a root-only folder") {
		t.Errorf("stderr: %s", errb)
	}
	// A stamped folder that is open, or a link where one should be, is
	// left too.
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(old, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(base, "20261101T000000Z")); err != nil {
		t.Fatal(err)
	}
	o, _, _ = purgeOpts(base)
	if err := Purge(o); err == nil {
		t.Fatal("Purge with an open stamped folder and a stamped link succeeded")
	}
	if !exists(old) || !exists(filepath.Join(old, "x")) {
		t.Error("an open stamped folder was deleted")
	}
	if !exists(filepath.Join(base, "20261101T000000Z")) || !exists(old) {
		t.Error("a stamped link was removed or followed")
	}
}

// A missing .lens-retired folder is nothing to do.
func TestPurgeSkipsMissingFolders(t *testing.T) {
	o, _, _ := purgeOpts(filepath.Join(t.TempDir(), ".lens-retired"))
	if err := Purge(o); err != nil {
		t.Fatal(err)
	}
}

func TestStampAge(t *testing.T) {
	for name, ok := range map[string]bool{
		"20261201T100000Z":        true,
		"20261201T100000Z-AbC123": true,
		"20261201T100000Zx":       false,
		"2026-12-01":              false,
		"lens-migrate":            false,
	} {
		if _, got := stampAge(name); got != ok {
			t.Errorf("stampAge(%q) ok = %v, want %v", name, got, ok)
		}
	}
}

func TestRetiredDirs(t *testing.T) {
	got := RetiredDirs("/opt/lens", "/var/lib/lens")
	want := []string{"/opt/.lens-retired", "/opt/lens/.lens-retired", "/var/lib/.lens-retired"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("RetiredDirs = %v, want %v", got, want)
	}
	// A clone outside /opt (LENS_SRC_DIR) has its old copies retired beside
	// it, so its parent's .lens-retired is purged too; /opt/lens-src adds
	// nothing new.
	got = RetiredDirs("/opt/lens", "/var/lib/lens", "/srv/lens-src/", "/opt/lens-src", "")
	want = []string{"/opt/.lens-retired", "/opt/lens/.lens-retired", "/var/lib/.lens-retired", "/srv/.lens-retired"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("RetiredDirs with clones = %v, want %v", got, want)
	}
}

// The service's half resolves each database path as the service's
// processes would: a link in the state directory (which the service owns)
// into data, a default path that is such a link, a relative path through
// the home, or a link to nothing all count as in use; paths that resolve
// elsewhere, or a home without data, do not.
func TestDataInUseResolvesLinksAsTheService(t *testing.T) {
	setup := func(t *testing.T, env string) (app, state string, defaults map[string]string) {
		app, state = t.TempDir(), t.TempDir()
		if err := os.Mkdir(filepath.Join(app, "data"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(app, ".env"), strings.ReplaceAll(env, "STATE", state))
		return app, state, map[string]string{"LENS_ACCESS_DB": filepath.Join(state, "access.db"), "LENS_API_TOKEN_DB": filepath.Join(state, "api_tokens.db")}
	}
	inUse := map[string]func(t *testing.T, app, state string){
		"a token folder linked into data": func(t *testing.T, app, state string) {
			if err := os.Symlink(filepath.Join(app, "data"), filepath.Join(state, "tokens")); err != nil {
				t.Fatal(err)
			}
		},
		"the default access database linked into data": func(t *testing.T, app, state string) {
			writeTestFile(t, filepath.Join(app, "data", "access.db"), "live")
			if err := os.Symlink(filepath.Join(app, "data", "access.db"), filepath.Join(state, "access.db")); err != nil {
				t.Fatal(err)
			}
		},
		"a link to nothing": func(t *testing.T, app, state string) {
			if err := os.Symlink(filepath.Join(app, "data", "gone.db"), filepath.Join(state, "access.db")); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, plant := range inUse {
		app, state, defaults := setup(t, "LENS_API_TOKEN_DB='STATE/tokens/api_tokens.db'\n")
		plant(t, app, state)
		why, err := DataInUse(app, defaults)
		if err != nil || why == "" {
			t.Errorf("%s: DataInUse = %q, %v; want in use", name, why, err)
		}
	}
	// Through data and out again: by a second link inside it, or by a
	// link into a folder below it followed by ..; neither opens once data
	// is renamed, so both count although they end outside it.
	app, state, defaults := setup(t, "LENS_API_TOKEN_DB='STATE/tokens/live/api_tokens.db'\n")
	if err := os.Symlink(filepath.Join(app, "data"), filepath.Join(state, "tokens")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(state, "actual"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(state, "actual"), filepath.Join(app, "data", "live")); err != nil {
		t.Fatal(err)
	}
	if why, err := DataInUse(app, defaults); why == "" || err != nil {
		t.Errorf("a path through data and back out: %q, %v", why, err)
	}
	app, state, defaults = setup(t, "LENS_ACCESS_DB='STATE/link/../access.db'\n")
	if err := os.Mkdir(filepath.Join(app, "data", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(app, "data", "sub"), filepath.Join(state, "link")); err != nil {
		t.Fatal(err)
	}
	if why, err := DataInUse(app, defaults); why == "" || err != nil {
		t.Errorf("link/.. through data: %q, %v", why, err)
	}
	// A relative path through data counts too.
	app, _, defaults = setup(t, "LENS_ACCESS_DB='data/../data/x.db'\n")
	if why, _ := DataInUse(app, defaults); why == "" {
		t.Error("a relative path into data is not in use")
	}
	app, state, defaults = setup(t, "LENS_API_TOKEN_DB='STATE/tokens/api_tokens.db'\n")
	if err := os.Mkdir(filepath.Join(state, "tokens"), 0o700); err != nil {
		t.Fatal(err)
	}
	if why, err := DataInUse(app, defaults); why != "" || err != nil {
		t.Errorf("databases in the state directory: %q, %v", why, err)
	}
	if err := os.Remove(filepath.Join(app, "data")); err != nil {
		t.Fatal(err)
	}
	if why, err := DataInUse(app, defaults); why != "" || err != nil {
		t.Errorf("no data folder: %q, %v", why, err)
	}
}

// RetireData moves the legacy data folder into the home's root-only
// .lens-retired once .env names no database in it, so the next purge
// deletes it after 14 days; nothing below data is opened (a link planted in
// it is carried along as a link).
func TestRetireDataMovesDataOnceNothingReadsIt(t *testing.T) {
	app := t.TempDir()
	writeTestFile(t, filepath.Join(app, "data", "access.db"), "old db")
	if err := os.Symlink("/etc/shadow", filepath.Join(app, "data", "evil")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(app, ".env"), "LENS_ACCESS_DB='/var/lib/lens/access.db'\nOPENROUTER_API_KEY='k'\n")
	var out bytes.Buffer
	if err := RetireData(app, "/var/lib/lens", uint32(os.Geteuid()), purgeNow, &out); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(app, "data")) {
		t.Fatal("data is still in the home")
	}
	matches, _ := filepath.Glob(filepath.Join(app, ".lens-retired", "20270120T120000Z-*", "data", "access.db"))
	if len(matches) != 1 {
		t.Fatalf("retired data not found: %v (stdout %s)", matches, &out)
	}
	if target, err := os.Readlink(filepath.Join(filepath.Dir(matches[0]), "evil")); err != nil || target != "/etc/shadow" {
		t.Errorf("the planted link was not carried as a link: %q %v", target, err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(filepath.Join(app, ".lens-retired"), &st); err != nil || st.Mode&0o777 != 0o700 {
		t.Errorf(".lens-retired is not 0700: %o %v", st.Mode&0o777, err)
	}
	// Then a purge 14 days later deletes it, and the link with it.
	o, _, errb := purgeOpts(filepath.Join(app, ".lens-retired"))
	o.Now = purgeNow.Add(RetiredKeep + time.Hour)
	if err := Purge(o); err != nil {
		t.Fatalf("Purge: %v\n%s", err, errb)
	}
	if exists(filepath.Dir(filepath.Dir(matches[0]))) {
		t.Error("the retired data was not purged after 14 days")
	}
	// A second call finds nothing to do.
	if err := RetireData(app, "/var/lib/lens", uint32(os.Geteuid()), purgeNow, &out); err != nil {
		t.Fatal(err)
	}
}

// data stays unless .env provably puts both databases in the state
// directory: a database named in data (relative or absolute), anywhere else
// root cannot judge (a path through a symlink to the home, which the
// service would follow into data), or in a line the readers of .env might
// take differently (a file that does not parse, a value quoted in pieces,
// a bare export, a line not in envline's form).
func TestRetireDataKeepsDataStillInUse(t *testing.T) {
	for _, env := range []string{
		"LENS_ACCESS_DB='data/access.db'\n",
		"LENS_ACCESS_DB=\"/var/lib/lens/access.db\"\nLENS_API_TOKEN_DB=PLACEHOLDER/data/api_tokens.db\n",
		"LENS_ACCESS_DB=PLACEHOLDER/data/sub/../access.db\n",
		"LENS_ACCESS_DB='/srv/lens/data/custom.db'\n",
		"LENS_ACCESS_DB='/var/lib/lens/../../../srv/lens/data/a.db'\n",
		"LENS_ACCESS_DB=\"PLACEHOLDER/data/\"custom.db\n",
		"A='unclosed\nLENS_ACCESS_DB='/var/lib/lens/access.db'\n",
		"LENS_ACCESS_DB='/var/lib/lens/access.db'\nexport LENS_ACCESS_DB\n",
		"LENS_ACCESS_DB=/var/lib/lens/access.db\n",
		"export LENS_ACCESS_DB='/var/lib/lens/access.db'\n",
		"LENS_ACCESS_DB='/var/lib/lens/access.db' # moved\n",
		"# note\rLENS_API_TOKEN_DB=data/api_tokens.db\rexport LENS_API_TOKEN_DB='/var/lib/lens/api_tokens.db'\n",
		"LENS_API_TOKEN_\\\nDB=data/api_tokens.db\n",
		"# a comment \\\nLENS_ACCESS_DB=data/access.db\n",
		"LENS_ACCESS_DB='/var/lib/lens/link/../access.db'\n",
	} {
		app := t.TempDir()
		writeTestFile(t, filepath.Join(app, "data", "access.db"), "live")
		writeTestFile(t, filepath.Join(app, ".env"), strings.ReplaceAll(env, "PLACEHOLDER", app))
		var out bytes.Buffer
		if err := RetireData(app, "/var/lib/lens", uint32(os.Geteuid()), purgeNow, &out); err != nil {
			t.Fatal(err)
		}
		if !exists(filepath.Join(app, "data", "access.db")) {
			t.Errorf(".env %q: data was retired while in use", env)
		}
		if !strings.Contains(out.String(), "kept ") {
			t.Errorf(".env %q: stdout does not say why data was kept: %s", env, &out)
		}
	}
}

// .env in the form lens env set writes, with both databases in the state
// directory and comments that mention them, lets data go.
func TestRetireDataRetiresWhenBothDatabasesAreInTheStateDirectory(t *testing.T) {
	app := t.TempDir()
	writeTestFile(t, filepath.Join(app, "data", "access.db"), "old")
	writeTestFile(t, filepath.Join(app, ".env"), "# LENS_ACCESS_DB used to be data/access.db\n"+
		"LENS_ACCESS_DB='/var/lib/lens/access.db'\r\nLENS_API_TOKEN_DB='/var/lib/lens/tokens/api_tokens.db'\nX='y'\n")
	var out bytes.Buffer
	if err := RetireData(app, "/var/lib/lens/", uint32(os.Geteuid()), purgeNow, &out); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(app, "data")) {
		t.Errorf("data stayed: %s", &out)
	}
}

// A data folder that is a mount point is kept, and the step goes on: like
// every other doubt it must not stop an update. Root only: it mounts a
// tmpfs.
func TestRetireDataKeepsAMountedDataFolder(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to mount")
	}
	app := t.TempDir()
	data := filepath.Join(app, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("tmpfs", data, "tmpfs", 0, ""); err != nil {
		skipUnlessMountRequired(t, err)
	}
	t.Cleanup(func() { _ = unix.Unmount(data, unix.MNT_DETACH) })
	var out bytes.Buffer
	if err := RetireData(app, "/var/lib/lens", uint32(os.Geteuid()), purgeNow, &out); err != nil {
		t.Fatalf("RetireData on a mount point: %v", err)
	}
	if !exists(data) || !strings.Contains(out.String(), "kept "+data+": it is a mount point") {
		t.Errorf("a mounted data folder was not kept: %s", &out)
	}
}

// Without a .env the databases are at their defaults, in the state
// directory, so data goes; a home without data is nothing to do.
func TestRetireDataWithoutEnvOrData(t *testing.T) {
	app := t.TempDir()
	var out bytes.Buffer
	if err := RetireData(app, "/var/lib/lens", uint32(os.Geteuid()), purgeNow, &out); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(app, ".lens-retired")) {
		t.Error("a home without data got a retired folder")
	}
	writeTestFile(t, filepath.Join(app, "data", "access.db"), "x")
	if err := RetireData(app, "/var/lib/lens", uint32(os.Geteuid()), purgeNow, &out); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(app, "data")) {
		t.Error("data stayed although nothing names it")
	}
}

// withStatx makes statx drop the fields in mask and the attribute bits in
// attrs from what it reports, as a kernel or filesystem that cannot
// provide them would.
func withStatx(t *testing.T, mask uint32, attrs uint64) {
	t.Helper()
	prev := statxCall
	t.Cleanup(func() { statxCall = prev })
	statxCall = func(dirfd int, path string, flags, want int, sx *unix.Statx_t) error {
		if err := prev(dirfd, path, flags, want, sx); err != nil {
			return err
		}
		sx.Mask &^= mask
		sx.Attributes_mask &^= attrs
		if mask&unix.STATX_MODE != 0 {
			sx.Mode &= unix.S_IFMT // what a kernel that did not fill the mode leaves: no permission bits
		}
		return nil
	}
}

// The purge decides on a retired tree's type, owner, mode and inode, and on
// whether it is a mount point. A field statx did not return reads as zero
// (root's uid, mode 0), which would pass for a root-only folder, so a tree
// whose statx lacks any of them is left in place, never deleted.
func TestPurgeLeavesWhatStatxCannotDescribe(t *testing.T) {
	for name, c := range map[string]struct {
		mask  uint32
		attrs uint64
	}{
		"no mode":              {mask: unix.STATX_MODE},
		"no owner":             {mask: unix.STATX_UID},
		"no inode":             {mask: unix.STATX_INO},
		"no type":              {mask: unix.STATX_TYPE},
		"no mount-point field": {attrs: unix.STATX_ATTR_MOUNT_ROOT},
	} {
		t.Run(name, func(t *testing.T) {
			base := filepath.Join(t.TempDir(), ".lens-retired")
			mkdirMode(t, base, 0o700)
			old := filepath.Join(base, "20261201T100000Z")
			mkdirMode(t, old, 0o700)
			writeTestFile(t, filepath.Join(old, "lens.legacy", ".env"), "OPENROUTER_API_KEY=x\n")
			withStatx(t, c.mask, c.attrs)
			o, out, errb := purgeOpts(base)
			if err := Purge(o); err == nil {
				t.Errorf("Purge reported nothing left (stdout %s)", out)
			}
			if !exists(filepath.Join(old, "lens.legacy", ".env")) {
				t.Fatalf("the tree was purged although statx could not describe it (stdout %s, stderr %s)", out, errb)
			}
			if !strings.Contains(errb.String(), "left in place") {
				t.Errorf("stderr does not say why: %s", errb)
			}
		})
	}
}

// RetireData renames data/ only once statx says it is not a mount point; a
// statx that cannot say keeps it, as every other doubt does.
func TestRetireDataKeepsDataWhenStatxCannotSayItIsNotAMount(t *testing.T) {
	app := t.TempDir()
	writeTestFile(t, filepath.Join(app, "data", "access.db"), "old db")
	writeTestFile(t, filepath.Join(app, ".env"), "LENS_ACCESS_DB='/var/lib/lens/access.db'\n")
	withStatx(t, 0, unix.STATX_ATTR_MOUNT_ROOT)
	var out bytes.Buffer
	if err := RetireData(app, "/var/lib/lens", uint32(os.Geteuid()), purgeNow, &out); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(app, "data", "access.db")) || !strings.Contains(out.String(), "cannot say whether it is a mount point") {
		t.Fatalf("data was retired without knowing it is not a mount point: %s", &out)
	}
}

// A data link that does not resolve (its target missing, a volume not
// mounted yet) is not "no data folder": a database path may go through it,
// so the service says it is in use and data/ is kept. Nothing at all is
// still no data folder.
func TestDataInUseKeepsADataLinkThatDoesNotResolve(t *testing.T) {
	app := t.TempDir()
	defaults := map[string]string{"LENS_ACCESS_DB": "/var/lib/lens/access.db", "LENS_API_TOKEN_DB": "/var/lib/lens/api_tokens.db"}
	if why, err := DataInUse(app, defaults); why != "" || err != nil {
		t.Fatalf("no data at all: %q, %v", why, err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "not-mounted", "data"), filepath.Join(app, "data")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(app, ".env"), "LENS_ACCESS_DB='"+filepath.Join(app, "data", "access.db")+"'\n")
	if why, err := DataInUse(app, defaults); why == "" || err != nil || !strings.Contains(why, "does not resolve") {
		t.Fatalf("a dangling data link: %q, %v; want it kept", why, err)
	}
}
