// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package trust

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// fakeRoot builds a tree under a temp dir that stands in for /, owned by the
// test user, who plays root: /opt (0755), /opt/lens (0755), /opt/lens/.env
// (0640) and /opt/lens/releases/r1/bin/lens (0755).
func fakeRoot(t *testing.T) (checker, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"opt", "opt/lens", "opt/lens/releases", "opt/lens/releases/r1", "opt/lens/releases/r1/bin"} {
		mkdir(t, filepath.Join(root, d), 0o755)
	}
	writeFile(t, filepath.Join(root, "opt/lens/.env"), 0o640)
	writeFile(t, filepath.Join(root, "opt/lens/releases/r1/bin/lens"), 0o755)
	return checker{root: root, rootUID: uint32(os.Getuid())}, root
}

func mkdir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(path, mode); err != nil {
		t.Fatal(err)
	}
	// Mkdir is subject to the umask; the tests need the exact mode.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

// requireUntrusted fails unless err reports component as the untrusted one,
// for a reason containing reason.
func requireUntrusted(t *testing.T, err error, component, reason string) *UntrustedError {
	t.Helper()
	var ue *UntrustedError
	if !errors.As(err, &ue) {
		t.Fatalf("got %v, want untrusted %q", err, component)
	}
	if ue.Component != component || !strings.Contains(ue.Reason, reason) {
		t.Fatalf("got component %q reason %q, want %q containing %q (%v)", ue.Component, ue.Reason, component, reason, err)
	}
	return ue
}

func TestRootOwnedClosedTreeIsTrusted(t *testing.T) {
	c, root := fakeRoot(t)
	// A root symlink inside a trusted directory is followed: current ->
	// releases/r1 and bin -> current/bin, as the release layout has them.
	symlink(t, "releases/r1", filepath.Join(root, "opt/lens/current"))
	symlink(t, "/opt/lens/current/bin", filepath.Join(root, "opt/lens/bin"))
	for _, p := range []string{
		"/", "/opt", "/opt/lens", "/opt/lens/", "/opt/lens/.env",
		"/opt/lens/releases/r1/bin/lens", "/opt/lens/current", "/opt/lens/bin/lens",
		"/opt/lens/releases/../.env", "/opt//lens/./.env",
	} {
		if err := c.check(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

// A parent the service account can write through its group (root:lens 0775,
// say) lets it rename the next component away and plant its own.
func TestGroupWritableParentIsUntrusted(t *testing.T) {
	c, root := fakeRoot(t)
	if err := os.Chmod(filepath.Join(root, "opt"), 0o775); err != nil {
		t.Fatal(err)
	}
	requireUntrusted(t, c.check("/opt/lens/.env"), "/opt", "writable by its group or others (mode 0775)")
}

// Write for others, without the sticky bit, is the same hole for everyone.
func TestNonStickyParentTheServiceCanWriteIsUntrusted(t *testing.T) {
	c, root := fakeRoot(t)
	if err := os.Chmod(filepath.Join(root, "opt/lens"), 0o757); err != nil {
		t.Fatal(err)
	}
	requireUntrusted(t, c.check("/opt/lens/releases/r1/bin/lens"), "/opt/lens", "mode 0757")
}

// The sticky bit stops others renaming root's entries, but not planting new
// names: a /tmp-like directory is never in T.
func TestStickyWorldWritableParentIsUntrusted(t *testing.T) {
	c, root := fakeRoot(t)
	mkdir(t, filepath.Join(root, "tmp"), 0o777|os.ModeSticky)
	if err := os.Chmod(filepath.Join(root, "tmp"), 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "tmp/root-file"), 0o644)
	requireUntrusted(t, c.check("/tmp/root-file"), "/tmp", "writable by its group or others")
}

func TestGroupWritableLeafIsUntrusted(t *testing.T) {
	c, root := fakeRoot(t)
	if err := os.Chmod(filepath.Join(root, "opt/lens/.env"), 0o660); err != nil {
		t.Fatal(err)
	}
	requireUntrusted(t, c.check("/opt/lens/.env"), "/opt/lens/.env", "mode 0660")
}

// posixACL encodes a POSIX access/default ACL as the kernel stores it in the
// system.posix_acl_* attributes: version 2, then (tag, perm, id) entries,
// sorted by tag. The mask is r-x, so the mode bits stay 0755 and only the
// ACL itself can make the path untrusted.
func posixACL(namedUID uint32) []byte {
	const undefined = 0xffffffff
	entries := []struct {
		tag, perm uint16
		id        uint32
	}{
		{0x01, 7, undefined}, // ACL_USER_OBJ rwx
		{0x02, 7, namedUID},  // ACL_USER rwx: what the service would be given
		{0x04, 5, undefined}, // ACL_GROUP_OBJ r-x
		{0x10, 5, undefined}, // ACL_MASK r-x
		{0x20, 5, undefined}, // ACL_OTHER r-x
	}
	buf := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range entries {
		buf = binary.LittleEndian.AppendUint16(buf, e.tag)
		buf = binary.LittleEndian.AppendUint16(buf, e.perm)
		buf = binary.LittleEndian.AppendUint32(buf, e.id)
	}
	return buf
}

func setACL(t *testing.T, path, attr string) {
	t.Helper()
	// Fail, not skip, when the fixture cannot be built: a skipped security
	// test reads as a pass.
	if err := syscall.Setxattr(path, attr, posixACL(65534), 0); err != nil {
		t.Fatalf("setxattr %s on %s (does the test filesystem support POSIX ACLs?): %v", attr, path, err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		t.Fatalf("fixture: the ACL made %s writable in its mode bits (%v), so the test would not isolate the ACL", path, fi.Mode())
	}
}

func TestACLIsUntrusted(t *testing.T) {
	c, root := fakeRoot(t)
	setACL(t, filepath.Join(root, "opt/lens"), "system.posix_acl_access")
	requireUntrusted(t, c.check("/opt/lens/.env"), "/opt/lens", "has an ACL (system.posix_acl_access)")
}

// A default ACL hands its entries to everything root later creates there.
func TestDefaultACLIsUntrusted(t *testing.T) {
	c, root := fakeRoot(t)
	setACL(t, filepath.Join(root, "opt"), "system.posix_acl_default")
	requireUntrusted(t, c.check("/opt/lens"), "/opt", "has an ACL (system.posix_acl_default)")
}

// A root symlink is followed, and its target must be trusted too.
func TestSymlinkToAnUntrustedTargetIsUntrusted(t *testing.T) {
	c, root := fakeRoot(t)
	mkdir(t, filepath.Join(root, "srv"), 0o775)
	writeFile(t, filepath.Join(root, "srv/lens"), 0o755)
	symlink(t, "../../srv/lens", filepath.Join(root, "opt/lens/planted"))
	requireUntrusted(t, c.check("/opt/lens/planted"), "/srv", "mode 0775")
}

func TestErrorsMeanUntrusted(t *testing.T) {
	c, root := fakeRoot(t)
	symlink(t, "loop", filepath.Join(root, "opt/lens/loop"))
	if err := syscall.Mkfifo(filepath.Join(root, "opt/lens/fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	mkdir(t, filepath.Join(root, "opt/sealed"), 0o755)
	writeFile(t, filepath.Join(root, "opt/sealed/file"), 0o644)
	if err := os.Chmod(filepath.Join(root, "opt/sealed"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "opt/sealed"), 0o755) })

	cases := []struct {
		path, component string
		want            error
	}{
		{"/opt/lens/missing", "/opt/lens/missing", syscall.ENOENT},
		{"/opt/lens/loop", "/opt/lens/loop", syscall.ELOOP},
		{"/opt/lens/.env/x", "/opt/lens/.env", syscall.ENOTDIR},
		{"/opt/lens/.env/", "/opt/lens/.env", syscall.ENOTDIR},
		{"/opt/lens/fifo", "/opt/lens/fifo", nil},
		{"opt/lens/.env", "opt/lens/.env", nil},
	}
	if os.Geteuid() != 0 { // root reads through a 0000 directory
		cases = append(cases, struct {
			path, component string
			want            error
		}{"/opt/sealed/file", "/opt/sealed/file", syscall.EACCES})
	}
	for _, tc := range cases {
		ue := requireUntrusted(t, c.check(tc.path), tc.component, "")
		if tc.want != nil && !errors.Is(ue, tc.want) {
			t.Errorf("%s: %v, want %v", tc.path, ue, tc.want)
		}
	}
}

// The real check (no test root) refuses anything under the shared temp
// directory, whoever runs it.
func TestTempDirIsUntrusted(t *testing.T) {
	dir := t.TempDir()
	if err := Check(dir); err == nil {
		t.Fatalf("%s is trusted", dir)
	}
}

// requireRoot skips the tests that need to chown to another uid. CI runs
// them as root (tests.yml, the go job's root step).
func requireRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root to make files another uid owns; CI runs this as root")
	}
}

// rootFakeRoot is fakeRoot as real root: uid 0 owns the tree.
func rootFakeRoot(t *testing.T) (checker, string) {
	t.Helper()
	requireRoot(t)
	c, root := fakeRoot(t)
	c.rootUID = 0
	if err := c.check("/opt/lens/.env"); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	return c, root
}

// The service account owning a symlink can point it anywhere at any time.
func TestRootNonRootSymlinkComponentIsUntrusted(t *testing.T) {
	c, root := rootFakeRoot(t)
	link := filepath.Join(root, "opt/lens/current")
	symlink(t, "releases/r1", link)
	if err := os.Lchown(link, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	requireUntrusted(t, c.check("/opt/lens/current/bin/lens"), "/opt/lens/current", "symlink owned by uid 65534")
}

func TestRootNonRootDirectoryAndFileAreUntrusted(t *testing.T) {
	c, root := rootFakeRoot(t)
	if err := os.Chown(filepath.Join(root, "opt/lens/releases"), 65534, 65534); err != nil {
		t.Fatal(err)
	}
	requireUntrusted(t, c.check("/opt/lens/releases/r1/bin/lens"), "/opt/lens/releases", "owned by uid 65534")
	if err := os.Chown(filepath.Join(root, "opt/lens/.env"), 65534, 0); err != nil {
		t.Fatal(err)
	}
	requireUntrusted(t, c.check("/opt/lens/.env"), "/opt/lens/.env", "owned by uid 65534")
}

// root:<service group> 0775 is the service account's to write, whatever its
// groups are.
func TestRootServiceGroupWritableParentIsUntrusted(t *testing.T) {
	c, root := rootFakeRoot(t)
	dir := filepath.Join(root, "opt/lens")
	if err := os.Chown(dir, 0, 65534); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	requireUntrusted(t, c.check("/opt/lens/.env"), "/opt/lens", "mode 0775")
}

// fakeCheckout adds a source checkout to fakeRoot's tree: /opt/lens-src
// (0700) with tracked files, a tracked symlink, and a .git holding config,
// info/attributes and an object.
func fakeCheckout(t *testing.T) (checker, string) {
	t.Helper()
	c, root := fakeRoot(t)
	src := filepath.Join(root, "opt/lens-src")
	mkdir(t, src, 0o700)
	for _, d := range []string{"scripts", ".git", ".git/info", ".git/objects", ".git/objects/ab"} {
		mkdir(t, filepath.Join(src, d), 0o755)
	}
	writeFile(t, filepath.Join(src, "scripts/update.sh"), 0o755)
	writeFile(t, filepath.Join(src, ".git/config"), 0o644)
	writeFile(t, filepath.Join(src, ".git/info/attributes"), 0o644)
	writeFile(t, filepath.Join(src, ".git/objects/ab/cdef"), 0o444)
	symlink(t, "scripts/update.sh", filepath.Join(src, "update"))
	if err := c.checkTree("/opt/lens-src"); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	return c, src
}

func TestTreeCheckRefusesWhatTheServiceCouldChangeBelow(t *testing.T) {
	cases := []struct {
		name      string
		plant     func(t *testing.T, src string)
		component string
		reason    string
	}{
		{"group-writable file deep inside", func(_ *testing.T, src string) {
			_ = os.Chmod(filepath.Join(src, ".git/objects/ab/cdef"), 0o664)
		}, "/opt/lens-src/.git/objects/ab/cdef", "mode 0664"},
		{"other-writable directory", func(_ *testing.T, src string) {
			_ = os.Chmod(filepath.Join(src, "scripts"), 0o757)
		}, "/opt/lens-src/scripts", "mode 0757"},
		{"symlink inside .git", func(t *testing.T, src string) {
			symlink(t, "/srv/lens-config", filepath.Join(src, ".git/info/exclude"))
		}, "/opt/lens-src/.git/info/exclude", "symlink inside .git"},
		{"ACL on a file", func(t *testing.T, src string) {
			setACL(t, filepath.Join(src, ".git/config"), "system.posix_acl_access")
		}, "/opt/lens-src/.git/config", "has an ACL"},
		{"FIFO", func(t *testing.T, src string) {
			if err := syscall.Mkfifo(filepath.Join(src, "scripts/fifo"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "/opt/lens-src/scripts/fifo", "not a directory, regular file or symlink"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, src := fakeCheckout(t)
			tc.plant(t, src)
			requireUntrusted(t, c.checkTree("/opt/lens-src"), tc.component, tc.reason)
			if err := c.check("/opt/lens-src"); err != nil {
				t.Fatalf("the path alone should still pass: %v", err)
			}
		})
	}
}

// The tree check starts with the path check: a trusted tree under an
// untrusted parent is untrusted.
func TestTreeCheckChecksThePathFirst(t *testing.T) {
	c, src := fakeCheckout(t)
	if err := os.Chmod(filepath.Dir(src), 0o775); err != nil {
		t.Fatal(err)
	}
	requireUntrusted(t, c.checkTree("/opt/lens-src"), "/opt", "mode 0775")
}

// A checkout whose files the service owns is refused whatever its config
// says: that is what keeps root's git from running a filter, credential
// helper or any other program a planted .git/config names.
func TestRootTreeCheckRefusesAServiceOwnedGitConfig(t *testing.T) {
	requireRoot(t)
	c, src := fakeCheckout(t)
	c.rootUID = 0
	if err := c.checkTree("/opt/lens-src"); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	if err := os.Chown(filepath.Join(src, ".git/config"), 65534, 65534); err != nil {
		t.Fatal(err)
	}
	requireUntrusted(t, c.checkTree("/opt/lens-src"), "/opt/lens-src/.git/config", "owned by uid 65534")
}

func TestRootTreeCheckRefusesAServiceOwnedSymlink(t *testing.T) {
	requireRoot(t)
	c, src := fakeCheckout(t)
	c.rootUID = 0
	if err := os.Lchown(filepath.Join(src, "update"), 65534, 65534); err != nil {
		t.Fatal(err)
	}
	requireUntrusted(t, c.checkTree("/opt/lens-src"), "/opt/lens-src/update", "symlink owned by uid 65534")
}

// A regular file passes the tree check when it passes the path check.
func TestTreeCheckOfAFile(t *testing.T) {
	c, _ := fakeCheckout(t)
	if err := c.checkTree("/opt/lens-src/scripts/update.sh"); err != nil {
		t.Fatal(err)
	}
}
