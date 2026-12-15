// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package resultcsv

import (
	"bytes"
	"strings"
	"testing"
	"testing/iotest"
)

func TestWithoutCost(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{
			"last column",
			"Domain,Quality,Cost_USD\r\nexample.com,High,0.0012\r\n",
			"Domain,Quality\r\nexample.com,High\r\n",
		},
		{
			"middle column, quoted neighbours and embedded line breaks kept byte for byte",
			"Domain,Cost_USD,Description\r\n\"a,b.com\",0.5,\"two\r\nlines, \"\"quoted\"\"\"\r\nc.com,,plain\r\n",
			"Domain,Description\r\n\"a,b.com\",\"two\r\nlines, \"\"quoted\"\"\"\r\nc.com,plain\r\n",
		},
		{
			"first column",
			"Cost_USD,Domain\nx,\"y\"\n",
			"Domain\n\"y\"\n",
		},
		{
			"short row and no trailing newline",
			"Domain,Quality,Cost_USD\r\nonly.com\r\nb.com,Low,1",
			"Domain,Quality\r\nonly.com\r\nb.com,Low",
		},
		{
			"only column",
			"Cost_USD\r\n1\r\n",
			"\r\n\r\n",
		},
		{"no cost column", "Domain,Quality\r\na.com,High\r\n", "Domain,Quality\r\na.com,High\r\n"},
		{"empty", "", ""},
	}
	for _, c := range cases {
		if got := string(WithoutCost([]byte(c.in))); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
		// Streaming from a reader that returns one byte per call gives the
		// same bytes, and Size agrees with them.
		var out bytes.Buffer
		n, err := Copy(&out, iotest.OneByteReader(strings.NewReader(c.in)))
		if err != nil || out.String() != c.want || n != int64(len(c.want)) {
			t.Errorf("%s: streamed %q (%d, %v)", c.name, out.String(), n, err)
		}
		if size, err := Size(strings.NewReader(c.in)); err != nil || size != int64(len(c.want)) {
			t.Errorf("%s: Size = %d, %v", c.name, size, err)
		}
	}
}

// A cell that a spreadsheet would run as a formula (scraped page titles and
// model output are untrusted text) downloads with a leading apostrophe, so
// Excel and Sheets show it as text. Plain numbers are left alone, and so is
// every other byte.
func TestFormulaCellsAreNeutralised(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{
			"unquoted and quoted triggers",
			"Domain,Title,Cost_USD\r\nevil.com,=HYPERLINK(\"x\"),0.1\r\nb.com,\"@SUM(1+1),x\",0.2\r\n",
			"Domain,Title\r\nevil.com,'=HYPERLINK(\"x\")\r\nb.com,\"'@SUM(1+1),x\"\r\n",
		},
		{
			"plus, minus, tab and carriage return",
			"Domain,Title\na.com,+cmd|' /C calc'!A0\nb.com,-2+3\nc.com,\"\tx\"\nd.com,\"\ry\"\n",
			"Domain,Title\na.com,'+cmd|' /C calc'!A0\nb.com,'-2+3\nc.com,\"'\tx\"\nd.com,\"'\ry\"\n",
		},
		{
			"numbers and ordinary text are untouched",
			"Domain,Score,Title\r\na.com,-1.5,Hello = world\r\nb.com,+2,\"-3e4\"\r\nc.com,,\"\"\r\n",
			"Domain,Score,Title\r\na.com,-1.5,Hello = world\r\nb.com,+2,\"-3e4\"\r\nc.com,,\"\"\r\n",
		},
	}
	for _, c := range cases {
		var out bytes.Buffer
		n, err := Copy(&out, iotest.OneByteReader(strings.NewReader(c.in)))
		if err != nil || out.String() != c.want || n != int64(len(c.want)) {
			t.Errorf("%s:\n got %q (%d, %v)\nwant %q", c.name, out.String(), n, err, c.want)
		}
	}
}
