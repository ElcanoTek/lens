// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package submit

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// The opener (running as the caller) streams the files it opened to the
// service half (running as the service) over a pipe; root only connects the
// two and never reads the bytes. The stream is a sequence of records:
//
//	kind (1 byte) then chunks of [uint32 big-endian length][bytes], ending
//	with a zero-length chunk
//
// kinds 'C' (the categories file, optional, first) and 'I' (the input),
// then a lone 'E' that marks the stream complete. A stream that stops
// before 'E' (the opener failed or was killed) is incomplete, and the
// service half queues nothing.
const (
	kindCategories = 'C'
	kindInput      = 'I'
	kindEnd        = 'E'
	chunkSize      = 64 << 10
)

// maxCategoriesBytes caps a streamed categories file.
const maxCategoriesBytes = 1 << 20

var errIncomplete = errors.New("the input stream ended early (the file could not be read)")

// writeRecord streams r as one record of kind.
func writeRecord(w io.Writer, kind byte, r io.Reader) error {
	if _, err := w.Write([]byte{kind}); err != nil {
		return err
	}
	buf := make([]byte, chunkSize)
	var hdr [4]byte
	for {
		n, err := r.Read(buf)
		if n > 0 {
			binary.BigEndian.PutUint32(hdr[:], uint32(n)) //nolint:gosec // n <= chunkSize
			if _, werr := w.Write(hdr[:]); werr != nil {
				return werr
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	binary.BigEndian.PutUint32(hdr[:], 0)
	_, err := w.Write(hdr[:])
	return err
}

// writeEnd marks the stream complete.
func writeEnd(w io.Writer) error {
	_, err := w.Write([]byte{kindEnd})
	return err
}

// readKind reads the next record's kind.
func readKind(r io.Reader) (byte, error) {
	var k [1]byte
	if _, err := io.ReadFull(r, k[:]); err != nil {
		return 0, errIncomplete
	}
	return k[0], nil
}

// readRecordBody copies one record's chunks to w, refusing more than limit
// bytes.
func readRecordBody(r io.Reader, w io.Writer, limit int64) error {
	var hdr [4]byte
	var total int64
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return errIncomplete
		}
		n := int64(binary.BigEndian.Uint32(hdr[:]))
		if n == 0 {
			return nil
		}
		if n > chunkSize {
			return fmt.Errorf("malformed input stream (chunk of %d bytes)", n)
		}
		if total += n; total > limit {
			return fmt.Errorf("file exceeds %d MB limit", limit/(1024*1024))
		}
		if _, err := io.CopyN(w, r, n); err != nil {
			return errIncomplete
		}
	}
}
