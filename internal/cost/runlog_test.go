// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package cost

import (
	"strings"
	"testing"
)

func TestCopyWithoutSpendDropsOnlyTheSpendLine(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"middle": {
			"a - x - INFO - start\r\nb - orchestration - INFO - " + RunSpendMessage + "$1.2345 over 3 calls\r\nc - x - INFO - end\r\n",
			"a - x - INFO - start\r\nc - x - INFO - end\r\n",
		},
		"last line, no newline": {
			"a - x - INFO - start\nb - orchestration - INFO - " + RunSpendMessage + "$0.0001 over 1 calls (1 without a reported cost)",
			"a - x - INFO - start\n",
		},
		// The raw response the client logs for an unparseable reply carries
		// the call's cost; logs written before this change have the same text.
		"raw response dump": {
			"a - x - INFO - start\nb - openrouter_client - ERROR - No tool_calls or parseable content in classification response; raw response: {\"usage\": {\"cost\": 0.0123}}\nc - x - ERROR - Failed to parse classification response\n",
			"a - x - INFO - start\nc - x - ERROR - Failed to parse classification response\n",
		},
		// A domain or message that merely mentions spend is not the line.
		"other text kept": {"a - x - INFO - spend: $5 for example.com\n", "a - x - INFO - spend: $5 for example.com\n"},
		"empty":           {"", ""},
	} {
		var out strings.Builder
		n, err := CopyWithoutSpend(&out, strings.NewReader(tc.in))
		if err != nil || out.String() != tc.want || n != int64(len(tc.want)) {
			t.Errorf("%s: %q (%d, %v), want %q", name, out.String(), n, err, tc.want)
		}
	}
}

func TestWithoutSpendLines(t *testing.T) {
	spend := "2026-12-15 10:00:09,000 - orchestration - INFO - " + RunSpendMessage + "$0.0012 over 2 calls"
	lines := []string{"a", spend, "b", "a note that mentions " + RunSpendMessage + "without the logger prefix"}
	got := WithoutSpendLines(lines)
	if strings.Join(got, "|") != "a|b|"+lines[3] {
		t.Fatalf("got %q", got)
	}
	if lines[1] != spend {
		t.Fatal("the caller's slice was changed")
	}
	if plain := []string{"a", "b"}; &WithoutSpendLines(plain)[0] != &plain[0] {
		t.Fatal("a slice without a spend line should come back as is")
	}
}
