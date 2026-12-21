// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package trust

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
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
			_ = os.Chmod(filepath.Join(src, ".git/objects"), 0o757)
		}, "/opt/lens-src/.git/objects", "mode 0757"},
		{"symlink inside .git", func(t *testing.T, src string) {
			symlink(t, "/srv/lens-config", filepath.Join(src, ".git/info/exclude"))
		}, "/opt/lens-src/.git/info/exclude", "symlink inside .git"},
		{"ACL on a file", func(t *testing.T, src string) {
			setACL(t, filepath.Join(src, ".git/config"), "system.posix_acl_access")
		}, "/opt/lens-src/.git/config", "has an ACL"},
		{".git as a symlink", func(t *testing.T, src string) {
			_ = os.RemoveAll(filepath.Join(src, ".git"))
			symlink(t, "/opt/lens/releases", filepath.Join(src, ".git"))
		}, "/opt/lens-src/.git", "not a directory"},
		{".git as a gitfile", func(t *testing.T, src string) {
			_ = os.RemoveAll(filepath.Join(src, ".git"))
			writeFile(t, filepath.Join(src, ".git"), 0o644)
		}, "/opt/lens-src/.git", "not a directory"},
		{"a nested .git file", func(t *testing.T, src string) {
			writeFile(t, filepath.Join(src, "scripts/.git"), 0o644)
		}, "/opt/lens-src/scripts/.git", "not a directory"},
		{"symlink to an absolute path outside the tree", func(t *testing.T, src string) {
			symlink(t, "/opt/lens/.env", filepath.Join(src, "scripts/Makefile"))
		}, "/opt/lens-src/scripts/Makefile", "out of the tree"},
		{"symlink up out of the tree", func(t *testing.T, src string) {
			symlink(t, "../../lens/.env", filepath.Join(src, "scripts/Makefile"))
		}, "/opt/lens-src/scripts/Makefile", "out of the tree"},
		{"symlink whose target is writable by others", func(t *testing.T, src string) {
			mkdir(t, filepath.Join(filepath.Dir(src), "drop"), 0o777)
			writeFile(t, filepath.Join(filepath.Dir(src), "drop/x.go"), 0o644)
			symlink(t, "/opt/drop/x.go", filepath.Join(src, "scripts/x.go"))
		}, "/opt/lens-src/scripts/x.go", "target is not root-trusted"},
		{"symlink that leaves the tree through another link's ..", func(t *testing.T, src string) {
			// up -> ".." is inside the tree (it names /opt/lens-src), and
			// "up/../lens/.env" cleans lexically to scripts/lens/.env,
			// inside it too; the kernel resolves it to /opt/lens/.env.
			symlink(t, "..", filepath.Join(src, "scripts/up"))
			symlink(t, "up/../lens/.env", filepath.Join(src, "scripts/env"))
		}, "/opt/lens-src/scripts/env", "out of the tree"},
		{"dangling symlink", func(t *testing.T, src string) {
			symlink(t, "missing", filepath.Join(src, "scripts/gone"))
		}, "/opt/lens-src/scripts/gone", "target is not root-trusted"},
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

// A link that stays inside the tree, through other links too, is fine.
func TestTreeCheckAcceptsLinksThatStayInside(t *testing.T) {
	c, src := fakeCheckout(t)
	symlink(t, "..", filepath.Join(src, "scripts/up"))
	symlink(t, "up/update", filepath.Join(src, "scripts/again"))
	symlink(t, "/opt/lens-src/scripts/update.sh", filepath.Join(src, "abs"))
	if err := c.checkTree("/opt/lens-src"); err != nil {
		t.Fatal(err)
	}
}

// Checking a directory inside .git applies the .git rules to it.
func TestTreeCheckBelowGitRefusesSymlinks(t *testing.T) {
	c, src := fakeCheckout(t)
	symlink(t, "../config", filepath.Join(src, ".git/info/exclude"))
	requireUntrusted(t, c.checkTree("/opt/lens-src/.git/info"), "/opt/lens-src/.git/info/exclude", "symlink inside .git")
}

// The .git rules hold on the path the tree check starts from, not only
// below it: a .git gitfile, a .git symlink, or a symlink inside .git on the
// way down is refused, even when what it leads to would pass.
func TestTreeCheckAppliesGitRulesToItsOwnPath(t *testing.T) {
	cases := []struct {
		name, start string
		plant       func(t *testing.T, root, src string)
		component   string
		reason      string
	}{
		{".git as a gitfile, checked itself", "/opt/lens-src/.git", func(t *testing.T, _, src string) {
			_ = os.RemoveAll(filepath.Join(src, ".git"))
			writeFile(t, filepath.Join(src, ".git"), 0o644)
		}, "/opt/lens-src/.git", "not a directory"},
		{".git as a symlink to a trusted directory, checked below", "/opt/lens-src/.git/info", func(t *testing.T, root, src string) {
			if err := os.Rename(filepath.Join(src, ".git"), filepath.Join(root, "opt/other")); err != nil {
				t.Fatal(err)
			}
			symlink(t, "../other", filepath.Join(src, ".git"))
		}, "/opt/lens-src/.git", "not a directory"},
		{".git/info as a symlink, checked through it", "/opt/lens-src/.git/info", func(t *testing.T, root, src string) {
			if err := os.Rename(filepath.Join(src, ".git/info"), filepath.Join(root, "opt/other")); err != nil {
				t.Fatal(err)
			}
			symlink(t, "/opt/other", filepath.Join(src, ".git/info"))
		}, "/opt/lens-src/.git/info", "symlink inside .git"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, src := fakeCheckout(t)
			root := c.root
			tc.plant(t, root, src)
			requireUntrusted(t, c.checkTree(tc.start), tc.component, tc.reason)
		})
	}
}

// Files inside .git that point git at another repository (its config, its
// objects) would make the walk check one repository while git reads
// another, so they are refused whatever they name.
func TestTreeCheckRefusesGitPointersOutOfTheRepository(t *testing.T) {
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name      string
		plant     func(t *testing.T, src string)
		component string
		reason    string
	}{
		{"commondir", func(t *testing.T, src string) {
			write(t, filepath.Join(src, ".git/commondir"), "/var/lib/lens/git\n")
		}, "/opt/lens-src/.git/commondir", "another repository"},
		{"a worktree's commondir", func(t *testing.T, src string) {
			mkdir(t, filepath.Join(src, ".git/worktrees"), 0o755)
			mkdir(t, filepath.Join(src, ".git/worktrees/w"), 0o755)
			write(t, filepath.Join(src, ".git/worktrees/w/commondir"), "../..\n")
		}, "/opt/lens-src/.git/worktrees/w/commondir", "another repository"},
		{"objects/info/alternates", func(t *testing.T, src string) {
			mkdir(t, filepath.Join(src, ".git/objects/info"), 0o755)
			write(t, filepath.Join(src, ".git/objects/info/alternates"), "/var/lib/lens/objects\n")
		}, "/opt/lens-src/.git/objects/info/alternates", "another repository"},
		{"objects/info/http-alternates", func(t *testing.T, src string) {
			mkdir(t, filepath.Join(src, ".git/objects/info"), 0o755)
			write(t, filepath.Join(src, ".git/objects/info/http-alternates"), "https://example.invalid/objects\n")
		}, "/opt/lens-src/.git/objects/info/http-alternates", "another repository"},
		{"config [include]", func(t *testing.T, src string) {
			write(t, filepath.Join(src, ".git/config"), "[core]\n\tbare = false\n[include]\n\tpath = /var/lib/lens/gitconfig\n")
		}, "/opt/lens-src/.git/config", "includes another file"},
		{"config [includeIf]", func(t *testing.T, src string) {
			write(t, filepath.Join(src, ".git/config"), "[core]\n  [IncludeIf \"gitdir:/opt/\"]\n    path = /var/lib/lens/gitconfig\n")
		}, "/opt/lens-src/.git/config", "includes another file"},
		{"config [include] after other text on the line", func(t *testing.T, src string) {
			write(t, filepath.Join(src, ".git/config"), "[core] bare = false\n[remote \"o\"] url = x ; [include]\n[include] path = /var/lib/lens/gitconfig\n")
		}, "/opt/lens-src/.git/config", "includes another file"},
		// A '#' or ';' inside a quoted subsection name is not a comment,
		// and git reads a second section header on the same line.
		{"config [include] after a quoted '#' on the same line", func(t *testing.T, src string) {
			write(t, filepath.Join(src, ".git/config"), "[core]\n\tbare = false\n[foo \"#\"][include]\n\tpath = /var/lib/lens/gitconfig\n")
		}, "/opt/lens-src/.git/config", "includes another file"},
		{"config [include] after a quoted ';' on the same line", func(t *testing.T, src string) {
			write(t, filepath.Join(src, ".git/config"), "[foo \";\"] [include]\n\tpath = /var/lib/lens/gitconfig\n")
		}, "/opt/lens-src/.git/config", "includes another file"},
		{"config [InClUdE] in mixed case after a quoted '#'", func(t *testing.T, src string) {
			write(t, filepath.Join(src, ".git/config"), "[foo \"#\"][InClUdE]\n\tpath = /var/lib/lens/gitconfig\n")
		}, "/opt/lens-src/.git/config", "includes another file"},
		{"config [includeIf] after a quoted ';'", func(t *testing.T, src string) {
			write(t, filepath.Join(src, ".git/config"), "[foo \";\"][includeIf \"gitdir:/\"]\n\tpath = /var/lib/lens/gitconfig\n")
		}, "/opt/lens-src/.git/config", "includes another file"},
		{"a worktree's config.worktree [include]", func(t *testing.T, src string) {
			write(t, filepath.Join(src, ".git/config.worktree"), "[a \"#\"][include]\npath = /var/lib/lens/gitconfig\n")
		}, "/opt/lens-src/.git/config.worktree", "includes another file"},
		// What git cannot parse, the check cannot vouch for.
		{"config git cannot parse", func(t *testing.T, src string) {
			write(t, filepath.Join(src, ".git/config"), "[core\n\tbare = false\n")
		}, "/opt/lens-src/.git/config", "git cannot parse"},
		{"oversized config", func(t *testing.T, src string) {
			write(t, filepath.Join(src, ".git/config"), strings.Repeat("#", 2<<20))
		}, "/opt/lens-src/.git/config", "too large"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, src := fakeCheckout(t)
			tc.plant(t, src)
			requireUntrusted(t, c.checkTree("/opt/lens-src"), tc.component, tc.reason)
		})
	}
}

// The config's verdict comes from git; without a git to ask, a config is
// refused rather than taken on trust.
func TestTreeCheckRefusesAConfigWhenGitIsMissing(t *testing.T) {
	c, src := fakeCheckout(t)
	if err := os.WriteFile(filepath.Join(src, ".git/config"), []byte("[core]\n\tbare = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := gitPath
	gitPath = t.TempDir()
	t.Cleanup(func() { gitPath = old })
	requireUntrusted(t, c.checkTree("/opt/lens-src"), "/opt/lens-src/.git/config", "git cannot parse")
}

// The same files are refused when the tree check is asked about them
// directly, not only when a walk reaches them.
func TestTreeCheckRefusesGitPointersNamedDirectly(t *testing.T) {
	c, src := fakeCheckout(t)
	mkdir(t, filepath.Join(src, ".git/objects/info"), 0o755)
	for rel, content := range map[string]string{
		".git/commondir":               "/var/lib/lens/git\n",
		".git/objects/info/alternates": "/var/lib/lens/objects\n",
		".git/config":                  "[include]\n\tpath = /var/lib/lens/gitconfig\n",
	} {
		if err := os.WriteFile(filepath.Join(src, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for rel, reason := range map[string]string{
		".git/commondir":               "commondir",
		".git/objects/info/alternates": "alternates",
		".git/config":                  "includes another file",
	} {
		requireUntrusted(t, c.checkTree("/opt/lens-src/"+rel), "/opt/lens-src/"+rel, reason)
	}
	// A regular file outside .git named like one is an ordinary file.
	writeFile(t, filepath.Join(src, "scripts/commondir"), 0o644)
	if err := c.checkTree("/opt/lens-src/scripts/commondir"); err != nil {
		t.Fatal(err)
	}
}

// A clone's own config (no include) passes, and so does a file named
// commondir or alternates outside .git.
func TestTreeCheckAcceptsAPlainGitConfig(t *testing.T) {
	c, src := fakeCheckout(t)
	config := "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[remote \"origin\"]\n\turl = https://github.com/ElcanoTek/lens.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n# [include] in a comment names nothing\n"
	if err := os.WriteFile(filepath.Join(src, ".git/config"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(src, "scripts/commondir"), 0o644)
	writeFile(t, filepath.Join(src, "scripts/alternates"), 0o644)
	if err := c.checkTree("/opt/lens-src"); err != nil {
		t.Fatal(err)
	}
}

// A regular file passes the tree check when it passes the path check.
func TestTreeCheckOfAFile(t *testing.T) {
	c, _ := fakeCheckout(t)
	if err := c.checkTree("/opt/lens-src/scripts/update.sh"); err != nil {
		t.Fatal(err)
	}
}

// fuseAt makes c report a FUSE filesystem for the inode at path (and for
// nothing else), as the kernel does for a mount there.
func fuseAt(t *testing.T, c *checker, path string) {
	t.Helper()
	var want unix.Stat_t
	if err := unix.Stat(path, &want); err != nil {
		t.Fatal(err)
	}
	c.fstatfs = func(fd int, buf *unix.Statfs_t) error {
		if err := unix.Fstatfs(fd, buf); err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Dev == want.Dev && st.Ino == want.Ino {
			buf.Type = fuseSuperMagic
		}
		return nil
	}
}

// FUSE reports whatever owner and mode its daemon likes, so a root 0755
// directory on it is still untrusted, and so is everything through it.
// TestRootRealFUSEMountIsUntrusted mounts a real one where it can.
func TestFUSEIsUntrusted(t *testing.T) {
	c, root := fakeRoot(t)
	fuseAt(t, &c, filepath.Join(root, "opt/lens/releases"))
	requireUntrusted(t, c.check("/opt/lens/releases"), "/opt/lens/releases", "FUSE")
	requireUntrusted(t, c.check("/opt/lens/releases/r1/bin/lens"), "/opt/lens/releases", "FUSE")
	requireUntrusted(t, c.checkTree("/opt/lens"), "/opt/lens/releases", "FUSE")
	if err := c.check("/opt/lens/.env"); err != nil {
		t.Fatalf("a path beside the mount: %v", err)
	}
}

// The FUSE answer comes from the descriptor the walk holds, not a second
// lookup of the path: the query sees the same inode the owner check saw.
func TestFUSEIsAskedOfTheCheckedDescriptor(t *testing.T) {
	c, root := fakeRoot(t)
	var asked []uint64
	c.fstatfs = func(fd int, buf *unix.Statfs_t) error {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		asked = append(asked, st.Ino)
		return unix.Fstatfs(fd, buf)
	}
	if err := c.check("/opt/lens/.env"); err != nil {
		t.Fatal(err)
	}
	components := []string{"", "opt", "opt/lens", "opt/lens/.env"}
	want := make([]uint64, 0, len(components))
	for _, p := range components {
		var st unix.Stat_t
		if err := unix.Stat(filepath.Join(root, p), &st); err != nil {
			t.Fatal(err)
		}
		want = append(want, st.Ino)
	}
	if fmt.Sprint(asked) != fmt.Sprint(want) {
		t.Fatalf("filesystem asked of inodes %v, want %v", asked, want)
	}
}

// A real FUSE mount, where the host lets this test make one (root and
// fuse-overlayfs; CI's root step installs it).
//
// It skips only on a host without FUSE (no fuse-overlayfs, or no /dev/fuse
// to open), and not even then under LENS_TEST_REQUIRE_FUSE=1, which CI's
// root step sets. Where FUSE is there, a mount that fails fails the test.
func TestRootRealFUSEMountIsUntrusted(t *testing.T) {
	requireRoot(t)
	noFUSE := func(why string, err error) {
		t.Helper()
		if os.Getenv("LENS_TEST_REQUIRE_FUSE") == "1" {
			t.Fatalf("%s (LENS_TEST_REQUIRE_FUSE=1): %v", why, err)
		}
		t.Skipf("%s: %v", why, err)
	}
	bin, err := exec.LookPath("fuse-overlayfs")
	if err != nil {
		noFUSE("fuse-overlayfs is not installed", err)
	}
	dev, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if err != nil {
		noFUSE("this host has no /dev/fuse to open", err)
	}
	_ = dev.Close()
	c, root := rootFakeRoot(t)
	for _, d := range []string{"lower", "upper", "work", "mnt"} {
		mkdir(t, filepath.Join(root, "opt", d), 0o755)
	}
	mnt := filepath.Join(root, "opt/mnt")
	o := "lowerdir=" + filepath.Join(root, "opt/lower") + ",upperdir=" + filepath.Join(root, "opt/upper") + ",workdir=" + filepath.Join(root, "opt/work")
	if out, err := exec.Command(bin, "-o", o, mnt).CombinedOutput(); err != nil {
		t.Fatalf("mount: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = unix.Unmount(mnt, unix.MNT_DETACH) })
	requireUntrusted(t, c.check("/opt/mnt"), "/opt/mnt", "FUSE")
}

// fsAt makes c report filesystem magic for the inode at path (and the real
// answer for everything else), as the kernel does for a mount there.
func fsAt(t *testing.T, c *checker, path string, magic int64) {
	t.Helper()
	var want unix.Stat_t
	if err := unix.Stat(path, &want); err != nil {
		t.Fatal(err)
	}
	c.fstatfs = func(fd int, buf *unix.Statfs_t) error {
		if err := unix.Fstatfs(fd, buf); err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Dev == want.Dev && st.Ino == want.Ino {
			buf.Type = magic
		}
		return nil
	}
}

// procfs's magic links (/proc/self/fd/N, /proc/<pid>/root, ...) open the
// descriptor's own file, which readlink's text does not name: the walk
// would check one file while root opened another. Nothing on procfs is
// trusted, so no path through /proc is.
func TestProcfsIsUntrusted(t *testing.T) {
	c, root := fakeRoot(t)
	fsAt(t, &c, filepath.Join(root, "opt/lens/releases"), procSuperMagic)
	requireUntrusted(t, c.check("/opt/lens/releases/r1/bin/lens"), "/opt/lens/releases", "procfs")
	requireUntrusted(t, c.checkTree("/opt/lens"), "/opt/lens/releases", "procfs")
}

// The real /proc, reached directly or through /dev/stdin (a devtmpfs
// symlink to /proc/self/fd/0), is refused at /proc itself, whoever runs
// the check: /proc is root's and mode 0555, so only its filesystem tells.
func TestRealProcPathsAreUntrusted(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "fd")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, p := range []string{"/proc", "/proc/self/fd/" + fmt.Sprint(f.Fd()), "/dev/stdin", "/dev/fd/0"} {
		requireUntrusted(t, Check(p), "/proc", "procfs")
	}
}

// TestGitConfigNamesRunsTheSystemGit: the git that parses a checkout's
// config as root is found in the fixed system folders, never through the
// PATH the trust check was started with.
func TestGitConfigNamesRunsTheSystemGit(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\necho planted > "+ran+"\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	names, err := gitConfigNames([]byte("[core]\n\tbare = false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("a git from the caller's PATH parsed the config")
	}
	if len(names) != 1 || names[0] != "core.bare" {
		t.Fatalf("names = %q", names)
	}
}

// TestSystemGitReportsAFolderItCannotRead: only a folder without git is
// passed over; one that cannot be read is an error, not "no git here".
func TestSystemGitReportsAFolderItCannotRead(t *testing.T) {
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	old := gitPath
	gitPath = t.TempDir() + ":" + notDir
	t.Cleanup(func() { gitPath = old })
	if _, err := systemGit(); err == nil || !strings.Contains(err.Error(), "looking for git") {
		t.Fatalf("systemGit = %v, want the unreadable folder reported", err)
	}
}
