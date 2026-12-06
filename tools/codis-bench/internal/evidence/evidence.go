package evidence

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/CodisLabs/codis/tools/codis-bench/internal/sysinfo"
)

// Status values match scripts/validation/vlib.py.
const (
	StatusRunning = "running"
	StatusPassed  = "passed"
	StatusFailed  = "failed"
	StatusBlocked = "blocked"
	StatusSkipped = "skipped"
)

// Step records one timestamped event inside a Case.
type Step struct {
	At      string         `json:"at"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data,omitempty"`
}

// Case mirrors scripts/validation/vlib.py:Case.
type Case struct {
	ID          string         `json:"id"`
	Title       string         `json:"title"`
	Status      string         `json:"status"`
	StartedAt   string         `json:"started_at"`
	DurationSec float64        `json:"duration_sec"`
	Steps       []Step         `json:"steps"`
	Data        map[string]any `json:"data"`
	Error       *string        `json:"error"`
	Reason      *string        `json:"reason"`

	started time.Time
	logger  io.Writer
	mu      sync.Mutex
}

// Document mirrors scripts/validation/vlib.py:Evidence.
type Document struct {
	Script      string                  `json:"script"`
	Feature     string                  `json:"feature"`
	Scope       string                  `json:"scope"`
	Cluster     *string                 `json:"cluster"`
	GeneratedAt string                  `json:"generated_at"`
	Host        sysinfo.HostFingerprint `json:"host"`
	Head        *sysinfo.GitInfo        `json:"head"`
	Status      string                  `json:"status"`
	Error       *string                 `json:"error"`
	Notes       []string                `json:"notes"`
	Cases       []*Case                 `json:"cases"`

	forcedStatus string
	logger       io.Writer
	mu           sync.Mutex
}

// UTCNow returns an ISO-8601 UTC timestamp matching vlib.utc_now().
func UTCNow() string {
	return time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
}

// NewRunID returns a sortable UTC run ID matching vlib.new_run_id().
func NewRunID() string {
	return time.Now().UTC().Format("20060102T150405Z")
}

// NewDocument initializes an Evidence document.
func NewDocument(script, feature, scope, clusterPath string, host sysinfo.HostFingerprint, logger io.Writer) *Document {
	if logger == nil {
		logger = os.Stderr
	}
	var cp *string
	if clusterPath != "" {
		s := clusterPath
		cp = &s
	}
	return &Document{
		Script:      script,
		Feature:     feature,
		Scope:       scope,
		Cluster:     cp,
		GeneratedAt: UTCNow(),
		Host:        host,
		Notes:       []string{},
		Cases:       []*Case{},
		logger:      logger,
	}
}

// AttachHead sets the git HEAD metadata.
func (d *Document) AttachHead(git sysinfo.GitInfo) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Head = &git
}

// Note appends a human-readable note to the document.
func (d *Document) Note(msg string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Notes = append(d.Notes, msg)
	d.logf("note: %s", msg)
}

// StartCase creates and appends a new Case in running state.
func (d *Document) StartCase(id, title string) *Case {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := &Case{
		ID:        id,
		Title:     title,
		Status:    StatusRunning,
		StartedAt: UTCNow(),
		Steps:     []Step{},
		Data:      map[string]any{},
		started:   time.Now(),
		logger:    d.logger,
	}
	d.Cases = append(d.Cases, c)
	d.logf("== case %s: %s", id, title)
	return c
}

// ForceStatus overrides the derived document status (e.g. fatal top-level error).
func (d *Document) ForceStatus(status, errMsg string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forcedStatus = status
	if errMsg != "" {
		e := errMsg
		d.Error = &e
	}
}

// ComputeStatus derives overall status matching vlib.Evidence.status and §8.4:
//   - failed if any case failed
//   - blocked if any case blocked
//   - skipped if any case skipped
//   - passed otherwise
func (d *Document) ComputeStatus() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.forcedStatus != "" {
		return d.forcedStatus
	}
	hasBlocked := false
	hasSkipped := false
	for _, c := range d.Cases {
		switch c.Status {
		case StatusFailed:
			return StatusFailed
		case StatusBlocked:
			hasBlocked = true
		case StatusSkipped:
			hasSkipped = true
		}
	}
	if hasBlocked {
		return StatusBlocked
	}
	if hasSkipped {
		return StatusSkipped
	}
	return StatusPassed
}

// ExitCode returns 0 (passed), 1 (failed), or 2 (blocked/skipped/all-invalid) (§8.4).
func (d *Document) ExitCode() int {
	switch d.ComputeStatus() {
	case StatusPassed:
		return 0
	case StatusFailed:
		return 1
	default:
		return 2
	}
}

// Write serializes the Evidence document as indented JSON to path.
func (d *Document) Write(path string) error {
	d.Status = d.ComputeStatus()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return os.WriteFile(path, raw, 0o644)
}

// SummaryText renders a concise, human-readable summary of all cases (§8.1).
func (d *Document) SummaryText() string {
	d.Status = d.ComputeStatus()
	var b strings.Builder
	fmt.Fprintf(&b, "=== Codis Benchmark Summary (status=%s, exit=%d) ===\n", d.Status, d.ExitCode())
	fmt.Fprintf(&b, "Generated: %s | Host: %s (%s, %d logical CPUs, affinity=%s)\n",
		d.GeneratedAt, d.Host.Hostname, d.Host.Platform, d.Host.LogicalCPUs, d.Host.Affinity.EffectiveList)
	if d.Head != nil && d.Head.Commit != "" {
		dirtyStr := "clean"
		if d.Head.Dirty != nil && *d.Head.Dirty {
			dirtyStr = "dirty"
		}
		fmt.Fprintf(&b, "Git HEAD:  %s (%s, %s)\n", d.Head.Commit, d.Head.Branch, dirtyStr)
	}
	fmt.Fprintf(&b, "\n%-22s %-9s %9s  %s\n", "CASE", "STATUS", "DURATION", "DETAILS")
	fmt.Fprintf(&b, "%s\n", strings.Repeat("-", 90))
	for _, c := range d.Cases {
		detail := summarizeCaseData(c)
		fmt.Fprintf(&b, "%-22s %-9s %8.2fs  %s\n", c.ID, c.Status, c.DurationSec, detail)
	}
	return b.String()
}

func summarizeCaseData(c *Case) string {
	if c.Error != nil && *c.Error != "" {
		return "ERR: " + *c.Error
	}
	if c.Reason != nil && *c.Reason != "" {
		return *c.Reason
	}
	if summary, ok := c.Data["summary_line"].(string); ok && summary != "" {
		return summary
	}
	return c.Title
}

func (d *Document) logf(format string, args ...any) {
	if d.logger != nil {
		fmt.Fprintf(d.logger, "[%s] %s\n", UTCNow(), fmt.Sprintf(format, args...))
	}
}

// Step appends a timestamped step to the case.
func (c *Case) Step(msg string, data map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Steps = append(c.Steps, Step{
		At:      UTCNow(),
		Message: msg,
		Data:    data,
	})
	if c.logger != nil {
		fmt.Fprintf(c.logger, "[%s]   . %s: %s\n", UTCNow(), c.ID, msg)
	}
}

// Set stores key-value pairs in case.Data.
func (c *Case) Set(k string, v any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Data[k] = v
}

// Fail marks the case as failed with errMsg.
func (c *Case) Fail(errMsg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Status = StatusFailed
	e := errMsg
	c.Error = &e
	if c.logger != nil {
		fmt.Fprintf(c.logger, "[%s]   x %s FAILED: %s\n", UTCNow(), c.ID, errMsg)
	}
}

// Blocked marks the case as blocked with reason (exit code 2).
func (c *Case) Blocked(reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Status = StatusBlocked
	r := reason
	c.Reason = &r
	if c.logger != nil {
		fmt.Fprintf(c.logger, "[%s]   ! %s BLOCKED: %s\n", UTCNow(), c.ID, reason)
	}
}

// Skip marks the case as skipped with reason.
func (c *Case) Skip(reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Status = StatusSkipped
	r := reason
	c.Reason = &r
	if c.logger != nil {
		fmt.Fprintf(c.logger, "[%s]   - %s SKIPPED: %s\n", UTCNow(), c.ID, reason)
	}
}

// Finish closes the case timer and marks a still-running case as passed.
func (c *Case) Finish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.DurationSec = float64(int64(time.Since(c.started).Seconds()*1000+0.5)) / 1000
	if c.Status == StatusRunning {
		c.Status = StatusPassed
		if c.logger != nil {
			fmt.Fprintf(c.logger, "[%s]   + %s passed (%.2fs)\n", UTCNow(), c.ID, c.DurationSec)
		}
	}
}
