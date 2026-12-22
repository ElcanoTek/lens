// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"bytes"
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
		Deletable: func(uid uint32) bool { return uid == euid },
		Stdout:    &out, Stderr: &errb,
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

// A tree the purge cannot empty (here an entry of another owner, neither
// root's nor the service's) is left with the folders above it, reported,
// and the purge fails so the update warns; the rest of it and the other
// trees still go. Root only: the test gives a file another owner.
func TestPurgeLeavesWhatItMayNotDelete(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to give a file another owner")
	}
	root := t.TempDir()
	base := filepath.Join(root, ".lens-retired")
	mkdirMode(t, base, 0o700)
	stuck := filepath.Join(base, "20261201T000000Z")
	foreign := filepath.Join(stuck, "a", "foreign")
	writeTestFile(t, foreign, "x")
	writeTestFile(t, filepath.Join(stuck, "b", "mine"), "x")
	if err := os.Lchown(foreign, 4242, 4242); err != nil {
		t.Fatal(err)
	}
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
	if !exists(foreign) || !exists(stuck) {
		t.Error("the folder with a foreign entry was not left in place")
	}
	if exists(filepath.Join(stuck, "b")) {
		t.Error("the deletable part of the stuck tree was not purged")
	}
	if exists(other) {
		t.Error("the other old tree was not purged")
	}
	if !strings.Contains(errb.String(), "left "+foreign) {
		t.Errorf("stderr does not report the foreign entry: %s", errb)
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
	if err := RetireData(app, uint32(os.Geteuid()), purgeNow, &out); err != nil {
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
	if err := RetireData(app, uint32(os.Geteuid()), purgeNow, &out); err != nil {
		t.Fatal(err)
	}
}

// data stays while .env still names a database in it, relative or
// absolute, for either database.
func TestRetireDataKeepsDataStillInUse(t *testing.T) {
	for _, env := range []string{
		"LENS_ACCESS_DB='data/access.db'\n",
		"LENS_ACCESS_DB=\"/var/lib/lens/access.db\"\nLENS_API_TOKEN_DB=PLACEHOLDER/data/api_tokens.db\n",
		"LENS_ACCESS_DB=PLACEHOLDER/data/sub/../access.db\n",
	} {
		app := t.TempDir()
		writeTestFile(t, filepath.Join(app, "data", "access.db"), "live")
		writeTestFile(t, filepath.Join(app, ".env"), strings.ReplaceAll(env, "PLACEHOLDER", app))
		var out bytes.Buffer
		if err := RetireData(app, uint32(os.Geteuid()), purgeNow, &out); err != nil {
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

// Without a .env the databases are at their defaults, in the state
// directory, so data goes; a home without data is nothing to do.
func TestRetireDataWithoutEnvOrData(t *testing.T) {
	app := t.TempDir()
	var out bytes.Buffer
	if err := RetireData(app, uint32(os.Geteuid()), purgeNow, &out); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(app, ".lens-retired")) {
		t.Error("a home without data got a retired folder")
	}
	writeTestFile(t, filepath.Join(app, "data", "access.db"), "x")
	if err := RetireData(app, uint32(os.Geteuid()), purgeNow, &out); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(app, "data")) {
		t.Error("data stayed although nothing names it")
	}
}
