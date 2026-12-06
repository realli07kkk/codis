package evidence

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/CodisLabs/codis/tools/codis-bench/internal/sysinfo"
)

func TestEvidenceSchemaAndExitCodes(t *testing.T) {
	var buf bytes.Buffer
	host := sysinfo.CollectHost(sysinfo.CurrentAffinity())

	doc := NewDocument("codis-bench", "perf", "test scope", "/tmp/cluster.json", host, &buf)
	c1 := doc.StartCase("case-ok", "passing case")
	c1.Step("did work", map[string]any{"n": 10})
	c1.Set("summary_line", "100k rps")
	c1.Finish()
	if doc.ExitCode() != 0 {
		t.Fatalf("expected exit 0, got %d", doc.ExitCode())
	}

	c2 := doc.StartCase("case-blocked", "all samples invalid")
	c2.Blocked("all samples invalidated")
	c2.Finish()
	if doc.ExitCode() != 2 {
		t.Fatalf("expected exit 2 for blocked, got %d", doc.ExitCode())
	}

	c3 := doc.StartCase("case-fail", "failure")
	c3.Fail("boom")
	c3.Finish()
	if doc.ExitCode() != 1 {
		t.Fatalf("expected exit 1 for failed, got %d", doc.ExitCode())
	}

	outPath := filepath.Join(t.TempDir(), "evidence.json")
	if err := doc.Write(outPath); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	// Verify vlib.py-compatible top-level keys.
	for _, k := range []string{"script", "feature", "scope", "cluster", "generated_at", "host", "status", "notes", "cases"} {
		if _, ok := parsed[k]; !ok {
			t.Fatalf("missing required evidence field %q", k)
		}
	}
	if doc.SummaryText() == "" {
		t.Fatalf("empty summary text")
	}
}
