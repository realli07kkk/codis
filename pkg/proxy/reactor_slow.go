// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"sync"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

// The slow path is where the reactor runs the operations it must not run on its
// event-loop goroutine: synchronous migration wrappers (SLOTSMGRT), AUTH and
// its brute-force protection, ACL DRYRUN probes, multi-key commands and every
// other command the narrow fast path does not cover. The client's EPOLLIN is
// removed before the job is submitted and restored when the completion arrives
// through the reactor's notification path (doc §4.2 P8 item 5), so a slow
// command pauses exactly one client.
//
// The job body is the unmodified legacy Session logic, which is what makes the
// reactor's client-visible bytes identical to the legacy engine for those
// commands.

// slowJob is one command handed to the slow-path pool.
type slowJob struct {
	rt     *reactor
	client *reactorClient
	idx    int
	req    *Request
	// full selects whether the worker starts at Session.handleRequestOp (all
	// checks and routing) or resumes after the reactor's pre-routing checks.
	full bool
	// opstr/flag are the command identity the scanner already derived; the raw
	// path needs them because it carries no AST.
	opstr string
	flag  OpFlag
	raw   bool
}

// slowResult is the completion posted back to the originating reactor.
type slowResult struct {
	client *reactorClient
	idx    int
	req    *Request
	out    []byte
	resp   *redis.Resp
	typ    redis.RespType
	quit   bool
}

// slowPathPool is the auxiliary goroutine pool. Its size bounds how many
// blocking commands can be in flight, never how many clients a reactor serves:
// a saturated pool parks the slow-path clients (they already have EPOLLIN
// removed) while the reactor keeps serving everybody else.
//
// The queue is bounded and submit is non-blocking. A full or closed pool makes
// submit return false instead of blocking the event-loop thread or racing a
// close of the channel; the caller answers that one request with an error.
type slowPathPool struct {
	ch     chan *slowJob
	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
}

func newSlowPathPool(workers, queue int) *slowPathPool {
	if workers < 1 {
		workers = 1
	}
	if queue < 1 {
		queue = 1
	}
	p := &slowPathPool{ch: make(chan *slowJob, queue)}
	p.wg.Add(workers)
	for i := 0; i < workers; i++ {
		go p.worker()
	}
	return p
}

// submit enqueues one job without blocking. It reports false when the bounded
// queue is full or the pool is shutting down; it never panics on a closed
// channel and never stalls the reactor.
func (p *slowPathPool) submit(job *slowJob) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	select {
	case p.ch <- job:
		return true
	default:
		return false
	}
}

// Close refuses further submissions, closes the queue and waits for every
// running job. Jobs already enqueued are still executed before the workers see
// the closed channel, so Close never drops accepted work.
func (p *slowPathPool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	close(p.ch)
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *slowPathPool) worker() {
	defer p.wg.Done()
	for job := range p.ch {
		job.run()
	}
}

// run executes one job and never lets a panic escape: the request may already be
// queued on a backend, so a panic must not leave this client's ring, its
// routing-snapshot account or the reactor waiting forever. The session is torn
// down instead, exactly like a panic in the legacy reader, which releases every
// in-flight request through the backend reply (or its failure) path.
func (j *slowJob) run() {
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		j.execute()
	}()
	if panicked != nil {
		log.Errorf("reactor slow path panic: %v", panicked)
		rt, c := j.rt, j.client
		if rt == nil || c == nil {
			return
		}
		// A panic skips the normal completion, so nothing would ever clear
		// slowInFlight. Clear it on the owning reactor goroutine and close the
		// client there: leave slowInFlight set and closeClient defers forever,
		// leaking the session, its descriptors and its in-flight accounts.
		rt.postCall(func() {
			c.slowInFlight = false
			rt.closeClient(c, errReactorSlowPanic)
		})
	}
}

func (j *slowJob) execute() {
	rt, c, r := j.rt, j.client, j.req
	sess, d := c.session, rt.router

	var err error
	if j.full {
		if j.raw {
			err = sess.handleRequestOp(r, d, j.opstr, j.flag)
		} else {
			err = sess.handleRequest(r, d)
		}
	} else {
		err = sess.handleRequestRoute(r, d)
		if err == nil && r.mirrorRouted {
			d.mirrorForwarded(r)
		}
	}

	res := &slowResult{client: c, idx: j.idx, req: r}
	if err != nil {
		// Same frame the legacy loopReader writes when handleRequest fails.
		r.Resp = redis.NewErrorf("ERR handle request, %s", err)
		r.releaseRawReq()
		r.rawRequest = false
		res.resp = r.Resp
		res.typ = r.Resp.Type
		res.out, _ = redis.EncodeToBytes(r.Resp)
	} else {
		res.resp, res.typ, res.out, res.quit = j.reply(sess, r)
	}
	// The per-reply accounting (incrOpStats + mirror) runs exactly once, on the
	// reactor goroutine, when the slot is flushed by applyStat. Counting it
	// here as well double-counted every slow-path command.
	rt.post(reactorMsg{kind: msgSlow, slow: res})
}

// reply is writeResponse without the socket: it runs the same completion, error
// and canonicalization rules and returns the exact bytes the legacy loopWriter
// would have written.
func (j *slowJob) reply(sess *Session, r *Request) (*redis.Resp, redis.RespType, []byte, bool) {
	if r.rawReplyPending.Load() {
		r.Batch.Wait()
		if e := r.Err; e != nil {
			resp := redis.NewErrorf("ERR handle response, %s", e)
			quit := false
			if sess.config.SessionBreakOnFailure {
				sess.incrOpFails(r, e)
				quit = true
			}
			return resp, resp.Type, j.encode(resp), quit
		}
		rb := r.RawResp.Swap(nil)
		if rb == nil {
			resp := redis.NewErrorf("ERR handle response, %s", ErrRespIsRequired)
			return resp, resp.Type, j.encode(resp), false
		}
		if rb.Canonical {
			out := append([]byte(nil), rb.Bytes()...)
			typ := rb.Type
			rb.Release()
			// The legacy raw path hands no AST to the mirror hook.
			return nil, typ, out, false
		}
		if sess.replyDecoder == nil {
			sess.replyDecoder = redis.NewFrameDecoder(8192)
		}
		decoded, derr := sess.replyDecoder.DecodeResp(rb.Bytes())
		rb.Release()
		if derr != nil {
			resp := redis.NewErrorf("ERR handle response, %s", derr)
			return resp, resp.Type, j.encode(resp), false
		}
		return decoded, decoded.Type, j.encode(decoded), false
	}

	r.releaseRawReq()
	resp, err := sess.handleResponse(r)
	if err != nil {
		resp = redis.NewErrorf("ERR handle response, %s", err)
		quit := false
		if sess.config.SessionBreakOnFailure {
			sess.incrOpFails(r, err)
			quit = true
		}
		return resp, resp.Type, j.encode(resp), quit
	}
	return resp, resp.Type, j.encode(resp), false
}

func (j *slowJob) encode(resp *redis.Resp) []byte {
	if raw := j.rt.router.slotsMappingCachedRaw(resp); raw != nil {
		return raw
	}
	out, _ := redis.EncodeToBytes(resp)
	return out
}
