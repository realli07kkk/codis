package utils

import (
	"context"
	"net"
	"strconv"
	"strings"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/log"
)

// 单节点 Cluster 尚未被其他节点发现时，myself 可能只通告 :port。
// 仅本人节点可复用发现连接的实际主机，避免把远端空地址当成本机。
func clusterNodeAddress(raw, flags, peer string) string {
	fields := strings.Split(raw, ",")
	addr, _, _ := strings.Cut(fields[0], "@")
	i := strings.LastIndexByte(addr, ':')
	if i < 0 {
		return ""
	}
	host, port := strings.Trim(addr[:i], "[]"), addr[i+1:]
	if len(fields) > 1 && fields[1] != "" {
		host = fields[1]
	}
	if host == "" && strings.Contains(","+flags+",", ",myself,") {
		host, _, _ = net.SplitHostPort(peer)
	}
	if n, err := strconv.Atoi(port); host == "" || err != nil || n <= 0 || n > 65535 {
		return ""
	}
	return net.JoinHostPort(host, port)
}

func GetRedisClusterNodes(ctx context.Context, address string, username string, password string, Tls bool, tlsConfig client.TlsConfig, perferReplica bool) (addresses []string, slots [][]int) {
	c := client.NewRedisClient(ctx, address, username, password, Tls, tlsConfig, false)
	defer c.Close()
	reply := c.DoWithStringReply("cluster", "nodes")
	reply = strings.TrimSpace(reply)
	slotsCount := 0
	var owned [16384]bool
	// map of master's nodeId to address
	masters := make(map[string]string)
	// map of master's nodeId to replica addresses
	replicas := make(map[string][]string)
	// keep nodeID sort by slots
	nodeIds := make([]string, 0)
	log.Infof("address=%v, reply=%v", address, reply)
	for _, line := range strings.Split(reply, "\n") {
		line = strings.TrimSpace(line)
		words := strings.Fields(line)
		if len(words) < 8 {
			log.Panicf("invalid cluster nodes line: %s", line)
		}

		isMaster := strings.Contains(words[2], "master")
		address := clusterNodeAddress(words[1], words[2], c.Peer())
		if isMaster && len(words) < 9 {
			log.Warnf("the current master node does not hold any slots. address=[%v]", address)
			continue
		}

		if address == "" || strings.Contains(words[2], "fail") || strings.Contains(words[2], "noaddr") {
			if isMaster {
				log.Panicf("unavailable cluster master with assigned slots: %s", words[0])
			}
			continue
		}
		nodeId := words[0]
		if isMaster {
			masters[nodeId] = address
		} else {
			masterId := words[3]
			replicas[masterId] = append(replicas[masterId], address)
			continue
		}

		// parse slots
		slot := make([]int, 0)
		for i := 8; i < len(words); i++ {
			words[i] = strings.TrimSpace(words[i])
			if strings.HasPrefix(words[i], "[") {
				log.Panicf("cluster slots are migrating, retry after topology stabilizes")
			}
			var start, end int
			var err error
			if strings.Contains(words[i], "-") {
				seg := strings.Split(words[i], "-")
				start, err = strconv.Atoi(seg[0])
				if err != nil {
					log.Panicf("%v", err)
				}
				end, err = strconv.Atoi(seg[1])
				if err != nil {
					log.Panicf("%v", err)
				}
			} else {
				start, err = strconv.Atoi(words[i])
				if err != nil {
					log.Panicf("%v", err)
				}
				end = start
			}
			if start < 0 || end >= 16384 || end < start {
				log.Panicf("invalid cluster slot range %d-%d", start, end)
			}
			for j := start; j <= end; j++ {
				if owned[j] {
					log.Panicf("duplicate cluster slot %d", j)
				}
				owned[j] = true
				slot = append(slot, j)
				slotsCount++
			}
		}
		slots = append(slots, slot)
		nodeIds = append(nodeIds, nodeId)
	}
	if slotsCount != 16384 {
		log.Panicf("invalid cluster nodes slots. slots_count=%v, address=%v", slotsCount, address)
	}

	for _, id := range nodeIds {
		if replicaAddr, exist := replicas[id]; exist && perferReplica {
			addresses = append(addresses, replicaAddr[0])
		} else if masterAddr, exist := masters[id]; exist {
			addresses = append(addresses, masterAddr)
		} else {
			log.Panicf("unknown id=%s", id)
		}
	}

	return addresses, slots
}
