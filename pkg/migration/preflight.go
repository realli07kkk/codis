package migration

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/commands"
	"github.com/CodisLabs/codis/pkg/shake/filter"
	"github.com/CodisLabs/codis/pkg/shake/utils"
)

func canonicalAddress(a string) string {
	host, port, _ := net.SplitHostPort(strings.ToLower(a))
	if host == "localhost" || host == "::1" {
		host = "127.0.0.1"
	}
	n, _ := strconv.Atoi(port)
	return net.JoinHostPort(host, strconv.Itoa(n))
}

func endpointAddresses(e Endpoint) []string {
	if e.Kind == EndpointStatic {
		return shardAddresses(e)
	}
	return []string{e.Address}
}

func infoValue(info, key string) string {
	for _, line := range strings.Split(info, "\n") {
		if value, ok := strings.CutPrefix(line, key+":"); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

type nodes struct {
	addresses  []string
	primaries  []string
	slots      [][]int
	valkey     bool
	dryRun     []bool
	identities []string
}

func discover(ctx context.Context, ep Endpoint) nodes {
	if ep.Kind == EndpointCluster {
		addresses, slots := utils.GetRedisClusterNodes(ctx, ep.Address, ep.Username, ep.Password, ep.TLS, client.TlsConfig{}, false)
		return nodes{addresses: addresses, slots: slots}
	}
	return nodes{addresses: endpointAddresses(ep)}
}

func connect(ctx context.Context, ep Endpoint, addr string) *client.Redis {
	return client.NewRedisClient(ctx, addr, ep.Username, ep.Password, ep.TLS, client.TlsConfig{}, false)
}

func (s *Spec) includesDB(db int) bool {
	return (len(s.Filter.AllowDB) == 0 || slices.Contains(s.Filter.AllowDB, db)) && !slices.Contains(s.Filter.BlockDB, db)
}

// 只发现一次主节点、读副本和路由。源端原始主节点、被选副本均不能出现在目标端。
func preflight(ctx context.Context, s *Spec) (nodes, nodes, error) {
	src, dst := discover(ctx, s.Source), discover(ctx, s.Target)
	src.primaries = slices.Clone(src.addresses)
	seen := make(map[string]bool)
	primary := make(map[string]bool)
	targets := make(map[string]bool)
	dst.dryRun = make([]bool, len(dst.addresses))
	dst.identities = make([]string, len(dst.addresses))
	dbs := make(map[int]bool)
	probe := func(ep Endpoint, addr string, source bool, replica bool, ns *nodes, index int) error {
		c := client.NewRedisClient(ctx, addr, ep.Username, ep.Password, ep.TLS, client.TlsConfig{}, replica)
		defer c.Close()
		if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			return err
		}
		c.Send("INFO", "server")
		reply, err := c.Receive()
		info, _ := reply.(string)
		id := infoValue(info, "run_id")
		if err != nil || (s.Advanced.EmptyDBBeforeSync && id == "") {
			return fmt.Errorf("cannot identify server %s using INFO server: %v", addr, err)
		}
		for _, identity := range []string{c.Peer(), id} {
			if identity == "" {
				continue
			}
			if !source && seen[identity] {
				return fmt.Errorf("source and target resolve to the same instance %s", addr)
			}
			if source {
				if !replica {
					if primary[identity] {
						return fmt.Errorf("duplicate source instance %s", addr)
					}
					primary[identity] = true
				}
				seen[identity] = true
			} else {
				if targets[identity] {
					return fmt.Errorf("duplicate target instance %s", addr)
				}
				targets[identity] = true
			}
		}
		if source && ep.PreferReplica && !replica {
			return nil
		}
		if replica {
			ns.addresses[index] = c.Peer()
		}
		v, err := client.ParseServerVersion(info)
		if err != nil && s.Advanced.EmptyDBBeforeSync {
			return fmt.Errorf("unknown engine on %s: %w", addr, err)
		}
		if index != 0 && ns.valkey != v {
			return fmt.Errorf("mixed engines within one endpoint at %s", addr)
		}
		ns.valkey = v
		if source {
			for _, db := range utils.ParseDBs(c.DoWithStringReply("INFO", "keyspace")) {
				if db != 0 && s.includesDB(db) {
					dbs[db] = true
				}
			}
		} else {
			ns.identities[index] = id
			major, _, _ := strings.Cut(infoValue(info, "redis_version"), ".")
			version, _ := strconv.Atoi(major)
			ns.dryRun[index] = v || version >= 7
			for db := range dbs {
				c.Send("SELECT", strconv.Itoa(db))
				if reply, err := c.Receive(); err != nil || reply != "OK" {
					return fmt.Errorf("target %s cannot SELECT %d: %v", addr, db, err)
				}
			}
		}
		return nil
	}
	for i, a := range src.addresses {
		if err := probe(s.Source, a, true, false, &src, i); err != nil {
			return src, dst, err
		}
		if s.Source.PreferReplica {
			if err := probe(s.Source, a, true, true, &src, i); err != nil {
				return src, dst, err
			}
		}
	}
	for i, a := range dst.addresses {
		if err := probe(s.Target, a, false, false, &dst, i); err != nil {
			return src, dst, err
		}
	}
	return src, dst, nil
}

func ownsSlot(ranges []SlotRange, slot int) bool {
	for _, r := range ranges {
		if slot >= r.Start && slot <= r.End {
			return true
		}
	}
	return false
}

// 重建 sync 不删除额外 key。检查目标上迁移范围内、源端已不存在的 key，
// 避免离线期间的删除被当成全量覆盖成功。源端没有槽表时需逐分片查询。
func extraKeys(ctx context.Context, s *Spec, src, dst nodes) (int64, int64, error) {
	if s.Mode != ModeSync || s.Advanced.EmptyDBBeforeSync {
		return 0, 0, nil
	}
	readers := make(map[int]*client.Redis)
	defer func() {
		for _, c := range readers {
			c.Close()
		}
	}()
	var cluster [16384]int
	for i, slots := range src.slots {
		for _, slot := range slots {
			cluster[slot] = i
		}
	}
	// 按 SCAN 批次合并 EXISTS 往返，避免对大目标逐键等待网络。
	var misplaced int64
	check := func(keys []string, db, targetIndex int) (int64, error) {
		pending := make(map[int][]int)
		found := make([]bool, len(keys))
		for index, k := range keys {
			if !filter.KeyAllowed(k) {
				found[index] = true
				continue
			}
			// 错分片的键即使在源端存在，也是当前目标分片的额外键；不要重复计数。
			if s.Target.Kind == EndpointStatic && !ownsSlot(s.Target.Shards[targetIndex].Slots, CodisSlot(k)) {
				misplaced++
				continue
			}
			switch s.Source.Kind {
			case EndpointCluster:
				if db == 0 {
					i := cluster[commands.CalcSlots([]string{k})[0]]
					pending[i] = append(pending[i], index)
				}
			case EndpointStatic:
				slot := CodisSlot(k)
				for i, shard := range s.Source.Shards {
					if len(shard.Slots) == 0 || ownsSlot(shard.Slots, slot) {
						pending[i] = append(pending[i], index)
					}
				}
			default:
				pending[0] = append(pending[0], index)
			}
		}
		for i, indices := range pending {
			c := readers[i]
			if c == nil {
				c = connect(ctx, s.Source, src.addresses[i])
				readers[i] = c
				if s.Source.Kind == EndpointCluster && s.Source.PreferReplica {
					c.Do("READONLY")
				}
				if db != 0 {
					c.Do("SELECT", db)
				}
			}
			for _, index := range indices {
				c.SendStringsNoFlush([]string{"EXISTS", keys[index]})
			}
			c.Flush()
			for _, index := range indices {
				reply, err := c.Receive()
				if err != nil {
					return 0, fmt.Errorf("check source keys: %w", err)
				}
				if reply == int64(1) {
					found[index] = true
				}
			}
		}
		var missing int64
		for _, ok := range found {
			if !ok {
				missing++
			}
		}
		return missing, nil
	}
	var extra int64
	for targetIndex, addr := range dst.addresses {
		target := connect(ctx, s.Target, addr)
		defer target.Close()
		for _, db := range utils.ParseDBs(target.DoWithStringReply("INFO", "keyspace")) {
			if !s.includesDB(db) {
				continue
			}
			if s.Target.Kind != EndpointCluster {
				target.Do("SELECT", db)
			}
			for _, r := range readers {
				if s.Source.Kind != EndpointCluster {
					r.Do("SELECT", db)
				}
			}
			var cursor uint64
			for {
				if err := ctx.Err(); err != nil {
					return 0, 0, err
				}
				var keys []string
				cursor, keys = target.Scan(cursor, 1000)
				for batch := range slices.Chunk(keys, 256) {
					n, err := check(batch, db, targetIndex)
					if err != nil {
						return 0, 0, err
					}
					extra += n
				}
				if cursor == 0 {
					break
				}
			}
		}
	}
	return extra, misplaced, nil
}
