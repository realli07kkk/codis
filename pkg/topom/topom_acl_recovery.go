package topom

import (
	"encoding/json"
	"slices"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
)

// 只记录发布前该节点不存在的新增账号。恢复时以已提交的 ACL 为准，
// 不从 ACL USERS 与期望用户名的全集差异推导删除操作。
type pendingACLUsers map[string][]string

func (s *Topom) loadPendingACL() error {
	raw, err := s.store.Client().Read(models.PendingACLPath(s.config.ProductName), false)
	if err != nil {
		return err
	}
	var pending pendingACLUsers
	if raw != nil {
		if err := json.Unmarshal(raw, &pending); err != nil {
			return errors.Errorf("invalid pending ACL users: %w", err)
		}
	}
	s.aclSync.pending = pending
	return nil
}

func (s *Topom) existingACLUsers(addr string) (map[string]bool, error) {
	pool := s.aclRedisPool()
	c, err := pool.GetClient(addr)
	if err != nil {
		return nil, err
	}
	defer pool.PutClient(c)
	reply, err := c.Do("ACL", "USERS")
	if err != nil {
		return nil, errors.Errorf("ACL USERS: %w", err)
	}
	list, ok := reply.([]any)
	if !ok {
		return nil, errors.New("invalid ACL USERS response")
	}
	existing := make(map[string]bool, len(list))
	for _, entry := range list {
		name, ok := entry.(string)
		if !ok {
			return nil, errors.New("invalid ACL USERS entry")
		}
		existing[name] = true
	}
	return existing, nil
}

// 先持久化补偿范围，再写后端。若上一次发布中断，保留它的范围直至整轮成功。
func (s *Topom) prepareACLRecovery(ctx *context, next *models.ACL) error {
	added := removedACLUsers(next, ctx.acl)
	added = slices.DeleteFunc(added, func(name string) bool { return name == "default" || name == s.config.BackendAuthUsername })
	if len(added) == 0 {
		return nil
	}
	addrs := aclTargetServerAddrs(ctx)
	absent := make([][]string, len(addrs))
	err := forACLServers(addrs, aclPublishConcurrency, func(i int, addr string) error {
		users, err := s.existingACLUsers(addr)
		if err != nil {
			return err
		}
		for _, name := range added {
			if !users[name] {
				absent[i] = append(absent[i], name)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	pending := make(pendingACLUsers)
	for addr, names := range s.aclSync.pending {
		pending[addr] = slices.Clone(names)
	}
	changed := false
	for i, addr := range addrs {
		if len(absent[i]) == 0 {
			continue
		}
		names := append(pending[addr], absent[i]...)
		slices.Sort(names)
		pending[addr] = slices.Compact(names)
		changed = true
	}
	if !changed {
		return nil
	}
	data, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	if err = s.store.Client().Update(models.PendingACLPath(s.config.ProductName), data); err != nil {
		return errors.Errorf("record pending ACL users: %w", err)
	}
	s.aclSync.pending = pending
	return nil
}

// 只向当前产品内的节点补发。未提交的新增用户在下一轮整量同步中按已移除处理。
func (s *Topom) aclBeforePublish(addr string, current *models.ACL) *models.ACL {
	names := s.aclSync.pending[addr]
	if len(names) == 0 {
		return current
	}
	previous := &models.ACL{}
	known := map[string]bool{"default": true, s.config.BackendAuthUsername: true}
	if current != nil {
		previous.Users = slices.Clone(current.Users)
		for _, u := range current.Users {
			if u != nil {
				known[u.Name] = true
			}
		}
	}
	for _, name := range names {
		if !known[name] && aclUserNameRe.MatchString(name) {
			previous.Users = append(previous.Users, &models.ACLUser{Name: name})
		}
	}
	return previous
}
