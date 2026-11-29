// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/redis"
)

// valkeyServerName is the INFO server "server_name" reported by the codis-server
// built on Valkey. Stock Redis reports "redis", Valkey builds without the Codis
// patch report "valkey" but lack SLOTSINFO.
const valkeyServerName = "valkey"

// checkValkeyCodisServer is the single admission check shared by group-server
// admission and slot-migration preparation (contract D12). A node qualifies only
// when INFO server reports server_name:valkey AND SLOTSINFO answers with a
// well-formed slot map; SlotsInfo() validates the reply shape, so a server that
// answers SLOTSINFO with garbage or an error is rejected.
func (s *Topom) checkValkeyCodisServer(pool *redis.Pool, addr string) error {
	c, err := pool.GetClient(addr)
	if err != nil {
		return errors.Errorf("server %s is not reachable to verify it is a Valkey codis-server: %v", addr, err)
	}
	defer pool.PutClient(c)

	info, err := c.Info()
	if err != nil {
		return errors.Errorf("server %s failed to answer INFO server: %v", addr, err)
	}
	if name := info["server_name"]; name != valkeyServerName {
		return errors.Errorf("server %s is not a Valkey codis-server (server_name=%q)", addr, name)
	}
	if _, err := c.SlotsInfo(); err != nil {
		return errors.Errorf("server %s does not support SLOTSINFO: %v", addr, err)
	}
	return nil
}

// checkSlotActionServers applies the admission check to the source and target
// master of a slot migration, so a node that never passed group admission (for
// example a leftover Redis 8 entry in the coordinator store) cannot enter a
// replication, HA or migration flow.
func (s *Topom) checkSlotActionServers(ctx *context, m *models.SlotMapping) error {
	for _, addr := range []string{ctx.getGroupMaster(m.GroupId), ctx.getGroupMaster(m.Action.TargetId)} {
		if addr == "" {
			continue
		}
		if err := s.checkValkeyCodisServer(s.action.redisp, addr); err != nil {
			return errors.Errorf("slot-[%d] rejected: %v", m.Id, err)
		}
	}
	return nil
}
