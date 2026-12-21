// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"strings"
	"testing"
)

func TestParseMountinfoUnescapesPoints(t *testing.T) {
	data := "22 1 0:21 / / rw - ext4 /dev/vda1 rw\n" +
		"40 22 0:50 / /opt/lens/managed\\040files rw,nosuid - fuse.sshfs host:/x rw,user_id=1001,group_id=1001\n"
	mounts, err := parseMountinfo([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(mounts) != 2 || mounts[1].Point != "/opt/lens/managed files" || !mounts[1].fuse() || mounts[1].UserID != 1001 {
		t.Fatalf("%+v", mounts)
	}
	if _, err := parseMountinfo([]byte("garbage\n")); err == nil {
		t.Error("garbage parsed")
	}
}

func TestGuardedMountsAllowOnlyTheServicesFUSE(t *testing.T) {
	ids := serviceIDs{uid: 1001, subuid: []IDRange{{Start: 100000, Count: 65536}}}
	fuse := func(point string, uid int) string {
		return "40 22 0:50 / " + point + " rw - fuse.sshfs x rw,user_id=" + itoa(uid) + ",group_id=1"
	}
	plain := func(point string) string { return "41 22 0:51 / " + point + " rw - xfs /dev/vdb rw" }
	cases := []struct {
		line string
		ok   bool
	}{
		{fuse("/opt/lens/managed-files", 1001), true},
		{fuse("/opt/lens/managed-files/outputs", 100005), true},
		{fuse("/opt/lens", 1001), true},
		{fuse("/opt/lens", 0), false},
		{fuse("/opt/lens/managed-files", 4242), false},
		{plain("/opt/lens/managed-files"), false},
		{plain("/opt/lens"), false},
		{plain("/opt/lens.rollback.20261201T000000Z"), false},
		{plain("/opt/lens.legacy-x/data"), false},
		{plain("/opt/lens-src"), false},
		{plain("/var/lib/lens"), false},
		{plain("/var/lib/lens/sub"), false},
		{plain("/opt/lensfoo"), true},
		{plain("/opt/other"), true},
		{plain("/var/lib/lensx"), true},
		{plain("/opt"), true},
	}
	for _, c := range cases {
		mounts, err := parseMountinfo([]byte("22 1 0:21 / / rw - ext4 /dev/vda1 rw\n" + c.line + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		err = guardedMounts(mounts, "/opt/lens", "/opt/lens-src", "/var/lib/lens", ids)
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok %v", c.line, err, c.ok)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

func TestParseSubIDs(t *testing.T) {
	in := "other:100000:65536\nlens:165536:65536\n1001:300000:10\n# comment\nbad\n"
	got, err := parseSubIDs(strings.NewReader(in), "lens", 1001)
	if err != nil || len(got) != 2 || got[0] != (IDRange{165536, 65536}) || got[1] != (IDRange{300000, 10}) {
		t.Fatalf("%v %v", got, err)
	}
	if !got[0].has(165536) || got[0].has(165536+65536) {
		t.Error("range bounds")
	}
}

// mountinfo separates its fields with single spaces and escapes only space,
// tab, newline and backslash: a carriage return (or any other byte
// strings.Fields would split on) stays in a mount point, and an empty
// source is an empty field. Both must parse exactly.
func TestParseMountinfoSplitsOnSingleSpacesOnly(t *testing.T) {
	data := "41 22 0:50 / /opt/lens/a\rb rw,nosuid shared:5 - fuse.sshfs src\rx rw,user_id=998,group_id=998\n" +
		"42 22 0:51 / /opt/lens/managed-files rw - fuse.x  rw,user_id=998,group_id=998\n" +
		"43 22 0:52 / /opt/lens/sp\\040ace\vv rw - fuse.y \v rw,user_id=200001\n"
	got, err := parseMountinfo([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	want := []Mount{
		{Point: "/opt/lens/a\rb", FSType: "fuse.sshfs", UserID: 998},
		{Point: "/opt/lens/managed-files", FSType: "fuse.x", UserID: 998},
		{Point: "/opt/lens/sp ace\vv", FSType: "fuse.y", UserID: 200001},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d mounts: %+v", len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d: %+v, want %+v", i+1, got[i], want[i])
		}
	}
}
