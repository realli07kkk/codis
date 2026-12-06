package resp

import (
	"bufio"
	"net"
	"testing"
)

func newPipeClient(t *testing.T, serverFn func(net.Conn)) *Client {
	t.Helper()
	cConn, sConn := net.Pipe()
	go func() {
		defer sConn.Close()
		serverFn(sConn)
	}()
	t.Cleanup(func() { _ = cConn.Close() })
	opts := Options{}.withDefaults()
	return &Client{
		addr:    "pipe",
		conn:    cConn,
		br:      bufio.NewReaderSize(cConn, opts.ReadBufSize),
		opts:    opts,
		wbuf:    make([]byte, 0, opts.WriteBufSize),
		scratch: make([]byte, 4096),
	}
}

func TestPipelineSetGetMGetMSetAndErrorClassification(t *testing.T) {
	cli := newPipeClient(t, func(s net.Conn) {
		br := bufio.NewReader(s)
		// Drain 4 pipelined commands (SET, GET, MSET, MGET).
		for i := 0; i < 4; i++ {
			line, _ := br.ReadString('\n')
			if len(line) < 2 || line[0] != '*' {
				return
			}
			var n int
			for _, ch := range line[1 : len(line)-2] {
				n = n*10 + int(ch-'0')
			}
			for j := 0; j < n; j++ {
				bl, _ := br.ReadString('\n')
				var blen int
				for _, ch := range bl[1 : len(bl)-2] {
					blen = blen*10 + int(ch-'0')
				}
				buf := make([]byte, blen+2)
				for off := 0; off < len(buf); {
					r, err := br.Read(buf[off:])
					if err != nil {
						return
					}
					off += r
				}
			}
		}
		_, _ = s.Write([]byte("+OK\r\n$5\r\nhello\r\n+OK\r\n*2\r\n$1\r\na\r\n$1\r\nb\r\n"))
		// Next command returns server error.
		buf := make([]byte, 64)
		_, _ = s.Read(buf)
		_, _ = s.Write([]byte("-ERR simulated error\r\n"))
	})

	cli.ResetWriteBuf()
	cli.AppendSet([]byte("k1"), []byte("hello"))
	cli.AppendGet([]byte("k1"))
	cli.AppendMSet([][]byte{[]byte("k1"), []byte("k2")}, []byte("v"))
	cli.AppendMGet([][]byte{[]byte("k1"), []byte("k2")})
	if err := cli.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := cli.ReadExpectOK(); err != nil {
		t.Fatalf("SET reply err: %v", err)
	}
	n, err := cli.ReadExpectBulk(false)
	if err != nil || n != 5 {
		t.Fatalf("GET reply n=%d err=%v", n, err)
	}
	if err := cli.ReadExpectOK(); err != nil {
		t.Fatalf("MSET reply err: %v", err)
	}
	if err := cli.ReadExpectArrayBulk(2, false); err != nil {
		t.Fatalf("MGET reply err: %v", err)
	}

	_, err = cli.Do("PING")
	if err == nil || KindOf(err) != ErrKindServer {
		t.Fatalf("expected ErrKindServer, got %v (kind=%s)", err, KindOf(err))
	}
}
