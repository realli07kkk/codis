package resp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// ErrorKind categorizes benchmark client errors for evidence reporting.
type ErrorKind string

const (
	ErrKindConnect    ErrorKind = "connect"
	ErrKindTimeout    ErrorKind = "timeout"
	ErrKindIO         ErrorKind = "io"
	ErrKindProtocol   ErrorKind = "protocol"
	ErrKindServer     ErrorKind = "server_err"
	ErrKindUnexpected ErrorKind = "unexpected_reply"
)

// OpError wraps a RESP operation failure with a machine-readable ErrorKind.
type OpError struct {
	Kind ErrorKind
	Err  error
}

func (e *OpError) Error() string {
	return fmt.Sprintf("%s: %v", e.Kind, e.Err)
}

func (e *OpError) Unwrap() error {
	return e.Err
}

// KindOf extracts the ErrorKind from an error.
func KindOf(err error) ErrorKind {
	if err == nil {
		return ""
	}
	var oe *OpError
	if errors.As(err, &oe) {
		return oe.Kind
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return ErrKindTimeout
	}
	return ErrKindIO
}

// Options configures a RESP2 TCP connection.
type Options struct {
	DialTimeout  time.Duration
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	Username     string
	Password     string
	DB           int
	ReadBufSize  int
	WriteBufSize int
}

func (o Options) withDefaults() Options {
	if o.DialTimeout <= 0 {
		o.DialTimeout = 5 * time.Second
	}
	if o.ReadTimeout <= 0 {
		o.ReadTimeout = 10 * time.Second
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = 10 * time.Second
	}
	if o.ReadBufSize <= 0 {
		o.ReadBufSize = 64 * 1024
	}
	if o.WriteBufSize <= 0 {
		o.WriteBufSize = 64 * 1024
	}
	return o
}

// ReplyType identifies a decoded RESP2 value kind.
type ReplyType byte

const (
	TypeSimpleString ReplyType = '+'
	TypeError        ReplyType = '-'
	TypeInteger      ReplyType = ':'
	TypeBulkString   ReplyType = '$'
	TypeArray        ReplyType = '*'
)

// Reply is a decoded RESP2 response used by control-plane commands.
type Reply struct {
	Type  ReplyType
	Str   string
	Int   int64
	Null  bool
	Array []Reply
}

// Client is a single-connection RESP2 client optimized for zero-allocation
// pipelined benchmark loops as well as control-plane operations.
type Client struct {
	addr    string
	conn    net.Conn
	br      *bufio.Reader
	opts    Options
	wbuf    []byte
	scratch []byte
}

// Dial connects to addr and performs optional AUTH / SELECT handshakes.
func Dial(addr string, opts Options) (*Client, error) {
	opts = opts.withDefaults()
	conn, err := net.DialTimeout("tcp", addr, opts.DialTimeout)
	if err != nil {
		return nil, &OpError{Kind: ErrKindConnect, Err: err}
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	c := &Client{
		addr:    addr,
		conn:    conn,
		br:      bufio.NewReaderSize(conn, opts.ReadBufSize),
		opts:    opts,
		wbuf:    make([]byte, 0, opts.WriteBufSize),
		scratch: make([]byte, 4096),
	}
	if opts.Username != "" || opts.Password != "" {
		var authArgs []string
		if opts.Username != "" {
			authArgs = []string{"AUTH", opts.Username, opts.Password}
		} else {
			authArgs = []string{"AUTH", opts.Password}
		}
		if _, err := c.Do(authArgs...); err != nil {
			_ = c.Close()
			return nil, err
		}
	}
	if opts.DB > 0 {
		if _, err := c.Do("SELECT", strconv.Itoa(opts.DB)); err != nil {
			_ = c.Close()
			return nil, err
		}
	}
	return c, nil
}

// Close closes the underlying TCP connection.
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Addr returns the target address of this connection.
func (c *Client) Addr() string {
	return c.addr
}

// ResetWriteBuf clears the pipeline write buffer without releasing memory.
func (c *Client) ResetWriteBuf() {
	c.wbuf = c.wbuf[:0]
}

// AppendCommand appends an arbitrary RESP2 array command to the write buffer.
func (c *Client) AppendCommand(args ...[]byte) {
	c.wbuf = append(c.wbuf, '*')
	c.wbuf = strconv.AppendInt(c.wbuf, int64(len(args)), 10)
	c.wbuf = append(c.wbuf, '\r', '\n')
	for _, a := range args {
		c.wbuf = append(c.wbuf, '$')
		c.wbuf = strconv.AppendInt(c.wbuf, int64(len(a)), 10)
		c.wbuf = append(c.wbuf, '\r', '\n')
		c.wbuf = append(c.wbuf, a...)
		c.wbuf = append(c.wbuf, '\r', '\n')
	}
}

// AppendGet appends a RESP2 GET command with zero heap allocations.
func (c *Client) AppendGet(key []byte) {
	c.wbuf = append(c.wbuf, "*2\r\n$3\r\nGET\r\n$"...)
	c.wbuf = strconv.AppendInt(c.wbuf, int64(len(key)), 10)
	c.wbuf = append(c.wbuf, '\r', '\n')
	c.wbuf = append(c.wbuf, key...)
	c.wbuf = append(c.wbuf, '\r', '\n')
}

// AppendSet appends a RESP2 SET command with zero heap allocations.
func (c *Client) AppendSet(key, val []byte) {
	c.wbuf = append(c.wbuf, "*3\r\n$3\r\nSET\r\n$"...)
	c.wbuf = strconv.AppendInt(c.wbuf, int64(len(key)), 10)
	c.wbuf = append(c.wbuf, '\r', '\n')
	c.wbuf = append(c.wbuf, key...)
	c.wbuf = append(c.wbuf, "\r\n$"...)
	c.wbuf = strconv.AppendInt(c.wbuf, int64(len(val)), 10)
	c.wbuf = append(c.wbuf, '\r', '\n')
	c.wbuf = append(c.wbuf, val...)
	c.wbuf = append(c.wbuf, '\r', '\n')
}

// AppendMGet appends a RESP2 MGET command for the given keys.
func (c *Client) AppendMGet(keys [][]byte) {
	c.wbuf = append(c.wbuf, '*')
	c.wbuf = strconv.AppendInt(c.wbuf, int64(len(keys)+1), 10)
	c.wbuf = append(c.wbuf, "\r\n$4\r\nMGET\r\n"...)
	for _, k := range keys {
		c.wbuf = append(c.wbuf, '$')
		c.wbuf = strconv.AppendInt(c.wbuf, int64(len(k)), 10)
		c.wbuf = append(c.wbuf, '\r', '\n')
		c.wbuf = append(c.wbuf, k...)
		c.wbuf = append(c.wbuf, '\r', '\n')
	}
}

// AppendMSet appends a RESP2 MSET command assigning the same val to each key.
func (c *Client) AppendMSet(keys [][]byte, val []byte) {
	c.wbuf = append(c.wbuf, '*')
	c.wbuf = strconv.AppendInt(c.wbuf, int64(len(keys)*2+1), 10)
	c.wbuf = append(c.wbuf, "\r\n$4\r\nMSET\r\n"...)
	for _, k := range keys {
		c.wbuf = append(c.wbuf, '$')
		c.wbuf = strconv.AppendInt(c.wbuf, int64(len(k)), 10)
		c.wbuf = append(c.wbuf, '\r', '\n')
		c.wbuf = append(c.wbuf, k...)
		c.wbuf = append(c.wbuf, "\r\n$"...)
		c.wbuf = strconv.AppendInt(c.wbuf, int64(len(val)), 10)
		c.wbuf = append(c.wbuf, '\r', '\n')
		c.wbuf = append(c.wbuf, val...)
		c.wbuf = append(c.wbuf, '\r', '\n')
	}
}

// AppendMSetVals appends a RESP2 MSET command with per-key values.
func (c *Client) AppendMSetVals(keys, vals [][]byte) {
	c.wbuf = append(c.wbuf, '*')
	c.wbuf = strconv.AppendInt(c.wbuf, int64(len(keys)*2+1), 10)
	c.wbuf = append(c.wbuf, "\r\n$4\r\nMSET\r\n"...)
	for i, k := range keys {
		v := vals[i]
		c.wbuf = append(c.wbuf, '$')
		c.wbuf = strconv.AppendInt(c.wbuf, int64(len(k)), 10)
		c.wbuf = append(c.wbuf, '\r', '\n')
		c.wbuf = append(c.wbuf, k...)
		c.wbuf = append(c.wbuf, "\r\n$"...)
		c.wbuf = strconv.AppendInt(c.wbuf, int64(len(v)), 10)
		c.wbuf = append(c.wbuf, '\r', '\n')
		c.wbuf = append(c.wbuf, v...)
		c.wbuf = append(c.wbuf, '\r', '\n')
	}
}

// Flush writes the buffered pipeline bytes to the socket in a single Write call.
func (c *Client) Flush() error {
	if len(c.wbuf) == 0 {
		return nil
	}
	if c.opts.WriteTimeout > 0 {
		_ = c.conn.SetWriteDeadline(time.Now().Add(c.opts.WriteTimeout))
	}
	buf := c.wbuf
	for len(buf) > 0 {
		n, err := c.conn.Write(buf)
		if err != nil {
			c.wbuf = c.wbuf[:0]
			return wrapIOErr(err)
		}
		buf = buf[n:]
	}
	c.wbuf = c.wbuf[:0]
	return nil
}

// SetReadDeadline sets the read deadline for an upcoming pipeline read batch.
func (c *Client) SetReadDeadline() {
	if c.opts.ReadTimeout > 0 {
		_ = c.conn.SetReadDeadline(time.Now().Add(c.opts.ReadTimeout))
	}
}

// ReadExpectOK reads one RESP2 reply and requires it to be "+OK".
func (c *Client) ReadExpectOK() error {
	line, err := c.readLine()
	if err != nil {
		return err
	}
	if len(line) == 0 {
		return &OpError{Kind: ErrKindProtocol, Err: errors.New("empty RESP line")}
	}
	switch line[0] {
	case '+':
		if len(line) == 3 && line[1] == 'O' && line[2] == 'K' {
			return nil
		}
		return &OpError{Kind: ErrKindUnexpected, Err: fmt.Errorf("expected +OK, got +%s", string(line[1:]))}
	case '-':
		return &OpError{Kind: ErrKindServer, Err: errors.New(string(line[1:]))}
	default:
		// Consume rest of unexpected frame so stream stays aligned if caller inspects it.
		if err := c.discardRestOfFrame(line); err != nil {
			return err
		}
		return &OpError{Kind: ErrKindUnexpected, Err: fmt.Errorf("expected +OK, got type %q", line[0])}
	}
}

// ReadExpectBulk reads one bulk string reply without allocating the payload.
// Returns the payload byte length (-1 for nil bulk reply).
func (c *Client) ReadExpectBulk(allowNil bool) (int, error) {
	line, err := c.readLine()
	if err != nil {
		return 0, err
	}
	if len(line) == 0 {
		return 0, &OpError{Kind: ErrKindProtocol, Err: errors.New("empty RESP line")}
	}
	switch line[0] {
	case '$':
		n, err := parseIntBytes(line[1:])
		if err != nil {
			return 0, &OpError{Kind: ErrKindProtocol, Err: fmt.Errorf("invalid bulk length %q", string(line[1:]))}
		}
		if n < 0 {
			if !allowNil {
				return -1, &OpError{Kind: ErrKindUnexpected, Err: errors.New("unexpected nil bulk reply")}
			}
			return -1, nil
		}
		if err := c.discardExact(int(n) + 2); err != nil {
			return 0, err
		}
		return int(n), nil
	case '-':
		return 0, &OpError{Kind: ErrKindServer, Err: errors.New(string(line[1:]))}
	default:
		if err := c.discardRestOfFrame(line); err != nil {
			return 0, err
		}
		return 0, &OpError{Kind: ErrKindUnexpected, Err: fmt.Errorf("expected bulk reply, got type %q", line[0])}
	}
}

// ReadExpectArrayBulk reads a RESP2 array of expectedLen bulk strings (for MGET).
func (c *Client) ReadExpectArrayBulk(expectedLen int, allowNil bool) error {
	line, err := c.readLine()
	if err != nil {
		return err
	}
	if len(line) == 0 {
		return &OpError{Kind: ErrKindProtocol, Err: errors.New("empty RESP line")}
	}
	switch line[0] {
	case '*':
		n, err := parseIntBytes(line[1:])
		if err != nil {
			return &OpError{Kind: ErrKindProtocol, Err: fmt.Errorf("invalid array length %q", string(line[1:]))}
		}
		if n < 0 {
			return &OpError{Kind: ErrKindUnexpected, Err: errors.New("unexpected nil array reply")}
		}
		var firstErr error
		for i := 0; i < int(n); i++ {
			if _, err := c.ReadExpectBulk(allowNil); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if firstErr != nil {
			return firstErr
		}
		if int(n) != expectedLen {
			return &OpError{Kind: ErrKindUnexpected, Err: fmt.Errorf("expected array len %d, got %d", expectedLen, n)}
		}
		return nil
	case '-':
		return &OpError{Kind: ErrKindServer, Err: errors.New(string(line[1:]))}
	default:
		if err := c.discardRestOfFrame(line); err != nil {
			return err
		}
		return &OpError{Kind: ErrKindUnexpected, Err: fmt.Errorf("expected array reply, got type %q", line[0])}
	}
}

// Do sends a single command and returns the fully decoded Reply.
func (c *Client) Do(args ...string) (Reply, error) {
	c.ResetWriteBuf()
	bargs := make([][]byte, len(args))
	for i, a := range args {
		bargs[i] = []byte(a)
	}
	c.AppendCommand(bargs...)
	if err := c.Flush(); err != nil {
		return Reply{}, err
	}
	c.SetReadDeadline()
	rep, err := c.readReply()
	if err != nil {
		return Reply{}, err
	}
	if rep.Type == TypeError {
		return rep, &OpError{Kind: ErrKindServer, Err: errors.New(rep.Str)}
	}
	return rep, nil
}

// Ping sends PING and returns the simple string reply.
func (c *Client) Ping() (string, error) {
	rep, err := c.Do("PING")
	if err != nil {
		return "", err
	}
	return rep.Str, nil
}

// DBSize returns the number of keys in the current database.
func (c *Client) DBSize() (int64, error) {
	rep, err := c.Do("DBSIZE")
	if err != nil {
		return 0, err
	}
	if rep.Type != TypeInteger {
		return 0, &OpError{Kind: ErrKindUnexpected, Err: fmt.Errorf("DBSIZE returned type %q", rep.Type)}
	}
	return rep.Int, nil
}

// FlushAll deletes all keys in all databases on the target server.
func (c *Client) FlushAll() error {
	rep, err := c.Do("FLUSHALL")
	if err != nil {
		return err
	}
	if rep.Type != TypeSimpleString || rep.Str != "OK" {
		return &OpError{Kind: ErrKindUnexpected, Err: fmt.Errorf("FLUSHALL returned %q", rep.Str)}
	}
	return nil
}

// Info sends INFO [section] and parses key:value lines into a map.
func (c *Client) Info(section string) (map[string]string, error) {
	var rep Reply
	var err error
	if section == "" {
		rep, err = c.Do("INFO")
	} else {
		rep, err = c.Do("INFO", section)
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, 64)
	for _, rawLine := range strings.Split(rep.Str, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, ":"); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out, nil
}

// ConfigGet queries a single server config parameter via CONFIG GET.
func (c *Client) ConfigGet(param string) (string, error) {
	rep, err := c.Do("CONFIG", "GET", param)
	if err != nil {
		return "", err
	}
	if rep.Type != TypeArray || len(rep.Array) < 2 {
		return "", &OpError{Kind: ErrKindUnexpected, Err: fmt.Errorf("CONFIG GET %s returned %d elements", param, len(rep.Array))}
	}
	return rep.Array[1].Str, nil
}

// ConfigSet sets a server config parameter via CONFIG SET.
func (c *Client) ConfigSet(param, val string) error {
	_, err := c.Do("CONFIG", "SET", param, val)
	return err
}

// SlotsInfo queries Codis Server's SLOTSINFO <start> <count> command.
// Returns map[slotID]keyCount for all non-empty slots.
func (c *Client) SlotsInfo(start, count int) (map[int]int64, error) {
	rep, err := c.Do("SLOTSINFO", strconv.Itoa(start), strconv.Itoa(count))
	if err != nil {
		return nil, err
	}
	if rep.Type != TypeArray {
		return nil, &OpError{Kind: ErrKindUnexpected, Err: fmt.Errorf("SLOTSINFO returned type %q", rep.Type)}
	}
	out := make(map[int]int64, len(rep.Array))
	for _, item := range rep.Array {
		if item.Type == TypeArray && len(item.Array) >= 2 {
			slotID := int(item.Array[0].Int)
			cnt := item.Array[1].Int
			out[slotID] = cnt
		}
	}
	return out, nil
}

// ScanSample uses SCAN to sample up to limit keys from the server.
func (c *Client) ScanSample(limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	cursor := "0"
	keys := make([]string, 0, limit)
	for len(keys) < limit {
		rep, err := c.Do("SCAN", cursor, "COUNT", strconv.Itoa(limit))
		if err != nil {
			return nil, err
		}
		if rep.Type != TypeArray || len(rep.Array) < 2 {
			return nil, &OpError{Kind: ErrKindUnexpected, Err: errors.New("invalid SCAN reply")}
		}
		cursor = rep.Array[0].Str
		for _, k := range rep.Array[1].Array {
			keys = append(keys, k.Str)
			if len(keys) >= limit {
				break
			}
		}
		if cursor == "0" {
			break
		}
	}
	return keys, nil
}

// Exists checks whether key exists on the server.
func (c *Client) Exists(key string) (bool, error) {
	rep, err := c.Do("EXISTS", key)
	if err != nil {
		return false, err
	}
	return rep.Int > 0, nil
}

func (c *Client) readLine() ([]byte, error) {
	line, err := c.br.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			// Fallback for unusually long status/error lines.
			var full []byte
			full = append(full, line...)
			for errors.Is(err, bufio.ErrBufferFull) {
				line, err = c.br.ReadSlice('\n')
				full = append(full, line...)
			}
			if err != nil {
				return nil, wrapIOErr(err)
			}
			return trimCRLF(full), nil
		}
		return nil, wrapIOErr(err)
	}
	return trimCRLF(line), nil
}

func trimCRLF(b []byte) []byte {
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	if len(b) > 0 && b[len(b)-1] == '\r' {
		b = b[:len(b)-1]
	}
	return b
}

func (c *Client) discardExact(n int) error {
	for n > 0 {
		chunk := n
		if chunk > len(c.scratch) {
			chunk = len(c.scratch)
		}
		read, err := io.ReadFull(c.br, c.scratch[:chunk])
		if err != nil {
			return wrapIOErr(err)
		}
		n -= read
	}
	return nil
}

func (c *Client) discardRestOfFrame(firstLine []byte) error {
	if len(firstLine) == 0 {
		return nil
	}
	switch firstLine[0] {
	case '+', '-', ':':
		return nil
	case '$':
		n, err := parseIntBytes(firstLine[1:])
		if err != nil {
			return &OpError{Kind: ErrKindProtocol, Err: err}
		}
		if n >= 0 {
			return c.discardExact(int(n) + 2)
		}
		return nil
	case '*':
		n, err := parseIntBytes(firstLine[1:])
		if err != nil {
			return &OpError{Kind: ErrKindProtocol, Err: err}
		}
		for i := 0; i < int(n); i++ {
			if _, err := c.readReply(); err != nil {
				return err
			}
		}
		return nil
	default:
		return &OpError{Kind: ErrKindProtocol, Err: fmt.Errorf("unknown RESP prefix %q", firstLine[0])}
	}
}

func (c *Client) readReply() (Reply, error) {
	line, err := c.readLine()
	if err != nil {
		return Reply{}, err
	}
	if len(line) == 0 {
		return Reply{}, &OpError{Kind: ErrKindProtocol, Err: errors.New("empty RESP line")}
	}
	switch line[0] {
	case '+':
		return Reply{Type: TypeSimpleString, Str: string(line[1:])}, nil
	case '-':
		return Reply{Type: TypeError, Str: string(line[1:])}, nil
	case ':':
		v, err := parseIntBytes(line[1:])
		if err != nil {
			return Reply{}, &OpError{Kind: ErrKindProtocol, Err: err}
		}
		return Reply{Type: TypeInteger, Int: v}, nil
	case '$':
		n, err := parseIntBytes(line[1:])
		if err != nil {
			return Reply{}, &OpError{Kind: ErrKindProtocol, Err: err}
		}
		if n < 0 {
			return Reply{Type: TypeBulkString, Null: true}, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(c.br, buf); err != nil {
			return Reply{}, wrapIOErr(err)
		}
		if !bytes.Equal(buf[n:], []byte("\r\n")) {
			return Reply{}, &OpError{Kind: ErrKindProtocol, Err: errors.New("bulk string missing CRLF")}
		}
		return Reply{Type: TypeBulkString, Str: string(buf[:n])}, nil
	case '*':
		n, err := parseIntBytes(line[1:])
		if err != nil {
			return Reply{}, &OpError{Kind: ErrKindProtocol, Err: err}
		}
		if n < 0 {
			return Reply{Type: TypeArray, Null: true}, nil
		}
		arr := make([]Reply, n)
		for i := 0; i < int(n); i++ {
			elem, err := c.readReply()
			if err != nil {
				return Reply{}, err
			}
			arr[i] = elem
		}
		return Reply{Type: TypeArray, Array: arr}, nil
	default:
		return Reply{}, &OpError{Kind: ErrKindProtocol, Err: fmt.Errorf("unsupported RESP prefix %q", line[0])}
	}
}

func parseIntBytes(b []byte) (int64, error) {
	if len(b) == 0 {
		return 0, errors.New("empty integer")
	}
	neg := false
	i := 0
	if b[0] == '-' {
		neg = true
		i = 1
	} else if b[0] == '+' {
		i = 1
	}
	if i >= len(b) {
		return 0, errors.New("invalid integer")
	}
	var v int64
	for ; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("invalid digit %q", c)
		}
		v = v*10 + int64(c-'0')
	}
	if neg {
		return -v, nil
	}
	return v, nil
}

func wrapIOErr(err error) error {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return &OpError{Kind: ErrKindTimeout, Err: err}
	}
	return &OpError{Kind: ErrKindIO, Err: err}
}
