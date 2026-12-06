package writer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/log"
)

// restoreEntry builds a representative RESTORE command. The payload dominates
// the argv, which is exactly what made the unconditional e.String() call
// expensive: strings.Join has to copy the whole payload before truncation.
func restoreEntry(payloadSize int) *entry.Entry {
	return &entry.Entry{
		Argv:    []string{"RESTORE", "user:10086", strings.Repeat("A", payloadSize), "0", "REPLACE"},
		CmdName: "RESTORE",
	}
}

// initLogForTest switches the process-wide logger to level and returns the
// file it writes to, so a test can assert on the emitted line.
func initLogForTest(t *testing.T, level string) string {
	t.Helper()
	prev := zerolog.GlobalLevel()
	dir := t.TempDir()
	log.Init(level, "shake.log", dir, false, 0, 0, 0, false)
	t.Cleanup(func() { zerolog.SetGlobalLevel(prev) })
	return filepath.Join(dir, "shake.log")
}

// readDebugMessages returns the message field of every debug record in the log
// file, skipping the info banner log.Init writes.
func readDebugMessages(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log file %s: %v", path, err)
	}
	var msgs []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]interface{}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode log line %q: %v", line, err)
		}
		if lvl, _ := rec["level"].(string); lvl != "debug" {
			continue
		}
		if msg, ok := rec["message"].(string); ok {
			msgs = append(msgs, msg)
		}
	}
	return msgs
}

// TestDebugLogSkipsEntryStringWhenDisabled proves the hot path does no work
// when debug logging is off: the guarded call must allocate nothing, while the
// frozen pre-K3 statement allocates (it builds e.String() over the payload).
func TestDebugLogSkipsEntryStringWhenDisabled(t *testing.T) {
	initLogForTest(t, "info")

	e := restoreEntry(64 * 1024)
	const name = "writer_127.0.0.1_6379"

	if allocs := testing.AllocsPerRun(200, func() { debugSendCmd(name, e) }); allocs != 0 {
		t.Fatalf("debugSendCmd allocated %v allocs/op with debug disabled, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(200, func() { debugReceiveReply(name, "OK", e) }); allocs != 0 {
		t.Fatalf("debugReceiveReply allocated %v allocs/op with debug disabled, want 0", allocs)
	}

	// Control: the frozen old statement does evaluate e.String(), so it must
	// allocate — otherwise the zero-allocation assertion above proves nothing.
	if allocs := testing.AllocsPerRun(200, func() { debugSendCmdUnchecked(name, e) }); allocs == 0 {
		t.Fatal("frozen pre-K3 debugSendCmd allocated 0, expected it to build e.String()")
	}
}

// TestDebugLogLineUnchangedWithDebugEnabled pins requirement "log output must
// be unchanged": the guarded statement emits byte-identical text to the frozen
// pre-K3 statement for both the send and the reply line.
func TestDebugLogLineUnchangedWithDebugEnabled(t *testing.T) {
	logFile := initLogForTest(t, "debug")

	e := restoreEntry(4096)
	const name = "writer_127.0.0.1_6379"

	debugSendCmdUnchecked(name, e)
	debugSendCmd(name, e)
	debugReceiveReplyUnchecked(name, "OK", e)
	debugReceiveReply(name, "OK", e)

	msgs := readDebugMessages(t, logFile)
	if len(msgs) != 4 {
		t.Fatalf("got %d debug records, want 4: %q", len(msgs), msgs)
	}
	for i := 0; i < len(msgs); i += 2 {
		if msgs[i] != msgs[i+1] {
			t.Fatalf("guarded log line changed:\n old=%q\n new=%q", msgs[i], msgs[i+1])
		}
	}

	// e.String() truncates the joined argv to 100 bytes plus "...", so the
	// payload is visible up to that boundary and the text is byte-for-byte the
	// pre-K3 wording.
	wantSend := "[writer_127.0.0.1_6379] send cmd. cmd=[RESTORE user:10086 " + strings.Repeat("A", 81) + "...]"
	if msgs[1] != wantSend {
		t.Fatalf("send log line = %q, want %q", msgs[1], wantSend)
	}
	wantReply := "[writer_127.0.0.1_6379] receive reply. reply=[OK], cmd=[RESTORE user:10086 " + strings.Repeat("A", 81) + "...]"
	if msgs[3] != wantReply {
		t.Fatalf("reply log line = %q, want %q", msgs[3], wantReply)
	}
}
