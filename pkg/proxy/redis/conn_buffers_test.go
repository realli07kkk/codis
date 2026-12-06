// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package redis

import (
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/utils/unsafe2"
)

// withOffheapBudget makes sure unsafe2 really hands out off-heap slices, so the
// accounting reflects the buffers a Conn owns.
func withOffheapBudget(t *testing.T) {
	t.Helper()
	old := unsafe2.MaxOffheapBytes()
	unsafe2.SetMaxOffheapBytes(1 << 30)
	t.Cleanup(func() { unsafe2.SetMaxOffheapBytes(old) })
}

func TestConnCloseReleasesBuffers(t *testing.T) {
	withOffheapBudget(t)
	base := unsafe2.OffheapBytes()

	client, server := net.Pipe()
	defer client.Close()
	c := NewConn(server, 16<<10, 32<<10)
	if got := unsafe2.OffheapBytes() - base; got != 16<<10+32<<10 {
		t.Fatalf("offheap bytes after NewConn = %d, want %d", got, 16<<10+32<<10)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// No GC, no finalizer: the buffers are already back.
	if got := unsafe2.OffheapBytes(); got != base {
		t.Fatalf("offheap bytes after Close = %d, want %d", got, base)
	}
	// Close is idempotent and keeps the accounting balanced.
	if err := c.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if got := unsafe2.OffheapBytes(); got != base {
		t.Fatalf("offheap bytes after second Close = %d, want %d", got, base)
	}
	c.ReleaseReader()
	c.ReleaseWriter()
	if got := unsafe2.OffheapBytes(); got != base {
		t.Fatalf("offheap bytes after extra releases = %d, want %d", got, base)
	}
}

// TestConnSidedOwnership verifies that Close does not free a side whose
// goroutine is still running, and that the goroutine's Release* call is the one
// that returns the buffer.
func TestConnSidedOwnership(t *testing.T) {
	withOffheapBudget(t)
	base := unsafe2.OffheapBytes()

	client, server := net.Pipe()
	defer client.Close()
	c := NewConn(server, 16<<10, 16<<10)
	c.BeginReader()
	c.BeginWriter()
	c.ReaderTimeout = 200 * time.Millisecond

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := unsafe2.OffheapBytes() - base; got != 16<<10+16<<10 {
		t.Fatalf("offheap bytes after Close with started sides = %d, want %d", got, 16<<10+16<<10)
	}
	c.ReleaseReader()
	if got := unsafe2.OffheapBytes() - base; got != 16<<10 {
		t.Fatalf("offheap bytes after ReleaseReader = %d, want %d", got, 16<<10)
	}
	c.ReleaseWriter()
	if got := unsafe2.OffheapBytes(); got != base {
		t.Fatalf("offheap bytes after ReleaseWriter = %d, want %d", got, base)
	}
	// Releasing twice must not double free.
	c.ReleaseReader()
	c.ReleaseWriter()
	if got := unsafe2.OffheapBytes(); got != base {
		t.Fatalf("offheap bytes after double release = %d, want %d", got, base)
	}
}

// TestUnsafe2HasNoFinalizer guards P7 item 4: off-heap buffers must be released
// explicitly, never by a runtime finalizer.
func TestUnsafe2HasNoFinalizer(t *testing.T) {
	src, err := os.ReadFile("../../utils/unsafe2/cgo_slice.go")
	if err != nil {
		t.Fatalf("read cgo_slice.go: %v", err)
	}
	if strings.Contains(string(src), "SetFinalizer") {
		t.Fatal("cgo_slice.go still registers a runtime finalizer")
	}
	if strings.Contains(string(src), `"runtime"`) {
		t.Fatal("cgo_slice.go still imports runtime")
	}
}
