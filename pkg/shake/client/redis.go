package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/client/proto"
	"github.com/CodisLabs/codis/pkg/shake/log"
)

// Connection buffer sizes. K4 raises the defaults from the legacy 4KiB reader /
// 32KiB writer to 256KiB for both directions (configurable, capped at 1MiB), so
// large RESTORE payloads are not chopped into many small write syscalls.
const (
	DefaultRedisBufferSize = 256 * 1024
	MaxRedisBufferSize     = 1 << 20

	LegacyRedisReaderBufferSize = 4 * 1024
	LegacyRedisWriterBufferSize = 32 * 1024
)

// LegacyRedisBufferSizes reproduces the pre-K4 connection buffer sizes.
var LegacyRedisBufferSizes = RedisBufferSizes{
	ReaderSize: LegacyRedisReaderBufferSize,
	WriterSize: LegacyRedisWriterBufferSize,
}

// RedisBufferSizes is the pair of bufio buffer sizes applied to every new Redis
// connection.
type RedisBufferSizes struct {
	ReaderSize int
	WriterSize int
}

var redisBufferSizes atomic.Pointer[RedisBufferSizes]

func init() {
	redisBufferSizes.Store(&RedisBufferSizes{ReaderSize: DefaultRedisBufferSize, WriterSize: DefaultRedisBufferSize})
}

// SetRedisBufferSizes overrides the buffer sizes NewRedisClient uses for new
// connections. Non-positive sizes fall back to DefaultRedisBufferSize and values
// above MaxRedisBufferSize are clamped to MaxRedisBufferSize. It is safe to call
// concurrently with NewRedisClient; connections that are already open keep the
// buffers they were created with. It returns the sizes actually applied.
func SetRedisBufferSizes(sizes RedisBufferSizes) RedisBufferSizes {
	applied := RedisBufferSizes{
		ReaderSize: normalizeRedisBufferSize(sizes.ReaderSize),
		WriterSize: normalizeRedisBufferSize(sizes.WriterSize),
	}
	redisBufferSizes.Store(&applied)
	return applied
}

// RedisBufferConfig returns the buffer sizes NewRedisClient applies to new
// connections.
func RedisBufferConfig() RedisBufferSizes {
	return *redisBufferSizes.Load()
}

func normalizeRedisBufferSize(size int) int {
	switch {
	case size <= 0:
		return DefaultRedisBufferSize
	case size > MaxRedisBufferSize:
		return MaxRedisBufferSize
	default:
		return size
	}
}

type Redis struct {
	conn        net.Conn
	reader      *bufio.Reader
	writer      *bufio.Writer
	protoReader *proto.Reader
	protoWriter *proto.Writer
}

type TlsConfig struct {
	CACertFilePath string `mapstructure:"ca_cert" default:""`
	CertFilePath   string `mapstructure:"cert" default:""`
	KeyFilePath    string `mapstructure:"key" default:""`
}

func NewRedisClient(ctx context.Context, address string, username string, password string, Tls bool, tlsConfig TlsConfig, replica bool) *Redis {
	r := new(Redis)
	var conn net.Conn
	var dialer = &net.Dialer{
		Timeout:   5 * time.Minute,
		KeepAlive: 30 * time.Second, // NAT and VPN gateways drop flows that stay silent for minutes
	}
	ctxWithDeadline, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var err error
	if Tls {
		tlsDialer := &tls.Dialer{
			NetDialer: dialer,
			Config:    getTlsConfig(tlsConfig),
		}
		conn, err = tlsDialer.DialContext(ctxWithDeadline, "tcp", address)
	} else {
		conn, err = dialer.DialContext(ctxWithDeadline, "tcp", address)
	}
	if err != nil {
		log.Panicf("dial failed. address=[%s], tls=[%v], err=[%v]", address, Tls, err)
	}

	r.conn = conn
	// Buffers default to 256KiB in both directions (configurable up to 1MiB) so
	// large RESTORE payloads do not turn into a flood of small write syscalls.
	sizes := RedisBufferConfig()
	r.reader = bufio.NewReaderSize(conn, sizes.ReaderSize)
	r.writer = bufio.NewWriterSize(conn, sizes.WriterSize)
	r.protoReader = proto.NewReader(r.reader)
	r.protoWriter = proto.NewWriter(r.writer)

	// auth
	if password != "" {
		var reply string
		if username != "" {
			reply = r.DoWithStringReply("auth", username, password)
		} else {
			reply = r.DoWithStringReply("auth", password)
		}
		if reply != "OK" {
			log.Panicf("auth failed with reply: %s", reply)
		}
	}

	// ping to test connection
	reply := r.DoWithStringReply("ping")
	if reply != "PONG" {
		panic("ping failed with reply: " + reply)
	}
	// get best replica
	if replica {
		reply = r.DoWithStringReply("info", "replication")
		replicaInfo := getReplicaAddr(reply, address)
		log.Infof("best replica: %s", replicaInfo.BestReplica)
		r = NewRedisClient(ctx, replicaInfo.BestReplica, username, password, Tls, tlsConfig, false)
	}

	return r
}

func getTlsConfig(tlsConfig TlsConfig) *tls.Config {
	if tlsConfig.CACertFilePath == "" || tlsConfig.CertFilePath == "" || tlsConfig.KeyFilePath == "" {
		return &tls.Config{InsecureSkipVerify: true}
	}

	// Use mutual authentication (mTLS)
	cert, err := tls.LoadX509KeyPair(tlsConfig.CertFilePath, tlsConfig.KeyFilePath)
	if err != nil {
		log.Panicf("load tls cert failed. cert=[%s], key=[%s], err=[%v]", tlsConfig.CertFilePath, tlsConfig.KeyFilePath, err)
	}
	caCert, err := os.ReadFile(tlsConfig.CACertFilePath)
	if err != nil {
		log.Panicf("read ca cert failed. ca_cert=[%s], err=[%v]", tlsConfig.CACertFilePath, err)
	}
	caCertPool := x509.NewCertPool()
	caCertPool.AppendCertsFromPEM(caCert)
	return &tls.Config{
		RootCAs:            caCertPool,
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: true,
	}
}

type Replica struct {
	Addr   string
	Offset string
}

type RedisReplicaInfo struct {
	Role        string
	BestReplica string
}

func getReplicaAddr(info, addr string) RedisReplicaInfo {
	infoReplica := RedisReplicaInfo{}
	replicas := make([]Replica, 0)
	slaveInfoRegexp := regexp.MustCompile(`slave\d+:ip=.*`)
	for _, line := range strings.Split(info, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "role:slave"):
			infoReplica.Role = "slave"
			infoReplica.BestReplica = addr
			return infoReplica
		case strings.HasPrefix(line, "role:master"):
			infoReplica.Role = "master"
		case slaveInfoRegexp.MatchString(line):
			slaveInfo := strings.Split(line, ":")
			s1 := slaveInfo[1]
			slaveInfo = strings.Split(s1, ",")
			replica := Replica{}
			var host string
			var port string
			var offset string
			for _, item := range slaveInfo {
				if strings.HasPrefix(item, "ip=") {
					host = strings.Split(item, "=")[1]
				}
				if strings.HasPrefix(item, "port=") {
					port = strings.Split(item, "=")[1]
				}
				if strings.HasPrefix(item, "offset=") {
					offset = strings.Split(item, "=")[1]
				}
			}
			replica.Addr = host + ":" + port
			replica.Offset = offset
			replicas = append(replicas, replica)
		}
	}
	if len(replicas) == 0 {
		log.Panicf("no replica found, should not set `prefer_replica` to true")
	}
	best := replicas[0]
	for _, replica := range replicas {
		if replica.Offset > best.Offset {
			best = replica
		}
	}
	infoReplica.BestReplica = best.Addr
	return infoReplica
}

func (r *Redis) DoWithStringReply(args ...interface{}) string {
	r.Send(args...)

	replyInterface, err := r.Receive()
	if err != nil {
		log.Panicf("%v", err)
	}
	reply := replyInterface.(string)
	return reply
}

func (r *Redis) Do(args ...interface{}) interface{} {
	r.Send(args...)

	reply, err := r.Receive()
	if err != nil {
		log.Panicf("%v", err)
	}
	return reply
}

func (r *Redis) Send(args ...interface{}) {
	argsInterface := make([]interface{}, len(args))
	for inx, item := range args {
		argsInterface[inx] = item
	}
	err := r.protoWriter.WriteArgs(argsInterface)
	if err != nil {
		log.Panicf("%v", err)
	}
	r.Flush()
}

// SendNoFlush queues one command in the connection's write buffer without
// flushing it. It is the pipelining primitive of K2: a caller that sends
// several commands in a row and then calls Flush once turns N write syscalls
// into one. Send keeps its flush-per-command semantics for every existing
// caller.
func (r *Redis) SendNoFlush(args ...interface{}) {
	argsInterface := make([]interface{}, len(args))
	for inx, item := range args {
		argsInterface[inx] = item
	}
	if err := r.protoWriter.WriteArgs(argsInterface); err != nil {
		log.Panicf("%v", err)
	}
}

// SendStringsNoFlush is SendNoFlush for an argv that is already a []string. It
// produces exactly the same wire bytes as SendNoFlush(argv...) but skips the
// intermediate []interface{}, so a per-key command costs no allocation. The
// command stays in the write buffer until Flush is called.
func (r *Redis) SendStringsNoFlush(argv []string) {
	if _, err := r.protoWriter.WriteStringSlice(argv); err != nil {
		log.Panicf("%v", err)
	}
}

// SendBytesBuff send bytes to buffer, need to call Flush() to send the buffer
func (r *Redis) SendBytesBuff(buf []byte) {
	_, err := r.writer.Write(buf)
	if err != nil {
		log.Panicf("%v", err)
	}
}

// ProtoWriter exposes the connection's RESP encoder. It lets a caller append an
// already-materialized argv straight into the connection's bufio.Writer (the K4
// zero-copy path: Entry.WriteTo) instead of allocating a serialized []byte and
// copying it. The bytes written are identical to SendBytesBuff(Serialize()).
func (r *Redis) ProtoWriter() *proto.Writer {
	return r.protoWriter
}

func (r *Redis) Flush() {
	err := r.writer.Flush()
	if err != nil {
		log.Panicf("%v", err)
	}
}

func (r *Redis) Receive() (interface{}, error) {
	return r.protoReader.ReadReply()
}

func (r *Redis) ReceiveString() string {
	reply, err := r.Receive()
	if err != nil {
		log.Panicf("%v", err)
	}
	return reply.(string)
}

func (r *Redis) Peek() (byte, error) {
	bytes, err := r.protoReader.Peek(1)
	if err != nil {
		return 0, err
	}
	return bytes[0], nil
}

func (r *Redis) Read(p []byte) (int, error) {
	return r.reader.Read(p)
}

func (r *Redis) ReadByte() (byte, error) {
	return r.reader.ReadByte()
}

func (r *Redis) ReadString(delim byte) (string, error) {
	return r.reader.ReadString(delim)
}

func (r *Redis) Close() {
	if err := r.conn.Close(); err != nil {
		log.Infof("close redis conn err: %s\n", err.Error())
	}
}

/* Commands */

func (r *Redis) Scan(cursor uint64, count int) (newCursor uint64, keys []string) {
	r.Send("scan", strconv.FormatUint(cursor, 10), "count", count)
	reply, err := r.Receive()
	if err != nil {
		log.Panicf("%v", err)
	}

	array := reply.([]interface{})
	if len(array) != 2 {
		log.Panicf("scan return length error. ret=%v", reply)
	}

	// cursor
	newCursor, err = strconv.ParseUint(array[0].(string), 10, 64)
	if err != nil {
		log.Panicf("%v", err)
	}
	// keys
	keys = make([]string, 0)
	for _, item := range array[1].([]interface{}) {
		keys = append(keys, item.(string))
	}
	return
}
