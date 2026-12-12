package etcd

import (
	"encoding/json"
	"strings"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
)

type dashboardOwner struct {
	product  string
	revision int64
}

// 每个 Dashboard 拥有独立客户端。仅业务写入携带任期，重新抢锁和人工解锁各用自己的比较条件。
func (c *Client) BindDashboard(product string, revision int64) {
	c.owner.Store(&dashboardOwner{product, revision})
}

func (owner *dashboardOwner) checkKey(key string) error {
	if owner == nil {
		return nil
	}
	if owner.revision <= 0 || !strings.HasPrefix(key, models.ProductDir(owner.product)+"/") || key == models.LockPath(owner.product) || key == restorePath(owner.product) {
		return &OpError{Op: "write", Key: key, Kind: KindRejected, Err: errors.New("invalid dashboard metadata key or lock revision")}
	}
	return nil
}

func (owner *dashboardOwner) fence() []clientv3.Cmp {
	if owner == nil {
		return nil
	}
	return []clientv3.Cmp{clientv3.Compare(clientv3.CreateRevision(models.LockPath(owner.product)), "=", owner.revision)}
}

// 业务 revision 保证单调，MVCC revision 防止检查与提交之间的并发更改。
func (c *Client) updateConditions(key string, data []byte) ([]clientv3.Cmp, error) {
	owner := c.owner.Load()
	if err := owner.checkKey(key); err != nil {
		return nil, err
	}
	if owner.isSlotMarker(key) {
		return c.markerConditions(owner, key)
	}
	cond := owner.fence()
	if owner == nil || (key != models.ACLPath(owner.product) && key != models.ProxyQPSLimitPath(owner.product)) {
		return cond, nil
	}
	raw, _, mod, _, err := c.ReadWithRevision(key)
	if err != nil {
		return nil, err
	}
	var prev, next struct {
		Revision int64 `json:"revision"`
	}
	if err := json.Unmarshal(data, &next); err != nil {
		return nil, err
	}
	if mod != 0 {
		if err := json.Unmarshal(raw, &prev); err != nil {
			return nil, errors.Errorf("invalid target at %s: %w", key, err)
		}
	}
	if next.Revision <= 0 || prev.Revision != next.Revision-1 {
		return nil, &OpError{Op: "update", Key: key, Kind: KindRejected, Err: errors.Errorf("stale revision: current %d, requested %d", prev.Revision, next.Revision)}
	}
	return append(cond, clientv3.Compare(clientv3.ModRevision(key), "=", mod)), nil
}

func (owner *dashboardOwner) isSlotMarker(key string) bool {
	return owner != nil && (key == models.PendingSlotsPath(owner.product) || key == models.SlotSelectionPath(owner.product))
}

// 恢复标记可能在同一任期内被删除和重建。对其更新和删除都要比较读取到的版本。
func (c *Client) markerConditions(owner *dashboardOwner, key string) ([]clientv3.Cmp, error) {
	_, _, mod, _, err := c.ReadWithRevision(key)
	if err != nil {
		return nil, err
	}
	return append(owner.fence(), clientv3.Compare(clientv3.ModRevision(key), "=", mod)), nil
}

// 超时的事务可能仍在途中。只推进标记的 MVCC 版本，保留待同步的槽号。
// 成功后旧条件已失效，才能回读槽位。应答丢失时可安全地再次推进版本。
func (c *Client) SealSlotBatch() error {
	owner := c.owner.Load()
	if owner == nil {
		return errors.New("missing dashboard owner")
	}
	key := models.PendingSlotsPath(owner.product)
	return c.writeTxn(owner.fence(), clientv3.OpPut(key, "", clientv3.WithIgnoreValue()))
}

func (c *Client) writeTxn(conditions []clientv3.Cmp, ops ...clientv3.Op) error {
	ctx, cancel := c.newContext()
	defer cancel()
	txn := c.client.Txn(ctx)
	if len(conditions) > 0 {
		txn = txn.If(conditions...)
	}
	reply, err := txn.Then(ops...).Commit()
	if err != nil {
		return err
	}
	if !reply.Succeeded {
		return &OpError{Op: "compare", Key: string(ops[0].KeyBytes()), Kind: KindRejected, Err: errors.New("dashboard ownership or metadata revision changed")}
	}
	return nil
}
