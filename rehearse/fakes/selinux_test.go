// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// runSELinuxCheck runs rehearse/selinux.sh with stub getenforce and ausearch
// first on PATH. getenforce prints mode; ausearch records its arguments,
// prints out and exits rc. audit is the audit log: "none", "readable" or
// "unreadable" (mode 0000).
func runSELinuxCheck(t *testing.T, mode, out string, rc int, audit string) (string, int, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	args := filepath.Join(dir, "ausearch.args")
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("getenforce", "echo '"+mode+"'\n")
	if err := os.WriteFile(filepath.Join(dir, "ausearch.out"), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	stub("ausearch", "printf '%s\\n' \"$@\" >'"+args+"'\ncat '"+filepath.Join(dir, "ausearch.out")+"'\nexit "+strconv.Itoa(rc)+"\n")
	log := filepath.Join(dir, "audit.log")
	switch audit {
	case "none":
	case "readable", "unreadable":
		if err := os.WriteFile(log, []byte("type=AVC\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if audit == "unreadable" {
			if err := os.Chmod(log, 0o000); err != nil {
				t.Fatal(err)
			}
		}
	default:
		t.Fatalf("audit %q", audit)
	}
	cmd := exec.Command("bash", "../selinux.sh", "1767225600") // 2026-01-01 00:00:00 UTC
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "REHEARSE_AUDIT_LOG=" + log, "TZ=UTC"}
	got, err := cmd.CombinedOutput()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	recorded, _ := os.ReadFile(args)
	return string(got), code, string(recorded)
}

func TestSELinuxCheckOnTheHost(t *testing.T) {
	cases := []struct {
		name     string
		mode     string
		out      string
		rc       int
		audit    string
		wantCode int
		want     string
	}{
		{"not enforcing skips", "Permissive", "", 0, "readable", 0, "SKIP  SELinux enforcing: this host is not enforcing"},
		{"no audit log skips", "Enforcing", "", 0, "none", 0, "cannot be read here"},
		{"unreadable audit log skips", "Enforcing", "", 0, "unreadable", 0, "cannot be read here"},
		{"no matches is clean", "Enforcing", "<no matches>\n", 1, "readable", 0, "ok    SELinux enforcing: no AVC"},
		{"an ausearch error fails", "Enforcing", "Error opening config file (Permission denied)\n", 1, "readable", 1, "ausearch failed (exit 1)"},
		{"a lens denial fails", "Enforcing", "type=AVC msg=audit(1): avc:  denied  { read } comm=\"lens\" scontext=system_u:system_r:container_t:s0\n", 0, "readable", 1, "SELinux denied lens or podman"},
		{"a podman denial fails", "Enforcing", "type=USER_AVC msg=audit(1): avc:  denied  { start } comm=\"podman\"\n", 0, "readable", 1, "SELinux denied lens or podman"},
		{"another program's denial is not ours", "Enforcing", "type=AVC msg=audit(1): avc:  denied  { read } comm=\"sshd\"\n", 0, "readable", 0, "ok    SELinux enforcing: no AVC"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.audit == "unreadable" && os.Geteuid() == 0 {
				// Root reads a 0000 file: only this case needs another user.
				t.Skip("root can read a mode 0000 file")
			}
			out, code, args := runSELinuxCheck(t, tc.mode, tc.out, tc.rc, tc.audit)
			if tc.audit != "readable" && args != "" {
				t.Fatalf("ausearch ran without a readable log:\n%s", args)
			}
			if code != tc.wantCode || !strings.Contains(out, tc.want) {
				t.Fatalf("exit %d, output:\n%s\nwant exit %d and %q", code, out, tc.wantCode, tc.want)
			}
			if tc.mode == "Enforcing" && tc.audit == "readable" {
				// It reads the log it checked, for the run's window only.
				for _, w := range []string{"-if\n", "audit.log\n", "-m\nAVC,USER_AVC\n", "-ts\n01/01/26\n00:00:00\n"} {
					if !strings.Contains(args, w) {
						t.Fatalf("ausearch arguments:\n%s\nlack %q", args, w)
					}
				}
			}
		})
	}
}
