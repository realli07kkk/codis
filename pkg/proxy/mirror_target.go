package proxy

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"

	"github.com/CodisLabs/codis/pkg/models"
)

// 只登记与镜像同端口的源端点。拓扑更新不做 DNS 查询；拨号协程在发送任何
// 凭据或命令之前，用 socket 的实际对端检查监听地址及当前各 slot 的后端。
type mirrorTargetGuard struct {
	port uint16
	self []string

	mu    sync.Mutex
	slots map[int][]string
	refs  map[string]int
}

func mirrorHostPort(addr string) (string, uint16) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return "", 0
	}
	return host, uint16(n)
}

func mirrorHostIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	if host == "" {
		return []netip.Addr{netip.IPv4Unspecified()}, nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip.Unmap()}, nil
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func mirrorIsLocalIP(ip netip.Addr) (bool, error) {
	if ip.IsLoopback() || ip.IsUnspecified() {
		return true, nil
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false, err
	}
	for _, a := range addrs {
		if subnet, ok := a.(*net.IPNet); ok {
			local, _ := netip.AddrFromSlice(subnet.IP)
			if local.Unmap() == ip.WithZone("").Unmap() {
				return true, nil
			}
		}
	}
	return false, nil
}

func mirrorPeerMatches(ctx context.Context, peer netip.Addr, host string) (bool, error) {
	ips, err := mirrorHostIPs(ctx, host)
	if err != nil {
		return false, err
	}
	for _, ip := range ips {
		if ip.IsUnspecified() {
			if local, err := mirrorIsLocalIP(peer); local || err != nil {
				return local, err
			}
			continue
		}
		if ip.Unmap() == peer.Unmap() {
			return true, nil
		}
	}
	return false, nil
}

func (m *mirrorSink) protectListener(addrs ...string) error {
	target, port := mirrorHostPort(m.addr)
	for _, addr := range addrs {
		host, p := mirrorHostPort(addr)
		if p == port && p != 0 && !slices.Contains(m.target.self, host) {
			m.target.self = append(m.target.self, host)
		}
	}
	if len(m.target.self) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(m.ctx, m.dialTimeout)
	defer cancel()
	ips, _ := mirrorHostIPs(ctx, target) // 目标暂不可解析时，连接建立后仍会再次校验。
	for _, host := range m.target.self {
		if host == target {
			return fmt.Errorf("invalid mirror_addr %q: it points at this proxy", m.addr)
		}
		for _, ip := range ips {
			if match, _ := mirrorPeerMatches(ctx, ip, host); match {
				return fmt.Errorf("invalid mirror_addr %q: it points at this proxy", m.addr)
			}
		}
	}
	return nil
}

func (m *mirrorSink) protectSlot(slot *models.Slot) {
	if !m.Enabled() {
		return
	}
	g := &m.target
	var next []string
	add := func(addr string) {
		if host, port := mirrorHostPort(addr); port != 0 && port == g.port && !slices.Contains(next, host) {
			next = append(next, host)
		}
	}
	add(slot.BackendAddr)
	add(slot.MigrateFrom)
	for _, group := range slot.ReplicaGroups {
		for _, addr := range group {
			add(addr)
		}
	}
	g.mu.Lock()
	old := g.slots[slot.Id]
	var added []string
	for _, host := range next {
		if !slices.Contains(old, host) {
			if g.refs[host] == 0 {
				added = append(added, host)
			}
			g.refs[host]++
		}
	}
	for _, host := range old {
		if !slices.Contains(next, host) {
			g.releaseHost(host)
		}
	}
	if len(next) == 0 {
		delete(g.slots, slot.Id)
	} else {
		g.slots[slot.Id] = next
	}
	g.mu.Unlock()

	// 先发布保护名单，再关闭可能冲突的既有连接，最后才允许路由发布新 slot。
	// 拨号端采用相反顺序：先登记 socket，再读取名单，因此两个路径不会互相漏检。
	if len(added) != 0 {
		for _, mc := range m.snapshotConns() {
			mc.recheckPeer(added)
		}
	}
}

// 调用方持有 g.mu。拓扑和活跃的后端连接分别持有引用。
func (g *mirrorTargetGuard) releaseHost(host string) {
	g.refs[host]--
	if g.refs[host] == 0 {
		delete(g.refs, host)
	}
}

// DNS 切换后，源连接可能仍连着旧 IP；新建源连接也可能落到曾经安全的
// 镜像 IP。记录已连接的实际地址直到 socket 退出，不需要在请求路径查询 DNS。
func (m *mirrorSink) protectBackendPeer(addr net.Addr) func() {
	peer, ok := addr.(*net.TCPAddr)
	if !m.Enabled() || !ok || peer.AddrPort().Port() != m.target.port {
		return nil
	}
	host := peer.AddrPort().Addr().Unmap().String()
	g := &m.target
	g.mu.Lock()
	g.refs[host]++
	first := g.refs[host] == 1
	g.mu.Unlock()
	if first {
		for _, mc := range m.snapshotConns() {
			mc.recheckPeer([]string{host})
		}
	}
	return func() {
		g.mu.Lock()
		g.releaseHost(host)
		g.mu.Unlock()
	}
}

func (mc *mirrorConn) recheckPeer(hosts []string) {
	mc.connMu.Lock()
	defer mc.connMu.Unlock()
	if mc.sock == nil {
		return
	}
	peer, ok := mc.sock.RemoteAddr().(*net.TCPAddr)
	for _, host := range hosts {
		ip, err := netip.ParseAddr(host)
		if !ok || err != nil || ip.IsUnspecified() || ip.Unmap() == peer.AddrPort().Addr().Unmap() {
			mc.closeConnLocked()
			return
		}
	}
}

func (m *mirrorSink) checkPeer(sock net.Conn) error {
	g := &m.target
	g.mu.Lock()
	hosts := slices.Clone(g.self)
	for host := range g.refs {
		hosts = append(hosts, host)
	}
	g.mu.Unlock()
	if len(hosts) == 0 {
		return nil
	}
	peer, ok := sock.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return fmt.Errorf("cannot verify mirror peer %v", sock.RemoteAddr())
	}
	ctx, cancel := context.WithTimeout(m.ctx, m.dialTimeout)
	defer cancel()
	for _, host := range hosts {
		match, err := mirrorPeerMatches(ctx, peer.AddrPort().Addr(), host)
		if err != nil {
			return fmt.Errorf("cannot verify mirror peer against %q: %w", host, err)
		}
		if match {
			return fmt.Errorf("%w proxy or backend: %s", errMirrorUnsafePeer, peer)
		}
	}
	return nil
}
