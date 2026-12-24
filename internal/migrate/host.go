// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ElcanoTek/lens/internal/deployfiles"
	"github.com/ElcanoTek/lens/internal/release"
	"github.com/ElcanoTek/lens/internal/runner"
	"github.com/ElcanoTek/lens/internal/trust"
	"github.com/ElcanoTek/lens/internal/version"
)

// Proc is a process as /proc shows it: its real, effective, saved and
// filesystem uids.
type Proc struct {
	PID  int
	UIDs [4]uint32
}

// Host is everything migrate-layout asks of the machine beyond plain file
// operations on root's own paths. realHost is the machine; tests fake it.
type Host interface {
	// Systemctl and Loginctl run those tools and return their output.
	Systemctl(args ...string) (string, error)
	Loginctl(args ...string) (string, error)
	// ExtractDeploy writes the deploy files this binary carries into dir
	// (internal/deployfiles).
	ExtractDeploy(dir string) error
	// Restorecon relabels paths (recursively when asked); a host without
	// SELinux tools succeeds doing nothing.
	Restorecon(recursive bool, paths ...string) error
	// RunService runs spec as the service account through the runner, with
	// the Lens home app.
	RunService(ctx context.Context, user, app string, spec runner.Spec) (int, error)
	// RunRoot runs a binary root trusts (a release's bin/lens) as root.
	RunRoot(stdout, stderr io.Writer, binary string, args ...string) error
	// Health is true once Lens answers /health; it gives up when ctx ends.
	Health(ctx context.Context) bool
	// Trusted and TrustedTree are internal/trust's checks; VerifyRelease is
	// internal/release's.
	Trusted(path string) error
	TrustedTree(path string) error
	VerifyRelease(dir string) error
	// Lookup is the service account.
	Lookup(name string) (runner.Account, error)
	// SubIDs is the account's subordinate uid and gid ranges.
	SubIDs(name string, uid uint32) (subuid, subgid []IDRange, err error)
	// Mountinfo is /proc/self/mountinfo.
	Mountinfo() ([]byte, error)
	// Unmount detaches the mount at name in the directory fd refers to
	// (umount2 with MNT_DETACH|UMOUNT_NOFOLLOW).
	Unmount(dirfd int, name string) error
	// Processes lists every process; Kill sends SIGKILL to p, but only
	// while p.PID is still the process listed.
	Processes() ([]Proc, error)
	Kill(p Proc) error
	// Now is the time.
	Now() time.Time
	// Self is this binary: its path, version and commit.
	Self() (path, ver, commit string, err error)
	// RootUID is the owner of root's files (0).
	RootUID() int
	// Crash is a test hook called at every point a crash must be
	// survivable; the real host does nothing.
	Crash(point string)
}

// IDRange is one /etc/subuid or /etc/subgid range.
type IDRange struct{ Start, Count uint32 }

func (r IDRange) has(id uint32) bool {
	return id >= r.Start && uint64(id) < uint64(r.Start)+uint64(r.Count)
}

// realHost is the machine.
type realHost struct {
	stderr io.Writer
}

// systemPath is the PATH root's tools are found in and run with, whatever
// the caller's.
const systemPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// systemEnv is the whole environment root's tools run with: nothing of the
// caller's (sudo's or a shell's) reaches them.
func systemEnv() []string {
	return []string{"PATH=" + systemPath, "HOME=/root", "LANG=C.UTF-8"}
}

// systemTool is name found in systemPath's folders only, never the caller's
// PATH: exec.Command would look name up in the PATH migration was started
// with before any environment of the child's applies.
//
// Only a folder that has no such name is passed over: any other error
// (permission, I/O) or a name that is not an executable file is returned,
// never taken for "not installed". errNoTool says none of the folders has it.
func systemTool(name string) (string, error) {
	if strings.ContainsRune(name, '/') {
		return "", fmt.Errorf("%s: a tool is named, not a path", name)
	}
	for _, dir := range toolDirs {
		p := filepath.Join(dir, name)
		fi, err := os.Stat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return "", fmt.Errorf("looking for %s: %w", name, err)
		case !fi.Mode().IsRegular() || fi.Mode()&0o111 == 0:
			return "", fmt.Errorf("looking for %s: %s is not an executable file", name, p)
		}
		return p, nil
	}
	return "", fmt.Errorf("%s: %w in %s", name, errNoTool, strings.Join(toolDirs, ":"))
}

// errNoTool is systemTool's answer when no folder has the tool.
var errNoTool = errors.New("not installed")

// toolDirs is systemPath's folders (a variable only so a test can stand
// for a box whose folders cannot be read).
var toolDirs = filepath.SplitList(systemPath)

// systemCommand is name from systemPath with args, run from / with
// systemEnv.
func systemCommand(name string, args ...string) (*exec.Cmd, error) {
	path, err := systemTool(name)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(context.Background(), path, args...) //nolint:gosec // a system tool from the fixed systemPath, argv only
	cmd.Env = systemEnv()
	cmd.Dir = "/"
	return cmd, nil
}

func (h realHost) command(name string, args ...string) (string, error) {
	cmd, err := systemCommand(name, args...)
	if err != nil {
		return "", err
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err,
			runner.Sanitize(strings.TrimSpace(errb.String())))
	}
	return out.String(), nil
}

func (h realHost) Systemctl(args ...string) (string, error) { return h.command("systemctl", args...) }
func (h realHost) Loginctl(args ...string) (string, error)  { return h.command("loginctl", args...) }

func (h realHost) ExtractDeploy(dir string) error { return deployfiles.Extract(dir) }

func (h realHost) Restorecon(recursive bool, paths ...string) error {
	switch _, err := systemTool("restorecon"); {
	case errors.Is(err, errNoTool):
		return nil // no SELinux tools: nothing to relabel
	case err != nil:
		return err
	}
	args := []string{"-F"}
	if recursive {
		args = []string{"-RF"}
	}
	_, err := h.command("restorecon", append(append(args, "--"), paths...)...)
	return err
}

func (h realHost) RunService(ctx context.Context, user, app string, spec runner.Spec) (int, error) {
	return runner.New(user, app).Run(ctx, spec)
}

// RunRoot runs binary as root, which must be releases/<id>/bin/lens of a
// sealed release that verifies (root-trusted, its MANIFEST exact) right
// before it runs, with systemEnv.
func (h realHost) RunRoot(stdout, stderr io.Writer, binary string, args ...string) error {
	rel := filepath.Dir(filepath.Dir(binary))
	if !filepath.IsAbs(binary) || filepath.Base(binary) != "lens" || filepath.Base(filepath.Dir(binary)) != "bin" ||
		filepath.Base(filepath.Dir(rel)) != "releases" || !release.ValidID(filepath.Base(rel)) {
		return fmt.Errorf("root runs only a release's bin/lens, not %s", binary)
	}
	if err := release.Verify(rel); err != nil {
		return fmt.Errorf("root runs only a release that verifies: %w", err)
	}
	cmd := exec.CommandContext(context.Background(), binary, args...) //nolint:gosec // a sealed release's binary, verified just now
	cmd.Env = systemEnv()
	cmd.Dir = "/"
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd.Run()
}

// healthURL is the service's health endpoint (the unit binds it).
const healthURL = "http://127.0.0.1:8808/health"

func (h realHost) Health(ctx context.Context) bool {
	client := &http.Client{Timeout: 3 * time.Second}
	for range 30 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	return false
}

func (h realHost) Trusted(path string) error     { return trust.Check(path) }
func (h realHost) TrustedTree(path string) error { return trust.CheckTree(path) }
func (h realHost) VerifyRelease(dir string) error {
	return release.Verify(dir)
}
func (h realHost) Lookup(name string) (runner.Account, error) { return runner.LookupAccount(name) }

func (h realHost) SubIDs(name string, uid uint32) (subuid, subgid []IDRange, err error) {
	if subuid, err = readSubIDs("/etc/subuid", name, uid); err != nil {
		return nil, nil, err
	}
	subgid, err = readSubIDs("/etc/subgid", name, uid)
	return subuid, subgid, err
}

// readSubIDs is the ranges path gives name (or its uid). A missing file has
// none.
func readSubIDs(path, name string, uid uint32) ([]IDRange, error) {
	f, err := os.Open(path) //nolint:gosec // fixed system file
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return parseSubIDs(f, name, uid)
}

func parseSubIDs(r io.Reader, name string, uid uint32) ([]IDRange, error) {
	var out []IDRange
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Split(strings.TrimSpace(sc.Text()), ":")
		if len(f) != 3 || (f[0] != name && f[0] != strconv.FormatUint(uint64(uid), 10)) {
			continue
		}
		start, err1 := strconv.ParseUint(f[1], 10, 32)
		count, err2 := strconv.ParseUint(f[2], 10, 32)
		if err1 != nil || err2 != nil || count == 0 {
			continue
		}
		out = append(out, IDRange{Start: uint32(start), Count: uint32(count)})
	}
	return out, sc.Err()
}

func (h realHost) Mountinfo() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") }

func (h realHost) Unmount(dirfd int, name string) error {
	// The directory by descriptor: /proc/self/fd/N names exactly the
	// directory walked to, and UMOUNT_NOFOLLOW refuses a link at name.
	return unix.Unmount("/proc/self/fd/"+strconv.Itoa(dirfd)+"/"+name, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW)
}

func (h realHost) Processes() ([]Proc, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []Proc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}
		uids, err := procUIDs(pid)
		if err != nil {
			continue // gone meanwhile
		}
		out = append(out, Proc{PID: pid, UIDs: uids})
	}
	return out, nil
}

// procUIDs reads the Uid line of /proc/<pid>/status.
func procUIDs(pid int) ([4]uint32, error) {
	var uids [4]uint32
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return uids, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		rest, ok := strings.CutPrefix(line, "Uid:")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) != 4 {
			break
		}
		for i := range f {
			v, err := strconv.ParseUint(f[i], 10, 32)
			if err != nil {
				return uids, err
			}
			uids[i] = uint32(v)
		}
		return uids, nil
	}
	return uids, fmt.Errorf("no Uid line for pid %d", pid)
}

// Kill opens a pidfd first and checks the uids again through it, so a pid
// reused by another process meanwhile is never signalled.
func (h realHost) Kill(p Proc) error {
	fd, err := unix.PidfdOpen(p.PID, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	uids, err := procUIDs(p.PID)
	if err != nil || uids != p.UIDs {
		return nil // gone, or no longer the process listed
	}
	err = unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	return err
}

func (h realHost) Now() time.Time { return time.Now().UTC() }

func (h realHost) Self() (string, string, string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", "", "", err
	}
	exe, err = filepath.EvalSymlinks(exe)
	return exe, version.Version, version.Commit, err
}

func (h realHost) RootUID() int { return 0 }
func (h realHost) Crash(string) {}
