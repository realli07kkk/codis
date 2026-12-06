// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"cmp"
	"context"
	"crypto/sha1"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

const (
	ClusterNodesCompatDisabled = "disabled"
	ClusterNodesCompatSelf     = "self"
	ClusterNodesCompatAll      = "all"

	redisClusterSlotCount = 16384
)

type clusterNodesProvider struct {
	config *Config
	self   *models.Proxy
	lister OnlineLister

	// state holds the last published topology snapshot together with the bulk
	// CLUSTER NODES reply built from it. The whole value is replaced on every
	// refresh and is immutable afterwards, so request handlers can share the
	// node slice and the *redis.Resp concurrently without copying or locking.
	state atomic.Pointer[clusterNodesState]

	ctx    context.Context
	cancel context.CancelFunc

	exit chan struct{}
	once sync.Once
	wg   sync.WaitGroup
}

// clusterNodesState is an immutable snapshot published by setNodes.
type clusterNodesState struct {
	nodes []clusterNode
	resp  *redis.Resp
}

type clusterNode struct {
	ID        string
	Token     string
	Addr      string
	IsSelf    bool
	SlotStart int
	SlotEnd   int
}

func newClusterNodesProvider(config *Config, self *models.Proxy, lister OnlineLister) *clusterNodesProvider {
	p := &clusterNodesProvider{
		config: config,
		self:   cloneProxyModel(self),
		lister: lister,
		exit:   make(chan struct{}),
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.setNodes(p.selfFallbackNodes())
	return p
}

func cloneProxyModel(p *models.Proxy) *models.Proxy {
	if p == nil {
		return nil
	}
	x := *p
	return &x
}

func (p *clusterNodesProvider) Start() {
	if p == nil || p.config.ClusterNodesCompat != ClusterNodesCompatAll || p.lister == nil {
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer utils.Recover("cluster nodes refresh")
		p.refresh()
		ticker := time.NewTicker(p.config.ClusterNodesRefreshPeriod.Duration())
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				p.refresh()
			case <-p.exit:
				return
			}
		}
	}()
}

func (p *clusterNodesProvider) Close() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		// Cancel first so an in-flight List returns before Close waits for it.
		if p.cancel != nil {
			p.cancel()
		}
		close(p.exit)
		p.wg.Wait()
	})
}

func (s *Router) clusterNodesDisabled() bool {
	return s == nil || s.clusterNodes == nil ||
		s.clusterNodes.config.ClusterNodesCompat == ClusterNodesCompatDisabled
}

func (s *Router) handleRequestCluster(r *Request) error {
	if s.clusterNodes == nil {
		return fmt.Errorf("command '%s' is not allowed", r.OpStr)
	}
	return s.clusterNodes.handleRequestCluster(r)
}

func (p *clusterNodesProvider) handleRequestCluster(r *Request) error {
	if p.config.ClusterNodesCompat == ClusterNodesCompatDisabled {
		return fmt.Errorf("command '%s' is not allowed", r.OpStr)
	}
	if len(r.Multi) < 2 {
		r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'CLUSTER' command")
		return nil
	}
	subcmd := strings.ToUpper(string(r.Multi[1].Value))
	switch subcmd {
	case "NODES":
		if len(r.Multi) != 2 {
			r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'CLUSTER NODES' command")
			return nil
		}
		r.Resp = p.responseCLUSTERNODES()
	default:
		r.Resp = redis.NewErrorf("ERR unsupported CLUSTER subcommand '%s'", string(r.Multi[1].Value))
	}
	return nil
}

func (p *clusterNodesProvider) refresh() error {
	if p == nil || p.config.ClusterNodesCompat != ClusterNodesCompatAll || p.lister == nil {
		return nil
	}
	nodes, err := p.loadOnlineNodes(p.ctx)
	if err != nil {
		log.WarnErrorf(err, "refresh cluster nodes from online registry failed")
		return err
	}
	// An empty result falls back to the self node inside setNodes; a failure
	// keeps the last successful snapshot.
	p.setNodes(nodes)
	return nil
}

func (p *clusterNodesProvider) loadOnlineNodes(ctx context.Context) ([]clusterNode, error) {
	records, err := p.lister.List(ctx)
	if err != nil {
		return nil, errors.Trace(err)
	}
	nodes := make([]clusterNode, 0, len(records)+1)
	for _, record := range records {
		if record.Token == "" || record.Addr == "" {
			log.Warnf("ignore invalid online proxy record token=%q addr=%q", record.Token, record.Addr)
			continue
		}
		nodes = append(nodes, clusterNode{
			Token: record.Token,
			Addr:  record.Addr,
		})
	}
	if len(nodes) == 0 {
		return nil, nil
	}
	nodes = p.normalizeClusterNodes(nodes)
	nodes = p.ensureSelfNode(nodes)
	return assignClusterSlots(p.fillClusterNodeIDs(nodes)), nil
}

func (p *clusterNodesProvider) normalizeClusterNodes(nodes []clusterNode) []clusterNode {
	if len(nodes) == 0 {
		return nil
	}
	normalized := make([]clusterNode, 0, len(nodes))
	for _, node := range nodes {
		if node.Addr == "" {
			continue
		}
		if sameClusterNode(node, p.self) {
			node.Token = p.self.Token
			node.Addr = p.self.ProxyAddr
			node.IsSelf = true
		}
		normalized = append(normalized, node)
	}
	if len(normalized) == 0 {
		return nil
	}
	sortClusterNodesForDedup(normalized)

	byToken := make(map[string]clusterNode, len(normalized))
	tokenOrder := make([]string, 0, len(normalized))
	addrOnly := make([]clusterNode, 0)
	for _, node := range normalized {
		if node.Token == "" {
			addrOnly = append(addrOnly, node)
			continue
		}
		if kept, ok := byToken[node.Token]; ok {
			log.Warnf("ignore duplicate cluster node token %s addr=%s kept=%s", node.Token, node.Addr, kept.Addr)
			continue
		}
		byToken[node.Token] = node
		tokenOrder = append(tokenOrder, node.Token)
	}

	tokenDeduped := make([]clusterNode, 0, len(tokenOrder)+len(addrOnly))
	for _, token := range tokenOrder {
		tokenDeduped = append(tokenDeduped, byToken[token])
	}
	tokenDeduped = append(tokenDeduped, addrOnly...)
	sortClusterNodesForDedup(tokenDeduped)

	byAddr := make(map[string]clusterNode, len(tokenDeduped))
	addrOrder := make([]string, 0, len(tokenDeduped))
	for _, node := range tokenDeduped {
		if kept, ok := byAddr[node.Addr]; ok {
			log.Warnf("ignore duplicate cluster node addr %s token=%s kept=%s", node.Addr, node.Token, kept.Token)
			continue
		}
		byAddr[node.Addr] = node
		addrOrder = append(addrOrder, node.Addr)
	}

	out := make([]clusterNode, 0, len(addrOrder))
	for _, addr := range addrOrder {
		out = append(out, byAddr[addr])
	}
	return out
}

func sortClusterNodesForDedup(nodes []clusterNode) {
	slices.SortFunc(nodes, func(a, b clusterNode) int {
		if a.IsSelf != b.IsSelf {
			if a.IsSelf {
				return -1
			}
			return 1
		}
		if a.Token != b.Token {
			return cmp.Compare(a.Token, b.Token)
		}
		return cmp.Compare(a.Addr, b.Addr)
	})
}

func (p *clusterNodesProvider) selfFallbackNodes() []clusterNode {
	if p.self == nil || p.self.ProxyAddr == "" {
		return nil
	}
	nodes := []clusterNode{{
		Token:  p.self.Token,
		Addr:   p.self.ProxyAddr,
		IsSelf: true,
	}}
	return assignClusterSlots(p.fillClusterNodeIDs(nodes))
}

func (p *clusterNodesProvider) ensureSelfNode(nodes []clusterNode) []clusterNode {
	if p.self == nil || p.self.ProxyAddr == "" {
		return nodes
	}
	for i := range nodes {
		if sameClusterNode(nodes[i], p.self) {
			nodes[i].Token = p.self.Token
			nodes[i].Addr = p.self.ProxyAddr
			nodes[i].IsSelf = true
			return nodes
		}
	}
	return append(nodes, clusterNode{
		Token:  p.self.Token,
		Addr:   p.self.ProxyAddr,
		IsSelf: true,
	})
}

func (p *clusterNodesProvider) fillClusterNodeIDs(nodes []clusterNode) []clusterNode {
	for i := range nodes {
		nodes[i].ID = fakeClusterNodeID(p.config.ProductName, nodes[i].Token, nodes[i].Addr)
		if p.self != nil && sameClusterNode(nodes[i], p.self) {
			nodes[i].IsSelf = true
		}
	}
	return nodes
}

func sameClusterNode(node clusterNode, self *models.Proxy) bool {
	if self == nil {
		return false
	}
	if node.Token != "" && self.Token != "" && node.Token == self.Token {
		return true
	}
	return node.Addr != "" && node.Addr == self.ProxyAddr
}

func fakeClusterNodeID(product, token, addr string) string {
	sum := sha1.Sum([]byte(product + "\x00" + token + "\x00" + addr))
	return fmt.Sprintf("%x", sum)
}

func assignClusterSlots(nodes []clusterNode) []clusterNode {
	if len(nodes) == 0 {
		return nil
	}
	slices.SortFunc(nodes, func(a, b clusterNode) int {
		if a.ID != b.ID {
			return cmp.Compare(a.ID, b.ID)
		}
		if a.Token != b.Token {
			return cmp.Compare(a.Token, b.Token)
		}
		return cmp.Compare(a.Addr, b.Addr)
	})
	base := redisClusterSlotCount / len(nodes)
	remainder := redisClusterSlotCount % len(nodes)
	start := 0
	for i := range nodes {
		width := base
		if i < remainder {
			width++
		}
		nodes[i].SlotStart = start
		nodes[i].SlotEnd = start + width - 1
		start += width
	}
	return nodes
}

func (p *clusterNodesProvider) setNodes(nodes []clusterNode) {
	if len(nodes) == 0 {
		nodes = p.selfFallbackNodes()
	}
	// Copy so the published state owns its slice, and build the bulk reply once
	// per topology refresh instead of per request.
	nodes = append([]clusterNode(nil), nodes...)
	p.state.Store(&clusterNodesState{
		nodes: nodes,
		resp:  redis.NewBulkBytes(formatClusterNodes(nodes)),
	})
}

// snapshot returns the currently published node slice. The slice is immutable
// and must not be modified by callers.
func (p *clusterNodesProvider) snapshot() []clusterNode {
	if s := p.state.Load(); s != nil {
		return s.nodes
	}
	return p.selfFallbackNodes()
}

// responseCLUSTERNODES returns the bulk reply built at the last topology
// refresh. The same *redis.Resp is shared by concurrent request handlers and
// must be treated as strictly read-only.
func (p *clusterNodesProvider) responseCLUSTERNODES() *redis.Resp {
	if s := p.state.Load(); s != nil && s.resp != nil {
		return s.resp
	}
	return redis.NewBulkBytes(formatClusterNodes(p.selfFallbackNodes()))
}

func formatClusterNodes(nodes []clusterNode) []byte {
	var b strings.Builder
	for _, node := range nodes {
		flags := "master"
		if node.IsSelf {
			flags = "myself,master"
		}
		fmt.Fprintf(&b, "%s %s@%d %s - 0 0 0 connected %s\n",
			node.ID, node.Addr, clusterBusPort(node.Addr), flags, formatClusterSlotRange(node.SlotStart, node.SlotEnd))
	}
	return []byte(b.String())
}

func formatClusterSlotRange(start, end int) string {
	if start == end {
		return strconv.Itoa(start)
	}
	return fmt.Sprintf("%d-%d", start, end)
}

func clusterBusPort(addr string) int {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return 0
	}
	return n + 10000
}
