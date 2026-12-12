package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/CodisLabs/codis/tools/codis-bench/internal/keyspace"
	"github.com/CodisLabs/codis/tools/codis-bench/internal/resp"
)

// Control provides HTTP / process control operations against a Codis cluster
// (Dashboard topom API, Proxy admin API, proxy restart, disposable mirror target).
type Control struct {
	Spec        *Spec
	ClusterPath string
	RepoDir     string
	HTTP        *http.Client
}

// NewControl creates a cluster controller.
func NewControl(spec *Spec, clusterPath, repoDir string) *Control {
	return &Control{
		Spec:        spec,
		ClusterPath: clusterPath,
		RepoDir:     repoDir,
		HTTP:        &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *Control) topomURL(path string) (string, error) {
	if c.Spec == nil || c.Spec.Dashboard == nil {
		return "", fmt.Errorf("cluster has no dashboard configured")
	}
	addr := ConnectAddr(c.Spec.Dashboard.Addr)
	if addr == "" && c.Spec.Dashboard.Port > 0 {
		host := c.Spec.Dashboard.Host
		if host == "" {
			host = "127.0.0.1"
		}
		addr = net.JoinHostPort(host, strconv.Itoa(c.Spec.Dashboard.Port))
	}
	if addr == "" {
		return "", fmt.Errorf("dashboard addr is empty")
	}
	p := strings.TrimLeft(path, "/")
	p = strings.ReplaceAll(p, "{xauth}", c.Spec.XAuth)
	return fmt.Sprintf("http://%s/%s", addr, p), nil
}

// TopomJSON performs a Dashboard HTTP JSON request.
func (c *Control) TopomJSON(method, path string, body any) (int, map[string]any, string, error) {
	u, err := c.topomURL(path)
	if err != nil {
		return 0, nil, "", err
	}
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, "", err
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, u, r)
	if err != nil {
		return 0, nil, "", err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer res.Body.Close()
	rawResp, err := io.ReadAll(res.Body)
	if err != nil {
		return res.StatusCode, nil, "", err
	}
	text := strings.TrimSpace(string(rawResp))
	if text == "" {
		return res.StatusCode, nil, "", nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return res.StatusCode, nil, text, nil
	}
	return res.StatusCode, parsed, text, nil
}

// FetchShardMap queries GET /api/topom/stats/{xauth} to build the exact live
// slot->shard mapping, falling back to EqualShardMap if unreachable.
func (c *Control) FetchShardMap() (keyspace.ShardMap, bool) {
	if c == nil || c.Spec == nil {
		return keyspace.EqualShardMap(nil), false
	}
	shards := c.Spec.ShardInfos()
	if len(shards) == 0 {
		return keyspace.EqualShardMap(nil), false
	}
	status, data, _, err := c.TopomJSON("GET", "/api/topom/stats/{xauth}", nil)
	if err != nil || status != http.StatusOK || data == nil {
		return keyspace.EqualShardMap(shards), false
	}
	slotsRaw, ok := data["slots"].([]any)
	if !ok || len(slotsRaw) != keyspace.MaxSlotNum {
		return keyspace.EqualShardMap(shards), false
	}
	var slotGIDs [keyspace.MaxSlotNum]int
	for _, item := range slotsRaw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := intFromAny(m["id"])
		gid := intFromAny(m["group_id"])
		if id >= 0 && id < keyspace.MaxSlotNum && gid > 0 {
			slotGIDs[id] = gid
		}
	}
	return keyspace.NewShardMapFromSlots(shards, slotGIDs), true
}

// ProxyStats fetches GET http://<admin_addr>/proxy/stats.
func (c *Control) ProxyStats(adminAddr string) (map[string]any, error) {
	u := fmt.Sprintf("http://%s/proxy/stats", ConnectAddr(adminAddr))
	res, err := c.HTTP.Get(u)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s returned HTTP %d: %s", u, res.StatusCode, strings.TrimSpace(string(raw)))
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("parse /proxy/stats from %s: %w", adminAddr, err)
	}
	return data, nil
}

// FetchPprof fetches raw bytes from a proxy admin pprof endpoint.
func (c *Control) FetchPprof(adminAddr, pprofPath string, timeout time.Duration) (int, []byte, error) {
	u := fmt.Sprintf("http://%s%s", ConnectAddr(adminAddr), pprofPath)
	cli := &http.Client{Timeout: timeout}
	res, err := cli.Get(u)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return res.StatusCode, nil, err
	}
	return res.StatusCode, body, nil
}

// GetQPSLimit queries GET /api/topom/proxy/qps-limit/{xauth}.
func (c *Control) GetQPSLimit() (map[string]any, error) {
	status, data, text, err := c.TopomJSON("GET", "/api/topom/proxy/qps-limit/{xauth}", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK || data == nil {
		return nil, fmt.Errorf("GET qps-limit HTTP %d: %s", status, text)
	}
	return data, nil
}

// PutQPSLimit sets PUT /api/topom/proxy/qps-limit/{xauth}.
func (c *Control) PutQPSLimit(limit int) (map[string]any, error) {
	status, data, text, err := c.TopomJSON("PUT", "/api/topom/proxy/qps-limit/{xauth}", map[string]any{"limit": limit})
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK || data == nil {
		return nil, fmt.Errorf("PUT qps-limit=%d HTTP %d: %s", limit, status, text)
	}
	return data, nil
}

// LimiterCounters extracts qps_limit counters from /proxy/stats.
type LimiterCounters struct {
	Present  bool  `json:"present"`
	Revision int64 `json:"revision"`
	Limit    int64 `json:"limit"`
	Enabled  bool  `json:"enabled"`
	Accepted int64 `json:"accepted"`
	Rejected int64 `json:"rejected"`
}

func (c *Control) ReadLimiterCounters(adminAddr string) (LimiterCounters, error) {
	stats, err := c.ProxyStats(adminAddr)
	if err != nil {
		return LimiterCounters{}, err
	}
	qps, ok := stats["qps_limit"].(map[string]any)
	if !ok {
		return LimiterCounters{Present: false}, nil
	}
	enabled, _ := qps["enabled"].(bool)
	return LimiterCounters{
		Present:  true,
		Revision: int64(intFromAny(qps["revision"])),
		Limit:    int64(intFromAny(qps["limit"])),
		Enabled:  enabled,
		Accepted: int64(intFromAny(qps["accepted"])),
		Rejected: int64(intFromAny(qps["rejected"])),
	}, nil
}

// WaitLimiter polls proxy admin until limit is active.
func (c *Control) WaitLimiter(adminAddr string, limit int, timeout time.Duration) (LimiterCounters, error) {
	deadline := time.Now().Add(timeout)
	var last LimiterCounters
	var lastErr error
	for time.Now().Before(deadline) {
		cnt, err := c.ReadLimiterCounters(adminAddr)
		if err != nil {
			lastErr = err
		} else {
			last = cnt
			if int(cnt.Limit) == limit && (limit == 0 || cnt.Enabled) {
				return cnt, nil
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return last, fmt.Errorf("proxy %s did not apply qps_limit=%d within %s (last=%+v err=%v)", adminAddr, limit, timeout, last, lastErr)
}

// GetACL queries GET /api/topom/acl/{xauth}.
func (c *Control) GetACL() (map[string]any, error) {
	status, data, text, err := c.TopomJSON("GET", "/api/topom/acl/{xauth}", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK || data == nil {
		return nil, fmt.Errorf("GET acl HTTP %d: %s", status, text)
	}
	return data, nil
}

// PutACL updates PUT /api/topom/acl/{xauth}.
func (c *Control) PutACL(body map[string]any) (map[string]any, error) {
	status, data, text, err := c.TopomJSON("PUT", "/api/topom/acl/{xauth}", body)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK || data == nil {
		return nil, fmt.Errorf("PUT acl HTTP %d: %s", status, text)
	}
	return data, nil
}

// RewriteTOML updates top-level key = value lines in a proxy TOML file.
func RewriteTOML(path string, setValues map[string]any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	for key, val := range setValues {
		pat := regexp.MustCompile(`^` + regexp.QuoteMeta(key) + `\s*=\s*`)
		formatted := fmt.Sprintf("%s = %s", key, formatTOMLValue(val))
		replaced := false
		for i, line := range lines {
			if pat.MatchString(line) {
				lines[i] = formatted
				replaced = true
				break
			}
		}
		if !replaced {
			lines = append(lines, formatted)
		}
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

func formatTOMLValue(v any) string {
	switch x := v.(type) {
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case []string:
		items := make([]string, len(x))
		for i, s := range x {
			items[i] = strconv.Quote(s)
		}
		return "[" + strings.Join(items, ", ") + "]"
	default:
		return strconv.Quote(fmt.Sprint(v))
	}
}

// RestartProxy stops proxy index, launches a fresh codis-proxy using its conf,
// updates cluster.json PID, and waits for online=true on /proxy/stats.
func (c *Control) RestartProxy(index int, note string, timeout time.Duration) (int, error) {
	if c.Spec == nil || index < 0 || index >= len(c.Spec.Proxies) {
		return 0, fmt.Errorf("proxy index %d out of range", index)
	}
	proxy := c.Spec.Proxies[index]
	if proxy.PID > 0 {
		if err := stopPID(proxy.PID, 10*time.Second); err != nil {
			return 0, fmt.Errorf("stop proxy-%d (pid %d): %w", index, proxy.PID, err)
		}
	}
	proxyAddr := proxy.ConnectAddr()
	if !waitPortClosed(proxyAddr, 15*time.Second) {
		return 0, fmt.Errorf("proxy port %s stayed open after stop", proxyAddr)
	}
	binDir := c.Spec.BinDir
	if binDir == "" && c.RepoDir != "" {
		binDir = filepath.Join(c.RepoDir, "bin")
	}
	proxyBin := filepath.Join(binDir, "codis-proxy")
	dashAddr := ""
	if c.Spec.Dashboard != nil {
		dashAddr = ConnectAddr(c.Spec.Dashboard.Addr)
	}
	args := []string{"-c", proxy.Conf, "--dashboard=" + dashAddr}
	if adminAddr := proxy.ConnectAdminAddr(); adminAddr != "" {
		args = append(args, "--host-admin="+adminAddr)
	}
	if proxyAddr != "" {
		args = append(args, "--host-proxy="+proxyAddr)
	}
	if c.Spec.Coordinator != nil && c.Spec.Coordinator.ConfigFile != "" {
		args = append(args, "--etcd-config", c.Spec.Coordinator.ConfigFile)
	}

	logPath := proxy.Log
	if logPath == "" {
		logPath = filepath.Join(os.TempDir(), fmt.Sprintf("codis-proxy-%d.log", index))
	}
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, fmt.Errorf("open proxy log %s: %w", logPath, err)
	}
	fmt.Fprintf(logFile, "# %s restart by codis-bench (%s)\n", time.Now().UTC().Format(time.RFC3339), note)

	cmd := exec.Command(proxyBin, args...)
	if c.RepoDir != "" {
		cmd.Dir = c.RepoDir
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return 0, fmt.Errorf("start codis-proxy: %w", err)
	}
	newPID := cmd.Process.Pid
	_ = logFile.Close()
	// Reap child in background so it cannot linger as a zombie if stopped later.
	go func() { _ = cmd.Wait() }()

	_ = c.Spec.SaveProxyPID(c.ClusterPath, index, newPID)

	adminAddr := proxy.ConnectAdminAddr()
	if err := waitTCP(adminAddr, timeout); err != nil {
		return newPID, fmt.Errorf("wait proxy admin %s: %w", adminAddr, err)
	}
	if err := waitTCP(proxyAddr, timeout); err != nil {
		return newPID, fmt.Errorf("wait proxy %s: %w", proxyAddr, err)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, err := c.ProxyStats(adminAddr)
		if err == nil {
			if online, _ := st["online"].(bool); online {
				return newPID, nil
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	return newPID, fmt.Errorf("proxy %s did not come online within %s", adminAddr, timeout)
}

// MirrorTarget manages a disposable standalone codis-server (codis-enabled no)
// for scenario-mirror.
type MirrorTarget struct {
	Addr    string
	Port    int
	Workdir string
	LogPath string
	cmd     *exec.Cmd
	logFile *os.File
}

// StartMirrorTarget starts a disposable codis-server on a free loopback port.
func StartMirrorTarget(binDir, workdir string) (*MirrorTarget, error) {
	serverBin, err := filepath.Abs(filepath.Join(binDir, "codis-server"))
	if err != nil {
		return nil, err
	}
	// 压测可能复用旧构建目录，在创建镜像目标前确认服务端身份。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	version, err := exec.CommandContext(ctx, serverBin, "--version").Output()
	if err != nil {
		return nil, fmt.Errorf("check codis-server at %s: %w", serverBin, err)
	}
	if fields := strings.Fields(string(version)); len(fields) < 3 || fields[0] != "Valkey" || fields[1] != "server" || fields[2] != "v=9.2.1" {
		return nil, fmt.Errorf("expected Valkey 9.2.1 at %s", serverBin)
	}
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	root := filepath.Join(workdir, "mirror-target")
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	confPath := filepath.Join(root, "mirror-target.conf")
	logPath := filepath.Join(root, "mirror-target.log")
	conf := strings.Join([]string{
		fmt.Sprintf("port %d", port),
		"bind 127.0.0.1",
		"protected-mode no",
		"daemonize no",
		"codis-enabled no",
		`save ""`,
		"appendonly no",
		"dir " + dataDir,
	}, "\n") + "\n"
	if err := os.WriteFile(confPath, []byte(conf), 0o644); err != nil {
		return nil, err
	}
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(serverBin, confPath)
	cmd.Dir = root
	cmd.Stdout = lf
	cmd.Stderr = lf
	if err := cmd.Start(); err != nil {
		_ = lf.Close()
		return nil, fmt.Errorf("start mirror target: %w", err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	mt := &MirrorTarget{
		Addr:    addr,
		Port:    port,
		Workdir: root,
		LogPath: logPath,
		cmd:     cmd,
		logFile: lf,
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		cli, err := resp.Dial(addr, resp.Options{DialTimeout: time.Second, ReadTimeout: time.Second})
		if err == nil {
			pong, perr := cli.Ping()
			_ = cli.Close()
			if perr == nil && pong == "PONG" {
				return mt, nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	mt.Stop()
	return nil, fmt.Errorf("mirror target %s did not answer PING within 15s (log: %s)", addr, logPath)
}

// Stop terminates the disposable mirror target.
func (m *MirrorTarget) Stop() {
	if m == nil {
		return
	}
	if m.cmd != nil && m.cmd.Process != nil {
		_ = m.cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() {
			_ = m.cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = m.cmd.Process.Kill()
			<-done
		}
	}
	if m.logFile != nil {
		_ = m.logFile.Close()
	}
}

// WaitMirrorDrained waits until mirror queued and inflight drop to 0.
func (c *Control) WaitMirrorDrained(adminAddr string, timeout time.Duration) map[string]any {
	deadline := time.Now().Add(timeout)
	var last map[string]any
	for time.Now().Before(deadline) {
		st, err := c.ProxyStats(adminAddr)
		if err == nil {
			if m, ok := st["mirror"].(map[string]any); ok {
				last = m
				if intFromAny(m["queued"]) == 0 && intFromAny(m["inflight"]) == 0 {
					return m
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return last
}

// PprofTop runs `go tool pprof -top` best-effort if `go` is on PATH.
func PprofTop(ctx context.Context, binary, profile, sampleIndex string) map[string]any {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return map[string]any{"error": "go toolchain not found on PATH"}
	}
	args := []string{"tool", "pprof", "-top", "-nodecount=20"}
	if sampleIndex != "" {
		args = append(args, "-sample_index="+sampleIndex)
	}
	args = append(args, binary, profile)
	cmd := exec.CommandContext(ctx, goBin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	rc := 0
	if err != nil {
		rc = 1
		if ee, ok := err.(*exec.ExitError); ok {
			rc = ee.ExitCode()
		}
	}
	var lines []string
	for _, line := range strings.Split(stdout.String(), "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) > 40 {
		lines = lines[:40]
	}
	return map[string]any{
		"command":    goBin + " " + strings.Join(args, " "),
		"returncode": rc,
		"lines":      lines,
		"stderr":     strings.TrimSpace(stderr.String()),
	}
}

func stopPID(pid int, timeout time.Duration) error {
	if pid <= 0 {
		return nil
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		if err == syscall.ESRCH {
			return nil
		}
		return err
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

func waitTCP(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		lastErr = err
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("tcp %s unreachable within %s: %v", addr, timeout, lastErr)
}

func waitPortClosed(addr string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if err != nil {
			return true
		}
		_ = conn.Close()
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		i, _ := x.Int64()
		return int(i)
	}
	return 0
}
