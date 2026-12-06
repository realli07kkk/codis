// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package redis

import (
	"bytes"
	"net"
	"testing"
	"time"
)

// framePair returns a FrameScanner reading from one end of an in-memory pipe,
// plus the writer end.
func framePair(t *testing.T) (*FrameScanner, net.Conn, *Conn) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	c := NewConn(client, 64*1024, 4096)
	return NewFrameScanner(c.Decoder), server, c
}

// writeAll sends p on a net.Pipe conn and closes it, so a scan that needs more
// bytes than p holds fails with EOF instead of blocking forever.
func writeAll(t *testing.T, w net.Conn, p []byte) {
	t.Helper()
	_ = w.SetWriteDeadline(time.Now().Add(10 * time.Second))
	go func() {
		_, _ = w.Write(p)
		_ = w.Close()
	}()
}

func TestFrameScannerArrayRequests(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		op        string
		key       string
		nargs     int
		canonical bool
	}{
		{"get", "*2\r\n$3\r\nGET\r\n$1\r\nk\r\n", "GET", "k", 2, true},
		{"lowercase", "*2\r\n$3\r\nget\r\n$1\r\nk\r\n", "get", "k", 2, true},
		{"set", "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$5\r\nvalue\r\n", "SET", "k", 3, true},
		{"no key", "*1\r\n$4\r\nPING\r\n", "PING", "", 1, true},
		{"empty value", "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$0\r\n\r\n", "SET", "k", 3, true},
		{"nil value", "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$-1\r\n", "SET", "k", 3, true},
		{"binary key", "*2\r\n$3\r\nGET\r\n$3\r\n\x00\xff\x01\r\n", "GET", "\x00\xff\x01", 2, true},
		// A non-canonical bulk length still scans, but must not take the raw
		// path: the AST encoder would rewrite it.
		{"plus length", "*2\r\n$3\r\nGET\r\n$+1\r\nk\r\n", "GET", "k", 2, false},
		{"leading zero", "*2\r\n$3\r\nGET\r\n$01\r\nk\r\n", "GET", "k", 2, false},
		{"inline", "GET k\r\n", "", "", 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc, w, _ := framePair(t)
			writeAll(t, w, []byte(tc.in))
			f, err := sc.Scan()
			if err != nil {
				t.Fatalf("Scan() error: %v", err)
			}
			if got := string(f.Raw.Bytes()); got != tc.in {
				t.Fatalf("raw = %q, want %q", got, tc.in)
			}
			if f.NArgs != tc.nargs {
				t.Fatalf("NArgs = %d, want %d", f.NArgs, tc.nargs)
			}
			if f.Canonical != tc.canonical {
				t.Fatalf("Canonical = %v, want %v", f.Canonical, tc.canonical)
			}
			if tc.canonical {
				if got := string(f.Op); got != tc.op {
					t.Fatalf("Op = %q, want %q", got, tc.op)
				}
				if got := string(f.HashKey); got != tc.key {
					t.Fatalf("HashKey = %q, want %q", got, tc.key)
				}
			}
			if f.Raw.Refcnt() != 1 {
				t.Fatalf("refcnt = %d, want 1", f.Raw.Refcnt())
			}
			if !f.Raw.Release() {
				t.Fatal("Release did not reach zero")
			}
		})
	}
}

func TestFrameScannerLargeFrame(t *testing.T) {
	sc, w, _ := framePair(t)
	value := bytes.Repeat([]byte{0xab, 0x00, 'x'}, 10000)
	frame := append([]byte("*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$30000\r\n"), value...)
	frame = append(frame, '\r', '\n')
	writeAll(t, w, frame)
	f, err := sc.Scan()
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if !bytes.Equal(f.Raw.Bytes(), frame) {
		t.Fatal("large frame was not copied verbatim")
	}
	f.Raw.Release()
}

func TestFrameScannerEmptyLineIsIgnored(t *testing.T) {
	sc, w, _ := framePair(t)
	writeAll(t, w, []byte("\r\n"))
	f, err := sc.Scan()
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if f.NArgs != 0 {
		t.Fatalf("NArgs = %d, want 0", f.NArgs)
	}
	f.Raw.Release()
}

func TestFrameScannerProtocolErrors(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want error
	}{
		{"zero args", "*0\r\n", ErrBadArrayLen},
		{"negative args", "*-1\r\n", ErrBadArrayLen},
		{"non bulk arg", "*1\r\n+a\r\n", ErrBadMultiBulkContent},
		{"bad crlf", "*2\r\n$3\r\nGET\r\n$1\r\nkXX", ErrBadCRLFEnd},
		{"bad bulk len", "*2\r\n$3\r\nGET\r\n$-2\r\n", ErrBadBulkBytesLen},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc, w, _ := framePair(t)
			writeAll(t, w, []byte(tc.in))
			if _, err := sc.Scan(); err == nil {
				t.Fatal("Scan() succeeded, want an error")
			}
		})
	}
}

func TestRespFrameScannerReplies(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		typ       RespType
		canonical bool
	}{
		{"string", "+OK\r\n", TypeString, true},
		{"error", "-WRONGTYPE bad\r\n", TypeError, true},
		{"int", ":42\r\n", TypeInt, true},
		{"bulk", "$5\r\nhello\r\n", TypeBulkBytes, true},
		{"empty bulk", "$0\r\n\r\n", TypeBulkBytes, true},
		{"nil bulk", "$-1\r\n", TypeBulkBytes, true},
		{"array", "*2\r\n$1\r\na\r\n:1\r\n", TypeArray, true},
		{"empty array", "*0\r\n", TypeArray, true},
		{"nil array", "*-1\r\n", TypeArray, true},
		{"nested", "*1\r\n*1\r\n$1\r\nx\r\n", TypeArray, true},
		{"binary bulk", "$3\r\n\x00\xff\x01\r\n", TypeBulkBytes, true},
		{"non canonical", "*1\r\n$01\r\nx\r\n", TypeArray, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			c := NewConn(client, 4096, 4096)
			sc := NewRespFrameScanner(c.Decoder)
			writeAll(t, server, []byte(tc.in))
			rep, err := sc.Scan()
			if err != nil {
				t.Fatalf("Scan() error: %v", err)
			}
			if got := string(rep.Raw.Bytes()); got != tc.in {
				t.Fatalf("raw = %q, want %q", got, tc.in)
			}
			if rep.Type != tc.typ {
				t.Fatalf("Type = %s, want %s", rep.Type, tc.typ)
			}
			if rep.Canonical != tc.canonical {
				t.Fatalf("Canonical = %v, want %v", rep.Canonical, tc.canonical)
			}
			rep.Raw.Release()
		})
	}
}

func TestRespFrameScannerRejectsBadFrames(t *testing.T) {
	cases := []string{
		"x1\r\n",
		"$3\r\nabXX",
		"$-2\r\n",
		"*-2\r\n",
	}
	for _, in := range cases {
		client, server := net.Pipe()
		c := NewConn(client, 4096, 4096)
		sc := NewRespFrameScanner(c.Decoder)
		writeAll(t, server, []byte(in))
		if _, err := sc.Scan(); err == nil {
			t.Fatalf("Scan(%q) succeeded, want an error", in)
		}
		client.Close()
		server.Close()
	}
}

// TestRawBufferRefcount pins the explicit lifetime contract: exactly one
// Release observes the zero transition, Retain delays it, and Release below
// zero is refused instead of corrupting the pool.
func TestRawBufferRefcount(t *testing.T) {
	b := NewRawBuffer([]byte("*1\r\n$1\r\na\r\n"))
	if got := b.Refcnt(); got != 1 {
		t.Fatalf("initial refcnt = %d, want 1", got)
	}
	b.Retain()
	if got := b.Refcnt(); got != 2 {
		t.Fatalf("refcnt after Retain = %d, want 2", got)
	}
	if b.Release() {
		t.Fatal("first Release reached zero with a remaining reference")
	}
	if !b.Release() {
		t.Fatal("last Release did not report the zero transition")
	}
}

func TestRawBufferReleaseBelowZero(t *testing.T) {
	b := NewRawBuffer(make([]byte, 8))
	b.Release()
	// A second release is a contract violation. It must not recycle twice; the
	// pool stays consistent and the flag below is irrelevant to callers.
	if b.Release() {
		t.Fatal("double Release reported a zero transition")
	}
}

// TestFrameDecoderMatchesConnectionDecoder proves the fallback decoder used by
// the raw path builds the same AST as the connection decoder.
func TestFrameDecoderMatchesConnectionDecoder(t *testing.T) {
	frames := []string{
		"*2\r\n$3\r\nGET\r\n$1\r\nk\r\n",
		"*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$5\r\nvalue\r\n",
		"*1\r\n$4\r\nPING\r\n",
		"GET k\r\n",
	}
	for _, frame := range frames {
		want, wantErr := NewDecoder(bytes.NewReader([]byte(frame))).DecodeMultiBulk()
		fd := NewFrameDecoder(8192)
		got, gotErr := fd.DecodeMultiBulk([]byte(frame))
		if (wantErr == nil) != (gotErr == nil) {
			t.Fatalf("frame %q: error mismatch: %v vs %v", frame, wantErr, gotErr)
		}
		if wantErr != nil {
			continue
		}
		if len(want) != len(got) {
			t.Fatalf("frame %q: %d args, want %d", frame, len(got), len(want))
		}
		for i := range want {
			if !bytes.Equal(want[i].Value, got[i].Value) {
				t.Fatalf("frame %q arg %d = %q, want %q", frame, i, got[i].Value, want[i].Value)
			}
		}
	}
}

func TestRespFrameScannerRoundTripsArbitraryReplies(t *testing.T) {
	// Every reply shape the AST decoder accepts must scan and, when canonical,
	// come back byte for byte.
	replies := []string{
		"+OK\r\n", "-ERR x\r\n", ":0\r\n", ":-1\r\n",
		"$0\r\n\r\n", "$-1\r\n", "$5\r\nab\rcd\r\n",
		"*0\r\n", "*-1\r\n", "*2\r\n+OK\r\n*1\r\n:1\r\n",
	}
	for _, reply := range replies {
		client, server := net.Pipe()
		c := NewConn(client, 4096, 4096)
		sc := NewRespFrameScanner(c.Decoder)
		writeAll(t, server, []byte(reply))
		rep, err := sc.Scan()
		if err != nil {
			t.Fatalf("scan %q: %v", reply, err)
		}
		if !rep.Canonical {
			t.Fatalf("%q reported non-canonical", reply)
		}
		if string(rep.Raw.Bytes()) != reply {
			t.Fatalf("raw = %q, want %q", rep.Raw.Bytes(), reply)
		}
		rep.Raw.Release()
		client.Close()
		server.Close()
	}
}
