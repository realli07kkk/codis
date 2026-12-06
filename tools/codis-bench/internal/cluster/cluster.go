package cluster

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/CodisLabs/codis/tools/codis-bench/internal/keyspace"
)

// Spec represents the cluster.json written by scripts/validation/env/setup_cluster.py.
type Spec struct {
	Status      string           `json:"status"`
	Error       string           `json:"error,omitempty"`
	Product     string           `json:"product"`
	XAuth       string           `json:"xauth"`
	BinDir      string           `json:"bin_dir"`
	Repo        string           `json:"repo,omitempty"`
	Coordinator *CoordinatorSpec `json:"coordinator,omitempty"`
	Dashboard   *DashboardSpec   `json:"dashboard,omitempty"`
	Groups      []GroupSpec      `json:"groups"`
	Proxies     []ProxySpec      `json:"proxies"`

	// Raw preserves unknown fields so saving updated proxy PIDs keeps cluster.json intact.
	Raw map[string]any `json:"-"`
}

type CoordinatorSpec struct {
	ConfigFile string   `json:"config_file,omitempty"`
	Endpoints  []string `json:"endpoints,omitempty"`
}

type DashboardSpec struct {
	Addr string `json:"addr"`
	Host string `json:"host"`
	Port int    `json:"port"`
	Conf string `json:"conf"`
	Log  string `json:"log"`
	PID  int    `json:"pid"`
}

type GroupSpec struct {
	GID     int          `json:"gid"`
	ID      int          `json:"id"`
	Servers []ServerSpec `json:"servers"`
}

func (g GroupSpec) GroupID(fallback int) int {
	if g.GID > 0 {
		return g.GID
	}
	if g.ID > 0 {
		return g.ID
	}
	return fallback
}

type ServerSpec struct {
	Addr string `json:"addr"`
	Host string `json:"host"`
	Port int    `json:"port"`
	Role string `json:"role"`
	Conf string `json:"conf"`
	Log  string `json:"log"`
	PID  int    `json:"pid"`
	AOF  bool   `json:"aof"`
}

func (s ServerSpec) ConnectAddr() string {
	if s.Host != "" && s.Port > 0 {
		return ConnectAddr(net.JoinHostPort(s.Host, strconv.Itoa(s.Port)))
	}
	return ConnectAddr(s.Addr)
}

type ProxySpec struct {
	Index     int    `json:"index"`
	Addr      string `json:"addr"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	AdminAddr string `json:"admin_addr"`
	AdminPort int    `json:"admin_port"`
	Conf      string `json:"conf"`
	Log       string `json:"log"`
	PID       int    `json:"pid"`
	Command   string `json:"command"`
}

func (p ProxySpec) ConnectAddr() string {
	if p.Host != "" && p.Port > 0 {
		return ConnectAddr(net.JoinHostPort(p.Host, strconv.Itoa(p.Port)))
	}
	return ConnectAddr(p.Addr)
}

func (p ProxySpec) ConnectAdminAddr() string {
	if p.AdminAddr != "" {
		return ConnectAddr(p.AdminAddr)
	}
	if p.AdminPort > 0 {
		host := p.Host
		if host == "" {
			host = "127.0.0.1"
		}
		return ConnectAddr(net.JoinHostPort(host, strconv.Itoa(p.AdminPort)))
	}
	return ""
}

// XAuthFor computes the dashboard xauth token matching vlib.xauth_for(product).
func XAuthFor(product string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("Codis-XAuth-[%s]", product)))
	return hex.EncodeToString(sum[:])[:32]
}

// ConnectAddr normalizes wildcard bind addresses (0.0.0.0 / ::) to 127.0.0.1.
func ConnectAddr(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// Load reads and parses a cluster.json file.
func Load(path string) (*Spec, error) {
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read cluster file %s: %w", path, err)
	}
	var spec Spec
	if err := json.Unmarshal(rawBytes, &spec); err != nil {
		return nil, fmt.Errorf("parse cluster file %s: %w", path, err)
	}
	var raw map[string]any
	if err := json.Unmarshal(rawBytes, &raw); err == nil {
		spec.Raw = raw
	}
	if spec.XAuth == "" && spec.Product != "" {
		spec.XAuth = XAuthFor(spec.Product)
	}
	if spec.BinDir == "" && spec.Repo != "" {
		spec.BinDir = filepath.Join(spec.Repo, "bin")
	}
	return &spec, nil
}

// MasterShard describes one group's master server.
type MasterShard struct {
	GroupID int
	Label   string
	Addr    string
	PID     int
}

// GroupMasters returns the master server for every group in cluster.json.
func (s *Spec) GroupMasters() []MasterShard {
	if s == nil {
		return nil
	}
	out := make([]MasterShard, 0, len(s.Groups))
	for i, g := range s.Groups {
		if len(g.Servers) == 0 {
			continue
		}
		master := g.Servers[0]
		for _, srv := range g.Servers {
			if strings.EqualFold(srv.Role, "master") {
				master = srv
				break
			}
		}
		gid := g.GroupID(i + 1)
		out = append(out, MasterShard{
			GroupID: gid,
			Label:   fmt.Sprintf("group-%d", gid),
			Addr:    master.ConnectAddr(),
			PID:     master.PID,
		})
	}
	return out
}

// ShardInfos converts GroupMasters to keyspace.ShardInfo entries.
func (s *Spec) ShardInfos() []keyspace.ShardInfo {
	masters := s.GroupMasters()
	out := make([]keyspace.ShardInfo, len(masters))
	for i, m := range masters {
		out[i] = keyspace.ShardInfo{
			ID:     m.GroupID,
			Label:  m.Label,
			Target: m.Addr,
		}
	}
	return out
}

// SaveProxyPID persists an updated proxy PID into cluster.json when possible.
func (s *Spec) SaveProxyPID(clusterPath string, index, newPID int) error {
	if s == nil || index < 0 || index >= len(s.Proxies) {
		return nil
	}
	s.Proxies[index].PID = newPID
	if clusterPath == "" || s.Raw == nil {
		return nil
	}
	proxiesAny, ok := s.Raw["proxies"].([]any)
	if !ok || index >= len(proxiesAny) {
		return nil
	}
	if pMap, ok := proxiesAny[index].(map[string]any); ok {
		pMap["pid"] = newPID
	}
	data, err := json.MarshalIndent(s.Raw, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(clusterPath, data, 0o644)
}
