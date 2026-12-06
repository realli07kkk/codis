package writer

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestCancelledFileWriterDoesNotSpin is the file-writer counterpart of
// TestCancelledLanesDoNotSpin. processWrite used to keep the ctx.Done() case
// enabled with an empty body, so a cancelled context spun the select on the
// already-closed channel until Close closed w.ch.
func TestCancelledFileWriterDoesNotSpin(t *testing.T) {
	if testing.Short() {
		t.Skip("CPU measurement skipped in -short mode")
	}
	initLogForTest(t, "warn")
	path := t.TempDir() + "/out.aof"

	ctx, cancel := context.WithCancel(context.Background())
	w := NewFileWriter(ctx, &FileWriterOptions{Filepath: path, FileType: string(AOF)})
	w.StartWrite(ctx)

	// Make sure the goroutine is running and the file exists before cancelling.
	w.Write(k5Cmd(0, "SET", "spin:first", "v"))
	time.Sleep(50 * time.Millisecond)

	cancel()
	// Let the cancellation propagate and the loop reach its idle path.
	time.Sleep(100 * time.Millisecond)

	before := cpuSeconds(t)
	time.Sleep(400 * time.Millisecond)
	spent := cpuSeconds(t) - before
	// A spinning select burns ~0.4s of CPU over this window; the idle path
	// (blocked on the 10ms ticker / w.ch) burns almost nothing.
	if spent > 0.15 {
		t.Fatalf("cancelled file writer burned %.2fs of CPU over 400ms: the ctx.Done case busy-spins", spent)
	}

	// The cancellation must not lose queued exports: Close still drains.
	w.Write(k5Cmd(0, "SET", "spin:last", "v"))
	w.Close()

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read export: %v", err)
	}
	for _, want := range []string{"spin:first", "spin:last"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("export lost %q after cancellation: %q", want, body)
		}
	}
	t.Logf("cancelled file writer burned %.3fs CPU over 400ms", spent)
}
