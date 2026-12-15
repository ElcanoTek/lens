// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package cost

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
)

// RunSpendMessage starts the one log line that reports a run's spend (the
// orchestrator writes it when the run ends). Spend is internal: the run log
// on disk keeps the line, and everything that shows a log to customers
// drops it (CopyWithoutSpend, WithoutSpendLines).
const RunSpendMessage = "OpenRouter spend for this run: "

// spendMarker is RunSpendMessage as it appears in a log line, after the
// logger's " - " separator.
const spendMarker = " - " + RunSpendMessage

// IsSpendLine reports whether a run-log line is the run's spend line.
func IsSpendLine(line string) bool {
	return strings.Contains(line, spendMarker)
}

// WithoutSpendLines returns lines without the run's spend line (the slice
// itself when there is none).
func WithoutSpendLines(lines []string) []string {
	if !slices.ContainsFunc(lines, IsSpendLine) {
		return lines
	}
	return slices.DeleteFunc(slices.Clone(lines), IsSpendLine)
}

// CopyWithoutSpend copies a run log from src to dst without its spend
// lines, keeping every other byte, and returns the bytes written. It works a
// line at a time, so memory stays bounded by the longest line.
func CopyWithoutSpend(dst io.Writer, src io.Reader) (int64, error) {
	in := bufio.NewReaderSize(src, 64<<10)
	out := bufio.NewWriterSize(dst, 64<<10)
	marker := []byte(spendMarker)
	var n int64
	for {
		line, err := in.ReadBytes('\n')
		if len(line) > 0 && !bytes.Contains(line, marker) {
			m, werr := out.Write(line)
			n += int64(m)
			if werr != nil {
				return n, werr
			}
		}
		if errors.Is(err, io.EOF) {
			return n, out.Flush()
		}
		if err != nil {
			_ = out.Flush()
			return n, err
		}
	}
}
