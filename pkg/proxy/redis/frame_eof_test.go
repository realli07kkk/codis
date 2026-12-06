// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package redis

import (
	"bytes"
	"fmt"
	"io"
	"testing"

	"github.com/CodisLabs/codis/pkg/utils/errors"
)

// truncatedReplyErrors scans p as one reply with both the raw frame scanner
// and the AST decoder and returns the unwrapped error of each.
func truncatedReplyErrors(t *testing.T, p []byte) (scanner, decoder error) {
	t.Helper()
	sc := NewRespFrameScanner(NewDecoder(bytes.NewReader(p)))
	if reply, err := sc.Scan(); err == nil {
		t.Fatalf("frame scanner accepted the truncated reply: %v", reply)
	} else {
		scanner = errors.Cause(err)
	}
	_, err := Decode(bytes.NewReader(p))
	if err == nil {
		t.Fatal("decoder accepted the truncated reply")
	}
	return scanner, errors.Cause(err)
}

// TestRespFrameScannerTruncatedBulkEOFMatchesDecoder locks readBulk's truncation
// errors to Decoder.readFull. The pre-fix readBulk upgraded every io.EOF to
// io.ErrUnexpectedEOF, so a bulk whose body had not arrived at all reported a
// different error on the raw path than on the AST path.
func TestRespFrameScannerTruncatedBulkEOFMatchesDecoder(t *testing.T) {
	large := fmt.Sprintf("$%d\r\n", maxBulkChunk+10)
	cases := []struct {
		name  string
		frame string
		want  error
	}{
		{"no body", "$5\r\n", io.EOF},
		{"partial body", "$5\r\nabc", io.ErrUnexpectedEOF},
		{"body without crlf", "$5\r\nabcde", io.ErrUnexpectedEOF},
		{"nil body", "$-1\r\n", nil},
		{"large header, no body", large, io.EOF},
		{"large header, partial body", large + "0123456789abcdef", io.EOF},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.want == nil {
				// A nil bulk is a complete reply, not a truncation.
				sc := NewRespFrameScanner(NewDecoder(bytes.NewReader([]byte(tc.frame))))
				if _, err := sc.Scan(); err != nil {
					t.Fatalf("frame scanner rejected a complete nil bulk: %v", err)
				}
				return
			}
			scannerErr, decoderErr := truncatedReplyErrors(t, []byte(tc.frame))
			if decoderErr != tc.want {
				t.Fatalf("decoder error = %v, want %v", decoderErr, tc.want)
			}
			if scannerErr != decoderErr {
				t.Fatalf("frame scanner error = %v, decoder error = %v: the raw and AST paths must agree", scannerErr, decoderErr)
			}
		})
	}
}

// TestFrameScannerTruncatedCommandEOFMatchesDecoder is the same contract for a
// command frame: a bulk argument whose body never arrived is io.EOF, while a
// partially received one is io.ErrUnexpectedEOF.
func TestFrameScannerTruncatedCommandEOFMatchesDecoder(t *testing.T) {
	cases := []struct {
		name  string
		frame string
		want  error
	}{
		{"key body missing", "*2\r\n$3\r\nGET\r\n$1\r\n", io.EOF},
		{"key body partial", "*2\r\n$3\r\nGET\r\n$3\r\nab", io.ErrUnexpectedEOF},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := NewFrameScanner(NewDecoder(bytes.NewReader([]byte(tc.frame))))
			if frame, err := sc.Scan(); err == nil {
				t.Fatalf("frame scanner accepted the truncated command: %v", frame)
			} else if got := errors.Cause(err); got != tc.want {
				t.Fatalf("frame scanner error = %v, want %v", got, tc.want)
			}
			d := NewDecoder(bytes.NewReader([]byte(tc.frame)))
			if _, err := d.DecodeMultiBulk(); err == nil {
				t.Fatal("decoder accepted the truncated command")
			} else if got := errors.Cause(err); got != tc.want {
				t.Fatalf("decoder error = %v, want %v", got, tc.want)
			}
		})
	}
}
