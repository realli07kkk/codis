// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package redis

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"

	"github.com/CodisLabs/codis/pkg/utils/bufio2"
)

// frameLimitsBuffer is far smaller than any long line or bulk these tests use,
// so every case crosses bufio.ErrBufferFull on the reader buffer.
const frameLimitsBuffer = 256

// sliceDecoder builds a Decoder over b with an explicit reader buffer size, so
// the tests can force the buffer-full paths deterministically without a socket.
func sliceDecoder(b []byte, bufsize int) *Decoder {
	return NewDecoderBuffer(bufio2.NewReaderBuffer(bytes.NewReader(b), make([]byte, bufsize)))
}

// repeatReader replays one frame forever, so a scanner can be benchmarked
// without IO overhead.
type repeatReader struct {
	data []byte
	off  int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		c := copy(p[n:], r.data[r.off:])
		n += c
		r.off = (r.off + c) % len(r.data)
	}
	return n, nil
}

// TestRespFrameScannerLongLines pins the fix for P0 defect 1: a single-line
// reply longer than the reader buffer must scan exactly like
// Decoder.decodeTextBytes, which read these lines with ReadBytes and therefore
// accepted any length. The old scanner used ReadSlice and failed with
// bufio.ErrBufferFull.
func TestRespFrameScannerLongLines(t *testing.T) {
	long := bytes.Repeat([]byte("e"), 1<<20)
	digits := bytes.Repeat([]byte("7"), 1<<20)
	cases := []struct {
		name string
		in   []byte
		typ  RespType
	}{
		{"string", append(append([]byte("+"), long...), '\r', '\n'), TypeString},
		{"error", append(append([]byte("-"), long...), '\r', '\n'), TypeError},
		{"int", append(append([]byte(":"), digits...), '\r', '\n'), TypeInt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, wantErr := NewDecoder(bytes.NewReader(tc.in)).Decode()
			if wantErr != nil {
				t.Fatalf("reference decoder rejected a %d-byte line: %v", len(tc.in), wantErr)
			}

			sc := NewRespFrameScanner(sliceDecoder(tc.in, frameLimitsBuffer))
			rep, err := sc.Scan()
			if err != nil {
				t.Fatalf("Scan() error: %v", err)
			}
			defer rep.Raw.Release()
			if got := rep.Raw.Bytes(); !bytes.Equal(got, tc.in) {
				t.Fatalf("raw = %d bytes, want %d", len(got), len(tc.in))
			}
			if rep.Type != tc.typ || rep.Type != want.Type {
				t.Fatalf("Type = %s, want %s (decoder %s)", rep.Type, tc.typ, want.Type)
			}
			if !rep.Canonical {
				t.Fatal("long line reported non-canonical")
			}
			if !bytes.Equal(rep.Raw.Bytes()[1:len(rep.Raw.Bytes())-2], want.Value) {
				t.Fatal("value mismatch with the reference decoder")
			}
		})
	}
}

// TestFrameScannerLongInline covers the legacy inline command form, whose line
// may also exceed the reader buffer.
func TestFrameScannerLongInline(t *testing.T) {
	key := bytes.Repeat([]byte("k"), 1<<20)
	in := append(append([]byte("GET "), key...), '\r', '\n')

	want, wantErr := NewDecoder(bytes.NewReader(in)).DecodeMultiBulk()
	if wantErr != nil {
		t.Fatalf("reference decoder rejected a %d-byte inline command: %v", len(in), wantErr)
	}

	sc := NewFrameScanner(sliceDecoder(in, frameLimitsBuffer))
	f, err := sc.Scan()
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	defer f.Raw.Release()
	if got := f.Raw.Bytes(); !bytes.Equal(got, in) {
		t.Fatalf("raw = %d bytes, want %d", len(got), len(in))
	}
	if f.NArgs != 1 {
		t.Fatalf("NArgs = %d, want 1", f.NArgs)
	}
	if f.Canonical {
		t.Fatal("inline command reported canonical")
	}
	// The frame must decode through the fallback decoder exactly like the
	// connection decoder decodes the same bytes.
	got, gotErr := NewFrameDecoder(8192).DecodeMultiBulk(f.Raw.Bytes())
	if gotErr != nil {
		t.Fatalf("FrameDecoder.DecodeMultiBulk: %v", gotErr)
	}
	if len(got) != len(want) {
		t.Fatalf("%d args, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i].Value, want[i].Value) {
			t.Fatalf("arg %d mismatch", i)
		}
	}
}

// TestRespFrameScannerBulkOverBuffer pins the large-bulk path: a payload far
// larger than the reader buffer must scan and match the reference decoder.
func TestRespFrameScannerBulkOverBuffer(t *testing.T) {
	const payloadLen = 8 << 20
	payload := make([]byte, payloadLen)
	for i := range payload {
		payload[i] = byte(i*7 + 3)
	}
	frame := make([]byte, 0, payloadLen+16)
	frame = append(frame, fmt.Sprintf("$%d\r\n", payloadLen)...)
	frame = append(frame, payload...)
	frame = append(frame, '\r', '\n')

	want, wantErr := NewDecoder(bytes.NewReader(frame)).Decode()
	if wantErr != nil {
		t.Fatalf("reference decoder rejected the frame: %v", wantErr)
	}

	sc := NewRespFrameScanner(sliceDecoder(frame, frameLimitsBuffer))
	rep, err := sc.Scan()
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	defer rep.Raw.Release()
	if got := rep.Raw.Len(); got != len(frame) {
		t.Fatalf("raw = %d bytes, want %d", got, len(frame))
	}
	if !bytes.Equal(rep.Raw.Bytes(), frame) {
		t.Fatal("raw bytes differ from the input frame")
	}
	if rep.Type != TypeBulkBytes || !rep.Canonical {
		t.Fatalf("Type = %s, Canonical = %v", rep.Type, rep.Canonical)
	}
	if !bytes.Equal(want.Value, payload) {
		t.Fatal("reference decoder payload mismatch")
	}
}

// TestFrameScannerBulkOverBuffer is the command-frame twin of the previous
// test, with an 8 MiB value inside a SET.
func TestFrameScannerBulkOverBuffer(t *testing.T) {
	const payloadLen = 8 << 20
	payload := make([]byte, payloadLen)
	for i := range payload {
		payload[i] = byte(i*11 + 5)
	}
	frame := make([]byte, 0, payloadLen+48)
	frame = append(frame, fmt.Sprintf("*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$%d\r\n", payloadLen)...)
	frame = append(frame, payload...)
	frame = append(frame, '\r', '\n')

	want, wantErr := NewDecoder(bytes.NewReader(frame)).DecodeMultiBulk()
	if wantErr != nil {
		t.Fatalf("reference decoder rejected the frame: %v", wantErr)
	}

	sc := NewFrameScanner(sliceDecoder(frame, frameLimitsBuffer))
	f, err := sc.Scan()
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	defer f.Raw.Release()
	if !bytes.Equal(f.Raw.Bytes(), frame) {
		t.Fatal("raw bytes differ from the input frame")
	}
	if f.NArgs != 3 || string(f.Op) != "SET" || string(f.HashKey) != "k" {
		t.Fatalf("NArgs = %d, Op = %q, HashKey = %q", f.NArgs, f.Op, f.HashKey)
	}
	if !bytes.Equal(want[2].Value, payload) {
		t.Fatal("reference decoder payload mismatch")
	}
}

// TestRespFrameScannerBogusBulkLengthAlloc pins the fix for P0 defect 2: a
// declared length near MaxBulkBytesLen must not reserve that much memory before
// the bytes arrive, and must fail exactly like Decoder.readFull does.
func TestRespFrameScannerBogusBulkLengthAlloc(t *testing.T) {
	huge := []byte(fmt.Sprintf("$%d\r\n", MaxBulkBytesLen))
	cases := []struct {
		name string
		in   []byte
	}{
		{"header only", huge},
		{"few bytes", append(append([]byte{}, huge...), bytes.Repeat([]byte{'x'}, 1000)...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec := sliceDecoder(tc.in, frameLimitsBuffer)
			_, wantErr := dec.Decode()
			if wantErr == nil {
				t.Fatal("reference decoder accepted a truncated bulk")
			}

			sc := NewRespFrameScanner(sliceDecoder(tc.in, frameLimitsBuffer))
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			_, err := sc.Scan()
			runtime.ReadMemStats(&after)
			if err == nil {
				t.Fatal("Scan() accepted a truncated bulk")
			}
			if got, want := err.Error(), wantErr.Error(); got != want {
				t.Fatalf("Scan() error = %q, want %q (reference decoder)", got, want)
			}
			alloc := after.TotalAlloc - before.TotalAlloc
			t.Logf("declared %d bytes, received %d: error %q, allocated %d bytes",
				MaxBulkBytesLen, len(tc.in)-len(huge), err, alloc)
			if alloc > 4<<20 {
				t.Fatalf("scan allocated %d bytes for a bogus %d-byte bulk length", alloc, MaxBulkBytesLen)
			}
		})
	}
}

// TestFrameScannerBogusBulkLengthAlloc is the command-frame twin.
func TestFrameScannerBogusBulkLengthAlloc(t *testing.T) {
	in := []byte(fmt.Sprintf("*1\r\n$%d\r\n", MaxBulkBytesLen))
	ref := sliceDecoder(in, frameLimitsBuffer)
	_, wantErr := ref.DecodeMultiBulk()
	if wantErr == nil {
		t.Fatal("reference decoder accepted a truncated bulk")
	}

	sc := NewFrameScanner(sliceDecoder(in, frameLimitsBuffer))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := sc.Scan()
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("Scan() accepted a truncated bulk")
	}
	if got, want := err.Error(), wantErr.Error(); got != want {
		t.Fatalf("Scan() error = %q, want %q (reference decoder)", got, want)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 4<<20 {
		t.Fatalf("scan allocated %d bytes for a bogus %d-byte bulk length", alloc, MaxBulkBytesLen)
	}
}

// TestFrameScannersTruncatedBulkErrors pins the truncation error each scanner
// reports against Decoder.readFull, which split bulk bodies at one chunk: a
// short body reported io.ErrUnexpectedEOF, a body over the chunk the plain
// io.EOF from the chunked copy.
func TestFrameScannersTruncatedBulkErrors(t *testing.T) {
	longBody := append([]byte("$2000000\r\n"), bytes.Repeat([]byte{'x'}, 1000)...)
	cases := []struct {
		name  string
		in    []byte
		reply bool
		want  string
	}{
		{"reply short bulk", []byte("$100\r\nabc"), true, "unexpected EOF"},
		{"reply long bulk", longBody, true, "EOF"},
		{"command short bulk", []byte("*1\r\n$100\r\nabc"), false, "unexpected EOF"},
		{"command long bulk", append([]byte("*1\r\n"), longBody...), false, "EOF"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var wantErr, err error
			if tc.reply {
				_, wantErr = sliceDecoder(tc.in, frameLimitsBuffer).Decode()
				_, err = NewRespFrameScanner(sliceDecoder(tc.in, frameLimitsBuffer)).Scan()
			} else {
				_, wantErr = sliceDecoder(tc.in, frameLimitsBuffer).DecodeMultiBulk()
				_, err = NewFrameScanner(sliceDecoder(tc.in, frameLimitsBuffer)).Scan()
			}
			if wantErr == nil || wantErr.Error() != tc.want {
				t.Fatalf("reference decoder error = %v, want %q", wantErr, tc.want)
			}
			if err == nil || err.Error() != wantErr.Error() {
				t.Fatalf("Scan() error = %v, want %q", err, wantErr.Error())
			}
		})
	}
}

// TestFrameScannersRejectLongHeadersLikeDecoder pins that only the text lines
// grew: a bulk/array header longer than the reader buffer is still rejected,
// exactly as Decoder.decodeInt rejects it.
func TestFrameScannersRejectLongHeadersLikeDecoder(t *testing.T) {
	longDigits := bytes.Repeat([]byte("1"), frameLimitsBuffer*4)
	cases := []struct {
		name  string
		in    []byte
		reply bool
	}{
		{"bulk header", append(append([]byte("$"), longDigits...), '\r', '\n'), true},
		{"array header", append(append([]byte("*"), longDigits...), '\r', '\n'), true},
		{"command bulk header", append(append([]byte("*1\r\n$"), longDigits...), '\r', '\n'), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var wantErr error
			if tc.reply {
				_, wantErr = sliceDecoder(tc.in, frameLimitsBuffer).Decode()
			} else {
				_, wantErr = sliceDecoder(tc.in, frameLimitsBuffer).DecodeMultiBulk()
			}
			if wantErr == nil {
				t.Fatal("reference decoder accepted an oversized header")
			}
			var err error
			if tc.reply {
				_, err = NewRespFrameScanner(sliceDecoder(tc.in, frameLimitsBuffer)).Scan()
			} else {
				_, err = NewFrameScanner(sliceDecoder(tc.in, frameLimitsBuffer)).Scan()
			}
			if err == nil {
				t.Fatal("Scan() accepted an oversized header")
			}
			if got, want := err.Error(), wantErr.Error(); got != want {
				t.Fatalf("Scan() error = %q, want %q (reference decoder)", got, want)
			}
		})
	}
}

// TestFrameScanHotPathZeroAlloc keeps the M3-P6 result: ordinary command and
// reply frames allocate nothing at all.
func TestFrameScanHotPathZeroAlloc(t *testing.T) {
	command := []byte("*2\r\n$3\r\nGET\r\n$8\r\nuser:123\r\n")
	sc := NewFrameScanner(NewDecoder(&repeatReader{data: command}))
	if got := testing.AllocsPerRun(1000, func() {
		f, err := sc.Scan()
		if err != nil {
			t.Fatal(err)
		}
		f.Raw.Release()
	}); got != 0 {
		t.Fatalf("command scan allocs/op = %v, want 0", got)
	}

	for _, reply := range [][]byte{
		[]byte("+OK\r\n"),
		[]byte(":42\r\n"),
		[]byte("$128\r\n" + string(make([]byte, 128)) + "\r\n"),
		[]byte("*2\r\n$1\r\na\r\n:1\r\n"),
	} {
		rc := NewRespFrameScanner(NewDecoder(&repeatReader{data: reply}))
		if got := testing.AllocsPerRun(1000, func() {
			rep, err := rc.Scan()
			if err != nil {
				t.Fatal(err)
			}
			rep.Raw.Release()
		}); got != 0 {
			t.Fatalf("reply scan of %q allocs/op = %v, want 0", reply, got)
		}
	}
}

// TestFrameScannerPoisoning is the Decoder.DecodeMultiBulk contract: a protocol
// error poisons the decoder with the same error the reference decoder stores.
func TestFrameScannerPoisoning(t *testing.T) {
	cases := []string{
		"*0\r\n",
		"*-1\r\n",
		"*1\r\n+a\r\n",
		"*2\r\n$3\r\nGET\r\n$1\r\nkXX",
		"*2\r\n$3\r\nGET\r\n$-2\r\n",
	}
	for _, in := range cases {
		t.Run(in, func(t *testing.T) {
			ref := sliceDecoder([]byte(in), frameLimitsBuffer)
			_, wantErr := ref.DecodeMultiBulk()
			if wantErr == nil || ref.Err == nil {
				t.Fatal("reference decoder did not reject or poison")
			}

			dec := sliceDecoder([]byte(in), frameLimitsBuffer)
			sc := NewFrameScanner(dec)
			_, err := sc.Scan()
			if err == nil {
				t.Fatal("Scan() accepted a protocol error")
			}
			if dec.Err == nil {
				t.Fatal("scanner did not poison the decoder")
			}
			if got, want := dec.Err.Error(), ref.Err.Error(); got != want {
				t.Fatalf("poisoned with %q, want %q", got, want)
			}
		})
	}
}

var benchCommandFrame = []byte("*2\r\n$3\r\nGET\r\n$8\r\nuser:123\r\n")

var benchReplyFrames = map[string][]byte{
	"status": []byte("+OK\r\n"),
	"int":    []byte(":42\r\n"),
	"bulk":   []byte("$128\r\n" + string(make([]byte, 128)) + "\r\n"),
}

func BenchmarkFrameScannerCommand(b *testing.B) {
	b.SetBytes(int64(len(benchCommandFrame)))
	b.ReportAllocs()
	sc := NewFrameScanner(NewDecoder(&repeatReader{data: benchCommandFrame}))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		f, err := sc.Scan()
		if err != nil {
			b.Fatal(err)
		}
		f.Raw.Release()
	}
}

func BenchmarkRespFrameScannerReply(b *testing.B) {
	for name, frame := range benchReplyFrames {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(frame)))
			b.ReportAllocs()
			sc := NewRespFrameScanner(NewDecoder(&repeatReader{data: frame}))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rep, err := sc.Scan()
				if err != nil {
					b.Fatal(err)
				}
				rep.Raw.Release()
			}
		})
	}
}
