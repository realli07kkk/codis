// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"context"
	stderrors "errors"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
	"github.com/CodisLabs/codis/pkg/utils/redis"
	"github.com/CodisLabs/codis/pkg/utils/rpc"
	"github.com/CodisLabs/codis/pkg/utils/unsafe2"
)

type Proxy struct {
	mu sync.Mutex

	xauth string
	model *models.Proxy

	exit struct {
		C chan struct{}
	}
	online bool
	closed bool

	// ctx is the root context of the proxy. Close cancels it before it closes
	// the listeners, so every background task can observe shutdown without
	// polling. exit.C is closed at the same point and kept for select callers.
	ctx       context.Context
	cancel    context.CancelFunc
	bg        sync.WaitGroup
	closeDone chan struct{}
	releases  []func()

	config         *Config
	router         *Router
	ignore         []byte
	authBruteforce *AuthBruteforceGuard

	lproxy net.Listener
	ladmin net.Listener

	// reactor is the sharded event-loop engine, or nil when the legacy engine
	// is selected (the default) or the reactor is unavailable on this platform.
	reactor *reactorEngine

	ha struct {
		monitor *redis.Sentinel
		masters map[int]string
		servers []string
	}

	// onlineRegistry publishes this proxy's online record once its token is
	// known and it is online. The registry may be created lazily, so
	// registryMu guards the read path used by the cluster-nodes provider: that
	// provider runs in its own goroutine and must not take s.mu, which Close
	// holds while it waits for the provider to stop.
	registryMu            sync.Mutex
	onlineRegistry        OnlineRegistry
	onlineRegistryFactory OnlineRegistryFactory
	registryStarted       bool
}

var ErrClosedProxy = errors.New("use of closed proxy")

// Option customizes a Proxy created by New. Options are only used at
// construction time, before setup validates and wires the dependencies.
type Option func(*Proxy)

// WithOnlineRegistry injects the online registration/discovery implementation.
// It is required when etcd_register_online is on, and when
// cluster_nodes_compat=all it is also the discovery source. pkg/proxy only
// program against the interface, never against the etcd client (rule D2).
func WithOnlineRegistry(r OnlineRegistry) Option {
	return func(s *Proxy) {
		s.onlineRegistry = r
	}
}

// WithOnlineRegistryFactory injects a factory that builds the implementation
// once the proxy token is known. Unlike WithOnlineRegistry it needs no
// coordinator connection at construction time: the registry is created by
// SetModel and only connects when Register runs, so a proxy that merely
// enabled the online registration goes online without waiting for etcd
// (contract R2).
func WithOnlineRegistryFactory(f OnlineRegistryFactory) Option {
	return func(s *Proxy) {
		s.onlineRegistryFactory = f
	}
}

func New(config *Config, opts ...Option) (*Proxy, error) {
	if err := config.Validate(); err != nil {
		return nil, errors.Trace(err)
	}
	if err := models.ValidateProduct(config.ProductName); err != nil {
		return nil, errors.Trace(err)
	}

	s := &Proxy{}
	s.config = config
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	s.exit.C = make(chan struct{})
	s.closeDone = make(chan struct{})
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.router = NewRouter(config)
	s.ignore = make([]byte, config.ProxyHeapPlaceholder.Int64())
	applyProxyMemoryLimit(config)
	s.authBruteforce = newAuthBruteforceGuard(config)

	s.model = &models.Proxy{
		StartTime: time.Now().String(),
	}
	s.model.ProductName = config.ProductName
	s.model.DataCenter = config.ProxyDataCenter
	s.model.Pid = os.Getpid()
	s.model.Pwd, _ = os.Getwd()
	if b, err := exec.Command("uname", "-a").Output(); err != nil {
		log.WarnErrorf(err, "run command uname failed")
	} else {
		s.model.Sys = strings.TrimSpace(string(b))
	}
	s.model.Hostname = utils.Hostname

	if err := s.setup(config); err != nil {
		s.Close()
		return nil, err
	}

	log.Warnf("[%p] create new proxy:\n%s", s, s.model.Encode())

	unsafe2.SetMaxOffheapBytes(config.ProxyMaxOffheapBytes.Int64())

	s.releases = append(s.releases,
		startStatsReporter(),
		startKeepAliveCallbacks(),
		startProxyClock(),
	)

	go s.serveAdmin()
	go s.serveProxy()

	s.startMetricsJson()
	s.startMetricsInfluxdb()
	s.startMetricsStatsd()

	return s, nil
}

func (s *Proxy) setup(config *Config) error {
	if config.ClusterNodesCompat == ClusterNodesCompatAll &&
		s.onlineRegistry == nil && s.onlineRegistryFactory == nil {
		return errors.New("cluster_nodes_compat=all requires etcd_register_online and an injected online registry or registry factory")
	}
	if config.EtcdRegisterOnline &&
		s.onlineRegistry == nil && s.onlineRegistryFactory == nil {
		return errors.New("etcd_register_online requires an injected online registry or registry factory")
	}

	proto := config.ProtoType
	if l, err := listenProxy(proto, config.ProxyAddr); err != nil {
		return errors.Trace(err)
	} else {
		s.lproxy = l

		x, err := utils.ReplaceUnspecifiedIP(proto, l.Addr().String(), config.HostProxy)
		if err != nil {
			return err
		}
		s.model.ProtoType = proto
		s.model.ProxyAddr = x
	}

	if err := s.validateMirrorTarget(config); err != nil {
		return err
	}

	proto = "tcp"
	if l, err := net.Listen(proto, config.AdminAddr); err != nil {
		return errors.Trace(err)
	} else {
		s.ladmin = l

		x, err := utils.ReplaceUnspecifiedIP(proto, l.Addr().String(), config.HostAdmin)
		if err != nil {
			return err
		}
		s.model.AdminAddr = x
	}

	s.model.Token = rpc.NewToken(
		config.ProductName,
		s.lproxy.Addr().String(),
		s.ladmin.Addr().String(),
	)
	s.xauth = rpc.NewXAuth(
		config.ProductName,
		config.ProductAuth,
		s.model.Token,
	)
	if s.router != nil && s.router.hotKeyCacheBroadcast != nil {
		s.router.hotKeyCacheBroadcast.SetSource(s.model.Token, rpc.NewXAuth(config.ProductName))
	}

	var lister OnlineLister
	switch {
	case s.onlineRegistry != nil:
		lister = s.onlineRegistry
	case s.onlineRegistryFactory != nil:
		// The registry itself is created once the proxy token is known; until
		// then discovery reads an empty list, so the provider is wired now.
		lister = &registryLister{proxy: s}
	}
	s.router.clusterNodes = newClusterNodesProvider(config, s.model, lister)

	s.setupEngine()
	return nil
}

// setupEngine resolves proxy_engine. The default (legacy) and every non-Linux
// platform leave s.reactor nil, which is exactly the pre-M4 proxy. The reactor
// is constructed here but binds its listeners only once serving starts, so a
// proxy that is never brought online opens no extra socket.
func (s *Proxy) setupEngine() {
	if s.config.ProxyEngine != EngineReactor {
		return
	}
	if !reactorEngineSupported() {
		log.Warnf("[%p] proxy_engine = %q needs epoll and is only supported on linux, falling back to %q",
			s, EngineReactor, EngineLegacy)
		return
	}
	engine, err := newReactorEngine(s.config, s.router, s.authBruteforce, reactorOptions{primary: s.lproxy})
	if err != nil {
		log.WarnErrorf(err, "[%p] create reactor engine failed, falling back to %q", s, EngineLegacy)
		return
	}
	s.reactor = engine
	log.Warnf("[%p] proxy_engine = %q, %d reactors", s, EngineReactor, len(engine.reactors))
}

// validateMirrorTarget refuses a mirror target that is this proxy itself: the
// proxy would mirror its own traffic back into itself and amplify every write
// until the queues saturate.
func (s *Proxy) validateMirrorTarget(config *Config) error {
	if !config.MirrorEnabled {
		return nil
	}
	return s.router.mirror.protectListener(s.lproxy.Addr().String(), config.ProxyAddr, config.HostProxy, s.model.ProxyAddr)
}

func (s *Proxy) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosedProxy
	}
	if s.online {
		return nil
	}
	s.online = true
	s.router.Start()
	// The record is published only after the proxy is online (contract §4),
	// and going online must not wait for the registry: Register blocks until
	// the proxy context is canceled.
	s.startRegisterLocked()
	return nil
}

// startRegisterLocked starts the registration loop at most once. The caller
// holds s.mu; s.online must already be true.
func (s *Proxy) startRegisterLocked() bool {
	if s.closed || !s.online || s.registryStarted || s.onlineRegistry == nil {
		return false
	}
	s.registryStarted = true
	registry := s.onlineRegistry
	s.startBackgroundLocked("online registry", func() {
		registry.Register(s.ctx)
	})
	return true
}

// registry returns the current registration implementation, or nil while the
// proxy token is unknown. It is safe to call from any goroutine: it never
// takes s.mu, so the cluster-nodes refresh can use it while Close holds s.mu.
func (s *Proxy) registry() OnlineRegistry {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	return s.onlineRegistry
}

// onlineRecordAddr returns the address clients use to reach this proxy, which
// is what the online record publishes (contract §4). The model the coordinator
// issued wins: the dashboard onboards a proxy by reading that model from its
// admin API, so it already carries the client-facing address — the bound
// proxy_addr with the unspecified IP resolved, or the --host-proxy override
// when one was given. The options and the configured listen address are only
// fallbacks, and an empty result means the record must not be written.
func onlineRecordAddr(modelAddr, hostProxy, proxyAddr string) string {
	if modelAddr != "" {
		return modelAddr
	}
	if hostProxy != "" {
		return hostProxy
	}
	return proxyAddr
}

// SetModel records the model issued by the coordinator for this proxy. Its
// token identifies the online record, so registration only starts here and
// never before: a proxy whose token is not known yet publishes nothing. When
// the proxy is already online the registration loop starts immediately;
// otherwise Start does it. The addr of the record is the client-facing
// address of the issued model (see onlineRecordAddr).
func (s *Proxy) SetModel(m *models.Proxy) {
	if m == nil || m.Token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if s.model.Token != "" && m.Token != s.model.Token {
		// The record is keyed by token: publishing another proxy's token
		// would claim its identity, so it is refused.
		log.Warnf("[%p] ignore model token %s: this proxy token is %s", s, m.Token, s.model.Token)
		return
	}
	if s.onlineRegistry != nil || s.onlineRegistryFactory == nil {
		return
	}
	addr := onlineRecordAddr(m.ProxyAddr, s.config.HostProxy, s.config.ProxyAddr)
	if addr == "" {
		// Nothing can be discovered without an address; publishing a record
		// with an empty addr would only be skipped by every reader.
		log.Warnf("[%p] online registration skipped for token %s: no client-facing addr", s, m.Token)
		return
	}
	registry := s.onlineRegistryFactory(s.config.ProductName, m.Token, addr)
	s.registryMu.Lock()
	s.onlineRegistry = registry
	s.registryMu.Unlock()
	log.Warnf("[%p] online registration enabled for token %s addr %q", s, m.Token, addr)
	s.startRegisterLocked()
}

// Close shuts the proxy down. It is idempotent and safe to call from an API
// handler (the admin server calls it) or from a serving goroutine: it never
// waits for the callers of Close. The order is
//
//  1. mark closed and cancel the root context / close exit.C,
//  2. close the listeners and the router so blocked accept/read users wake up,
//  3. wait for the registered background tasks and release the process-wide
//     workers.
//
// Step 3 only waits for tasks with a definite exit (tickers, accept loop,
// sentinel watchers, metrics reporters); no task is allowed to call Close.
func (s *Proxy) Close() error {
	s.mu.Lock()
	if s.closed {
		done := s.closeDone
		s.mu.Unlock()
		<-done
		return nil
	}
	s.closed = true
	// Wake concurrent and future Close callers even if a downstream Close
	// hook panics and the panic is recovered by an HTTP or serving boundary.
	defer close(s.closeDone)
	// The online registry goes first: it stops the registration loop, revokes
	// its own lease with a bound and closes its client (contract R3). It also
	// happens before the proxy context is canceled so a shutdown is never
	// reported as a registry failure by the registration loop.
	if registry := s.registry(); registry != nil {
		if err := registry.Close(); err != nil {
			log.WarnErrorf(err, "[%p] close online registry failed", s)
		}
	}
	if s.cancel != nil {
		s.cancel()
	}
	close(s.exit.C)

	if s.ladmin != nil {
		s.ladmin.Close()
	}
	if s.lproxy != nil {
		s.lproxy.Close()
	}
	if s.reactor != nil {
		// Stops the acceptor goroutines and every reactor, releasing all
		// client and backend descriptors and the slow-path pool. It runs
		// before the router is torn down because in-flight requests still
		// release their routing snapshots through it.
		s.reactor.Close()
	}
	if s.router != nil {
		s.router.Close()
	}
	if s.ha.monitor != nil {
		s.ha.monitor.Cancel()
		s.ha.monitor = nil
	}
	s.mu.Unlock()

	s.bg.Wait()

	for _, release := range s.releases {
		release()
	}
	return nil
}

// startBackground registers a background task with the proxy lifecycle. The
// task must return once Close cancels the root context and closes the
// listeners; Close waits for every registered task, so a task must never need
// Close to make progress. Registering after Close is a no-op, which keeps
// sync.WaitGroup free of Add-during-Wait misuse.
func (s *Proxy) startBackground(scope string, fn func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startBackgroundLocked(scope, fn)
}

// startBackgroundLocked is startBackground for callers that already hold s.mu.
func (s *Proxy) startBackgroundLocked(scope string, fn func()) bool {
	if s.closed {
		return false
	}
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		// A recovered panic ends this task for good: the panic is logged with
		// its stack and the task is not restarted behind the owner's back.
		defer utils.Recover(scope)
		fn()
	}()
	return true
}

// sleepFor waits for d, returning false if the proxy starts shutting down
// first. It replaces time.Sleep in backoff paths so Close does not have to wait
// for a full backoff window. exit.C is closed together with the root context.
func (s *Proxy) sleepFor(d time.Duration) bool {
	if d <= 0 {
		return !s.IsClosed()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-s.exit.C:
		return false
	case <-timer.C:
		return true
	}
}

func (s *Proxy) XAuth() string {
	return s.xauth
}

func (s *Proxy) Model() *models.Proxy {
	return s.model
}

func (s *Proxy) SetQPSLimit(config *QPSLimitConfig) error {
	if config == nil {
		return errors.New("missing qps limit config")
	}
	return s.router.qpsLimiter.SetLimit(config.Revision, config.Limit, time.Now())
}

func (s *Proxy) ResetStats() {
	ResetStats()
	if s.router != nil {
		s.router.qpsLimiter.ResetStats()
		if s.router.mirror != nil {
			s.router.mirror.ResetStats()
		}
	}
}

func (s *Proxy) Config() *Config {
	return s.config
}

func (s *Proxy) SetTopomAdminAddr(addr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.router != nil && s.router.hotKeyCacheBroadcast != nil {
		s.router.hotKeyCacheBroadcast.SetTopomAdminAddr(addr)
	}
}

func (s *Proxy) InvalidateHotKeyCache(database int32, keys [][]byte) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ErrClosedProxy
	}
	return s.router.hotKeyCacheInvalidateRemote(database, keys), nil
}

func (s *Proxy) IsOnline() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.online && !s.closed
}

func (s *Proxy) IsClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Done returns a channel that is closed when the proxy starts shutting down.
func (s *Proxy) Done() <-chan struct{} {
	return s.exit.C
}

func (s *Proxy) HasSwitched() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.router.HasSwitched()
}

func (s *Proxy) Slots() []*models.Slot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.router.GetSlots()
}

func (s *Proxy) FillSlot(m *models.Slot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosedProxy
	}
	return s.router.FillSlot(m)
}

func (s *Proxy) FillSlots(slots []*models.Slot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosedProxy
	}
	// Router.FillSlots folds the whole push into one hot key cache scan, so
	// every caller (this one, Proxy.FillSlot, Router.FillSlot) shares the same
	// batch path without nesting a second batch here.
	return s.router.FillSlots(slots)
}

func (s *Proxy) SwitchMasters(masters map[int]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosedProxy
	}
	s.ha.masters = masters

	if len(masters) != 0 {
		s.router.SwitchMasters(masters)
	}
	return nil
}

func (s *Proxy) GetSentinels() ([]string, map[int]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil
	}
	return s.ha.servers, s.ha.masters
}

func (s *Proxy) SetSentinels(servers []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosedProxy
	}
	s.ha.servers = servers
	log.Warnf("[%p] set sentinels = %v", s, s.ha.servers)

	s.rewatchSentinels(s.ha.servers)
	return nil
}

func (s *Proxy) RewatchSentinels() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosedProxy
	}
	log.Warnf("[%p] rewatch sentinels = %v", s, s.ha.servers)

	s.rewatchSentinels(s.ha.servers)
	return nil
}

// rewatchSentinels replaces the sentinel monitor and starts one registered
// watcher task for it. Callers must hold s.mu; the previous monitor is canceled
// so its watcher observes a definite exit.
func (s *Proxy) rewatchSentinels(servers []string) {
	if s.ha.monitor != nil {
		s.ha.monitor.Cancel()
		s.ha.monitor = nil
		s.ha.masters = nil
	}
	if len(servers) != 0 {
		s.ha.monitor = redis.NewSentinelWithAuthIdentity(s.config.ProductName, s.config.BackendAuthIdentity())
		s.ha.monitor.LogFunc = log.Warnf
		s.ha.monitor.ErrFunc = log.WarnErrorf
		monitor := s.ha.monitor
		s.startBackgroundLocked("sentinel watcher", func() {
			s.watchSentinels(monitor, servers)
		})
	}
}

// watchSentinels keeps the sentinel subscription and the master fetch on two
// goroutines so a slow fetch cannot delay the subscription, and joins them
// before returning: the registered task only completes when both are gone.
func (s *Proxy) watchSentinels(p *redis.Sentinel, servers []string) {
	var wg sync.WaitGroup
	var trigger = make(chan struct{}, 1)

	delayUntil := func(deadline time.Time) bool {
		for !p.IsCanceled() {
			var d = time.Until(deadline)
			if d <= 0 {
				return true
			}
			if !s.sleepFor(min(d, time.Second)) {
				return false
			}
		}
		return false
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		// A panic here must not leave the master-fetch goroutine waiting on a
		// trigger that nobody closes.
		defer utils.Recover("sentinel subscribe watcher")
		defer close(trigger)
		callback := func() {
			select {
			case trigger <- struct{}{}:
			default:
			}
		}
		for !p.IsCanceled() && !s.IsClosed() {
			timeout := time.Minute * 15
			retryAt := time.Now().Add(time.Second * 10)
			if !p.Subscribe(servers, timeout, callback) {
				if !delayUntil(retryAt) {
					return
				}
			} else {
				callback()
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer utils.Recover("sentinel masters watcher")
		for range trigger {
			var success int
			for i := 0; i != 10 && !p.IsCanceled() && success != 2; i++ {
				timeout := time.Second * 5
				masters, err := p.Masters(servers, timeout)
				if err != nil {
					log.WarnErrorf(err, "[%p] fetch group masters failed", s)
				} else {
					if !p.IsCanceled() {
						s.SwitchMasters(masters)
					}
					success += 1
				}
				if !delayUntil(time.Now().Add(time.Second * 5)) {
					return
				}
			}
		}
	}()

	wg.Wait()
}

// serveAdmin owns the admin HTTP server and shuts the proxy down if it fails.
// It is not part of the proxy WaitGroup on purpose: the API "shutdown" handler
// calls Close from inside this server, so Close must never wait for it.
func (s *Proxy) serveAdmin() {
	if s.IsClosed() {
		return
	}
	defer s.Close()
	defer utils.Recover("proxy admin server")

	log.Warnf("[%p] admin start service on %s", s, s.ladmin.Addr())

	eh := make(chan error, 1)
	h := http.NewServeMux()
	h.Handle("/", newApiServer(s))
	hs := utils.NewAdminHTTPServer(h)
	go func(l net.Listener) {
		var err error
		defer func() {
			eh <- err
		}()
		defer utils.RecoverAsError("proxy admin http server", &err)
		err = hs.Serve(l)
	}(s.ladmin)

	select {
	case <-s.ctx.Done():
		utils.ShutdownHTTPServer(hs, 5*time.Second)
		log.Warnf("[%p] admin shutdown", s)
	case err := <-eh:
		if !s.IsClosed() {
			log.ErrorErrorf(err, "[%p] admin exit on error", s)
		}
	}
}

// serveProxy owns the client listener and shuts the proxy down if it fails.
// It is not part of the proxy WaitGroup for the same reason as serveAdmin.
func (s *Proxy) serveProxy() {
	if s.IsClosed() {
		return
	}
	defer s.Close()
	defer utils.Recover("proxy server")

	log.Warnf("[%p] proxy start service on %s", s, s.lproxy.Addr())

	eh := make(chan error, 1)

	// The reactor engine owns the client listeners and the whole data plane.
	// It only starts when proxy_engine = "reactor" resolved successfully; a
	// startup failure falls back to the legacy accept loop below.
	if s.reactor != nil {
		if err := s.reactor.serve(); err == nil {
			return
		} else if !s.IsClosed() {
			log.WarnErrorf(err, "[%p] reactor engine failed to start, falling back to %q", s, EngineLegacy)
			s.reactor.Close()
			s.reactor = nil
			if s.config.ProxyEngine == EngineReactor {
				log.Warnf("[%p] reusing the bound proxy listener with the legacy accept loop", s)
			}
		} else {
			return
		}
	}

	s.startBackground("proxy accept loop", func() {
		eh <- s.acceptLoop(s.lproxy)
	})

	if d := s.config.BackendPingPeriod.Duration(); d != 0 {
		s.startBackground("backend keepalive", func() {
			s.keepAlive(d)
		})
	}

	select {
	case <-s.ctx.Done():
		log.Warnf("[%p] proxy shutdown", s)
	case err := <-eh:
		if !s.IsClosed() {
			log.ErrorErrorf(err, "[%p] proxy exit on error", s)
		}
	}
}

// acceptLoop accepts client connections until the listener is closed or fails
// with a fatal error. A panic is converted into an error so the owning
// serveProxy shuts the proxy down instead of leaving a listener that looks
// healthy but accepts nothing.
func (s *Proxy) acceptLoop(l net.Listener) (err error) {
	defer utils.RecoverAsError("proxy accept loop", &err)
	for {
		c, err := s.acceptConn(l)
		if err != nil {
			return err
		}
		NewSessionWithAuthBruteforceGuard(c, s.config, s.authBruteforce).Start(s.router)
	}
}

func (s *Proxy) keepAlive(d time.Duration) {
	var ticker = time.NewTicker(max(d, time.Second))
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.router.KeepAlive()
		}
	}
}

// acceptErrorRetryable classifies accept failures without the deprecated
// net.Error.Temporary. A closed listener (or a canceled proxy) is fatal so
// serveProxy can exit; resource exhaustion, interrupted accepts, accept
// timeouts and connections aborted before accept completed are transient and
// retried with backoff.
func acceptErrorRetryable(err error) bool {
	switch {
	case err == nil:
		return false
	case stderrors.Is(err, net.ErrClosed), stderrors.Is(err, context.Canceled):
		return false
	case stderrors.Is(err, syscall.EINTR):
		return true
	case stderrors.Is(err, syscall.EMFILE), stderrors.Is(err, syscall.ENFILE),
		stderrors.Is(err, syscall.ENOBUFS), stderrors.Is(err, syscall.ENOMEM):
		return true
	case stderrors.Is(err, syscall.ECONNRESET), stderrors.Is(err, syscall.ECONNABORTED):
		// net.OpError has always reported these as temporary for accept.
		return true
	}
	var ne net.Error
	if stderrors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}

func (s *Proxy) acceptConn(l net.Listener) (net.Conn, error) {
	var delay = &DelayExp2{
		Min: 10, Max: 500,
		Unit: time.Millisecond,
	}
	for {
		c, err := l.Accept()
		if err == nil {
			return c, nil
		}
		if !acceptErrorRetryable(err) || s.IsClosed() {
			return nil, err
		}
		log.WarnErrorf(err, "[%p] proxy accept new connection failed", s)
		if !s.sleepFor(time.Duration(delay.NextValue()) * delay.Unit) {
			return nil, err
		}
	}
}

type Overview struct {
	Version string         `json:"version"`
	Compile string         `json:"compile"`
	Config  *Config        `json:"config,omitempty"`
	Model   *models.Proxy  `json:"model,omitempty"`
	Stats   *Stats         `json:"stats,omitempty"`
	Slots   []*models.Slot `json:"slots,omitempty"`
}

type Stats struct {
	Registration *models.OnlineStats `json:"etcd_registration,omitempty"`
	Online       bool                `json:"online"`
	Closed       bool                `json:"closed"`

	Sentinels struct {
		Servers  []string          `json:"servers,omitempty"`
		Masters  map[string]string `json:"masters,omitempty"`
		Switched bool              `json:"switched,omitempty"`
	} `json:"sentinels"`

	Ops struct {
		Total int64 `json:"total"`
		Fails int64 `json:"fails"`
		Redis struct {
			Errors int64 `json:"errors"`
		} `json:"redis"`
		QPS int64      `json:"qps"`
		Cmd []*OpStats `json:"cmd,omitempty"`
	} `json:"ops"`

	Sessions struct {
		Total int64 `json:"total"`
		Alive int64 `json:"alive"`
	} `json:"sessions"`

	Rusage struct {
		Now string       `json:"now"`
		CPU float64      `json:"cpu"`
		Mem int64        `json:"mem"`
		Raw *utils.Usage `json:"raw,omitempty"`
	} `json:"rusage"`

	Backend struct {
		PrimaryOnly bool `json:"primary_only"`
	} `json:"backend"`

	HotKeyCache           *HotKeyCacheStats    `json:"hot_key_cache,omitempty"`
	SessionAuthBruteforce *AuthBruteforceStats `json:"session_auth_bruteforce,omitempty"`
	ACLAuthEnabled        *bool                `json:"acl_auth_enabled,omitempty"`
	ACLRevision           *int64               `json:"acl_revision,omitempty"`
	BroadcastDashboard    *string              `json:"broadcast_dashboard,omitempty"`
	QPSLimit              *QPSLimitStats       `json:"qps_limit,omitempty"`
	Mirror                *MirrorStats         `json:"mirror,omitempty"`

	Runtime *RuntimeStats `json:"runtime,omitempty"`
}

type RuntimeStats struct {
	General struct {
		Alloc   uint64 `json:"alloc"`
		Sys     uint64 `json:"sys"`
		Lookups uint64 `json:"lookups"`
		Mallocs uint64 `json:"mallocs"`
		Frees   uint64 `json:"frees"`
	} `json:"general"`

	Heap struct {
		Alloc   uint64 `json:"alloc"`
		Sys     uint64 `json:"sys"`
		Idle    uint64 `json:"idle"`
		Inuse   uint64 `json:"inuse"`
		Objects uint64 `json:"objects"`
	} `json:"heap"`

	GC struct {
		Num          uint32  `json:"num"`
		CPUFraction  float64 `json:"cpu_fraction"`
		TotalPauseMs uint64  `json:"total_pausems"`
	} `json:"gc"`

	NumProcs      int   `json:"num_procs"`
	NumGoroutines int   `json:"num_goroutines"`
	NumCgoCall    int64 `json:"num_cgo_call"`
	MemOffheap    int64 `json:"mem_offheap"`
}

type StatsFlags uint32

func (s StatsFlags) HasBit(m StatsFlags) bool {
	return (s & m) != 0
}

const (
	StatsCmds = StatsFlags(1 << iota)
	StatsSlots
	StatsRuntime

	StatsFull = StatsFlags(^uint32(0))
)

func (s *Proxy) Overview(flags StatsFlags) *Overview {
	o := &Overview{
		Version: utils.Version,
		Compile: utils.Compile,
		Config:  s.Config().Redacted(),
		Model:   s.Model(),
		Stats:   s.Stats(flags),
	}
	if flags.HasBit(StatsSlots) {
		o.Slots = s.Slots()
	}
	return o
}

func (s *Proxy) Stats(flags StatsFlags) *Stats {
	stats := &Stats{}
	stats.Online = s.IsOnline()
	stats.Closed = s.IsClosed()
	if reporter, ok := s.registry().(models.OnlineReporter); ok {
		stats.Registration = reporter.OnlineStats()
	}

	servers, masters := s.GetSentinels()
	if servers != nil {
		stats.Sentinels.Servers = servers
	}
	if masters != nil {
		stats.Sentinels.Masters = make(map[string]string)
		for gid, addr := range masters {
			stats.Sentinels.Masters[strconv.Itoa(gid)] = addr
		}
	}
	stats.Sentinels.Switched = s.HasSwitched()

	stats.Ops.Total = OpTotal()
	stats.Ops.Fails = OpFails()
	stats.Ops.Redis.Errors = OpRedisErrors()
	stats.Ops.QPS = OpQPS()

	if flags.HasBit(StatsCmds) {
		stats.Ops.Cmd = GetOpStatsAll()
	}

	stats.Sessions.Total = SessionsTotal()
	stats.Sessions.Alive = SessionsAlive()

	if u := GetSysUsage(); u != nil {
		stats.Rusage.Now = u.Now.String()
		stats.Rusage.CPU = u.CPU
		stats.Rusage.Mem = u.MemTotal()
		stats.Rusage.Raw = u.Usage
	}

	stats.Backend.PrimaryOnly = s.Config().BackendPrimaryOnly
	if hotKeyCache := s.router.hotKeyCache.Stats(); hotKeyCache.Visible() {
		stats.HotKeyCache = &hotKeyCache
	}
	if authBruteforce := s.authBruteforce.Stats(); authBruteforce.Visible() {
		stats.SessionAuthBruteforce = &authBruteforce
	}
	stats.ACLAuthEnabled = new(bool)
	if acl := s.router.ACLSnapshot(); acl != nil {
		*stats.ACLAuthEnabled = s.Config().CodisACLEnabled && acl.Enabled
		revision := acl.Revision
		stats.ACLRevision = &revision
	} else {
		stats.ACLRevision = new(int64)
	}
	if r := s.router.hotKeyCacheBroadcast; r != nil && r.enabled {
		r.mu.RLock()
		addr := r.topomAdminAddr
		r.mu.RUnlock()
		stats.BroadcastDashboard = &addr
	}
	if qpsLimit := s.router.qpsLimiter.Stats(); qpsLimit.Visible() {
		stats.QPSLimit = &qpsLimit
	}
	if s.router.mirror != nil {
		if mirror := s.router.mirror.Stats(flags.HasBit(StatsCmds)); mirror.Visible() {
			stats.Mirror = mirror
		}
	}

	if flags.HasBit(StatsRuntime) {
		stats.Runtime = &RuntimeStats{}
		readRuntimeStats(stats.Runtime)
		stats.Runtime.NumProcs = runtime.GOMAXPROCS(0)
		stats.Runtime.NumGoroutines = runtime.NumGoroutine()
		stats.Runtime.NumCgoCall = runtime.NumCgoCall()
		stats.Runtime.MemOffheap = unsafe2.OffheapBytes()
	}
	return stats
}

// runtimeMetricNames lists the runtime/metrics samples that replace
// runtime.ReadMemStats. ReadMemStats stops the world, and the 1s metrics
// reporters plus the /proxy and /proxy/stats endpoints used to trigger that
// pause periodically; runtime/metrics.Read reads the same counters without a
// stop-the-world.
var runtimeMetricNames = [...]string{
	"/memory/classes/heap/objects:bytes",
	"/memory/classes/heap/free:bytes",
	"/memory/classes/heap/unused:bytes",
	"/memory/classes/heap/released:bytes",
	"/memory/classes/heap/stacks:bytes",
	"/memory/classes/total:bytes",
	"/gc/heap/objects:objects",
	"/gc/heap/allocs:objects",
	"/gc/heap/frees:objects",
	"/gc/cycles/total:gc-cycles",
	"/sched/pauses/total/gc:seconds",
	"/cpu/classes/gc/total:cpu-seconds",
	"/cpu/classes/total:cpu-seconds",
}

// These indices must stay in sync with runtimeMetricNames.
const (
	runtimeMetricHeapObjectsBytes = iota
	runtimeMetricHeapFreeBytes
	runtimeMetricHeapUnusedBytes
	runtimeMetricHeapReleasedBytes
	runtimeMetricHeapStacksBytes
	runtimeMetricTotalBytes
	runtimeMetricHeapObjectCount
	runtimeMetricAllocsObjects
	runtimeMetricFreesObjects
	runtimeMetricGCCycles
	runtimeMetricGCPauseSeconds
	runtimeMetricGCCPUSeconds
	runtimeMetricTotalCPUSeconds
)

// runtimeMetricSamplesPool reuses the sample slice for consecutive Stats
// calls: metrics.Read needs one sample per metric, Stats can be called from
// several goroutines (reporters, admin endpoints) and the same slice must not
// be shared between them.
var runtimeMetricSamplesPool = sync.Pool{
	New: func() any { return make([]metrics.Sample, len(runtimeMetricNames)) },
}

func runtimeMetricUint64(samples []metrics.Sample, index int) uint64 {
	if samples[index].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return samples[index].Value.Uint64()
}

func runtimeMetricFloat64(samples []metrics.Sample, index int) float64 {
	switch samples[index].Value.Kind() {
	case metrics.KindFloat64:
		return samples[index].Value.Float64()
	case metrics.KindUint64:
		return float64(samples[index].Value.Uint64())
	default:
		return 0
	}
}

// gcPauseSeconds sums the /sched/pauses/total/gc:seconds histogram. The
// runtime only keeps the bucket counts, so the total is recovered from bucket
// midpoints: the result is within the histogram's bucket resolution (1/64
// relative) of the exact cumulative pause time.
//
// The first and last buckets are unbounded. An unbounded bucket must be
// estimated from its single finite bound: multiplying a count by -Inf (the
// lower bound of the underflow bucket) would turn the whole total into -Inf
// and poison GC.TotalPauseMs. Pause durations are non-negative, so the
// underflow bucket contributes its finite upper bound and the overflow bucket
// its finite lower bound; a bucket unbounded on both sides is skipped.
func gcPauseSeconds(h *metrics.Float64Histogram) float64 {
	var total float64
	for i, count := range h.Counts {
		if count == 0 {
			continue
		}
		lo, hi := h.Buckets[i], h.Buckets[i+1]
		loInf, hiInf := math.IsInf(lo, -1), math.IsInf(hi, 1)
		switch {
		case loInf && hiInf:
			continue
		case loInf:
			total += float64(count) * hi
		case hiInf:
			total += float64(count) * lo
		default:
			total += float64(count) * (lo + hi) / 2
		}
	}
	return total
}

// readRuntimeStats fills the memory fields of dst from runtime/metrics. Field
// mapping (see runtimeMetricNames for the sample list):
//
//	General.Alloc, Heap.Alloc  <- /memory/classes/heap/objects:bytes
//	General.Sys                <- /memory/classes/total:bytes
//	Heap.Sys                   <- heap objects+free+unused+released+stacks
//	Heap.Idle                  <- heap free+unused+released
//	Heap.Inuse                 <- heap objects+stacks
//	Heap.Objects               <- /gc/heap/objects:objects
//	General.Mallocs/Frees      <- /gc/heap/{allocs,frees}:objects
//	GC.Num                     <- /gc/cycles/total:gc-cycles
//	GC.TotalPauseMs            <- sum of /sched/pauses/total/gc:seconds
//	GC.CPUFraction             <- gc cpu-seconds / total cpu-seconds
//
// The values are live counters, while ReadMemStats reported the snapshot of
// the last completed GC cycle, so a few fields (Mallocs, Frees, the heap
// class sums) can be a handful of allocations ahead of the old numbers. They
// measure the same thing. General.Lookups has no runtime/metrics equivalent
// (it counts pointer lookups performed while marking) and stays 0.
func readRuntimeStats(dst *RuntimeStats) {
	samples := runtimeMetricSamplesPool.Get().([]metrics.Sample)
	defer runtimeMetricSamplesPool.Put(samples)

	if cap(samples) < len(runtimeMetricNames) {
		samples = make([]metrics.Sample, len(runtimeMetricNames))
	}
	samples = samples[:len(runtimeMetricNames)]
	for i, name := range runtimeMetricNames {
		samples[i].Name = name
	}
	metrics.Read(samples)

	objects := runtimeMetricUint64(samples, runtimeMetricHeapObjectsBytes)
	free := runtimeMetricUint64(samples, runtimeMetricHeapFreeBytes)
	unused := runtimeMetricUint64(samples, runtimeMetricHeapUnusedBytes)
	released := runtimeMetricUint64(samples, runtimeMetricHeapReleasedBytes)
	stacks := runtimeMetricUint64(samples, runtimeMetricHeapStacksBytes)

	dst.General.Alloc = objects
	dst.General.Sys = runtimeMetricUint64(samples, runtimeMetricTotalBytes)
	dst.General.Mallocs = runtimeMetricUint64(samples, runtimeMetricAllocsObjects)
	dst.General.Frees = runtimeMetricUint64(samples, runtimeMetricFreesObjects)

	dst.Heap.Alloc = objects
	dst.Heap.Sys = objects + free + unused + released + stacks
	dst.Heap.Idle = free + unused + released
	dst.Heap.Inuse = objects + stacks
	dst.Heap.Objects = runtimeMetricUint64(samples, runtimeMetricHeapObjectCount)

	dst.GC.Num = uint32(runtimeMetricUint64(samples, runtimeMetricGCCycles))
	if v := samples[runtimeMetricGCPauseSeconds].Value; v.Kind() == metrics.KindFloat64Histogram {
		dst.GC.TotalPauseMs = uint64(gcPauseSeconds(v.Float64Histogram()) * 1000)
	}
	if total := runtimeMetricFloat64(samples, runtimeMetricTotalCPUSeconds); total > 0 {
		dst.GC.CPUFraction = runtimeMetricFloat64(samples, runtimeMetricGCCPUSeconds) / total
	}
}

// applyProxyMemoryLimit wires the optional proxy_memory_limit option to
// debug.SetMemoryLimit. It is a no-op unless the option is configured, so the
// Go runtime keeps its default (unlimited) soft limit and GOGC tuning stays
// with the operator. It returns the previous limit and whether it changed it.
func applyProxyMemoryLimit(config *Config) (int64, bool) {
	if config == nil || config.ProxyMemoryLimit <= 0 {
		return 0, false
	}
	return debug.SetMemoryLimit(config.ProxyMemoryLimit.Int64()), true
}
