// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package etcd

import (
	"bytes"
	"context"
	"crypto/tls"
	stderrors "errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	rpctypes "go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

var _ models.Client = (*Client)(nil)
var _ models.PrefixReader = (*Client)(nil)
var _ models.BatchReader = (*Client)(nil)
var _ models.BatchWriter = (*Client)(nil)

const (
	// defaultMaxTxnOps caps the operations of one ReadBatch/UpdateBatch
	// transaction. It matches etcd's own default --max-txn-ops, so a generated
	// transaction is accepted by a default server; a smaller deployment can
	// lower it through Options.MaxTxnOps.
	defaultMaxTxnOps = 128
	// defaultMaxTxnBytes caps the estimated serialized bytes of one
	// UpdateBatch transaction at 1 MiB, leaving headroom under etcd's default
	// --max-request-bytes of 1.5 MiB for the protobuf/gRPC framing.
	defaultMaxTxnBytes = 1 << 20
	// putOpFramingBytes is the conservative per-operation allowance for the
	// framing of one OpPut (request op tag, PutRequest fields, length
	// prefixes). Counting it keeps the byte limit on the serialized request
	// rather than on the raw payload alone.
	putOpFramingBytes = 64
)

// Options tunes the client. The zero value is usable.
type Options struct {
	// Logger overrides the SDK logger. When nil, SDK log entries are bridged
	// into the Codis logger at warn level instead of being printed to stderr.
	Logger *zap.Logger
	// 部署预检要求全部地址可用；业务进程可以先使用已确认的健康节点。
	RequireAllEndpoints bool
	// MaxTxnOps caps the operations of one ReadBatch/UpdateBatch transaction.
	// Zero (or negative) uses defaultMaxTxnOps (128).
	MaxTxnOps int
	// MaxTxnBytes caps the estimated serialized bytes of one UpdateBatch
	// transaction. Zero (or negative) uses defaultMaxTxnBytes (1 MiB).
	MaxTxnBytes int
}

type Client struct {
	client         *clientv3.Client
	requestTimeout time.Duration
	closed         atomic.Bool
	owner          atomic.Pointer[dashboardOwner]
	metrics        *rpcMetrics
	clusterID      uint64
	versions       []string

	maxTxnOps   int
	maxTxnBytes int
}

// New builds a client from a validated connection config.
func New(cfg *Config) (*Client, error) {
	return NewWithOptions(cfg, Options{})
}

func NewWithOptions(cfg *Config, opts Options) (*Client, error) {
	if cfg == nil {
		return nil, errors.New("nil etcd config")
	}
	c := *cfg
	c.Endpoints = append([]string(nil), cfg.Endpoints...)
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, errors.Trace(err)
	}
	eps, err := checkEndpoints(c.Endpoints, true)
	if err != nil {
		return nil, errors.Trace(err)
	}
	c.Endpoints = eps

	tlsCfg, err := c.TLSConfig()
	if err != nil {
		return nil, errors.Trace(err)
	}
	deadline := time.Now().Add(c.DialTimeout)
	if tlsCfg != nil {
		if err := preflightTLS(c.Endpoints, tlsCfg, c.DialTimeout); err != nil {
			return nil, err
		}
	}

	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, context.DeadlineExceeded
	}
	logger := opts.Logger
	if logger == nil {
		logger = codisZapLogger()
	}
	metrics := &rpcMetrics{}
	client, err := clientv3.New(clientv3.Config{
		DialOptions: []grpc.DialOption{grpc.WithChainUnaryInterceptor(metrics.observe)},
		Endpoints:   c.Endpoints,
		DialTimeout: remaining,
		TLS:         tlsCfg,
		Username:    c.Username,
		Password:    c.Password.Value(),
		Logger:      logger,
	})
	if err != nil {
		if stderrors.Is(err, rpctypes.ErrAuthFailed) || stderrors.Is(err, rpctypes.ErrPermissionDenied) ||
			stderrors.Is(err, rpctypes.ErrAuthNotEnabled) || stderrors.Is(err, rpctypes.ErrInvalidAuthToken) {
			return nil, errors.Errorf("etcd client: authentication failed for user %q: %w", c.Username, err)
		}
		return nil, errors.Errorf("etcd client: initialize failed: %w", err)
	}
	checked, err := verifiedEndpoints(ctx, c.Endpoints, client, opts.RequireAllEndpoints)
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	driver := &Client{
		clusterID:      checked.clusterID,
		versions:       checked.versions,
		client:         client,
		metrics:        metrics,
		requestTimeout: c.RequestTimeout,
		maxTxnOps:      opts.MaxTxnOps,
		maxTxnBytes:    opts.MaxTxnBytes,
	}
	if len(checked.pending) > 0 {
		client.SetEndpoints(checked.good...)
		log.Warnf("etcd: deferring %d unverified endpoints", len(checked.pending))
		go driver.retryEndpoints(checked.pending, checked.clusterID, c.DialTimeout)
	}
	return driver, nil
}

// tlsProbeReadTimeout bounds the post-handshake read used by preflightTLS.
const tlsProbeReadTimeout = 200 * time.Millisecond

// preflightTLS probes every endpoint concurrently under ONE shared deadline
// (dial_timeout), not one budget per endpoint: the first successful handshake
// wins and cancels the rest, so a slow or blackholed endpoint in front cannot
// starve the healthy ones, and an unreachable cluster fails after one
// dial_timeout instead of N. A misconfigured CA, a missing client certificate
// or a plaintext port still fail with the underlying reason instead of a bare
// timeout.
func preflightTLS(endpoints []string, tlsCfg *tls.Config, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = DefaultDialTimeout
	}
	type probe struct {
		endpoint string
		addr     string
	}
	probes := make([]probe, 0, len(endpoints))
	for _, ep := range endpoints {
		u, err := url.Parse(ep)
		if err != nil || u.Host == "" {
			continue
		}
		probes = append(probes, probe{endpoint: ep, addr: probeAddr(u)})
	}
	if len(probes) == 0 {
		return errors.Errorf("no endpoint passed the tls preflight within %s: no probeable endpoint", timeout)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	type result struct {
		endpoint string
		err      error
	}
	// The channel is buffered for every probe, so a probe that finishes after
	// preflightTLS returned can still deliver its result and exit; the shared
	// ctx cancels the remaining handshakes.
	results := make(chan result, len(probes))
	for _, p := range probes {
		go func(p probe) {
			results <- result{endpoint: p.endpoint, err: probeEndpointTLS(ctx, p.addr, tlsCfg)}
		}(p)
	}

	causes := make([]error, 0, len(probes))
	for range probes {
		r := <-results
		if r.err == nil {
			return nil
		}
		causes = append(causes, fmt.Errorf("%s: %w", r.endpoint, r.err))
	}
	return errors.Errorf("no endpoint passed the tls preflight within %s: %w", timeout, joinProbeCauses(causes))
}

// joinProbeCauses merges the first few probe failures so the reported reason
// stays readable however many endpoints are configured.
func joinProbeCauses(causes []error) error {
	const limit = 3
	switch {
	case len(causes) == 0:
		return errors.New("no reason reported")
	case len(causes) <= limit:
		return stderrors.Join(causes...)
	default:
		rest := fmt.Errorf("%d more endpoint(s) failed", len(causes)-limit)
		return stderrors.Join(append(causes[:limit:limit], rest)...)
	}
}

// probeAddr is the address the TLS preflight dials for one endpoint. An
// endpoint given without an explicit port is probed on the scheme's default
// (https 443, http 80): the gRPC resolver uses the same default for a bare
// host, so such a URL works with the SDK even though tls.Dialer rejects an
// address without a port. The configured endpoints are never rewritten; this
// only supplies a port for the probe.
func probeAddr(u *url.URL) string {
	host := u.Hostname()
	if host == "" {
		return ""
	}
	if port := u.Port(); port != "" {
		return net.JoinHostPort(host, port)
	}
	if u.Scheme == "http" {
		return net.JoinHostPort(host, "80")
	}
	return net.JoinHostPort(host, "443")
}

// probeEndpointTLS returns nil when the endpoint accepts a TLS session with
// the configured credentials, or the underlying handshake failure. Both the
// handshake and the post-handshake read are bounded by ctx, the shared
// preflight deadline.
func probeEndpointTLS(ctx context.Context, addr string, tlsCfg *tls.Config) error {
	dialer := &tls.Dialer{Config: tlsCfg.Clone()}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return describeTLSProbeError(err)
	}
	defer conn.Close()

	// TLS 1.3 may deliver server alerts such as "certificate required" only
	// after the handshake call returned, so a bounded read confirms the
	// session is usable. A healthy etcd keeps the connection silent (it waits
	// for the HTTP/2 preface), so a read timeout means success — unless the
	// shared deadline expired first, in which case the read proves nothing.
	deadline := time.Now().Add(tlsProbeReadTimeout)
	if shared, ok := ctx.Deadline(); ok && shared.Before(deadline) {
		deadline = shared
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		return describeTLSProbeError(err)
	}
	var buf [1]byte
	n, err := conn.Read(buf[:])
	if err == nil || n > 0 {
		return nil
	}
	var netErr net.Error
	if stderrors.As(err, &netErr) && netErr.Timeout() {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return describeTLSProbeError(ctxErr)
		}
		return nil
	}
	return describeTLSProbeError(err)
}

func describeTLSProbeError(err error) error {
	if stderrors.Is(err, io.EOF) || stderrors.Is(err, io.ErrUnexpectedEOF) {
		return errors.New("connection closed during tls handshake: endpoint is likely a plaintext listener (" + err.Error() + ")")
	}
	return err
}

// codisZapLogger bridges the SDK log entries into the Codis logger. Only
// warn and above are forwarded, so the SDK stops writing to stderr.
func codisZapLogger() *zap.Logger {
	core := codisCore{
		LevelEnabler: zap.LevelEnablerFunc(func(l zapcore.Level) bool {
			return l >= zapcore.WarnLevel
		}),
		encoder: zapcore.NewConsoleEncoder(zapcore.EncoderConfig{
			MessageKey:     "msg",
			LevelKey:       "level",
			EncodeLevel:    zapcore.LowercaseLevelEncoder,
			EncodeDuration: zapcore.StringDurationEncoder,
		}),
	}
	return zap.New(core).Named("etcd-client")
}

type codisCore struct {
	zapcore.LevelEnabler
	encoder zapcore.Encoder
}

func (c codisCore) With(fields []zapcore.Field) zapcore.Core {
	encoder := c.encoder.Clone()
	for i := range fields {
		fields[i].AddTo(encoder)
	}
	return codisCore{LevelEnabler: c.LevelEnabler, encoder: encoder}
}

func (c codisCore) Check(entry zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(entry.Level) {
		return ce.AddCore(entry, c)
	}
	return ce
}

func (c codisCore) Write(entry zapcore.Entry, fields []zapcore.Field) error {
	buf, err := c.encoder.EncodeEntry(entry, fields)
	if err != nil {
		return err
	}
	line := strings.TrimSpace(buf.String())
	buf.Free()
	if entry.LoggerName != "" {
		line = entry.LoggerName + ": " + line
	}
	switch entry.Level {
	case zapcore.WarnLevel:
		log.Warnf("%s", line)
	case zapcore.ErrorLevel, zapcore.DPanicLevel, zapcore.PanicLevel, zapcore.FatalLevel:
		log.Errorf("%s", line)
	default:
		log.Infof("%s", line)
	}
	return nil
}

func (c codisCore) Sync() error { return nil }

func (c *Client) newContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), c.requestTimeout)
}

func (c *Client) checkOpen() error {
	if c.closed.Load() {
		return errors.Trace(ErrClosedClient)
	}
	return nil
}

// txnCreate atomically creates key only if it does not exist. The returned
// header carries CreateRevision/ModRevision so a later lock API can reuse the
// same compare-then-put shape. succeeded is false when the key already exists.
func (c *Client) txnCreate(key string, data []byte, conditions ...clientv3.Cmp) (succeeded bool, header *pb.ResponseHeader, err error) {
	ctx, cancel := c.newContext()
	defer cancel()
	resp, err := c.client.Txn(ctx).
		If(append(conditions, clientv3.Compare(clientv3.Version(key), "=", 0))...).
		Then(clientv3.OpPut(key, string(data))).
		Commit()
	if err != nil {
		return false, nil, wrapOp("create", key, err)
	}
	hdr := resp.Header
	return resp.Succeeded, hdr, nil
}

func (c *Client) Create(path string, data []byte) error {
	if err := c.checkOpen(); err != nil {
		return err
	}
	owner := c.owner.Load()
	if err := owner.checkKey(path); err != nil {
		return err
	}
	succeeded, _, err := c.txnCreate(path, data, owner.fence()...)
	if err != nil {
		return err
	}
	if !succeeded {
		return &OpError{Op: "create", Key: path, Err: ErrExist, Kind: KindExist}
	}
	return nil
}

func (c *Client) Update(path string, data []byte) error {
	if err := c.checkOpen(); err != nil {
		return err
	}
	conditions, err := c.updateConditions(path, data)
	if err != nil {
		return err
	}
	if err := c.writeTxn(conditions, clientv3.OpPut(path, string(data))); err != nil {
		if Classify(err) == KindUnknown {
			if got, _, mod, _, e := c.ReadWithRevision(path); e == nil && mod != 0 && bytes.Equal(got, data) {
				c.metrics.confirmed.Add(1)
				return nil
			}
		}
		return wrapOp("update", path, err)
	}
	return nil
}

func (c *Client) Delete(path string) error {
	if err := c.checkOpen(); err != nil {
		return err
	}
	owner := c.owner.Load()
	if err := owner.checkKey(path); err != nil {
		return err
	}
	conditions := owner.fence()
	if owner.isSlotMarker(path) {
		var err error
		conditions, err = c.markerConditions(owner, path)
		if err != nil {
			return err
		}
	}
	if err := c.writeTxn(conditions, clientv3.OpDelete(path)); err != nil {
		if Classify(err) == KindUnknown {
			if _, rev, _, _, e := c.ReadWithRevision(path); e == nil && rev == 0 {
				c.metrics.confirmed.Add(1)
				return nil
			}
		}
		return wrapOp("delete", path, err)
	}
	return nil
}

func (c *Client) Read(path string, must bool) ([]byte, error) {
	return c.ReadContext(context.Background(), path, must)
}

func (c *Client) ReadContext(parent context.Context, path string, must bool) ([]byte, error) {
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(parent, c.requestTimeout)
	defer cancel()
	resp, err := c.client.Get(ctx, path)
	if err != nil {
		return nil, wrapOp("read", path, err)
	}
	for _, kv := range resp.Kvs {
		if string(kv.Key) == path {
			return kv.Value, nil
		}
	}
	if !must {
		return nil, nil
	}
	return nil, &OpError{Op: "read", Key: path, Err: ErrNotExist, Kind: KindNotFound}
}

func (c *Client) List(path string, must bool) ([]string, error) {
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	dir := strings.TrimSuffix(path, "/")
	ctx, cancel := c.newContext()
	defer cancel()
	resp, err := c.client.Get(ctx, dir+"/", clientv3.WithPrefix(), clientv3.WithKeysOnly())
	if err != nil {
		return nil, wrapOp("list", path, err)
	}
	keys := make([]string, 0, len(resp.Kvs))
	for _, kv := range resp.Kvs {
		keys = append(keys, string(kv.Key))
	}
	results := directChildren(dir, keys)
	if len(results) == 0 {
		if !must {
			return nil, nil
		}
		return nil, &OpError{Op: "list", Key: path, Err: ErrNotExist, Kind: KindNotFound}
	}
	return results, nil
}

// ChangedDashboards 只传输游标之后有变化的键名。etcd 可在服务端扫描
// 整个前缀；删除事件由调用方复查已知的 topom 键来发现。
func (c *Client) ChangedDashboards(after int64) ([]string, int64, error) {
	return c.ChangedDashboardsContext(context.Background(), after)
}

func (c *Client) ChangedDashboardsContext(parent context.Context, after int64) ([]string, int64, error) {
	if err := c.checkOpen(); err != nil {
		return nil, 0, err
	}
	ctx, cancel := context.WithTimeout(parent, c.requestTimeout)
	defer cancel()
	prefix := models.CodisDir + "/"
	for {
		opts := []clientv3.OpOption{clientv3.WithPrefix(), clientv3.WithKeysOnly()}
		if after > 0 {
			opts = append(opts, clientv3.WithMinModRev(after+1))
		}
		start := time.Now()
		resp, err := c.client.Get(ctx, prefix, opts...)
		if err != nil {
			return nil, 0, wrapOp("discover", prefix, err)
		}
		if resp.Header.Revision < after {
			after = 0
			continue
		}
		var products []string
		n := 0
		for _, kv := range resp.Kvs {
			n += len(kv.Key)
			product, part, _ := strings.Cut(strings.TrimPrefix(string(kv.Key), prefix), "/")
			if product != "" && part == "topom" {
				products = append(products, product)
			}
		}
		log.Debugf("etcd discovery revision=%d keys=%d key_bytes=%d dashboards=%d duration=%s", resp.Header.Revision, len(resp.Kvs), n, len(products), time.Since(start))
		return products, resp.Header.Revision, nil
	}
}

// ReadPrefix implements models.PrefixReader with one prefix scan. Each direct
// child key maps to its stored value. A direct child that has no key of its
// own but does have deeper nested keys is reported with a nil value, so the
// caller can detect that the directory entry is missing while nested content
// exists instead of reading the directory as empty.
//
// etcd encodes an empty stored value as a nil Value too, so a nil entry also
// covers an existing child with an empty value. Callers that need the old
// must-read semantics fall back to List + Read for any nil entry, which
// reproduces them for both cases.
func (c *Client) ReadPrefix(prefix string) (map[string][]byte, error) {
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	dir := strings.TrimSuffix(prefix, "/")
	ctx, cancel := c.newContext()
	defer cancel()
	resp, err := c.client.Get(ctx, dir+"/", clientv3.WithPrefix())
	if err != nil {
		return nil, wrapOp("read-prefix", prefix, err)
	}
	results := make(map[string][]byte)
	for _, kv := range resp.Kvs {
		key := string(kv.Key)
		child := directChild(dir, key)
		if child == "" {
			continue
		}
		if key == child {
			results[child] = kv.Value
			continue
		}
		// A deep key was seen without its direct child key so far. Keep the
		// nil marker unless the direct child key itself shows up later.
		if _, ok := results[child]; !ok {
			results[child] = nil
		}
	}
	return results, nil
}

// directChild returns the direct child path of key under dir, or "" when key
// does not sit under dir + "/". Only the first path segment below dir is kept.
func directChild(dir, key string) string {
	prefix := dir + "/"
	if !strings.HasPrefix(key, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(key, prefix)
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	if rest == "" {
		return ""
	}
	return prefix + rest
}

// directChildren maps full keys under path to its direct child paths, dedupes
// them and sorts them. /codis3/foo and /codis3/foo-bar stay isolated.
func directChildren(path string, keys []string) []string {
	seen := make(map[string]struct{}, len(keys))
	results := make([]string, 0, len(keys))
	for _, key := range keys {
		full := directChild(path, key)
		if full == "" {
			continue
		}
		if _, ok := seen[full]; ok {
			continue
		}
		seen[full] = struct{}{}
		results = append(results, full)
	}
	slices.Sort(results)
	return results
}

// ReadBatch implements models.BatchReader with one Txn(OpGet...) per chunk of
// at most maxTxnOps keys. Keys are deduplicated and sorted first, so the chunk
// boundaries, and therefore the round trips, are deterministic. Every key that
// exists is returned, including an existing key with an empty value (a nil
// value in the map); a missing key is absent, which is what lets a caller
// reproduce the old Read(path, must) semantics. A failed transaction aborts the
// remaining chunks, and the error names the first key of the failed chunk.
// Reads are side-effect free, so a caller may retry.
func (c *Client) ReadBatch(paths []string) (map[string][]byte, error) {
	return c.ReadBatchContext(context.Background(), paths)
}

func (c *Client) ReadBatchContext(parent context.Context, paths []string) (map[string][]byte, error) {
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	result := make(map[string][]byte, len(paths))
	for _, chunk := range planReadBatches(paths, c.txnOpLimit()) {
		ops := make([]clientv3.Op, 0, len(chunk))
		for _, key := range chunk {
			ops = append(ops, clientv3.OpGet(key))
		}
		ctx, cancel := context.WithTimeout(parent, c.requestTimeout)
		resp, err := c.client.Txn(ctx).Then(ops...).Commit()
		cancel()
		if err != nil {
			return nil, wrapOp("read-batch", chunk[0], err)
		}
		// Responses are positional, but the key carried by each range
		// response is authoritative, so an exact match is stored.
		for _, r := range resp.Responses {
			for _, kv := range r.GetResponseRange().GetKvs() {
				result[string(kv.Key)] = kv.Value
			}
		}
	}
	return result, nil
}

// BatchWriteError 保留已确认、失败和未尝试的键。失败批次是否已提交须按
// Classify 判断；结果未知时应回源核对，不能直接重放。
type BatchWriteError struct {
	Batch, Total                   int
	Confirmed, Failed, Unattempted []string
	Err                            error
}

func (e *BatchWriteError) Error() string {
	return fmt.Sprintf("etcd client: update-batch: batch %d/%d (%d key(s)) failed, %d later batch(es) not attempted: %v",
		e.Batch, e.Total, len(e.Failed), e.Total-e.Batch, e.Err)
}
func (e *BatchWriteError) Unwrap() error { return e.Err }

// UpdateBatch implements models.BatchWriter with one Txn(OpPut...) per batch.
//
// The batches are not one cross-batch transaction: once a batch fails or its
// result is unknown (timeout, disconnect), the remaining batches are NOT
// attempted and the returned error says so. Keys already committed by earlier
// batches stay committed, so the caller must not write through to any cache and
// must mark every key of the operation dirty (or re-read them through a
// linearizable prefix scan) so the cache converges with etcd. Never reselect slots on a partial commit.
func (c *Client) UpdateBatch(kvs map[string][]byte) error {
	if err := c.checkOpen(); err != nil {
		return err
	}
	owner := c.owner.Load()
	for key := range kvs {
		if err := owner.checkKey(key); err != nil {
			return err
		}
		if owner != nil && (key == models.ACLPath(owner.product) || key == models.ProxyQPSLimitPath(owner.product)) {
			return &OpError{Op: "update-batch", Key: key, Kind: KindRejected, Err: errors.New("revisioned targets require individual updates")}
		}
	}
	batches, err := planUpdateBatches(kvs, c.txnOpLimit(), c.txnByteLimit())
	if err != nil {
		return err
	}
	conditions := owner.fence()
	if owner != nil && len(batches) > 0 && strings.HasPrefix(batches[0][0].key, models.SlotDir(owner.product)+"/") {
		conditions, err = c.markerConditions(owner, models.PendingSlotsPath(owner.product))
		if err != nil {
			return err
		}
	}
	for i, batch := range batches {
		ops := make([]clientv3.Op, 0, len(batch))
		for _, put := range batch {
			ops = append(ops, clientv3.OpPut(put.key, string(put.value)))
		}
		err := c.writeTxn(conditions, ops...)
		if err != nil {
			failure := &BatchWriteError{Batch: i + 1, Total: len(batches), Err: wrapOp("update-batch", batch[0].key, err)}
			for j, part := range batches {
				keys := &failure.Failed
				if j < i {
					keys = &failure.Confirmed
				} else if j > i {
					keys = &failure.Unattempted
				}
				for _, p := range part {
					*keys = append(*keys, p.key)
				}
			}
			return failure
		}
	}
	return nil
}

// txnOpLimit is the configured operation cap, defaulting to defaultMaxTxnOps.
func (c *Client) txnOpLimit() int {
	if c.maxTxnOps > 0 {
		return c.maxTxnOps
	}
	return defaultMaxTxnOps
}

// txnByteLimit is the configured byte cap, defaulting to defaultMaxTxnBytes.
func (c *Client) txnByteLimit() int {
	if c.maxTxnBytes > 0 {
		return c.maxTxnBytes
	}
	return defaultMaxTxnBytes
}

// batchKeyValue is one key/value pair of a planned UpdateBatch batch.
type batchKeyValue struct {
	key   string
	value []byte
}

// putOpBytes is the conservative serialized size charged for one OpPut: the
// key and value plus the per-operation framing allowance.
func putOpBytes(key string, value []byte) int {
	return len(key) + len(value) + putOpFramingBytes
}

// planReadBatches deduplicates and sorts the requested keys, then splits them
// into chunks of at most maxOps keys. Sorting before splitting keeps the chunk
// assignment deterministic across runs. Empty paths are ignored: they cannot
// name a key.
func planReadBatches(paths []string, maxOps int) [][]string {
	if maxOps <= 0 {
		maxOps = defaultMaxTxnOps
	}
	keys := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		keys = append(keys, path)
	}
	slices.Sort(keys)

	batches := make([][]string, 0, (len(keys)+maxOps-1)/maxOps)
	for len(keys) > 0 {
		n := min(maxOps, len(keys))
		batches = append(batches, keys[:n:n])
		keys = keys[n:]
	}
	return batches
}

// planUpdateBatches sorts the key/value set and splits it into batches that
// respect BOTH limits: at most maxOps operations and at most maxBytes estimated
// serialized bytes. Sorting keeps the split, and therefore the etcd write
// order, deterministic. A single pair that cannot fit in an empty batch is
// reported instead of being written over the request limit.
func planUpdateBatches(kvs map[string][]byte, maxOps, maxBytes int) ([][]batchKeyValue, error) {
	if maxOps <= 0 {
		maxOps = defaultMaxTxnOps
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxTxnBytes
	}
	keys := make([]string, 0, len(kvs))
	for key := range kvs {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	batches := make([][]batchKeyValue, 0, (len(keys)+maxOps-1)/maxOps)
	var (
		current []batchKeyValue
		size    int
	)
	flush := func() {
		if len(current) == 0 {
			return
		}
		batches = append(batches, current)
		current, size = nil, 0
	}
	for _, key := range keys {
		value := kvs[key]
		n := putOpBytes(key, value)
		if n > maxBytes {
			return nil, errors.Errorf("etcd update-batch: key %q needs %d bytes, over the %d-byte batch limit", key, n, maxBytes)
		}
		if len(current) >= maxOps || size+n > maxBytes {
			flush()
		}
		current = append(current, batchKeyValue{key: key, value: value})
		size += n
	}
	flush()
	return batches, nil
}

func (c *Client) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	if err := c.client.Close(); err != nil {
		return errors.Trace(err)
	}
	return nil
}
