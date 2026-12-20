// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package submit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ElcanoTek/lens/internal/runner"
	"github.com/ElcanoTek/lens/internal/trust"
)

func TestCallerIsTheSudoUserOnlyWhenSudoRanLensSubmit(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "lens")
	mustWrite(t, exe, "binary", 0o755)
	lookup := func(uid string) (runner.Account, error) {
		if uid != "1000" {
			return runner.Account{}, errors.New("unknown uid")
		}
		return runner.Account{Name: "op", UID: 1000, GID: 1000, Groups: []uint32{1000, 10}}, nil
	}
	link := filepath.Join(t.TempDir(), "lens")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		uid  uint32
	}{
		{"sudo lens submit", map[string]string{"SUDO_UID": "1000", "SUDO_COMMAND": exe + " submit /home/op/sites.csv"}, 1000},
		{"the CLI's own sudo re-run", map[string]string{"SUDO_UID": "1000", "SUDO_COMMAND": exe + " submit /home/op/sites.csv --ctv"}, 1000},
		{"sudo -i root shell", map[string]string{"SUDO_UID": "1000", "SUDO_COMMAND": "/bin/bash"}, 0},
		{"sudo -s root shell", map[string]string{"SUDO_UID": "1000", "SUDO_COMMAND": "/bin/bash -c lens submit x"}, 0},
		{"plain root login", map[string]string{}, 0},
		{"SUDO_COMMAND without SUDO_UID", map[string]string{"SUDO_COMMAND": exe + " submit x"}, 0},
	} {
		getenv := func(k string) string { return tc.env[k] }
		got, err := callerOf(realSudo(getenv, lookup), exe)
		if err != nil || got.UID != tc.uid {
			t.Errorf("%s: caller %+v, err %v, want uid %d", tc.name, got, err, tc.uid)
		}
	}
	// A path that resolves to the binary counts as the binary.
	if got, err := callerOf(realSudo(func(k string) string {
		return map[string]string{"SUDO_UID": "1000", "SUDO_COMMAND": link + " submit x"}[k]
	}, lookup), exe); err != nil || got.UID != 1000 || !slices.Equal(got.Groups, []uint32{1000, 10}) {
		t.Errorf("via a link: %+v %v", got, err)
	}
	if _, err := callerOf(realSudo(func(k string) string {
		return map[string]string{"SUDO_UID": "4242", "SUDO_COMMAND": exe + " submit x"}[k]
	}, lookup), exe); err == nil {
		t.Error("an unknown sudo uid was accepted")
	}
}

// realSudo is callerOf's view of this machine (its working directory and
// the real root-trusted check) with env and lookup standing in for sudo.
func realSudo(getenv func(string) string, lookup func(string) (runner.Account, error)) sudoContext {
	return sudoContext{getenv: getenv, getwd: os.Getwd, trusted: trust.Check, lookup: lookup}
}

// selfOpener is the opener for the test user, with the real filesystem and
// ACL checks.
func selfOpener(t *testing.T) opener {
	t.Helper()
	return opener{caller: uint32(os.Geteuid()), privateGID: -1}
}

func mustWrite(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func readAllFile(t *testing.T, f *os.File) string {
	t.Helper()
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func wantRefused(t *testing.T, o opener, path, reason string) {
	t.Helper()
	f, err := o.open(path)
	if err == nil {
		_ = f.Close()
		t.Fatalf("%s was opened, want refused (%s)", path, reason)
	}
	if !strings.Contains(err.Error(), reason) {
		t.Fatalf("%s: %v, want %q", path, err, reason)
	}
}

// The test user's own file under the shared /tmp (sticky, world-writable)
// opens: /tmp is accepted because it is sticky, and the next entry is the
// caller's.
func TestOpenerAcceptsTheCallersFileUnderTmp(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sites.csv")
	mustWrite(t, file, "Domain\nexample.com\n", 0o600)
	f, err := selfOpener(t).open(file)
	if err != nil {
		t.Fatal(err)
	}
	if readAllFile(t, f) != "Domain\nexample.com\n" {
		t.Fatal("wrong content")
	}
	// Relative-looking components resolve as the kernel would.
	f, err = selfOpener(t).open(dir + "/./sub/../sites.csv")
	if err == nil {
		_ = f.Close()
		t.Fatal("opened through a missing directory")
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err = selfOpener(t).open(dir + "/./sub/../sites.csv")
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
}

// A symlink in a directory another account can write is refused, however
// its target looks: whoever can write the directory can repoint it.
func TestOpenerRefusesASymlinkInADirectoryOthersCanWrite(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "real.csv")
	mustWrite(t, file, "x", 0o600)
	shared := filepath.Join(dir, "shared")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, filepath.Join(shared, "sites.csv")); err != nil {
		t.Fatal(err)
	}
	// The caller's own directory, closed: the link is followed.
	f, err := selfOpener(t).open(filepath.Join(shared, "sites.csv"))
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	// Writable by others (not sticky): refused.
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, selfOpener(t), filepath.Join(shared, "sites.csv"), "others can write")
	// Writable by a group that is not the caller's private one: refused.
	if err := os.Chmod(shared, 0o770); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, selfOpener(t), filepath.Join(shared, "sites.csv"), "others can write")
}

// Fedora's umask 0002 makes a home's files and directories group-writable
// through the user's private group: accepted when that group is the
// caller's alone, refused otherwise.
func TestOpenerAcceptsAFedoraUmask0002Home(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0o775); err != nil {
		t.Fatal(err)
	}
	docs := filepath.Join(home, "docs")
	if err := os.Mkdir(docs, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(docs, 0o775); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(docs, "sites.csv")
	mustWrite(t, file, "x", 0o664)
	o := selfOpener(t)
	o.privateGID = int64(os.Getegid())
	f, err := o.open(file)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	o.privateGID = -1
	wantRefused(t, o, file, "others can write")
}

func TestPrivateGroupIsTheUsersOwnAndNobodyElses(t *testing.T) {
	passwd := "root:x:0:0::/root:/bin/bash\nop:x:1000:1000::/home/op:/bin/bash\nlens:x:990:990::/opt/lens:/sbin/nologin\n"
	if g := privateGroup(1000, passwd, "root:x:0:\nop:x:1000:\nlens:x:990:\n"); g != 1000 {
		t.Fatalf("private group %d", g)
	}
	if g := privateGroup(1000, passwd, "op:x:1000:op\n"); g != 1000 {
		t.Fatalf("listing the user itself: %d", g)
	}
	for name, group := range map[string]string{
		"another member":      "op:x:1000:lens\n",
		"named for another":   "staff:x:1000:\n",
		"group missing":       "lens:x:990:\n",
		"comment and garbage": "# op:x:1000:\nbad\n",
	} {
		if g := privateGroup(1000, passwd, group); g != -1 {
			t.Errorf("%s: %d, want -1", name, g)
		}
	}
	if g := privateGroup(1000, passwd+"other:x:1001:1000::/:/bin/sh\n", "op:x:1000:\n"); g != -1 {
		t.Errorf("another account's primary group: %d", g)
	}
}

func TestOpenerRefusesHardLinksFIFOsDirectoriesAndForeignFiles(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sites.csv")
	mustWrite(t, file, "x", 0o600)
	if err := os.Link(file, filepath.Join(dir, "second")); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, selfOpener(t), file, "hard links")

	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { wantRefused(t, selfOpener(t), fifo, "not a regular file or directory"); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the opener blocked on a FIFO")
	}
	wantRefused(t, selfOpener(t), dir, "is a directory")

	// A file the caller does not own (here: a caller who is someone else).
	other := selfOpener(t)
	other.caller++
	wantRefused(t, other, file, "not by you")
}

func TestOpenerRefusesFUSEAndACLs(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "mnt")
	file := filepath.Join(sub, "sites.csv")
	mustWrite(t, file, "x", 0o600)
	var mnt unix.Stat_t
	if err := unix.Stat(sub, &mnt); err != nil {
		t.Fatal(err)
	}
	isSub := func(fd int) bool {
		var st unix.Stat_t
		return unix.Fstat(fd, &st) == nil && st.Ino == mnt.Ino && st.Dev == mnt.Dev
	}
	o := selfOpener(t)
	o.fsCheck = func(fd int) (string, error) {
		if isSub(fd) {
			return "is on a FUSE filesystem, whose owners its daemon makes up", nil
		}
		return "", nil
	}
	wantRefused(t, o, file, "FUSE")
	o = selfOpener(t)
	o.acl = func(fd int) (bool, error) { return isSub(fd), nil }
	wantRefused(t, o, file, "has an ACL")
	o.acl = func(fd int) (bool, error) {
		if isSub(fd) {
			return false, errors.New("EIO")
		}
		return false, nil
	}
	wantRefused(t, o, file, "cannot be read")
}

// A path that resolves into the service's own directories is refused even
// for a caller allowed to read it.
func TestOpenerRefusesPathsIntoTheServicesDirectories(t *testing.T) {
	app := t.TempDir()
	file := filepath.Join(app, "managed-files", "outputs", "x.csv")
	mustWrite(t, file, "x", 0o600)
	link := filepath.Join(t.TempDir(), "link.csv")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	o := selfOpener(t)
	o.service = serviceDirs(app)
	wantRefused(t, o, file, "which the service account controls")
	wantRefused(t, o, link, "which the service account controls")

	// A home reached through a symlink (/opt/lens to /srv/lens): the walk
	// resolves the path, so S is recognised by the resolved spelling too.
	home := filepath.Join(t.TempDir(), "lens")
	if err := os.Symlink(app, home); err != nil {
		t.Fatal(err)
	}
	o.service = serviceDirs(home)
	wantRefused(t, o, filepath.Join(home, "managed-files", "outputs", "x.csv"), "which the service account controls")
	wantRefused(t, o, file, "which the service account controls")
}

// The stream carries both files; one that stops early queues nothing.
func TestServiceHalfQueuesOnlyACompleteStream(t *testing.T) {
	r, out, errOut := testRunner(t)
	t.Setenv("LENS_HOME", r.AppDir)
	spool := filepath.Join(r.AppDir, "managed-files", "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	in, cats := filepath.Join(dir, "my sites!.csv"), filepath.Join(dir, "cats.json")
	mustWrite(t, in, "Domain\nexample.com\n", 0o600)
	mustWrite(t, cats, spec, 0o600)
	var stream bytes.Buffer
	if code := openAndStream(selfOpener(t), in, cats, &stream, errOut); code != 0 {
		t.Fatalf("opener exit %d: %s", code, errOut)
	}
	full := stream.Bytes()

	// Cut anywhere before the end marker: nothing is queued, no entry left.
	for _, cut := range []int{0, 1, 10, len(full) - 1} {
		if code := r.ServiceMain([]string{"--input", "my sites!.csv", "--categories-streamed"}, bytes.NewReader(full[:cut])); code != 1 {
			t.Fatalf("cut at %d: exit %d", cut, code)
		}
		if entries, _ := os.ReadDir(spool); len(entries) != 0 {
			t.Fatalf("cut at %d left %v", cut, entries)
		}
	}

	r.Sleep = func(time.Duration) {
		entries, _ := os.ReadDir(spool)
		if len(entries) != 1 {
			t.Fatalf("spool %v", entries)
		}
		entry := filepath.Join(spool, entries[0].Name())
		raw, err := os.ReadFile(filepath.Join(entry, "request.json"))
		if err != nil {
			t.Fatal(err)
		}
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		if req["input_file"] != "my sites_.csv" || req["mode"] != "ctv" || req["custom_categories"] == nil {
			t.Fatalf("request %v", req)
		}
		if got, _ := os.ReadFile(filepath.Join(entry, "my sites_.csv")); string(got) != "Domain\nexample.com\n" {
			t.Fatalf("input %q", got)
		}
		_ = os.WriteFile(filepath.Join(entry, "result.json"), []byte(`{"job_id": "J9", "input_file": "my sites_.csv"}`), 0o600)
	}
	if code := r.ServiceMain([]string{"--input", "my sites!.csv", "--categories-streamed", "--ctv"}, bytes.NewReader(full)); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if out.String() != "Queued my sites_.csv as job J9\n" {
		t.Fatalf("stdout %q", out.String())
	}
}

func TestServiceHalfRefusesUnusableNames(t *testing.T) {
	r, _, _ := testRunner(t)
	t.Setenv("LENS_HOME", r.AppDir)
	for _, name := range []string{"..", ".", "/", "categories.json"} {
		if code := r.ServiceMain([]string{"--input", name}, strings.NewReader("")); code != 1 {
			t.Errorf("%q: exit %d", name, code)
		}
	}
}

// On the new layout a non-root operator re-runs under sudo, and root never
// looks at FILE itself: the opener reads it as the caller, and the service
// half, run through the runner, gets it over a pipe.
// lockedWriter lets the fake opener's goroutine and the in-process service
// half share one buffer (in production they are two processes writing to
// the same stderr).
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestNewLayoutOperatorRoutesThroughTheOpenerAndTheRunner(t *testing.T) {
	r, out, errOut := testRunner(t)
	r.Stderr = &lockedWriter{w: errOut}
	r.NewLayout = func() bool { return true }
	var argv []string
	r.Exec = func(a, _ []string) error { argv = a; return nil }
	if code := r.Main([]string{"sites.csv", "--ctv"}); code != 0 {
		t.Fatalf("non-root: exit %d", code)
	}
	if len(argv) < 4 || argv[0] != "sudo" || argv[2] != "/opt/lens/bin/lens" || argv[3] != "submit" || !filepath.IsAbs(argv[4]) {
		t.Fatalf("non-root re-run: %v", argv)
	}

	// Root, from `sudo lens submit`: the opener runs as the sudo caller.
	r.Geteuid = func() int { return 0 }
	r.Getenv = func(k string) string {
		return map[string]string{"SUDO_UID": "1000", "SUDO_COMMAND": "/opt/lens/bin/lens submit x"}[k]
	}
	r.LookupUID = func(string) (runner.Account, error) {
		return runner.Account{Name: "op", UID: uint32(os.Geteuid()), GID: uint32(os.Getegid())}, nil
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "sites.csv")
	mustWrite(t, file, "Domain\nexample.com\n", 0o600)
	var openerArgs []string
	var openerCaller Caller
	r.StartOpener = func(_ context.Context, _ string, args []string, caller Caller, w *os.File, stderr io.Writer) (func() error, error) {
		openerArgs, openerCaller = args, caller
		// A child process gets its own copy of the pipe's write end; root
		// closes its own as soon as the opener starts.
		fd, err := unix.Dup(int(w.Fd()))
		if err != nil {
			return nil, err
		}
		own := os.NewFile(uintptr(fd), "opener-stdout")
		done := make(chan int, 1)
		go func() {
			done <- openAndStream(selfOpener(t), args[len(args)-1], "", own, stderr)
			_ = own.Close()
		}()
		return func() error {
			if <-done != 0 {
				return errors.New("opener failed")
			}
			return nil
		}, nil
	}
	spool := filepath.Join(r.AppDir, "managed-files", "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LENS_HOME", r.AppDir)
	var service runner.Spec
	r.RunAsService = func(_ context.Context, spec runner.Spec) (int, error) {
		service = spec
		// The service half, in-process: it reads the pipe root passed on.
		return r.ServiceMain(spec.Args[2:], spec.Stdin), nil
	}
	r.Sleep = func(time.Duration) {
		entries, _ := os.ReadDir(spool)
		_ = os.WriteFile(filepath.Join(spool, entries[0].Name(), "result.json"), []byte(`{"job_id": "J7", "input_file": "sites.csv"}`), 0o600)
	}
	if code := r.Main([]string{file, "--ctv"}); code != 0 {
		t.Fatalf("root: exit %d: %s", code, errOut)
	}
	if openerCaller.UID != uint32(os.Geteuid()) || !slices.Equal(openerArgs, []string{"internal", "submit-open", "--home", r.AppDir, "--", file}) {
		t.Fatalf("opener %v as %+v", openerArgs, openerCaller)
	}
	if service.Binary != "/opt/lens/bin/lens" || !slices.Equal(service.Args[:4], []string{"internal", "submit-service", "--input", "sites.csv"}) || !slices.Contains(service.Args, "--ctv") {
		t.Fatalf("service step %s %v", service.Binary, service.Args)
	}
	if _, ok := service.Stdin.(*os.File); !ok {
		t.Fatal("the service half's stdin is not the opener's pipe")
	}
	if out.String() != "Queued sites.csv as job J7\n" {
		t.Fatalf("stdout %q", out.String())
	}

	// An opener that refuses the file (a hard-linked one, refused for every
	// caller, root included): nothing is queued, exit 1.
	out.Reset()
	linked := filepath.Join(dir, "linked.csv")
	if err := os.Link(file, linked); err != nil {
		t.Fatal(err)
	}
	r.Sleep = func(time.Duration) { t.Fatal("waited for a request that should not exist") }
	if code := r.Main([]string{linked}); code != 1 {
		t.Fatalf("refused file: exit %d", code)
	}
	if entries, _ := os.ReadDir(spool); len(entries) != 0 {
		t.Fatalf("spool %v", entries)
	}
}

// Root starts the opener from its own executable: one anybody but root could
// replace is refused before it runs.
func TestStartOpenerRefusesAnUntrustedExecutable(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	exe := filepath.Join(dir, "lens")
	mustWrite(t, exe, "#!/bin/sh\ntouch "+marker+"\n", 0o755)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pr.Close(); _ = pw.Close() }()
	wait, err := startOpener(context.Background(), exe, nil, Caller{UID: uint32(os.Getuid())}, pw, io.Discard)
	if err == nil {
		_ = wait()
		t.Fatal("started an opener from a binary under /tmp")
	}
	if !strings.Contains(err.Error(), "refusing to run") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("the untrusted binary ran")
	}
}

// The file itself must be closed to everyone but the caller (and the
// caller's private group): a group or other write bit, or an ACL, would let
// the service change it while root streams it as the caller's submission.
func TestOpenerRefusesALeafOthersCanWrite(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sites.csv")
	mustWrite(t, file, "x", 0o600)
	for _, mode := range []os.FileMode{0o666, 0o662, 0o660, 0o620} {
		if err := os.Chmod(file, mode); err != nil {
			t.Fatal(err)
		}
		wantRefused(t, selfOpener(t), file, "others can write")
	}
	// Group-writable through the caller's own private group: accepted.
	if err := os.Chmod(file, 0o664); err != nil {
		t.Fatal(err)
	}
	o := selfOpener(t)
	o.privateGID = int64(os.Getegid())
	f, err := o.open(file)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	var leaf unix.Stat_t
	if err := unix.Stat(file, &leaf); err != nil {
		t.Fatal(err)
	}
	isLeaf := func(fd int) bool {
		var st unix.Stat_t
		return unix.Fstat(fd, &st) == nil && st.Ino == leaf.Ino && st.Dev == leaf.Dev
	}
	o = selfOpener(t)
	o.acl = func(fd int) (bool, error) { return isLeaf(fd), nil }
	wantRefused(t, o, file, "has an ACL")
	o.acl = func(fd int) (bool, error) {
		if isLeaf(fd) {
			return false, errors.New("EIO")
		}
		return false, nil
	}
	wantRefused(t, o, file, "cannot be read")
}

// sudo records a command path that contains a slash as it was typed, so
// `sudo ./bin/lens submit FILE` from /opt/lens puts ./bin/lens in
// SUDO_COMMAND. A relative path is resolved against the directory sudo ran
// in, and when the command cannot be matched to this binary (nor shown to be
// a program only root can change, such as a root shell), the caller is
// refused rather than taken to be root: root reading FILE is the one outcome
// that must never be a fallback.
func TestCallerResolvesARelativeSudoCommandAndFailsClosed(t *testing.T) {
	home := t.TempDir()
	exe := filepath.Join(home, "bin", "lens")
	mustWrite(t, exe, "binary", 0o755)
	lookup := func(string) (runner.Account, error) {
		return runner.Account{Name: "op", UID: 1000, GID: 1000}, nil
	}
	trustedPaths := map[string]bool{"/usr/bin/bash": true, "/bin/bash": true}
	trusted := func(p string) error {
		if trustedPaths[p] {
			return nil
		}
		return errors.New(p + " is not root-trusted (test)")
	}
	ctx := func(cmd, wd string) sudoContext {
		return sudoContext{
			getenv:  func(k string) string { return map[string]string{"SUDO_UID": "1000", "SUDO_COMMAND": cmd}[k] },
			getwd:   func() (string, error) { return wd, nil },
			trusted: trusted,
			lookup:  lookup,
		}
	}
	for _, tc := range []struct{ name, cmd, wd string }{
		{"./bin/lens from the home", "./bin/lens submit sites.csv", home},
		{"bin/lens from the home", "bin/lens submit sites.csv", home},
		{"../lens from bin", "../bin/lens submit sites.csv", filepath.Join(home, "bin")},
	} {
		got, err := callerOf(ctx(tc.cmd, tc.wd), exe)
		if err != nil || got.UID != 1000 {
			t.Errorf("%s: caller %+v, err %v; want the sudo user", tc.name, got, err)
		}
	}
	// A relative command that does not resolve to this binary from where
	// lens runs (sudo was told another directory, or it was renamed) is
	// refused, not read as root.
	elsewhere := t.TempDir()
	for _, tc := range []struct{ name, cmd, wd string }{
		{"relative path that resolves to nothing", "./bin/lens submit sites.csv", elsewhere},
		{"a program someone else could have swapped", filepath.Join(elsewhere, "lens") + " submit x", home},
	} {
		if got, err := callerOf(ctx(tc.cmd, tc.wd), exe); err == nil {
			t.Errorf("%s: caller %+v, want refused", tc.name, got)
		}
	}
	other := filepath.Join(elsewhere, "lens")
	mustWrite(t, other, "another program", 0o755)
	if got, err := callerOf(ctx(other+" submit x", home), exe); err == nil {
		t.Errorf("a program in a directory others control: caller %+v, want refused", got)
	}
	// A root shell (`sudo -i`, `sudo -s`) is a root-trusted program that is
	// not this binary: the caller is root, as documented.
	for _, cmd := range []string{"/usr/bin/bash", "/usr/bin/bash -c lens submit x"} {
		if got, err := callerOf(ctx(cmd, home), exe); err != nil || got.UID != 0 {
			t.Errorf("%s: caller %+v, err %v; want root", cmd, got, err)
		}
	}
	// No SUDO_COMMAND under sudo: refused, not root.
	if got, err := callerOf(ctx("", home), exe); err == nil {
		t.Errorf("SUDO_UID without SUDO_COMMAND: caller %+v, want refused", got)
	}
}

// A non-root operator's FILE crosses the sudo re-run as typed, made absolute
// but not cleaned: filepath.Abs would turn missing/../sites.csv into
// sites.csv, and the opener would then stream a file the path never named
// (the old layout refuses it before sudo, as the kernel does). The same holds
// for --categories.
func TestNewLayoutSudoKeepsTheOperatorsPathUncleaned(t *testing.T) {
	r, _, _ := testRunner(t)
	r.NewLayout = func() bool { return true }
	dir := t.TempDir()
	t.Chdir(dir)
	mustWrite(t, filepath.Join(dir, "sites.csv"), "Domain\nexample.com\n", 0o600)
	mustWrite(t, filepath.Join(dir, "cats.json"), "[]", 0o600)
	var argv []string
	r.Exec = func(a, _ []string) error { argv = a; return nil }
	if code := r.Main([]string{"missing/../sites.csv", "--categories", "gone/../cats.json"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if len(argv) < 5 || argv[4] != dir+"/missing/../sites.csv" {
		t.Fatalf("FILE handed to sudo: %v", argv)
	}
	if i := slices.Index(argv, "--categories"); i < 0 || i+1 >= len(argv) || argv[i+1] != dir+"/gone/../cats.json" {
		t.Fatalf("--categories handed to sudo: %v", argv)
	}
	// The opener, which reads that path as the caller, refuses it.
	f, err := selfOpener(t).open(argv[4])
	if err == nil {
		_ = f.Close()
		t.Fatal("the opener read a path through a missing directory")
	}
}
