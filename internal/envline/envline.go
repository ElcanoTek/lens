// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package envline writes one KEY=value statement of a Lens .env so that
// every reader of the file takes the same value from it: systemd's
// EnvironmentFile= (lens serve's environment), POSIX shell words (lens
// internal migrate-access-db) and Lens's dotenv (lens access, lens token,
// which load the instance's .env themselves).
package envline

import (
	"strings"
	"unicode"
)

// Unportable says what a value Format refuses has, for an error message:
// "KEY's value has " + Unportable.
const Unportable = "a backslash, a ${...} (which Lens's .env reader expands and systemd does not), a line break, " +
	"or a single quote together with a double quote, $ or backtick"

// Format returns KEY='value', or KEY="value" for a value with a single
// quote, followed by a newline: forms all three readers take as the same
// bytes, expanding nothing. ok is false for a value that has no such form:
//   - a backslash (an escape in dotenv's quotes and systemd's, not in the
//     shell's single quotes);
//   - "${" (dotenv expands ${VAR} even inside single quotes; systemd and
//     the shell do not);
//   - a single quote together with a double quote, $ or backtick;
//   - a character one of the readers ends a line at (HasControl).
func Format(key, value string) (line string, ok bool) {
	switch {
	case HasControl(value), strings.Contains(value, "${"):
		return "", false
	case !strings.ContainsAny(value, `'\`):
		return key + "='" + value + "'\n", true
	case !strings.ContainsAny(value, "\"\\$`"):
		return key + `="` + value + "\"\n", true
	}
	return "", false
}

// HasControl reports whether s holds a C0 or C1 control character, DEL, or
// a Unicode line or paragraph separator: every character one of the .env
// readers ends a line at (migrate-access-db splits as Python's splitlines
// does, U+0085, U+2028 and U+2029 included).
func HasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}
