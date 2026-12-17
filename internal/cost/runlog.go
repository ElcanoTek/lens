// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package cost

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"slices"
)

// RunSpendMessage starts the one log line that reports a run's spend (the
// orchestrator writes it when the run ends). Spend is internal: the run log
// on disk keeps the line, and everything that shows a log to customers
// drops it (CopyWithoutSpend, WithoutSpendLines).
const RunSpendMessage = "OpenRouter spend for this run: "

// RawResponseMessage introduces the raw OpenRouter response the client logs
// when it cannot parse a reply. The response's usage carries the call's
// billed cost, so those lines are spend lines too.
const RawResponseMessage = "; raw response: "

// spendMarkers are what mark a spend line: RunSpendMessage as it appears in
// a log line, after the logger's " - " separator, and RawResponseMessage.
var spendMarkers = [][]byte{[]byte(" - " + RunSpendMessage), []byte(RawResponseMessage)}

// IsSpendLine reports whether a run-log line records spend: the run's spend
// line or a raw response dump.
func IsSpendLine(line string) bool {
	return isSpendLine([]byte(line))
}

func isSpendLine(line []byte) bool {
	for _, m := range spendMarkers {
		if bytes.Contains(line, m) {
			return true
		}
	}
	return false
}

// WithoutSpendLines returns lines without the spend lines (the slice itself
// when there is none).
func WithoutSpendLines(lines []string) []string {
	if !slices.ContainsFunc(lines, IsSpendLine) {
		return lines
	}
	return slices.DeleteFunc(slices.Clone(lines), IsSpendLine)
}

// CopyWithoutSpend copies a run log from src to dst without its spend
// lines (IsSpendLine), keeping every other byte, and returns the bytes written. It works a
// line at a time, so memory stays bounded by the longest line.
func CopyWithoutSpend(dst io.Writer, src io.Reader) (int64, error) {
	in := bufio.NewReaderSize(src, 64<<10)
	out := bufio.NewWriterSize(dst, 64<<10)
	var n int64
	for {
		line, err := in.ReadBytes('\n')
		if len(line) > 0 && !isSpendLine(line) {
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
