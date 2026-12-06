package engine

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodisLabs/codis/tools/codis-bench/internal/resp"
)

// PersistenceMode controls server AOF/RDB handling during measurement (§5.5).
type PersistenceMode string

const (
	PersistenceKeep    PersistenceMode = "keep"
	PersistenceDisable PersistenceMode = "disable"
)

// MasterInfoSnapshot holds key INFO persistence/memory/cpu/clients fields.
type MasterInfoSnapshot struct {
	Addr                   string  `json:"addr"`
	Timestamp              string  `json:"timestamp"`
	AOFEnabled             int     `json:"aof_enabled"`
	AOFRewriteInProgress   int     `json:"aof_rewrite_in_progress"`
	RDBBgsaveInProgress    int     `json:"rdb_bgsave_in_progress"`
	AOFLastBgrewriteStatus string  `json:"aof_last_bgrewrite_status,omitempty"`
	RDBLastBgsaveStatus    string  `json:"rdb_last_bgsave_status,omitempty"`
	AOFCurrentSize         int64   `json:"aof_current_size,omitempty"`
	AOFBaseSize            int64   `json:"aof_base_size,omitempty"`
	UsedMemory             int64   `json:"used_memory,omitempty"`
	UsedMemoryRSS          int64   `json:"used_memory_rss,omitempty"`
	ConnectedClients       int64   `json:"connected_clients,omitempty"`
	UsedCPUSys             float64 `json:"used_cpu_sys,omitempty"`
	UsedCPUUser            float64 `json:"used_cpu_user,omitempty"`
	Error                  string  `json:"error,omitempty"`
}

// MasterDelta summarizes resource changes on one master across a sample window.
type MasterDelta struct {
	Addr             string  `json:"addr"`
	CPUSysDeltaSec   float64 `json:"cpu_sys_delta_sec"`
	CPUUserDeltaSec  float64 `json:"cpu_user_delta_sec"`
	MemoryDeltaBytes int64   `json:"memory_delta_bytes"`
	RSSDeltaBytes    int64   `json:"rss_delta_bytes"`
	AOFSizeDelta     int64   `json:"aof_size_delta_bytes"`
	PeakClients      int64   `json:"peak_clients"`
}

// InterferenceReport records background persistence/resource interference (§4).
type InterferenceReport struct {
	Mode        PersistenceMode      `json:"persistence_mode"`
	Detected    bool                 `json:"detected"`
	Reasons     []string             `json:"reasons,omitempty"`
	Anomalies   []string             `json:"anomalies,omitempty"`
	PollCount   int                  `json:"poll_count"`
	Before      []MasterInfoSnapshot `json:"before,omitempty"`
	After       []MasterInfoSnapshot `json:"after,omitempty"`
	MasterDelta []MasterDelta        `json:"master_deltas,omitempty"`
}

// SavedPersistence stores original CONFIG values so they are always restored.
type SavedPersistence struct {
	Addr       string
	AppendOnly string
	Save       string
}

// ApplyPersistenceDisable sets appendonly=no and save="" on every master and
// returns a restore function to run in defer (§5.5).
func ApplyPersistenceDisable(masters []string, opts resp.Options) ([]SavedPersistence, func() []string, error) {
	var saved []SavedPersistence
	for _, addr := range masters {
		cli, err := resp.Dial(addr, opts)
		if err != nil {
			restoreSavedPersistence(saved, opts)
			return nil, nil, fmt.Errorf("dial %s for persistence disable: %w", addr, err)
		}
		aof, err1 := cli.ConfigGet("appendonly")
		saveVal, err2 := cli.ConfigGet("save")
		if err1 != nil || err2 != nil {
			_ = cli.Close()
			restoreSavedPersistence(saved, opts)
			return nil, nil, fmt.Errorf("CONFIG GET persistence on %s failed: aof=%v save=%v", addr, err1, err2)
		}
		if err := cli.ConfigSet("appendonly", "no"); err != nil {
			_ = cli.Close()
			restoreSavedPersistence(saved, opts)
			return nil, nil, fmt.Errorf("CONFIG SET appendonly no on %s: %w", addr, err)
		}
		if err := cli.ConfigSet("save", ""); err != nil {
			_ = cli.ConfigSet("appendonly", aof)
			_ = cli.Close()
			restoreSavedPersistence(saved, opts)
			return nil, nil, fmt.Errorf("CONFIG SET save \"\" on %s: %w", addr, err)
		}
		_ = cli.Close()
		saved = append(saved, SavedPersistence{Addr: addr, AppendOnly: aof, Save: saveVal})
	}
	restore := func() []string {
		return restoreSavedPersistence(saved, opts)
	}
	return saved, restore, nil
}

func restoreSavedPersistence(saved []SavedPersistence, opts resp.Options) []string {
	var errs []string
	for _, s := range saved {
		cli, err := resp.Dial(s.Addr, opts)
		if err != nil {
			errs = append(errs, fmt.Sprintf("restore %s dial: %v", s.Addr, err))
			continue
		}
		if err := cli.ConfigSet("appendonly", s.AppendOnly); err != nil {
			errs = append(errs, fmt.Sprintf("restore %s appendonly=%s: %v", s.Addr, s.AppendOnly, err))
		}
		if err := cli.ConfigSet("save", s.Save); err != nil {
			errs = append(errs, fmt.Sprintf("restore %s save=%q: %v", s.Addr, s.Save, err))
		}
		_ = cli.Close()
	}
	return errs
}

// ProbeMasterInfo collects INFO persistence, memory, cpu, clients from one server.
func ProbeMasterInfo(addr string, opts resp.Options) MasterInfoSnapshot {
	snap := MasterInfoSnapshot{
		Addr:      addr,
		Timestamp: time.Now().UTC().Truncate(time.Second).Format(time.RFC3339),
	}
	cli, err := resp.Dial(addr, opts)
	if err != nil {
		snap.Error = err.Error()
		return snap
	}
	defer cli.Close()

	info, err := cli.Info("")
	if err != nil {
		// Some proxies or minimal servers may reject bare INFO; try INFO persistence.
		info, err = cli.Info("persistence")
		if err != nil {
			snap.Error = err.Error()
			return snap
		}
	}
	snap.AOFEnabled = parseInt(info["aof_enabled"])
	snap.AOFRewriteInProgress = parseInt(info["aof_rewrite_in_progress"])
	snap.RDBBgsaveInProgress = parseInt(info["rdb_bgsave_in_progress"])
	snap.AOFLastBgrewriteStatus = info["aof_last_bgrewrite_status"]
	snap.RDBLastBgsaveStatus = info["rdb_last_bgsave_status"]
	snap.AOFCurrentSize = parseInt64(info["aof_current_size"])
	snap.AOFBaseSize = parseInt64(info["aof_base_size"])
	snap.UsedMemory = parseInt64(info["used_memory"])
	snap.UsedMemoryRSS = parseInt64(info["used_memory_rss"])
	snap.ConnectedClients = parseInt64(info["connected_clients"])
	snap.UsedCPUSys = parseFloat(info["used_cpu_sys"])
	snap.UsedCPUUser = parseFloat(info["used_cpu_user"])
	return snap
}

// CheckSnapshotInterference inspects a single MasterInfoSnapshot against §4 rules.
func CheckSnapshotInterference(s MasterInfoSnapshot) []string {
	if s.Error != "" {
		return nil
	}
	var reasons []string
	if s.AOFRewriteInProgress != 0 {
		reasons = append(reasons, fmt.Sprintf("%s: aof_rewrite_in_progress=%d", s.Addr, s.AOFRewriteInProgress))
	}
	if s.RDBBgsaveInProgress != 0 {
		reasons = append(reasons, fmt.Sprintf("%s: rdb_bgsave_in_progress=%d", s.Addr, s.RDBBgsaveInProgress))
	}
	if s.AOFLastBgrewriteStatus != "" && !strings.EqualFold(s.AOFLastBgrewriteStatus, "ok") {
		reasons = append(reasons, fmt.Sprintf("%s: aof_last_bgrewrite_status=%s", s.Addr, s.AOFLastBgrewriteStatus))
	}
	return reasons
}

// InterferenceMonitor polls masters periodically throughout a measurement sample.
type InterferenceMonitor struct {
	masters  []string
	opts     resp.Options
	mode     PersistenceMode
	interval time.Duration

	mu        sync.Mutex
	before    []MasterInfoSnapshot
	after     []MasterInfoSnapshot
	reasons   map[string]struct{}
	anomalies []string
	peakCli   map[string]int64
	pollCount int

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// StartInterferenceMonitor takes a before-snapshot and begins periodic polling.
func StartInterferenceMonitor(masters []string, opts resp.Options, mode PersistenceMode, interval time.Duration) *InterferenceMonitor {
	if interval <= 0 {
		interval = time.Second
	}
	if mode == "" {
		mode = PersistenceKeep
	}
	m := &InterferenceMonitor{
		masters:  append([]string(nil), masters...),
		opts:     opts,
		mode:     mode,
		interval: interval,
		reasons:  make(map[string]struct{}),
		peakCli:  make(map[string]int64),
	}
	m.before = m.pollOnce()
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	if len(m.masters) > 0 {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			ticker := time.NewTicker(m.interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					m.pollOnce()
				}
			}
		}()
	}
	return m
}

func (m *InterferenceMonitor) pollOnce() []MasterInfoSnapshot {
	snaps := make([]MasterInfoSnapshot, len(m.masters))
	for i, addr := range m.masters {
		snaps[i] = ProbeMasterInfo(addr, m.opts)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pollCount++
	for _, s := range snaps {
		if s.Error != "" {
			m.anomalies = append(m.anomalies, fmt.Sprintf("%s info probe error: %s", s.Addr, s.Error))
			continue
		}
		if s.ConnectedClients > m.peakCli[s.Addr] {
			m.peakCli[s.Addr] = s.ConnectedClients
		}
		for _, r := range CheckSnapshotInterference(s) {
			m.reasons[r] = struct{}{}
		}
	}
	return snaps
}

// Stop halts background polling, takes the after-snapshot, and builds the report.
func (m *InterferenceMonitor) Stop() InterferenceReport {
	if m.cancel != nil {
		m.cancel()
		m.wg.Wait()
	}
	m.after = m.pollOnce()

	m.mu.Lock()
	defer m.mu.Unlock()

	reasons := make([]string, 0, len(m.reasons))
	for r := range m.reasons {
		reasons = append(reasons, r)
	}

	var deltas []MasterDelta
	anomalies := append([]string(nil), m.anomalies...)
	for i := range m.before {
		if i >= len(m.after) {
			break
		}
		b, a := m.before[i], m.after[i]
		if b.Error != "" || a.Error != "" {
			continue
		}
		d := MasterDelta{
			Addr:             a.Addr,
			CPUSysDeltaSec:   round3(a.UsedCPUSys - b.UsedCPUSys),
			CPUUserDeltaSec:  round3(a.UsedCPUUser - b.UsedCPUUser),
			MemoryDeltaBytes: a.UsedMemory - b.UsedMemory,
			RSSDeltaBytes:    a.UsedMemoryRSS - b.UsedMemoryRSS,
			AOFSizeDelta:     a.AOFCurrentSize - b.AOFCurrentSize,
			PeakClients:      m.peakCli[a.Addr],
		}
		deltas = append(deltas, d)
		if b.UsedMemoryRSS > 64*1024*1024 && a.UsedMemoryRSS > int64(float64(b.UsedMemoryRSS)*1.5) {
			anomalies = append(anomalies, fmt.Sprintf("%s: used_memory_rss jumped from %d to %d bytes",
				a.Addr, b.UsedMemoryRSS, a.UsedMemoryRSS))
		}
	}

	return InterferenceReport{
		Mode:        m.mode,
		Detected:    len(reasons) > 0,
		Reasons:     reasons,
		Anomalies:   anomalies,
		PollCount:   m.pollCount,
		Before:      m.before,
		After:       m.after,
		MasterDelta: deltas,
	}
}

func parseInt(s string) int {
	v, _ := strconv.Atoi(strings.TrimSpace(s))
	return v
}

func parseInt64(s string) int64 {
	v, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return v
}

func parseFloat(s string) float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return v
}

func round3(v float64) float64 {
	return float64(int64(v*1000+0.5)) / 1000
}
