package log

import (
	"sync"
	"testing"

	"github.com/rs/zerolog"
)

// restoreLevel snapshots the global level and puts it back after the test so
// one test's level switch cannot leak into another.
func restoreLevel(t *testing.T) {
	t.Helper()
	prev := zerolog.GlobalLevel()
	t.Cleanup(func() { zerolog.SetGlobalLevel(prev) })
}

// TestIsDebugEnabledFollowsInitLevel pins the mapping used by the hot paths:
// debug messages are emitted for a debug configuration and suppressed for
// info/warn. Init is the production level switch, so it is the source of truth.
func TestIsDebugEnabledFollowsInitLevel(t *testing.T) {
	restoreLevel(t)
	dir := t.TempDir()

	for _, tc := range []struct {
		level string
		want  bool
	}{
		{"debug", true},
		{"info", false},
		{"warn", false},
	} {
		Init(tc.level, "shake.log", dir, false, 0, 0, 0, false)
		if got := IsDebugEnabled(); got != tc.want {
			t.Fatalf("IsDebugEnabled() after Init(%q) = %v, want %v", tc.level, got, tc.want)
		}
	}

	// Lowering the level back to debug must re-enable it.
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	if !IsDebugEnabled() {
		t.Fatal("IsDebugEnabled() = false at trace global level, want true")
	}
}

// TestIsDebugEnabledNoAlloc guards the "cheap, allocation-free" contract: the
// check runs once or twice per written command, so it must not allocate.
func TestIsDebugEnabledNoAlloc(t *testing.T) {
	restoreLevel(t)
	zerolog.SetGlobalLevel(zerolog.InfoLevel)
	if n := testing.AllocsPerRun(1000, func() { _ = IsDebugEnabled() }); n != 0 {
		t.Fatalf("IsDebugEnabled() allocs = %v, want 0", n)
	}
}

// TestIsDebugEnabledConcurrent flips the global level while readers call
// IsDebugEnabled. Run under -race it proves the check is safe to use on the
// concurrent write path while log.Init changes the level.
func TestIsDebugEnabledConcurrent(t *testing.T) {
	restoreLevel(t)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = IsDebugEnabled()
				}
			}
		}()
	}
	for i := 0; i < 2000; i++ {
		if i%2 == 0 {
			zerolog.SetGlobalLevel(zerolog.DebugLevel)
		} else {
			zerolog.SetGlobalLevel(zerolog.InfoLevel)
		}
	}
	close(stop)
	wg.Wait()
}
