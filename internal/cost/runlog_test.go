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
