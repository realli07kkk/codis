// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// This file is the V8 harness for O1: it measures the FE under concurrent
// reverse-proxy traffic with an injected coordinator latency, before (a copy of
// the pre-O1 implementation: lazy locked routing table, http.Dir static probe,
// default transport) and after (this change).
//
// It is opt-in because it takes seconds per scenario:
//
//	CODIS_FE_V8=1 go test -run TestV8FEConcurrentProxy -v ./cmd/fe
//
// Loopback numbers on darwin/arm64 are indicative only; the authoritative V8
// run is a Linux real-machine benchmark (doc/validation/README.md).

// v8Loader is a ConfigLoader with an injected coordinator latency.
type v8Loader struct {
	routes  map[string]string
	latency time.Duration
}

func (l *v8Loader) Reload() (map[string]string, error) {
	time.Sleep(l.latency)
	return l.routes, nil
}

// legacyRoundTripper is the zero-value transport the pre-O1 FE used: only
// http.DefaultMaxIdleConnsPerHost (2) idle connections per dashboard.
var legacyRoundTripper = &http.Transport{}

// legacyReverseProxy is the pre-O1 routing table: one mutex for readers and
// writers, and a discovery pass that runs inside GetNames while holding it.
type legacyReverseProxy struct {
	sync.Mutex
	loadAt     time.Time
	loader     ConfigLoader
	routes     map[string]*httputil.ReverseProxy
	reloadGate time.Duration // zero means the production 5s
}

func newLegacyReverseProxy(loader ConfigLoader) *legacyReverseProxy {
	return &legacyReverseProxy{
		loader: loader,
		routes: make(map[string]*httputil.ReverseProxy),
	}
}

func (r *legacyReverseProxy) reload(d time.Duration) {
	if time.Since(r.loadAt) < d {
		return
	}
	r.loadAt = time.Now()
	m, err := r.loader.Reload()
	if err != nil {
		return
	}
	routes := make(map[string]*httputil.ReverseProxy, len(m))
	for name, host := range m {
		if name == "" || host == "" {
			continue
		}
		p := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: host})
		p.Transport = legacyRoundTripper
		routes[name] = p
	}
	r.routes = routes
}

func (r *legacyReverseProxy) GetProxy(name string) *httputil.ReverseProxy {
	r.Lock()
	defer r.Unlock()
	return r.routes[name]
}

func (r *legacyReverseProxy) GetNames() []string {
	r.Lock()
	defer r.Unlock()
	gate := r.reloadGate
	if gate <= 0 {
		gate = 5 * time.Second
	}
	r.reload(gate)
	var names []string
	for name := range r.routes {
		names = append(names, name)
	}
	return names
}

// legacyFEServer is the pre-O1 request path: a failing os.Open() disk probe for
// every request, then /list, then the locked forward.
type legacyFEServer struct {
	assets http.Dir
	router *legacyReverseProxy
}

func (s *legacyFEServer) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if s.serveStatic(w, req) {
		return
	}
	if p := req.URL.Path; p == "/list" || p == "/list/" {
		if req.Method == http.MethodGet || req.Method == http.MethodHead {
			names := s.router.GetNames()
			sort.Strings(names)
			_, _ = fmt.Fprintf(w, "%q", names)
			return
		}
	}
	if p := s.router.GetProxy(req.URL.Query().Get("forward")); p != nil {
		p.ServeHTTP(w, req)
	} else {
		w.WriteHeader(http.StatusForbidden)
	}
}

func (s *legacyFEServer) serveStatic(w http.ResponseWriter, req *http.Request) bool {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return false
	}
	f, err := s.assets.Open(req.URL.Path)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		return false
	}
	http.ServeContent(w, req, req.URL.Path, fi.ModTime(), f)
	return true
}

// v8BackendHost returns the host:port of a test server.
func v8BackendHost(s *httptest.Server) string {
	return strings.TrimPrefix(s.URL, "http://")
}

// v8Backend returns a dashboard double that answers after delay, plus a
// counter of the TCP connections it accepted (one per dial of the FE).
func v8Backend(delay time.Duration) (*httptest.Server, *atomic.Int64) {
	payload := []byte(`{"slots":[],"groups":[],"proxies":[],"servers":[]}`)
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delay > 0 {
			time.Sleep(delay)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	return srv, &conns
}

type v8Result struct {
	name     string
	requests int64
	rps      float64
	p50, p99 time.Duration
	max      time.Duration
	errors   int64
	dials    int64
}

// v8Run drives workers concurrent clients against the FE for dur and returns
// requests/s and tail latencies. Every tenth request is a /list so the console
// polling load is part of the measurement (and the pre-O1 routing table has to
// refresh through the request path). dials reports the backend connections the
// FE opened during the run.
func v8Run(t *testing.T, name string, handler http.Handler, workers int, dur time.Duration, dials *atomic.Int64) v8Result {
	t.Helper()
	fe := httptest.NewServer(handler)
	defer fe.Close()

	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        512,
			MaxIdleConnsPerHost: 512,
			IdleConnTimeout:     90 * time.Second,
		},
		Timeout: 30 * time.Second,
	}
	// Warm up through /list first: the pre-O1 routing table is only populated
	// from that request path.
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := client.Get(fe.URL + "/list")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: /list never answered", name)
		}
		time.Sleep(5 * time.Millisecond)
	}
	for {
		resp, err := client.Get(fe.URL + "/api/topom/model?forward=alpha")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: FE never routed the product", name)
		}
		time.Sleep(5 * time.Millisecond)
	}

	var (
		wg      sync.WaitGroup
		latMu   sync.Mutex
		all     []time.Duration
		errs    atomic.Int64
		stopAt  = time.Now().Add(dur)
		started = time.Now()
	)
	dialsBefore := dials.Load()
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := make([]time.Duration, 0, 4096)
			reqs := 0
			for time.Now().Before(stopAt) {
				reqs++
				target := "/api/topom/model?forward=alpha"
				if reqs%10 == 0 {
					target = "/list"
				}
				t0 := time.Now()
				resp, err := client.Get(fe.URL + target)
				if err != nil {
					errs.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					errs.Add(1)
				}
				local = append(local, time.Since(t0))
			}
			latMu.Lock()
			all = append(all, local...)
			latMu.Unlock()
		}()
	}
	wg.Wait()
	elapsed := time.Since(started)

	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	quantile := func(q float64) time.Duration {
		if len(all) == 0 {
			return 0
		}
		return all[int(q*float64(len(all)-1))]
	}
	res := v8Result{
		name:     name,
		requests: int64(len(all)),
		rps:      float64(len(all)) / elapsed.Seconds(),
		p50:      quantile(0.50),
		p99:      quantile(0.99),
		max:      all[len(all)-1],
		errors:   errs.Load(),
		dials:    dials.Load() - dialsBefore,
	}
	t.Logf("%-40s rps=%8.0f p50=%9s p99=%10s max=%10s errors=%6d fe_dials=%d",
		name, res.rps, res.p50.Round(time.Microsecond), res.p99.Round(time.Microsecond),
		res.max.Round(time.Microsecond), res.errors, res.dials)
	return res
}

// TestV8FEConcurrentProxy measures the before/after throughput and tail
// latency with injected coordinator latency.
func TestV8FEConcurrentProxy(t *testing.T) {
	if os.Getenv("CODIS_FE_V8") != "1" {
		t.Skip("set CODIS_FE_V8=1 to run the V8 before/after measurement")
	}

	// A realistic dashboard answers a small JSON request in a few
	// milliseconds; the delay makes the backend hold its connection long enough
	// for the idle-pool behavior to matter while keeping the total number of
	// loopback dials below the ephemeral-port limit (the pre-O1 transport dials
	// on nearly every request under concurrency).
	const backendDelay = 5 * time.Millisecond
	const workers = 6
	const dur = 6 * time.Second

	// Both implementations refresh at the same compressed cadence (1s instead
	// of the production 5s) so several coordinator jitter events land inside
	// the measurement window; only the number of events per second changes,
	// never the injected etcd latency itself.
	const refreshCadence = time.Second
	oldInterval := refreshInterval
	refreshInterval = refreshCadence
	t.Cleanup(func() { refreshInterval = oldInterval })

	assetsDir := t.TempDir()
	feWriteAsset(t, assetsDir, "index.html", "<html><body>fe-index</body></html>")
	feWriteAsset(t, assetsDir, "app.js", "console.log(1);\n")

	cache, err := loadAssets(assetsDir)
	if err != nil {
		t.Fatalf("loadAssets() failed: %v", err)
	}

	// Coordinator latency scenarios: no jitter, a slow etcd, and a badly
	// degraded etcd.
	for _, latency := range []time.Duration{0, 250 * time.Millisecond, time.Second} {
		backend, dials := v8Backend(backendDelay)
		routes := map[string]string{"alpha": v8BackendHost(backend)}

		legacy := &legacyFEServer{
			assets: http.Dir(assetsDir),
			router: newLegacyReverseProxy(&v8Loader{routes: routes, latency: latency}),
		}
		legacy.router.reloadGate = refreshCadence
		router := NewReverseProxy(&v8Loader{routes: routes, latency: latency})
		current := newFEServer(cache, router)

		label := fmt.Sprintf("etcd latency %-9s", latency)
		v8Run(t, label+" BEFORE (pre-O1)", legacy, workers, dur, dials)
		v8Run(t, label+" AFTER  (O1)", current, workers, dur, dials)

		if err := router.Close(); err != nil {
			t.Fatal(err)
		}
		backend.Close()
	}
}
