package etcd

import (
	"context"
	"fmt"
	"slices"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/CodisLabs/codis/pkg/utils/log"
)

// 复用 SDK 的认证和 TLS 配置，独立检查每个地址，不读取业务键。
type endpointCheck struct {
	index   int
	id      uint64
	version string
	err     error
}

func endpointCluster(ctx context.Context, ep string, client *clientv3.Client) endpointCheck {
	status, err := client.Status(ctx, ep)
	if err != nil {
		return endpointCheck{err: err}
	}
	if status.Header.GetClusterId() == 0 || status.Version == "" {
		return endpointCheck{err: fmt.Errorf("missing cluster ID or version")}
	}
	return endpointCheck{id: status.Header.ClusterId, version: status.Version}
}

type endpointSet struct {
	clusterID     uint64
	versions      []string
	good, pending []string
}

func verifiedEndpoints(ctx context.Context, eps []string, client *clientv3.Client, requireAll bool) (endpointSet, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	responses := make(chan endpointCheck, len(eps))
	for i, ep := range eps {
		go func() {
			r := endpointCluster(ctx, ep, client)
			r.index = i
			responses <- r
		}()
	}
	set := endpointSet{versions: make([]string, len(eps))}
	var causes []error
	for range eps {
		r := <-responses
		if r.err != nil {
			causes = append(causes, fmt.Errorf("%s: %w", eps[r.index], r.err))
			continue
		}
		if set.clusterID == 0 {
			set.clusterID = r.id
			if !requireAll && len(eps) > 1 {
				// 留出短暂窗口收集其余健康节点，避免启动等待失联节点。
				timer := time.AfterFunc(250*time.Millisecond, cancel)
				defer timer.Stop()
			}
		} else if set.clusterID != r.id {
			return endpointSet{}, fmt.Errorf("etcd endpoints belong to different clusters (%x and %x)", set.clusterID, r.id)
		}
		set.versions[r.index] = r.version
	}
	if set.clusterID == 0 || (requireAll && len(causes) != 0) {
		return endpointSet{}, fmt.Errorf("etcd endpoint preflight failed: %w", joinProbeCauses(causes))
	}
	for i, ep := range eps {
		if set.versions[i] != "" {
			set.good = append(set.good, ep)
		} else {
			set.pending = append(set.pending, ep)
		}
	}
	return set, nil
}

func (c *Client) retryEndpoints(pending []string, id uint64, timeout time.Duration) {
	ctx := c.client.Ctx()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for len(pending) > 0 {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		retry := pending[:0]
		for _, ep := range pending {
			probe, cancel := context.WithTimeout(ctx, timeout)
			result := endpointCluster(probe, ep, c.client)
			cancel()
			if ctx.Err() != nil {
				return
			}
			switch {
			case result.err != nil:
				retry = append(retry, ep)
			case result.id != id:
				log.Errorf("etcd: ignoring %s from cluster %x, expected %x", ep, result.id, id)
			default:
				c.client.SetEndpoints(append(c.client.Endpoints(), ep)...)
			}
		}
		pending = retry
	}
}

// 未通过启动预检的端点在对应位置保留空版本。
func (c *Client) InitialEndpointVersions() (uint64, []string) {
	return c.clusterID, slices.Clone(c.versions)
}

func (c *Client) CountPrefix(prefix string) (int64, error) {
	ctx, cancel := c.newContext()
	defer cancel()
	reply, err := c.client.Get(ctx, prefix, clientv3.WithPrefix(), clientv3.WithCountOnly())
	if err != nil {
		return 0, wrapOp("count", prefix, err)
	}
	return reply.Count, nil
}
