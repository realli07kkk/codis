// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package redis

import (
	stderrors "errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/utils/bufio2"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/unsafe2"
)

// CoarseClockSample is one published sample of the process-wide coarse clock
// (pkg/proxy/clock.go owns the ticker). The ticker is the only writer and
// updates the sample in place, so readers only load it.
type CoarseClockSample struct {
	nowUnixNano atomic.Int64
	nowUnix     atomic.Int64
}

// Set publishes one clock tick.
func (s *CoarseClockSample) Set(t time.Time) {
	s.nowUnixNano.Store(t.UnixNano())
	s.nowUnix.Store(t.Unix())
}

// coarseClockSample is the sample published by the clock owner, or nil when no
// coarse clock is running.
var coarseClockSample atomic.Pointer[CoarseClockSample]

// PublishCoarseClock installs the process-wide coarse clock sample, or removes
// it when s is nil. While no sample is published every reader falls back to
// time.Now(), which is exactly the behavior of a process that never starts a
// coarse clock (for example codis-shake, which shares this package).
func PublishCoarseClock(s *CoarseClockSample) {
	coarseClockSample.Store(s)
}

// CoarseClockRunning reports whether a coarse clock sample is published, i.e.
// whether Now/NowUnix/NowUnixNano read the ticker instead of time.Now().
func CoarseClockRunning() bool {
	return coarseClockSample.Load() != nil
}

// NowUnixNano returns the coarse clock in nanoseconds. It is the hot-path
// replacement for time.Now().UnixNano(): one atomic load instead of a clock
// read. The value lags real time by at most one tick (1ms).
func NowUnixNano() int64 {
	if s := coarseClockSample.Load(); s != nil {
		return s.nowUnixNano.Load()
	}
	return time.Now().UnixNano()
}

// NowUnix returns the coarse clock in seconds.
func NowUnix() int64 {
	if s := coarseClockSample.Load(); s != nil {
		return s.nowUnix.Load()
	}
	return time.Now().Unix()
}

// Now returns the coarse clock as a time.Time (without a monotonic reading).
// Differences of two coarse stamps are as accurate as the tick they were
// sampled on.
func Now() time.Time {
	if s := coarseClockSample.Load(); s != nil {
		return time.Unix(0, s.nowUnixNano.Load())
	}
	return time.Now()
}

type Conn struct {
	Sock net.Conn

	*Decoder
	*Encoder

	ReaderTimeout time.Duration
	WriterTimeout time.Duration

	// LastWrite is the coarse timestamp of the last write to the socket.
	LastWrite time.Time

	readDeadline  deadlineState
	writeDeadline deadlineState

	// readSlice/writeSlice are the buffers the connection reads into and
	// encodes into (off-heap when the size and the memory budget allow it).
	// They are released explicitly (P7 item 4): no finalizer runs for them any
	// more. Ownership is per side: the goroutine that reads calls
	// ReleaseReader when it stops, the one that writes calls ReleaseWriter,
	// and Close releases a side that never started.
	readSlice  unsafe2.Slice
	writeSlice unsafe2.Slice

	readerStarted atomic.Bool
	writerStarted atomic.Bool

	freeMu     sync.Mutex
	readFreed  bool
	writeFreed bool

	closeOnce sync.Once
	closeErr  error
}

// deadlineState remembers the socket deadline a connection last installed. Only
// the goroutine that owns the read side (respectively the write side) of a Conn
// touches it, so it needs no synchronization.
type deadlineState struct {
	set     bool
	lastSec int64
}

// lazyDeadlineMinTimeout is the shortest timeout that uses the lazy deadline
// refresh.
//
// Effective bound: the deadline installed at the last refresh T0 is T0+timeout,
// and a refresh happens on the first socket call of every new wall-clock second.
// An operation that starts at W and does not refresh satisfies
// floor(W) == floor(T0), i.e. T0 <= W < T0+1s, so its deadline is
//
//	timeout-1s < (T0+timeout)-W <= timeout
//
// away: never later than the nominal now+timeout (a dead peer is still detected
// within the configured timeout) and never more than one second tighter, plus
// at most one 1ms tick of coarse-clock lag. The second part is why the lazy
// path needs timeout >= 2s: every operation is still left with at least ~1s of
// its configured budget. Shorter timeouts keep the original behavior of
// installing a fresh deadline on every socket call, so their bound stays
// exactly the nominal one. With the timeouts codis-proxy actually configures
// (session_recv_timeout=30m, session_send_timeout=30s,
// backend_recv/send_timeout=30s) this replaces one SetDeadline syscall per
// socket call with one per connection per second.
const lazyDeadlineMinTimeout = 2 * time.Second

func DialTimeout(addr string, timeout time.Duration, rbuf, wbuf int) (*Conn, error) {
	c, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, errors.Trace(err)
	}
	return NewConn(c, rbuf, wbuf), nil
}

func NewConn(sock net.Conn, rbuf, wbuf int) *Conn {
	conn := &Conn{Sock: sock}
	conn.Decoder, conn.readSlice = newConnDecoder(conn, rbuf)
	conn.Encoder, conn.writeSlice = newConnEncoder(conn, wbuf)
	return conn
}

func (c *Conn) LocalAddr() string {
	return c.Sock.LocalAddr().String()
}

func (c *Conn) RemoteAddr() string {
	return c.Sock.RemoteAddr().String()
}

// BeginReader marks that a goroutine is (or is about to be) reading this
// connection. The reader goroutine must call it before its first read and
// ReleaseReader when it stops, so Close never frees a buffer still in use.
func (c *Conn) BeginReader() { c.readerStarted.Store(true) }

// BeginWriter is BeginReader for the writer side.
func (c *Conn) BeginWriter() { c.writerStarted.Store(true) }

// ReleaseReader releases the read-side buffer. Only the reader goroutine may
// call it, and only after it has stopped reading.
func (c *Conn) ReleaseReader() {
	c.freeMu.Lock()
	c.readFreed = c.freeSliceLocked(&c.readSlice, c.readFreed)
	c.freeMu.Unlock()
}

// ReleaseWriter releases the write-side buffer. Only the writer goroutine may
// call it, and only after it has stopped writing.
func (c *Conn) ReleaseWriter() {
	c.freeMu.Lock()
	c.writeFreed = c.freeSliceLocked(&c.writeSlice, c.writeFreed)
	c.freeMu.Unlock()
}

func (c *Conn) freeSliceLocked(s *unsafe2.Slice, freed bool) bool {
	if freed || *s == nil {
		return true
	}
	unsafe2.FreeSlice(*s)
	*s = nil
	return true
}

// Close closes the socket and releases the buffers of any side that never
// started, so a connection closed before it is served leaks nothing. A side
// that is still running keeps its buffer; its owning goroutine releases it when
// it stops.
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.Sock.Close()
	})
	if !c.readerStarted.Load() {
		c.ReleaseReader()
	}
	if !c.writerStarted.Load() {
		c.ReleaseWriter()
	}
	return c.closeErr
}

// CloseReader stops the read side. For a TCP socket it half-closes the read
// direction so already queued responses can still be written; other sockets are
// closed entirely. The reader goroutine releases its own buffer separately.
func (c *Conn) CloseReader() error {
	if t, ok := c.Sock.(*net.TCPConn); ok {
		return t.CloseRead()
	}
	return c.Close()
}

func (c *Conn) SetKeepAlivePeriod(d time.Duration) error {
	if t, ok := c.Sock.(*net.TCPConn); ok {
		if err := t.SetKeepAlive(d != 0); err != nil {
			return errors.Trace(err)
		}
		if d != 0 {
			if err := t.SetKeepAlivePeriod(d); err != nil {
				return errors.Trace(err)
			}
		}
	}
	return nil
}

func (c *Conn) FlushEncoder() *FlushEncoder {
	return &FlushEncoder{Conn: c}
}

// refreshReadDeadline guarantees that a read starting now is bounded by
// ReaderTimeout. The deadline is installed at most once per wall-clock second
// (and on every call for timeouts below lazyDeadlineMinTimeout). With
// timeout == 0 it clears any installed deadline and installs none.
func (c *Conn) refreshReadDeadline() error {
	return refreshDeadline(&c.readDeadline, c.ReaderTimeout, c.Sock, false)
}

// refreshWriteDeadline is refreshReadDeadline for the write side.
func (c *Conn) refreshWriteDeadline() error {
	return refreshDeadline(&c.writeDeadline, c.WriterTimeout, c.Sock, true)
}

// refreshDeadline is the lazy-deadline state machine shared by Conn's read and
// write sides and by the standalone SocketDeadline (the mirror connection). It
// takes the socket explicitly so the hot path creates no method value.
func refreshDeadline(d *deadlineState, timeout time.Duration, sock net.Conn, write bool) error {
	if timeout == 0 {
		if !d.set {
			return nil
		}
		var err error
		if write {
			err = sock.SetWriteDeadline(time.Time{})
		} else {
			err = sock.SetReadDeadline(time.Time{})
		}
		if err != nil {
			return errors.Trace(err)
		}
		*d = deadlineState{}
		return nil
	}
	if timeout >= lazyDeadlineMinTimeout && d.set && NowUnix() == d.lastSec {
		return nil
	}
	// The refresh itself is rare, so it uses the exact clock: the installed
	// deadline is never earlier than the nominal now+timeout.
	now := time.Now()
	var err error
	if write {
		err = sock.SetWriteDeadline(now.Add(timeout))
	} else {
		err = sock.SetReadDeadline(now.Add(timeout))
	}
	if err != nil {
		return errors.Trace(err)
	}
	*d = deadlineState{set: true, lastSec: now.Unix()}
	return nil
}

// SocketDeadline applies Conn's lazy deadline discipline to a bare net.Conn
// that its owner keeps outside a redis.Conn: the mirror connection reads and
// writes through its own decoder/bufio pair, so it cannot reuse Conn's fields.
//
// One instance belongs to one socket side. Create it together with the
// connection (the state is per socket) and only touch it from the goroutine
// that owns that side: the write side is armed by the pump, the read side by
// the reader. Timeout 0 keeps Conn's "no deadline" behavior; timeouts below
// lazyDeadlineMinTimeout install a fresh deadline on every call, so their bound
// stays exactly the nominal one.
type SocketDeadline struct {
	Timeout time.Duration
	write   bool
	state   deadlineState
}

// NewSocketReadDeadline returns a read-side SocketDeadline.
func NewSocketReadDeadline(timeout time.Duration) *SocketDeadline {
	return &SocketDeadline{Timeout: timeout}
}

// NewSocketWriteDeadline returns a write-side SocketDeadline.
func NewSocketWriteDeadline(timeout time.Duration) *SocketDeadline {
	return &SocketDeadline{Timeout: timeout, write: true}
}

// Refresh installs the socket deadline unless this wall-clock second already
// did.
func (d *SocketDeadline) Refresh(sock net.Conn) error {
	return refreshDeadline(&d.state, d.Timeout, sock, d.write)
}

// WriteRaw writes b straight to the socket, bypassing the buffered encoder. It
// shares connWriter's lazy write-deadline handling, so a cached reply keeps the
// same slow-client protection as the regular encoder path. The caller must
// flush the encoder first so the wire order is preserved.
func (c *Conn) WriteRaw(b []byte) error {
	if err := c.refreshWriteDeadline(); err != nil {
		return err
	}
	for len(b) > 0 {
		n, err := c.Sock.Write(b)
		if err != nil {
			return errors.Trace(err)
		}
		b = b[n:]
	}
	c.LastWrite = Now()
	return nil
}

type connReader struct {
	*Conn
	unsafe2.Slice
}

func newConnDecoder(conn *Conn, bufsize int) (*Decoder, unsafe2.Slice) {
	r := &connReader{Conn: conn}
	r.Slice = unsafe2.MakeSlice(bufsize)
	return NewDecoderBuffer(bufio2.NewReaderBuffer(r, r.Buffer())), r.Slice
}

func (r *connReader) Read(b []byte) (int, error) {
	if err := r.refreshReadDeadline(); err != nil {
		return 0, err
	}
	n, err := r.Sock.Read(b)
	if err != nil {
		err = errors.Trace(err)
	}
	return n, err
}

type connWriter struct {
	*Conn
	unsafe2.Slice
}

func newConnEncoder(conn *Conn, bufsize int) (*Encoder, unsafe2.Slice) {
	w := &connWriter{Conn: conn}
	w.Slice = unsafe2.MakeSlice(bufsize)
	return NewEncoderBuffer(bufio2.NewWriterBuffer(w, w.Buffer())), w.Slice
}

func (w *connWriter) Write(b []byte) (int, error) {
	if err := w.refreshWriteDeadline(); err != nil {
		return 0, err
	}
	n, err := w.Sock.Write(b)
	if err != nil {
		err = errors.Trace(err)
	}
	w.LastWrite = Now()
	return n, err
}

func IsTimeout(err error) bool {
	var e *net.OpError
	return stderrors.As(err, &e) && e.Timeout()
}

type FlushEncoder struct {
	Conn *Conn

	MaxInterval time.Duration
	MaxBuffered int

	nbuffered int
}

func (p *FlushEncoder) NeedFlush() bool {
	if p.nbuffered != 0 {
		if p.MaxBuffered < p.nbuffered {
			return true
		}
		if p.MaxInterval < Now().Sub(p.Conn.LastWrite) {
			return true
		}
	}
	return false
}

func (p *FlushEncoder) Flush(force bool) error {
	if force || p.NeedFlush() {
		if err := p.Conn.Flush(); err != nil {
			return err
		}
		p.nbuffered = 0
	}
	return nil
}

func (p *FlushEncoder) Encode(resp *Resp) error {
	if err := p.Conn.Encode(resp, false); err != nil {
		return err
	} else {
		p.nbuffered++
		return nil
	}
}

func (p *FlushEncoder) EncodeMultiBulk(multi []*Resp) error {
	if err := p.Conn.EncodeMultiBulk(multi, false); err != nil {
		return err
	} else {
		p.nbuffered++
		return nil
	}
}

// WriteRaw appends an already encoded RESP frame to the same buffered encoder,
// so raw and AST requests share one write batch and one Flush.
func (p *FlushEncoder) WriteRaw(frame []byte) error {
	if err := p.Conn.EncodeRaw(frame); err != nil {
		return err
	}
	p.nbuffered++
	return nil
}
