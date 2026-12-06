// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package redis

import (
	"bufio"
	"io"
	"math"
	"sync"
	"sync/atomic"

	"github.com/CodisLabs/codis/pkg/utils/bufio2"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

// P6/P7 of doc/performance_10x_optimization_design_zh.md: raw RESP2 frame
// passthrough with an explicit buffer lifetime.
//
// A FrameScanner cuts one client command out of the connection stream without
// building the []*Resp AST. A RespFrameScanner does the same for one backend
// reply. Both copy the frame bytes into a RawBuffer whose lifetime is governed
// by an explicit refcount, so the bytes can travel to the backend writer
// without aliasing the connection's read buffer.

// rawSlabSize is the pooled block size. Ordinary single-key commands and
// replies fit in one slab, so the steady state performs no heap allocation for
// the frame bytes at all.
const rawSlabSize = 4096

// maxFrameDepth bounds the reply nesting a RespFrameScanner accepts. The AST
// decoder has no such bound; real Redis/Valkey replies nest two levels (EXEC,
// script results), so 512 leaves a wide margin while turning a hostile reply
// into an ordinary decode error instead of an unbounded recursion.
const maxFrameDepth = 512

var (
	rawSlabPool = sync.Pool{New: func() any {
		b := make([]byte, rawSlabSize)
		return &b
	}}
	rawBufferPool = sync.Pool{New: func() any {
		return &RawBuffer{}
	}}

	// Optional diagnostics used by the P7 tests to prove the refcount always
	// returns to zero. The branch is one predictable atomic load on the buffer
	// creation/release paths only; it is off in production.
	rawBufferTrack atomic.Bool
	rawBufferLive  atomic.Int64
	rawBufferPeak  atomic.Int64
)

// EnableRawBufferTracking turns on the live-buffer counter used by tests and
// resets it.
func EnableRawBufferTracking() {
	rawBufferLive.Store(0)
	rawBufferPeak.Store(0)
	rawBufferTrack.Store(true)
}

// DisableRawBufferTracking turns the counter off.
func DisableRawBufferTracking() { rawBufferTrack.Store(false) }

// RawBuffersLive reports how many RawBuffers currently hold a reference. It is
// only meaningful while tracking is enabled.
func RawBuffersLive() int64 { return rawBufferLive.Load() }

// RawBuffersPeak reports the highest live count observed since tracking was
// enabled.
func RawBuffersPeak() int64 { return rawBufferPeak.Load() }

func trackBufferCreated(rb *RawBuffer) {
	if rawBufferTrack.Load() {
		// The buffer crosses goroutines (reader -> backend writer), so the
		// tracking flag it carries must be atomic too.
		rb.tracked.Store(true)
		n := rawBufferLive.Add(1)
		for {
			peak := rawBufferPeak.Load()
			if n <= peak || rawBufferPeak.CompareAndSwap(peak, n) {
				break
			}
		}
	}
}

func trackBufferReleased(rb *RawBuffer) {
	if rb.tracked.Load() {
		rb.tracked.Store(false)
		rawBufferLive.Add(-1)
	}
}

// RawBuffer is one refcounted RESP frame.
//
// Ownership: NewRawBuffer and the scanners return a buffer with refcnt == 1.
// Every holder releases exactly once with Release. The bytes are recycled when
// the last holder releases, so no holder may touch Bytes after its own Release.
// Retain is only meaningful before the last Release and exists for the mirror
// handoff described by P7.
type RawBuffer struct {
	refcnt atomic.Int32

	// Type is the RESP type byte of a scanned reply. It is 0 for a request
	// frame, which always starts with '*'.
	Type RespType

	// Canonical reports whether every RESP2 integer header in the frame used
	// the canonical form Redis itself emits. A non-canonical reply is
	// re-encoded through the AST path so the client sees exactly what the
	// legacy encoder produced.
	Canonical bool

	buf []byte
	// slab is the pooled backing store buf points into, or nil for a frame
	// that outgrew it. Keeping the pool pointer (not the slice) is what makes
	// the release side allocation free.
	slab *[]byte
	// tracked marks a buffer that the optional P7 diagnostics counted at
	// creation; its Release decrements the same counter.
	tracked atomic.Bool
}

// NewRawBuffer returns a buffer with the given content, ready to use with a
// refcount of one.
func NewRawBuffer(b []byte) *RawBuffer {
	n := len(b)
	rb := rawBufferPool.Get().(*RawBuffer)
	rb.refcnt.Store(1)
	if n <= rawSlabSize {
		slab := rawSlabPool.Get().(*[]byte)
		copy(*slab, b)
		rb.buf = (*slab)[:n]
		rb.slab = slab
	} else {
		rb.buf = make([]byte, n)
		copy(rb.buf, b)
	}
	trackBufferCreated(rb)
	return rb
}

// Bytes returns the frame bytes. They are valid until Release is called by this
// holder.
func (b *RawBuffer) Bytes() []byte { return b.buf }

// Len returns the frame length.
func (b *RawBuffer) Len() int { return len(b.buf) }

// Refcnt reports the current reference count. It is only intended for tests
// and diagnostics.
func (b *RawBuffer) Refcnt() int32 { return b.refcnt.Load() }

// Retain adds one reference. Call it before handing the buffer to another
// goroutine that will Release it.
func (b *RawBuffer) Retain() { b.refcnt.Add(1) }

// Release drops one reference and recycles the buffer when the count reaches
// zero. It reports whether this call released the last reference.
func (b *RawBuffer) Release() bool {
	n := b.refcnt.Add(-1)
	if n > 0 {
		return false
	}
	if n < 0 {
		log.Errorf("redis: RawBuffer released %d times too many", -n)
		return false
	}
	slab := b.slab
	b.buf, b.slab = nil, nil
	b.Type, b.Canonical = 0, false
	if slab != nil {
		rawSlabPool.Put(slab)
	}
	// Account before the struct can be handed to another goroutine by the
	// pool, so a new creation can never interleave with this release.
	trackBufferReleased(b)
	rawBufferPool.Put(b)
	return true
}

// rawBuilder accumulates one frame. It starts from a pooled slab and grows into
// a plain allocation only for frames larger than the slab.
type rawBuilder struct {
	buf  []byte
	slab *[]byte
}

func (b *rawBuilder) start() {
	slab := rawSlabPool.Get().(*[]byte)
	b.slab = slab
	b.buf = (*slab)[:0]
}

func (b *rawBuilder) releaseSlab() {
	if b.slab != nil {
		rawSlabPool.Put(b.slab)
		b.slab = nil
	}
}

func (b *rawBuilder) abort() {
	b.releaseSlab()
	b.buf = nil
}

// ensure returns a writable region of exactly n bytes past the current end. The
// builder length is not advanced; the caller does that.
func (b *rawBuilder) ensure(n int) []byte {
	if cap(b.buf)-len(b.buf) >= n {
		return b.buf[len(b.buf) : len(b.buf)+n]
	}
	need := len(b.buf) + n
	c := cap(b.buf) * 2
	if c < need {
		c = need
	}
	if c < 64 {
		c = 64
	}
	nb := make([]byte, len(b.buf), c)
	copy(nb, b.buf)
	b.releaseSlab()
	b.buf = nb
	return b.buf[len(b.buf) : len(b.buf)+n]
}

func (b *rawBuilder) appendByte(c byte) {
	dst := b.ensure(1)
	dst[0] = c
	b.buf = b.buf[:len(b.buf)+1]
}

func (b *rawBuilder) append(p []byte) {
	dst := b.ensure(len(p))
	copy(dst, p)
	b.buf = b.buf[:len(b.buf)+len(p)]
}

// maxBulkChunk caps how far ahead of the bytes actually received a bulk body
// may grow the buffer. Decoder.readFull used the same 1 MiB chunk for the same
// reason: a declared length up to MaxBulkBytesLen must not reserve that much
// memory (512 MiB) before any payload has arrived.
const maxBulkChunk = 1024 * 1024

// readBulk appends exactly n bytes read from br and returns them. The buffer
// grows incrementally with the data that really arrives: it starts at one slab
// and doubles only while reads keep coming back full, so an ordinary small bulk
// stays inside the pooled slab and a bogus huge length costs a few KiB.
//
// Truncation errors match Decoder.readFull exactly, which split bodies at one
// chunk: at or below the chunk size io.ReadFull reported io.EOF when not a
// single byte of the body had arrived and io.ErrUnexpectedEOF once some had;
// above the chunk size the bytes.Buffer/io.CopyN path reported io.EOF for every
// truncation.
func (b *rawBuilder) readBulk(br *bufio2.Reader, n int) ([]byte, error) {
	start := len(b.buf)
	remaining, step := n, rawSlabSize
	for remaining > 0 {
		if step > remaining {
			step = remaining
		}
		if step > maxBulkChunk {
			step = maxBulkChunk
		}
		dst := b.ensure(step)
		nr, err := br.Read(dst)
		b.buf = b.buf[:len(b.buf)+nr]
		remaining -= nr
		if err == nil {
			if nr == step && step < maxBulkChunk {
				step *= 2
			}
			continue
		}
		if remaining == 0 {
			break
		}
		// remaining < n means at least one body byte arrived before the
		// truncation, which is exactly when io.ReadFull upgraded io.EOF to
		// io.ErrUnexpectedEOF.
		if err == io.EOF && remaining < n && n <= maxBulkChunk {
			err = io.ErrUnexpectedEOF
		}
		return nil, errors.Trace(err)
	}
	return b.buf[start:], nil
}

// readTextLine appends one complete '\n'-terminated line to b and returns it.
// Decoder.decodeTextBytes read these lines with ReadBytes and therefore
// accepted any length, so a line longer than the reader buffer is accumulated
// fragment by fragment instead of failing with bufio.ErrBufferFull. The
// ordinary case still takes ReadSlice's zero-copy path and allocates nothing.
func readTextLine(b *rawBuilder, br *bufio2.Reader) ([]byte, error) {
	line, err := br.ReadSlice('\n')
	if err == nil {
		b.append(line)
		return b.buf[len(b.buf)-len(line):], nil
	}
	if err != bufio.ErrBufferFull {
		return nil, errors.Trace(err)
	}
	start := len(b.buf)
	b.append(line)
	for {
		frag, err := br.ReadSlice('\n')
		switch err {
		case nil:
			b.append(frag)
			return b.buf[start:], nil
		case bufio.ErrBufferFull:
			b.append(frag)
		default:
			return nil, errors.Trace(err)
		}
	}
}

func (b *rawBuilder) finish(typ RespType, canonical bool) *RawBuffer {
	rb := rawBufferPool.Get().(*RawBuffer)
	rb.refcnt.Store(1)
	rb.Type = typ
	rb.Canonical = canonical
	rb.buf = b.buf
	rb.slab = b.slab
	b.buf, b.slab = nil, nil
	trackBufferCreated(rb)
	return rb
}

// parseFrameInt parses the "<int>\r\n" body already captured after a RESP type
// byte. It accepts exactly what Decoder.decodeInt accepts (including a leading
// '+' or redundant zeros) and reports separately whether the encoding was the
// canonical one.
func parseFrameInt(line []byte) (int, bool, error) {
	if n := len(line) - 2; n < 0 || line[n] != '\r' {
		return 0, false, errors.Trace(ErrBadCRLFEnd)
	}
	b := line[:len(line)-2]
	v, err := Btoi64(b)
	if err != nil {
		return 0, false, err
	}
	if v < math.MinInt32 || v > math.MaxInt32 {
		return 0, false, errors.New("integer overflow")
	}
	return int(v), isCanonicalInt(b, v), nil
}

func isCanonicalInt(b []byte, v int64) bool {
	if v == 0 {
		return len(b) == 1 && b[0] == '0'
	}
	if v < 0 {
		if len(b) < 2 || b[0] != '-' {
			return false
		}
		b = b[1:]
	}
	if len(b) == 0 || b[0] == '0' {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// ScannedFrame is one scanned client command.
//
// Op and HashKey are sub-slices of Raw and stay valid only while Raw is alive.
// HashKey is argv[1], the key the router hashes for every command that may take
// the raw path (those commands all use hash-key index 1).
type ScannedFrame struct {
	Raw       *RawBuffer
	NArgs     int
	Op        []byte
	HashKey   []byte
	Canonical bool
}

// FrameScanner scans client command frames from one connection decoder. It is
// not safe for concurrent use: exactly the session reader goroutine owns it.
type FrameScanner struct {
	dec     *Decoder
	builder rawBuilder
}

func NewFrameScanner(d *Decoder) *FrameScanner {
	return &FrameScanner{dec: d}
}

// Scan reads one complete command frame. The returned RawBuffer is owned by the
// caller and must be Released.
func (s *FrameScanner) Scan() (ScannedFrame, error) {
	b := &s.builder
	b.start()
	f, err := s.scan(b)
	if err != nil {
		b.abort()
		return ScannedFrame{}, err
	}
	return f, nil
}

// scan resolves the two request forms the decoder accepts: an array of bulk
// strings, and the legacy single-line form.
func (s *FrameScanner) scan(b *rawBuilder) (ScannedFrame, error) {
	br := s.dec.br
	c, err := br.PeekByte()
	if err != nil {
		return ScannedFrame{}, errors.Trace(err)
	}
	if RespType(c) != TypeArray {
		return s.scanInline(b)
	}
	if _, err := br.ReadByte(); err != nil {
		return ScannedFrame{}, errors.Trace(err)
	}
	b.appendByte(byte(TypeArray))
	n, canonical, err := s.readHeaderInt(b)
	if err != nil {
		return ScannedFrame{}, err
	}
	switch {
	case n <= 0:
		return ScannedFrame{}, s.fail(ErrBadArrayLen)
	case n > MaxArrayLen:
		return ScannedFrame{}, s.fail(ErrBadArrayLenTooLong)
	}

	var opStart, opLen, keyStart, keyLen int
	opSet, keySet := false, false
	for i := 0; i < n; i++ {
		t, err := br.ReadByte()
		if err != nil {
			return ScannedFrame{}, errors.Trace(err)
		}
		if RespType(t) != TypeBulkBytes {
			return ScannedFrame{}, s.fail(ErrBadMultiBulkContent)
		}
		b.appendByte(byte(TypeBulkBytes))
		m, can, err := s.readHeaderInt(b)
		if err != nil {
			return ScannedFrame{}, err
		}
		switch {
		case m < -1:
			return ScannedFrame{}, s.fail(ErrBadBulkBytesLen)
		case m > MaxBulkBytesLen:
			return ScannedFrame{}, s.fail(ErrBadBulkBytesLenTooLong)
		case m == -1:
			// A nil argument: the AST encoder writes it back as "$-1\r\n".
		default:
			start := len(b.buf)
			payload, err := b.readBulk(br, m+2)
			if err != nil {
				return ScannedFrame{}, err
			}
			if payload[m] != '\r' || payload[m+1] != '\n' {
				return ScannedFrame{}, s.fail(ErrBadCRLFEnd)
			}
			switch i {
			case 0:
				opStart, opLen, opSet = start, m, true
			case 1:
				keyStart, keyLen, keySet = start, m, true
			}
		}
		canonical = canonical && can
	}

	raw := b.finish(TypeArray, canonical)
	f := ScannedFrame{
		Raw:       raw,
		NArgs:     n,
		Canonical: canonical && opSet,
	}
	if opSet {
		f.Op = raw.buf[opStart : opStart+opLen]
	}
	if keySet {
		f.HashKey = raw.buf[keyStart : keyStart+keyLen]
	}
	return f, nil
}

// scanInline captures the legacy single-line command form. It is never eligible
// for raw passthrough (the AST path rewrites it into a multi-bulk on the wire),
// so the frame is returned with Canonical == false for the caller to decode.
func (s *FrameScanner) scanInline(b *rawBuilder) (ScannedFrame, error) {
	line, err := readTextLine(b, s.dec.br)
	if err != nil {
		return ScannedFrame{}, err
	}
	if n := len(line) - 2; n < 0 || line[n] != '\r' {
		return ScannedFrame{}, s.fail(ErrBadCRLFEnd)
	}
	if len(line) == 2 {
		// An empty line, ignored exactly like the decoder.
		return ScannedFrame{Raw: b.finish(0, false), NArgs: 0}, nil
	}
	return ScannedFrame{Raw: b.finish(0, false), NArgs: 1}, nil
}

func (s *FrameScanner) readHeaderInt(b *rawBuilder) (int, bool, error) {
	line, err := s.dec.br.ReadSlice('\n')
	if err != nil {
		return 0, false, errors.Trace(err)
	}
	b.append(line)
	return parseFrameInt(line)
}

// fail records a terminal decoder error, matching Decoder.DecodeMultiBulk which
// poisons the decoder after a protocol error.
func (s *FrameScanner) fail(err error) error {
	s.dec.Err = errors.Trace(err)
	return s.dec.Err
}

// ScannedReply is one scanned backend reply.
type ScannedReply struct {
	Raw       *RawBuffer
	Type      RespType
	Canonical bool
}

// RespFrameScanner scans backend reply frames from one connection decoder. It
// validates the frame boundaries and copies the bytes into a RawBuffer; the
// backend reader checks the first byte for the error markers it cares about.
// It is owned by the backend reader goroutine.
type RespFrameScanner struct {
	dec     *Decoder
	builder rawBuilder
}

func NewRespFrameScanner(d *Decoder) *RespFrameScanner {
	return &RespFrameScanner{dec: d}
}

// Scan reads one complete reply. The returned RawBuffer is owned by the caller
// and must be Released.
func (s *RespFrameScanner) Scan() (ScannedReply, error) {
	b := &s.builder
	b.start()
	typ, canonical, err := s.scanValue(b, 0)
	if err != nil {
		b.abort()
		return ScannedReply{}, err
	}
	return ScannedReply{Raw: b.finish(typ, canonical), Type: typ, Canonical: canonical}, nil
}

func (s *RespFrameScanner) scanValue(b *rawBuilder, depth int) (RespType, bool, error) {
	if depth > maxFrameDepth {
		return 0, false, errors.New("resp frame nesting too deep")
	}
	br := s.dec.br
	c, err := br.ReadByte()
	if err != nil {
		return 0, false, errors.Trace(err)
	}
	typ := RespType(c)
	b.appendByte(c)

	switch typ {
	case TypeString, TypeError, TypeInt:
		line, err := readTextLine(b, br)
		if err != nil {
			return 0, false, err
		}
		if n := len(line) - 2; n < 0 || line[n] != '\r' {
			return 0, false, s.fail(ErrBadCRLFEnd)
		}
		return typ, true, nil

	case TypeBulkBytes:
		line, err := br.ReadSlice('\n')
		if err != nil {
			return 0, false, errors.Trace(err)
		}
		b.append(line)
		n, canonical, err := parseFrameInt(line)
		if err != nil {
			return 0, false, err
		}
		switch {
		case n < -1:
			return 0, false, s.fail(ErrBadBulkBytesLen)
		case n > MaxBulkBytesLen:
			return 0, false, s.fail(ErrBadBulkBytesLenTooLong)
		case n == -1:
			return typ, canonical, nil
		}
		payload, err := b.readBulk(br, n+2)
		if err != nil {
			return 0, false, err
		}
		if payload[n] != '\r' || payload[n+1] != '\n' {
			return 0, false, s.fail(ErrBadCRLFEnd)
		}
		return typ, canonical, nil

	case TypeArray:
		line, err := br.ReadSlice('\n')
		if err != nil {
			return 0, false, errors.Trace(err)
		}
		b.append(line)
		n, canonical, err := parseFrameInt(line)
		if err != nil {
			return 0, false, err
		}
		switch {
		case n < -1:
			return 0, false, s.fail(ErrBadArrayLen)
		case n > MaxArrayLen:
			return 0, false, s.fail(ErrBadArrayLenTooLong)
		case n == -1:
			return typ, canonical, nil
		}
		for i := 0; i < n; i++ {
			_, can, err := s.scanValue(b, depth+1)
			if err != nil {
				return 0, false, err
			}
			canonical = canonical && can
		}
		return typ, canonical, nil

	default:
		return 0, false, s.fail(errors.Errorf("bad resp type %s", typ))
	}
}

func (s *RespFrameScanner) fail(err error) error {
	s.dec.Err = errors.Trace(err)
	return s.dec.Err
}

// FrameDecoder decodes an AST straight from a complete frame that a scanner has
// already copied. It reuses one buffered reader, so the fallback path adds no
// per-request allocation beyond the AST itself. It is owned by a single
// goroutine.
type FrameDecoder struct {
	r       sliceReader
	scratch []byte
	br      *bufio2.Reader
	dec     *Decoder
}

type sliceReader struct {
	b []byte
}

func (r *sliceReader) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	return n, nil
}

// NewFrameDecoder builds a decoder over a scratch read buffer of the given
// size.
func NewFrameDecoder(size int) *FrameDecoder {
	if size <= 0 {
		size = 8192
	}
	fd := &FrameDecoder{scratch: make([]byte, size)}
	fd.reset()
	return fd
}

func (fd *FrameDecoder) reset() {
	fd.r.b = nil
	fd.br = bufio2.NewReaderBuffer(&fd.r, fd.scratch)
	fd.dec = &Decoder{br: fd.br}
}

// DecodeMultiBulk decodes one command out of p, which must be exactly one
// complete frame as returned by FrameScanner.
func (fd *FrameDecoder) DecodeMultiBulk(p []byte) ([]*Resp, error) {
	if fd.dec.Err != nil {
		fd.reset()
	}
	fd.r.b = p
	m, err := fd.dec.DecodeMultiBulk()
	if err != nil {
		fd.reset()
	}
	return m, err
}

// DecodeResp decodes one reply out of p, which must be exactly one complete
// frame as returned by RespFrameScanner.
func (fd *FrameDecoder) DecodeResp(p []byte) (*Resp, error) {
	if fd.dec.Err != nil {
		fd.reset()
	}
	fd.r.b = p
	r, err := fd.dec.Decode()
	if err != nil {
		fd.reset()
	}
	return r, err
}
