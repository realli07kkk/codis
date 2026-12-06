// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestFERoundTripperTuning pins the O1 transport settings.
func TestFERoundTripperTuning(t *testing.T) {
	tr := roundTripper
	if tr == nil {
		t.Fatal("roundTripper is nil")
	}
	if tr.MaxIdleConns != 512 {
		t.Fatalf("MaxIdleConns = %d, want 512", tr.MaxIdleConns)
	}
	if tr.MaxIdleConnsPerHost != 128 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want 128", tr.MaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Fatalf("IdleConnTimeout = %s, want 90s", tr.IdleConnTimeout)
	}
	if tr.DialContext == nil {
		t.Fatal("DialContext is nil")
	}
	if tr.DisableKeepAlives {
		t.Fatal("keep-alives are disabled")
	}
}

// TestFERoundTripperReusesIdleConnections proves the tuning is effective: a
// burst of concurrent requests leaves its connections idle in the pool, and an
// identical second burst dials no new connection. With the previous
// http.DefaultMaxIdleConnsPerHost (2) all but two of the idle connections would
// have been closed, so this is the behavior the old transport lost.
func TestFERoundTripperReusesIdleConnections(t *testing.T) {
	const workers = 32

	var dials atomic.Int64
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Hold the connection long enough that the whole burst is in flight at
		// once, so every concurrent request really needs its own connection.
		time.Sleep(5 * time.Millisecond)
		_, _ = io.WriteString(w, "ok")
	}))
	backend.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			dials.Add(1)
		}
	}
	backend.Start()
	defer backend.Close()

	client := &http.Client{Transport: roundTripper, Timeout: 10 * time.Second}
	burst := func() {
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resp, err := client.Get(backend.URL + "/ping")
				if err != nil {
					t.Errorf("GET: %v", err)
					return
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
					return
				}
				if strings.TrimSpace(string(body)) != "ok" {
					t.Errorf("body = %q", body)
				}
			}()
		}
		wg.Wait()
	}

	burst()
	afterFirst := dials.Load()
	if afterFirst < workers/2 || afterFirst > workers {
		t.Fatalf("first burst dialed %d connections, want %d..%d", afterFirst, workers/2, workers)
	}

	// Let the transport finish returning the last connections to the idle
	// pool; that return happens on the connection's read-loop goroutine.
	time.Sleep(50 * time.Millisecond)

	burst()
	// A healthy pool serves the whole second burst without a dial. A couple of
	// late returns may still race with the second burst; the default
	// MaxIdleConnsPerHost (2) would have forced ~workers-2 new dials instead.
	if extra := dials.Load() - afterFirst; extra > 2 {
		t.Fatalf("second burst dialed %d new connections (%d -> %d): idle connections were not reused",
			extra, afterFirst, afterFirst+extra)
	}
}
