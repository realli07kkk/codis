package writer

import (
	"bufio"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/client/proto"
)

// k5Event is one command as the target executed it, in global execution order.
type k5Event struct {
	seq  int
	conn int
	db   int
	argv []string
}

// k5Target is a minimal in-process Redis used by the K5 ordering tests. It
// applies every command under one mutex, so the recorded sequence is the real
// cross-connection execution order: that is what the ordering assertions check.
type k5Target struct {
	t  testing.TB
	ln net.Listener

	mu       sync.Mutex
	seq      int
	nextConn int
	events   []k5Event
	data     map[int]map[string]string
	conns    []net.Conn

	// replyDelay delays every reply, which exercises the graceful drain.
	replyDelay time.Duration
	// errorKey makes SET/RESTORE of that key fail with errReply.
	errorKey string
	errReply string

	// openConns counts the client connections the target still has open. It
	// lets a test prove that Close releases the writer's sockets.
	openConns int

	reads int64 // server-side socket reads, reported by the V7 measurement

	wg sync.WaitGroup
}

func newK5Target(t testing.TB) *k5Target {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &k5Target{t: t, ln: ln, data: map[int]map[string]string{}}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			id := f.nextConn
			f.nextConn++
			f.openConns++
			f.conns = append(f.conns, conn)
			f.mu.Unlock()
			f.wg.Add(1)
			go func() {
				defer f.wg.Done()
				defer conn.Close()
				defer func() {
					f.mu.Lock()
					f.openConns--
					f.mu.Unlock()
				}()
				f.serve(id, conn)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		f.mu.Lock()
		for _, c := range f.conns {
			_ = c.Close()
		}
		f.mu.Unlock()
		f.wg.Wait()
	})
	return f
}

func (f *k5Target) addr() string { return f.ln.Addr().String() }

type k5CountingConn struct {
	net.Conn
	reads *int64
}

func (c k5CountingConn) Read(p []byte) (int, error) {
	atomic.AddInt64(c.reads, 1)
	return c.Conn.Read(p)
}

func (f *k5Target) serve(id int, conn net.Conn) {
	counting := k5CountingConn{Conn: conn, reads: &f.reads}
	br := bufio.NewReaderSize(counting, 256*1024)
	pr := proto.NewReader(br)
	db := 0
	for {
		reply, err := pr.ReadReply()
		if err != nil {
			return
		}
		argv := client.ArrayString(reply, nil)
		if len(argv) == 0 {
			continue
		}
		out := f.apply(id, &db, argv)
		if f.replyDelay > 0 {
			time.Sleep(f.replyDelay)
		}
		if _, err := conn.Write(out); err != nil {
			return
		}
	}
}

// apply records and executes one command under the target mutex.
func (f *k5Target) apply(connID int, db *int, argv []string) []byte {
	cmd := strings.ToUpper(argv[0])

	f.mu.Lock()
	defer f.mu.Unlock()

	f.seq++
	f.events = append(f.events, k5Event{seq: f.seq, conn: connID, db: *db, argv: append([]string(nil), argv...)})

	if cmd == "SELECT" {
		next, err := strconv.Atoi(argv[1])
		if err != nil {
			return []byte("-ERR bad db index\r\n")
		}
		*db = next
		return []byte("+OK\r\n")
	}

	if f.errorKey != "" && len(argv) > 1 && argv[1] == f.errorKey &&
		(cmd == "SET" || cmd == "RESTORE") {
		return []byte("-" + f.errReply + "\r\n")
	}

	space := f.data[*db]
	if space == nil {
		space = map[string]string{}
		f.data[*db] = space
	}

	switch cmd {
	case "PING":
		return []byte("+PONG\r\n")
	case "SET":
		space[argv[1]] = argv[2]
	case "MSET":
		for i := 1; i+1 < len(argv); i += 2 {
			space[argv[i]] = argv[i+1]
		}
	case "DEL":
		for _, key := range argv[1:] {
			delete(space, key)
		}
	case "RENAME":
		if v, ok := space[argv[1]]; ok {
			delete(space, argv[1])
			space[argv[2]] = v
		} else {
			return []byte("-ERR no such key\r\n")
		}
	case "RESTORE":
		space[argv[1]] = argv[3]
	case "PEXPIRE":
		// expiry is irrelevant to the ordering assertions
	case "FLUSHDB":
		f.data[*db] = map[string]string{}
	case "FLUSHALL":
		f.data = map[int]map[string]string{}
	case "SWAPDB":
		a, _ := strconv.Atoi(argv[1])
		b, _ := strconv.Atoi(argv[2])
		f.data[a], f.data[b] = f.data[b], f.data[a]
	}
	return []byte("+OK\r\n")
}

// snapshot returns the recorded execution order and a copy of the key space.
func (f *k5Target) snapshot() ([]k5Event, map[int]map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	events := append([]k5Event(nil), f.events...)
	data := make(map[int]map[string]string, len(f.data))
	for db, space := range f.data {
		cp := make(map[string]string, len(space))
		for k, v := range space {
			cp[k] = v
		}
		data[db] = cp
	}
	return events, data
}

func (f *k5Target) value(db int, key string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.data[db][key]
	return v, ok
}

func (f *k5Target) commands() [][]string {
	events, _ := f.snapshot()
	out := make([][]string, 0, len(events))
	for _, e := range events {
		out = append(out, e.argv)
	}
	return out
}

func (f *k5Target) sawCommand(match func([]string) bool) bool {
	for _, cmd := range f.commands() {
		if match(cmd) {
			return true
		}
	}
	return false
}

func (f *k5Target) readCount() int64 { return atomic.LoadInt64(&f.reads) }

func (f *k5Target) openConnsCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.openConns
}

// pingCount returns how many PING commands reached the target. Each writer lane
// sends exactly one PING during the connection handshake, so the count is the
// number of lanes unless a barrier or keep-alive leaked as a real command.
func (f *k5Target) pingCount() int {
	events, _ := f.snapshot()
	n := 0
	for _, e := range events {
		if len(e.argv) > 0 && strings.EqualFold(e.argv[0], "PING") {
			n++
		}
	}
	return n
}

// k5SeqOf returns the execution sequence number of the first event that matches.
func k5SeqOf(events []k5Event, match func(k5Event) bool) (int, bool) {
	for _, e := range events {
		if match(e) {
			return e.seq, true
		}
	}
	return 0, false
}

func k5EventString(e k5Event) string {
	return fmt.Sprintf("#%d conn=%d db=%d %s", e.seq, e.conn, e.db, strings.Join(e.argv, " "))
}
