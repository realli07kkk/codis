package etcd

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/CodisLabs/codis/pkg/models"
)

type restoreProgress struct {
	Digest string `json:"sha256"`
	Done   int    `json:"done"`
}

func restorePath(product string) string { return models.ProductDir(product) + "/restore" }

// RestoreTopology 的首批写与空前缀检查原子提交。后续每批比较进度的
// ModRevision，并在同一个事务推进进度，最后一批才允许 Dashboard 重新上线。
func (c *Client) RestoreTopology(product string, kvs map[string][]byte) error {
	if err := c.checkOpen(); err != nil {
		return err
	}
	if err := models.ValidateProduct(product); err != nil {
		return err
	}
	marker := restorePath(product)
	prefix := models.ProductDir(product) + "/"
	for key := range kvs {
		if !strings.HasPrefix(key, models.GroupDir(product)+"/") && !strings.HasPrefix(key, models.ProxyDir(product)+"/") && !strings.HasPrefix(key, models.SlotDir(product)+"/") {
			return fmt.Errorf("invalid restore key %q", key)
		}
	}
	// map 的 JSON 编码按键排序，摘要与分批大小、输入中记录的顺序无关。
	data, err := json.Marshal(kvs)
	if err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	// 进度版本和锁占两个比较项，后续每个目标再比较一次版本，禁止覆盖意外出现的记录。
	maxOps, maxBytes := c.txnOpLimit()-2, c.txnByteLimit()-putOpBytes(marker, nil)-128
	if len(kvs) == 0 || maxOps < 1 || maxBytes < 1 {
		return fmt.Errorf("empty restore or insufficient transaction budget")
	}
	batches, err := planUpdateBatches(kvs, maxOps, maxBytes)
	if err != nil {
		return err
	}
	raw, _, mod, _, err := c.ReadWithRevision(marker)
	if err != nil {
		return err
	}
	progress := restoreProgress{Digest: digest}
	if mod != 0 {
		if json.Unmarshal(raw, &progress) != nil || progress.Digest != digest || progress.Done <= 0 || progress.Done >= len(kvs) {
			return fmt.Errorf("restore in progress for %s: resume with the original dump", product)
		}
		if err := c.verifyRestore(batches, progress.Done); err != nil {
			return err
		}
	}
	skip := progress.Done
	for _, batch := range batches {
		if skip >= len(batch) {
			skip -= len(batch)
			continue
		}
		batch = batch[skip:]
		skip = 0
		cond := []clientv3.Cmp{clientv3.Compare(clientv3.ModRevision(prefix), "=", 0).WithPrefix()}
		if mod != 0 {
			cond = []clientv3.Cmp{clientv3.Compare(clientv3.ModRevision(marker), "=", mod), clientv3.Compare(clientv3.Version(models.LockPath(product)), "=", 0)}
		}
		ops := make([]clientv3.Op, 0, len(batch)+1)
		for _, put := range batch {
			if mod != 0 {
				cond = append(cond, clientv3.Compare(clientv3.Version(put.key), "=", 0))
			}
			ops = append(ops, clientv3.OpPut(put.key, string(put.value)))
		}
		progress.Done += len(batch)
		if progress.Done < len(kvs) {
			v, err := json.Marshal(progress)
			if err != nil {
				return err
			}
			ops = append(ops, clientv3.OpPut(marker, string(v)))
		} else if mod != 0 {
			ops = append(ops, clientv3.OpDelete(marker))
		}
		ctx, cancel := c.newContext()
		resp, err := c.client.Txn(ctx).If(cond...).Then(ops...).Commit()
		cancel()
		if err != nil {
			if Classify(err) == KindUnknown && progress.Done == len(kvs) {
				if _, rev, _, _, e := c.ReadWithRevision(marker); e == nil && rev == 0 && c.verifyRestore(batches, len(kvs)) == nil {
					return nil
				}
			}
			return fmt.Errorf("restore %s after %d records, check progress before resuming with the same dump: %w", product, progress.Done-len(batch), wrapOp("restore", marker, err))
		}
		if !resp.Succeeded {
			if mod == 0 {
				return fmt.Errorf("product %s is not empty", product)
			}
			return fmt.Errorf("restore %s interrupted: lock, target or restore progress changed", product)
		}
		mod = resp.Header.Revision
	}
	return nil
}

func (c *Client) verifyRestore(batches [][]batchKeyValue, count int) error {
	keys := make([]string, 0, count)
	expected := make(map[string][]byte, count)
	for _, b := range batches {
		for _, p := range b[:min(len(b), count-len(keys))] {
			keys = append(keys, p.key)
			expected[p.key] = p.value
		}
		if len(keys) == count {
			break
		}
	}
	got, err := c.ReadBatch(keys)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if v, ok := got[k]; !ok || !bytes.Equal(v, expected[k]) {
			return fmt.Errorf("restore verification failed at %s", k)
		}
	}
	return nil
}

// TopologySnapshot 将三次目录读和恢复状态检查固定在同一个 MVCC 版本。
// Store 仍然负责原有的解码和缺省槽填充。
func (c *Client) TopologySnapshot(product string) (models.Client, error) {
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	dirs := []string{models.GroupDir(product), models.ProxyDir(product), models.SlotDir(product)}
	ops := []clientv3.Op{clientv3.OpGet(restorePath(product))}
	for _, dir := range dirs {
		ops = append(ops, clientv3.OpGet(dir+"/", clientv3.WithPrefix()))
	}
	ctx, cancel := c.newContext()
	defer cancel()
	resp, err := c.client.Txn(ctx).Then(ops...).Commit()
	if err != nil {
		return nil, wrapOp("dump", models.ProductDir(product), err)
	}
	if len(resp.Responses[0].GetResponseRange().Kvs) != 0 {
		return nil, fmt.Errorf("restore in progress for %s", product)
	}
	snap := &topologySnapshot{Client: c, values: make(map[string]map[string][]byte)}
	for i, dir := range dirs {
		values := make(map[string][]byte)
		for _, kv := range resp.Responses[i+1].GetResponseRange().Kvs {
			key := string(kv.Key)
			child := directChild(dir, key)
			if key == child && len(kv.Value) > 0 {
				values[child] = kv.Value
			} else if _, exists := values[child]; !exists {
				return nil, fmt.Errorf("missing or empty record %s", child)
			}
		}
		snap.values[dir] = values
	}
	return snap, nil
}

type topologySnapshot struct {
	models.Client
	values map[string]map[string][]byte
}

func (s *topologySnapshot) ReadPrefix(dir string) (map[string][]byte, error) {
	v, ok := s.values[dir]
	if !ok {
		return nil, fmt.Errorf("directory %s not in snapshot", dir)
	}
	return v, nil
}
