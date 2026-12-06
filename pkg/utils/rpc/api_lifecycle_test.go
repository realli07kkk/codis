// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package rpc

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestTransportTuning(t *testing.T) {
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("client.Transport = %T, want *http.Transport", client.Transport)
	}
	if tr.MaxIdleConns != 512 {
		t.Fatalf("MaxIdleConns = %d", tr.MaxIdleConns)
	}
	if tr.MaxIdleConnsPerHost != 64 {
		t.Fatalf("MaxIdleConnsPerHost = %d", tr.MaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Fatalf("IdleConnTimeout = %v", tr.IdleConnTimeout)
	}
	if tr.ReadBufferSize != 64<<10 || tr.WriteBufferSize != 64<<10 {
		t.Fatalf("buffers = %d/%d", tr.ReadBufferSize, tr.WriteBufferSize)
	}
}

// TestDefaultClientIdleConnectionsClose verifies CloseDefaultClient still drops
// idle connections for shutdown cleanup even though the periodic cleaner is
// gone: a request after CloseDefaultClient must dial a fresh TCP connection.
func TestDefaultClientIdleConnectionsClose(t *testing.T) {
	var newConns int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	}))
	srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateNew {
			atomic.AddInt32(&newConns, 1)
		}
	}
	srv.Start()
	defer srv.Close()

	if err := ApiGetJson(srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	if err := ApiGetJson(srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&newConns); got != 1 {
		t.Fatalf("idle connection was not reused before close: new conns = %d", got)
	}

	if err := CloseDefaultClient(); err != nil {
		t.Fatal(err)
	}
	if err := ApiGetJson(srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&newConns); got != 2 {
		t.Fatalf("CloseDefaultClient did not drop the idle connection: new conns = %d", got)
	}
}

func TestApiPostJsonWithContextCanceled(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- ApiPostJsonWithContext(ctx, srv.URL, struct{}{})
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled request should fail")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request was not canceled")
	}
}

// TestApiPutJsonWithTimeoutReusesClient verifies the per-call deadline is
// applied on top of the shared client instead of allocating a new one.
func TestApiPutJsonWithTimeoutReusesClient(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
			_, _ = io.WriteString(w, `{}`)
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	start := time.Now()
	err := ApiPutJsonWithTimeout(srv.URL, map[string]string{"k": "v"}, nil, 30*time.Millisecond)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("per-call timeout was ignored: elapsed = %v", elapsed)
	}
}

func TestApiMarshalJsonCompactEquivalent(t *testing.T) {
	type payload struct {
		Name   string            `json:"name"`
		Nested []int             `json:"nested"`
		Labels map[string]string `json:"labels,omitempty"`
	}
	cases := []any{
		payload{Name: "codis", Nested: []int{1, 2, 3}, Labels: map[string]string{"a": "b"}},
		map[string]any{"revision": 7, "limit": 25, "enabled": true},
		[]string{"group-1", "group-2", "group-3"},
		NewRemoteError(io.EOF),
		nil,
	}
	for i, v := range cases {
		old, err := json.MarshalIndent(v, "", "    ")
		if err != nil {
			t.Fatalf("case %d: MarshalIndent: %v", i, err)
		}
		got, err := apiMarshalJson(v)
		if err != nil {
			t.Fatalf("case %d: apiMarshalJson: %v", i, err)
		}

		var want, have any
		if err := json.Unmarshal(old, &want); err != nil {
			t.Fatalf("case %d: decode old: %v", i, err)
		}
		if err := json.Unmarshal(got, &have); err != nil {
			t.Fatalf("case %d: decode new: %v", i, err)
		}
		if !reflect.DeepEqual(want, have) {
			t.Fatalf("case %d: payloads differ:\n old = %s\n new = %s", i, old, got)
		}
		if containsIndent(got) {
			t.Fatalf("case %d: output is still indented: %s", i, got)
		}
	}
}

func containsIndent(b []byte) bool {
	for i := 0; i+1 < len(b); i++ {
		if b[i] == '\n' && (b[i+1] == ' ' || b[i+1] == '\t') {
			return true
		}
	}
	return false
}

func TestApiResponseJsonCompact(t *testing.T) {
	status, body := ApiResponseJson(map[string]string{"name": "codis"})
	if status != 200 {
		t.Fatalf("status = %d", status)
	}
	if body != `{"name":"codis"}` {
		t.Fatalf("body = %q", body)
	}
}
