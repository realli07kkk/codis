// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"sync"
	"sync/atomic"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/sync2/atomic2"
)

type Request struct {
	Multi []*redis.Resp
	Batch *sync.WaitGroup

	Broken *atomic2.Bool

	OpStr string
	OpFlag

	Database int32
	UnixNano int64

	// SessionID is the owning session id. Routing uses it to pick the fixed
	// slot stripe whose in-flight counter accounts for this request while it
	// holds a routing snapshot.
	SessionID int64

	// SlotStripe is the stripe this request is accounted on while it uses a
	// slot routing snapshot. Routing arms it right before the request is
	// handed to a backend; setResponse disarms it exactly once when the reply
	// or error is set. It is nil for requests that bypass slot routing.
	SlotStripe *slotStripe

	// aggFences holds the additional routing-snapshot accounts taken by a
	// multi-key aggregation (P4): one entry per aggregated key whose slot
	// snapshot the merged backend command is routed under. setResponse
	// releases every entry exactly once, together with SlotStripe, so the P2
	// blockAndWait fence still covers every aggregated key.
	aggFences []*slotStripe

	// seed is computed once when the session creates the request. Seed16 only
	// reads it, so repeated calls return the same value for the same request.
	seed uint32
	done uint32

	ACLIdentity         *SessionACLIdentity
	SkipRedisErrorStats bool

	// mirrorRouted is set by the router once the request was really handed to
	// a backend connection. It is written and read only by the session
	// goroutine that owns the request, so it is safe to read right after
	// routing, unlike r.Resp which the backend reader may write concurrently.
	mirrorRouted bool

	// mirrorEligible marks a request that was forwarded to a backend and is
	// therefore a mirror candidate when its primary reply is processed
	// (mirror_trigger = "success"). It is only ever touched by the
	// session goroutines that own this request.
	mirrorEligible bool

	*redis.Resp
	Err error

	// 无参 SLOTSMAPPING 持有选定的不可变快照，直到该次回复写完。
	slotsMapping *slotsMappingCacheEntry

	Coalesce func() error

	// rawRequest marks a request whose command bytes were scanned from a raw
	// RESP frame and written to the backend verbatim. It is set once by the
	// session reader before the request is queued and never changes, so the
	// backend reader can pick raw reply scanning even after the request buffer
	// itself was released.
	rawRequest bool

	// rawReplyPending reports that the request was handed to a backend
	// connection, so a reply (or a backend error) is on its way. A locally
	// answered request leaves it false and is written from r.Resp.
	rawReplyPending atomic.Bool

	// RawReq owns the scanned request frame (refcount 1). The backend writer
	// releases it once the bytes reached the socket; setResponse releases it
	// when the request was dropped before being written.
	RawReq atomic.Pointer[redis.RawBuffer]

	// RawKey is argv[1] inside RawReq. It is only read while routing, before
	// the request is queued.
	RawKey []byte

	// RawResp owns the scanned reply frame (refcount 1) once the backend reader
	// stored it. The session writer releases it after flushing it to the
	// client, and an abandoned request releases it as soon as it is known that
	// nobody will read it.
	RawResp atomic.Pointer[redis.RawBuffer]

	// abandoned is set by the session when it will never read the reply. The
	// backend reader then releases a reply that arrives afterwards.
	abandoned atomic.Bool

	// alloc is the pooled allocation this Request belongs to. It is nil for
	// Requests that are not pooled (MGET/MSET/DEL subrequests, tests,
	// internal backend requests).
	alloc *requestAlloc
}

func (r *Request) slotsMappingCachedRaw(resp *redis.Resp) []byte {
	if e := r.slotsMapping; e != nil && e.resp == resp {
		return e.rawBytes
	}
	return nil
}

// requestAlloc joins a Request with the WaitGroup that tracks its backend
// writes in a single allocation. The inner Request is never copied: callers
// only ever hold a pointer into the allocation and Batch points at the
// embedded WaitGroup.
type requestAlloc struct {
	r  Request
	wg sync.WaitGroup
}

// requestPool recycles session Requests (P7 item 1). A Request is only put
// back once loopWriter has finished encoding, flushing and accounting its
// reply, so no BackendConn and no Session still refers to it.
var requestPool = sync.Pool{New: func() any {
	a := &requestAlloc{}
	a.r.Batch = &a.wg
	return a
}}

// newRequest borrows a Request whose Batch is ready for backend writes. One
// allocation serves both the Request and its WaitGroup, and the allocation is
// recycled between requests.
func newRequest() *Request {
	a := requestPool.Get().(*requestAlloc)
	a.r.alloc = a
	return &a.r
}

// releaseRequest returns a fully consumed Request to the pool. The caller must
// have waited for its backend writes and released its RawReq/RawResp buffers.
func releaseRequest(r *Request) {
	a := r.alloc
	if a == nil {
		return
	}
	*r = Request{}
	r.alloc = a
	r.Batch = &a.wg
	requestPool.Put(a)
}

// releaseRawReq drops the request frame buffer if this request still owns it.
// Exactly one of the backend writer, setResponse and the session release path
// wins the swap.
func (r *Request) releaseRawReq() {
	if rb := r.RawReq.Swap(nil); rb != nil {
		rb.Release()
	}
}

// releaseAggFences drops the extra slot-routing accounts a multi-key
// aggregation took. The backend response path calls it exactly once per
// queued request; releaseMultiKeyPlan handles the case where the command
// aborted before anything was queued.
func (r *Request) releaseAggFences() {
	for _, stripe := range r.aggFences {
		stripe.inflight.Add(-1)
	}
	r.aggFences = nil
}

// IsDone reports whether the backend response has been written. It is safe to
// call concurrently with setResponse; a true result means Resp can be read.
func (r *Request) IsDone() bool {
	return atomic.LoadUint32(&r.done) == 1
}

func (r *Request) markDone() {
	atomic.StoreUint32(&r.done, 1)
}

func (r *Request) IsBroken() bool {
	return r.Broken != nil && r.Broken.IsTrue()
}

// subRequestStats is optional instrumentation the multi-key tests use to prove
// a handler did not allocate sub-requests it never dispatched. It is off in
// production (one predictable atomic load per multi-key split).
var subRequestStats struct {
	enabled atomic.Bool
	total   atomic.Int64
}

func enableSubRequestStats() {
	subRequestStats.total.Store(0)
	subRequestStats.enabled.Store(true)
}

func disableSubRequestStats() { subRequestStats.enabled.Store(false) }

func subRequestsMade() int64 { return subRequestStats.total.Load() }

// MakeSubRequest builds one sub-request per unit of a multi-key command.
func (r *Request) MakeSubRequest(n int) []Request {
	if subRequestStats.enabled.Load() {
		subRequestStats.total.Add(int64(n))
	}
	var sub = make([]Request, n)
	for i := range sub {
		x := &sub[i]
		x.Batch = r.Batch
		x.OpStr = r.OpStr
		x.OpFlag = r.OpFlag
		x.Broken = r.Broken
		x.Database = r.Database
		x.UnixNano = r.UnixNano
		x.SessionID = r.SessionID
		// Keep each subrequest idempotent while spreading children over
		// backend connections, as the old per-address seeds did.
		x.seed = r.seed + uint32(i)
		x.ACLIdentity = r.ACLIdentity
		x.SkipRedisErrorStats = r.SkipRedisErrorStats
	}
	return sub
}

// seed16Mask keeps Seed16 inside the 16-bit range its callers expect when
// they rotate over replica groups and backend connections.
const seed16Mask = 0xffff

// Seed16 returns the rotation seed precomputed for this request. It only reads
// a field, so it is idempotent and safe to call after the request was handed
// to a backend.
func (r *Request) Seed16() uint {
	return uint(r.seed & seed16Mask)
}

// requestRing is one immutable generation of the ring buffer. The producer
// grows it by allocating a new (doubled) ring and publishing it through
// RequestChan.data, so a consumer that is still reading an older generation
// keeps reading stable element slots while the producer fills the new one.
// len(buf) is always a power of two.
type requestRing struct {
	buf []*Request
}

// RequestChan is a single-producer/single-consumer (SPSC) lock-free FIFO. It
// replaces the old mutex+sync.Cond queue used by a Session: exactly one
// goroutine (loopReader) pushes and exactly one goroutine (loopWriter) pops.
//
// The producer owns head and the consumer owns tail; they are separated by a
// cache line to avoid false sharing. The consumer is woken through a
// 1-buffered notify channel, and only on the empty -> non-empty transition, so
// a burst of pushes costs at most one channel operation.
//
// The ring grows without bound: PushBack never drops a request and never takes
// a lock, which keeps the existing semantics of the previous []*Request based
// queue (PushBack keeps accepting while Closed has not been called).
type RequestChan struct {
	head atomic.Uint64
	_    [56]byte // pad head to its own 64-byte cache line

	tail atomic.Uint64
	_    [56]byte // pad tail to its own 64-byte cache line

	// data is the ring generation published to the consumer. writer is the
	// producer's own handle on the same object and is only touched by PushBack.
	data   atomic.Pointer[requestRing]
	writer *requestRing

	// notify has capacity 1. A producer writes it only when the consumer is
	// parked (i.e. observed an empty queue and is about to sleep), which is the
	// empty -> non-empty transition that needs a wakeup. closedCh is closed
	// once by Close to wake a parked consumer.
	notify   chan struct{}
	closedCh chan struct{}
	closeOne sync.Once
	closed   atomic.Bool
	parked   atomic.Bool

	// consumerGone is set by the consumer goroutine after it finished its final
	// drain. The producer checks it after Close: if the consumer already left,
	// the producer drains the queue itself so no request is left stranded.
	consumerGone atomic.Bool
}

const DefaultRequestChanBuffer = 128

func NewRequestChan() *RequestChan {
	return NewRequestChanBuffer(0)
}

func NewRequestChanBuffer(n int) *RequestChan {
	if n <= 0 {
		n = DefaultRequestChanBuffer
	}
	size := 1
	for size < n {
		size <<= 1
	}
	if size < 2 {
		size = 2
	}
	ring := &requestRing{buf: make([]*Request, size)}
	c := &RequestChan{
		notify:   make(chan struct{}, 1),
		closedCh: make(chan struct{}),
	}
	c.writer = ring
	c.data.Store(ring)
	return c
}

// Close stops the queue and wakes a blocked consumer. Requests already pushed
// stay drainable, matching the old RequestChan behavior.
func (c *RequestChan) Close() {
	c.closeOne.Do(func() {
		c.closed.Store(true)
		close(c.closedCh)
	})
}

func (c *RequestChan) Buffered() int {
	head, tail := c.head.Load(), c.tail.Load()
	if head <= tail {
		return 0
	}
	return int(head - tail)
}

// PushBack appends r and returns the new buffered length. It never blocks and
// never drops unless Close has already been called.
func (c *RequestChan) PushBack(r *Request) int {
	n, _ := c.pushBack(r)
	return n
}

// PushBackTracked is PushBack but reports whether the request was queued. A
// false result means the queue was already closed and the caller still owns r
// (and must release anything it holds).
func (c *RequestChan) PushBackTracked(r *Request) bool {
	_, ok := c.pushBack(r)
	return ok
}

func (c *RequestChan) pushBack(r *Request) (int, bool) {
	if c.closed.Load() {
		return c.Buffered(), false
	}
	head := c.head.Load()
	tail := c.tail.Load()

	ring := c.writer
	size := uint64(len(ring.buf))
	if head-tail >= size {
		ring = c.grow(ring, head, tail)
		size = uint64(len(ring.buf))
	}

	ring.buf[head&(size-1)] = r
	// Publish the element before advertising the new head.
	c.head.Store(head + 1)
	// Only wake a parked consumer. A running consumer re-checks the queue after
	// every pop, so it either drains this element or parks and is woken here.
	if c.parked.Load() {
		select {
		case c.notify <- struct{}{}:
		default:
		}
	}
	return int(head + 1 - tail), true
}

// grow allocates a ring twice as large, copies every live element by absolute
// index, and publishes it. The caller (producer) then writes into the returned
// ring. Old generations are never mutated again, so a consumer racing with the
// swap keeps observing valid elements.
func (c *RequestChan) grow(old *requestRing, head, tail uint64) *requestRing {
	oldSize := uint64(len(old.buf))
	newSize := oldSize * 2
	for newSize <= head-tail {
		newSize *= 2
	}
	buf := make([]*Request, newSize)
	for i := tail; i < head; i++ {
		buf[i&(newSize-1)] = old.buf[i&(oldSize-1)]
	}
	ring := &requestRing{buf: buf}
	c.writer = ring
	c.data.Store(ring)
	return ring
}

// popOne is the consumer's non-blocking dequeue. It loads head before the ring
// generation: a head that includes an element written after a grow is
// guaranteed to observe the new generation, so the element is found.
func (c *RequestChan) popOne() (*Request, bool) {
	head := c.head.Load()
	tail := c.tail.Load()
	if tail == head {
		return nil, false
	}
	ring := c.data.Load()
	r := ring.buf[tail&(uint64(len(ring.buf))-1)]
	c.tail.Store(tail + 1)
	return r, true
}

// park puts the consumer to sleep until a producer publishes work or the queue
// is closed. It re-checks the head after setting parked so a producer that saw
// parked == false either published before this recheck (visible now) or will
// observe parked == true and signal. This closes the empty->non-empty window
// without a per-request channel operation on the fast path.
func (c *RequestChan) park() {
	c.parked.Store(true)
	if c.head.Load() != c.tail.Load() {
		c.parked.Store(false)
		return
	}
	if c.closed.Load() {
		c.parked.Store(false)
		return
	}
	select {
	case <-c.notify:
	case <-c.closedCh:
	}
	c.parked.Store(false)
}

// PopFront blocks until a request is available or the queue is closed and
// drained.
func (c *RequestChan) PopFront() (*Request, bool) {
	for {
		if r, ok := c.popOne(); ok {
			return r, true
		}
		if c.closed.Load() {
			return nil, false
		}
		c.park()
	}
}

// PopBatch fills dst with up to len(dst) requests, in FIFO order. If dst is
// empty of work it blocks exactly like PopFront; it returns 0 only once the
// queue is closed and fully drained.
func (c *RequestChan) PopBatch(dst []*Request) int {
	if len(dst) == 0 {
		return 0
	}
	for {
		if n := c.popBatchNonBlocking(dst); n > 0 {
			return n
		}
		if c.closed.Load() {
			return 0
		}
		c.park()
	}
}

func (c *RequestChan) popBatchNonBlocking(dst []*Request) int {
	n := 0
	for n < len(dst) {
		r, ok := c.popOne()
		if !ok {
			break
		}
		dst[n] = r
		n++
	}
	return n
}

func (c *RequestChan) IsEmpty() bool {
	return c.Buffered() == 0
}

// ConsumerGone reports whether the consumer goroutine finished its final
// drain. Once it has, the producer owns the queue and may drain it itself.
func (c *RequestChan) ConsumerGone() bool {
	return c.consumerGone.Load()
}

// SetConsumerGone is called by the consumer exactly once, after it has drained
// the queue and will never pop again.
func (c *RequestChan) SetConsumerGone() {
	c.consumerGone.Store(true)
}

func (c *RequestChan) PopFrontAll(onRequest func(r *Request) error) error {
	for {
		r, ok := c.PopFront()
		if ok {
			if err := onRequest(r); err != nil {
				return err
			}
		} else {
			return nil
		}
	}
}

func (c *RequestChan) PopFrontAllVoid(onRequest func(r *Request)) {
	c.PopFrontAll(func(r *Request) error {
		onRequest(r)
		return nil
	})
}
