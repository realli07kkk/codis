package client

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// TestSendStillFlushesImmediately pins the semantics existing callers rely on:
// one Send reaches the server without an explicit Flush.
func TestSendStillFlushesImmediately(t *testing.T) {
	srv := startFakeRedis(t)
	c := NewRedisClient(context.Background(), srv.addr(), "", "", false, TlsConfig{}, false)
	defer c.Close()

	want := legacyEncodeArgv([]string{"SET", "k", "v"})
	c.Send("SET", "k", "v")
	if got := srv.waitForBytes(t, len(want)); !bytes.Equal(got, want) {
		t.Fatalf("Send did not flush the command: got %q, want %q", got, want)
	}
}

func TestSendNoFlushWaitsForFlush(t *testing.T) {
	srv := startFakeRedis(t)
	c := NewRedisClient(context.Background(), srv.addr(), "", "", false, TlsConfig{}, false)
	defer c.Close()

	want := legacyEncodeArgv([]string{"SET", "k", "v"})
	c.SendNoFlush("SET", "k", "v")
	time.Sleep(20 * time.Millisecond)
	if got := srv.capturedBytes(); len(got) != 0 {
		t.Fatalf("SendNoFlush wrote %d bytes before Flush, want 0", len(got))
	}
	c.Flush()
	if got := srv.waitForBytes(t, len(want)); !bytes.Equal(got, want) {
		t.Fatalf("wire bytes differ: got %q, want %q", got, want)
	}
}

// TestSendPipelineWireBytes checks that pipelining with the K2 primitives
// produces exactly the bytes of the equivalent Send calls, after a single Flush.
func TestSendPipelineWireBytes(t *testing.T) {
	srv := startFakeRedis(t)
	c := NewRedisClient(context.Background(), srv.addr(), "", "", false, TlsConfig{}, false)
	defer c.Close()

	var want []byte
	want = append(want, legacyEncodeArgv([]string{"SELECT", "3"})...)
	for _, key := range []string{"key:1", "key:2"} {
		want = append(want, legacyEncodeArgv([]string{"DUMP", key})...)
		want = append(want, legacyEncodeArgv([]string{"PTTL", key})...)
	}

	c.SendNoFlush("SELECT", "3")
	for _, key := range []string{"key:1", "key:2"} {
		c.SendStringsNoFlush([]string{"DUMP", key})
		c.SendStringsNoFlush([]string{"PTTL", key})
	}
	if got := srv.capturedBytes(); len(got) != 0 {
		t.Fatalf("pipelined commands leaked %d bytes before Flush", len(got))
	}
	c.Flush()
	if got := srv.waitForBytes(t, len(want)); !bytes.Equal(got, want) {
		t.Fatalf("pipelined wire bytes differ from per-command Send bytes")
	}
}
