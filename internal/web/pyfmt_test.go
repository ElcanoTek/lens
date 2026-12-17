// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package web

import "testing"

// htmlSafeJSON is Jinja's `| tojson`: the markup characters come out as
// JSON \u escapes, so the value cannot close the single-quoted attribute it
// is placed in or open a tag, and it still decodes to the same string.
func TestHTMLSafeJSONEscapesMarkupCharacters(t *testing.T) {
	got := htmlSafeJSON(map[string]any{"label": `</span><img src=x onerror=alert(1)>' & "`})
	want := `{"label": "\u003c/span\u003e\u003cimg src=x onerror=alert(1)\u003e\u0027 \u0026 \""}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}
