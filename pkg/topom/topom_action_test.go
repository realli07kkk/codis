// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/assert"
)

// TestSlotActionPrepareRejectsNonValkeyServer is the D12 second line of defense:
// a slot action must not start when the source or the target is not a Valkey
// codis-server, even when the group bypassed GroupAddServer.
func TestSlotActionPrepareRejectsNonValkeyServer(x *testing.T) {
	t := openTopom(x)
	defer t.Close()

	redis8 := newFakeServerWithHandler(x, func(args []string) *redis.Resp {
		switch strings.ToUpper(args[0]) {
		case "INFO":
			return redis.NewBulkBytes([]byte("# Server\r\nserver_name:redis\r\nredis_version:8.6.3\r\n"))
		case "SLOTSINFO":
			return redis.NewError([]byte("ERR unknown command 'SLOTSINFO'"))
		}
		return nil
	})
	defer redis8.Close()

	valkey := newFakeServer(x)
	defer valkey.Close()

	const sid = 100
	const gid1 = 200
	const gid2 = 300

	contextUpdateGroup(x, t, &models.Group{Id: gid1, Servers: []*models.GroupServer{
		{Addr: redis8.Addr},
	}})
	contextUpdateGroup(x, t, &models.Group{Id: gid2, Servers: []*models.GroupServer{
		{Addr: valkey.Addr},
	}})
	m := &models.SlotMapping{Id: sid, GroupId: gid1}
	m.Action.State = models.ActionPending
	m.Action.TargetId = gid2
	contextUpdateSlotMapping(x, t, m)

	_, ok, err := t.SlotActionPrepare()
	assert.Must(x, err != nil)
	assert.Must(x, !ok)
	assert.Must(x, strings.Contains(err.Error(), `not a Valkey codis-server (server_name="redis")`))

	m = getSlotMapping(x, t, sid)
	assert.Must(x, m.Action.State == models.ActionPending)
}

func TestSlotAction(x *testing.T) {
	t := openTopom(x)
	defer t.Close()

	s := newFakeServer(x)
	defer s.Close()

	const sid = 100
	const gid = 200

	reset := func() {
		m := &models.SlotMapping{Id: sid}
		m.Action.State = models.ActionPending
		m.Action.TargetId = gid
		contextUpdateSlotMapping(x, t, m)
		g := &models.Group{Id: gid}
		g.Servers = []*models.GroupServer{
			&models.GroupServer{Addr: s.Addr},
		}
		contextUpdateGroup(x, t, g)
	}

	reset()

	prepareSlotAction(x, t, sid, true)
	exec1, err := t.newSlotActionExecutor(sid)
	assert.MustNoError(x, err)
	assert.Must(x, t.action.executor.Int64() != 0)
	assert.Must(x, exec1 != nil)
	exec1(0)
	assert.Must(x, t.action.executor.Int64() == 0)

	reset()

	prepareSlotAction(x, t, sid, true)
	g2 := getGroup(x, t, gid)
	g2.Promoting.State = models.ActionPrepared
	contextUpdateGroup(x, t, g2)
	exec2, err := t.newSlotActionExecutor(sid)
	assert.MustNoError(x, err)
	assert.Must(x, exec2 == nil)
	assert.Must(x, t.action.executor.Int64() == 0)

	reset()

	assert.MustNoError(x, t.ProcessSlotAction())
	m := getSlotMapping(x, t, sid)
	assert.Must(x, m.Action.State == models.ActionNothing)
	assert.Must(x, m.GroupId == gid)
}

func TestSlotActionExecutorSemiAsyncRedis8Response(x *testing.T) {
	t := openTopom(x)
	defer t.Close()

	const migrationRemaining = 5
	source := newFakeServerWithHandler(x, func(args []string) *redis.Resp {
		if args[0] != "SLOTSMGRTTAGSLOT-ASYNC" {
			return nil
		}
		return redis.NewArray([]*redis.Resp{
			redis.NewInt([]byte("1")),
			redis.NewInt([]byte(strconv.Itoa(migrationRemaining))),
		})
	})
	defer source.Close()

	target := newFakeServer(x)
	defer target.Close()

	const sid = 100
	const gid1 = 200
	const gid2 = 300

	contextUpdateGroup(x, t, &models.Group{Id: gid1, Servers: []*models.GroupServer{
		&models.GroupServer{Addr: source.Addr},
	}})
	contextUpdateGroup(x, t, &models.Group{Id: gid2, Servers: []*models.GroupServer{
		&models.GroupServer{Addr: target.Addr},
	}})
	m := &models.SlotMapping{Id: sid, GroupId: gid1}
	m.Action.State = models.ActionMigrating
	m.Action.TargetId = gid2
	contextUpdateSlotMapping(x, t, m)

	exec, err := t.newSlotActionExecutor(sid)
	assert.MustNoError(x, err)
	assert.Must(x, exec != nil)
	remains, nextdb, err := exec(0)
	assert.MustNoError(x, err)
	assert.Must(x, remains == migrationRemaining)
	assert.Must(x, nextdb == 0)
}

// TestSlotActionMigratingRechecksAdmissionAfterRestart covers the recovery path:
// an ActionMigrating task persisted before a dashboard restart is never picked up
// by SlotActionPrepareFilter, so newSlotActionExecutor must re-run the shared
// D12 admission check before it hands out a SLOTSMGRT executor. A source or
// target that stopped being a Valkey codis-server fails the task with the same
// slot-[%d] rejected error and no migration command reaches either server.
func TestSlotActionMigratingRechecksAdmissionAfterRestart(x *testing.T) {
	const sid = 100
	const gid1 = 200
	const gid2 = 300

	recordServer := func(t *testing.T, serverName string) (*fakeServer, func() []string) {
		t.Helper()
		var mu sync.Mutex
		var cmds []string
		s := newFakeServerWithHandler(t, func(args []string) *redis.Resp {
			cmd := strings.ToUpper(args[0])
			mu.Lock()
			cmds = append(cmds, cmd)
			mu.Unlock()
			if cmd == "INFO" {
				return redis.NewBulkBytes([]byte("# Server\r\nserver_name:" + serverName + "\r\n"))
			}
			return nil
		})
		return s, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), cmds...)
		}
	}

	sentMigration := func(cmds []string) bool {
		for _, c := range cmds {
			if strings.HasPrefix(c, "SLOTSMGRT") {
				return true
			}
		}
		return false
	}

	// seed persists groups and the ActionMigrating slot into a coordinator
	// namespace, then opens a fresh Topom over the same namespace, which is what
	// a dashboard restart does.
	restart := func(t *testing.T, src, dst *fakeServer) *Topom {
		state := modelstest.NewState()
		first, err := New(state.NewClient(), config)
		assert.MustNoError(t, err)
		assert.MustNoError(t, first.Start(false))

		contextUpdateGroup(t, first, &models.Group{Id: gid1, Servers: []*models.GroupServer{
			{Addr: src.Addr},
		}})
		contextUpdateGroup(t, first, &models.Group{Id: gid2, Servers: []*models.GroupServer{
			{Addr: dst.Addr},
		}})
		m := &models.SlotMapping{Id: sid, GroupId: gid1}
		m.Action.State = models.ActionMigrating
		m.Action.TargetId = gid2
		contextUpdateSlotMapping(t, first, m)

		assert.MustNoError(t, first.Close())

		restarted, err := New(state.NewClient(), config)
		assert.MustNoError(t, err)
		assert.MustNoError(t, restarted.Start(false))
		t.Cleanup(func() { _ = restarted.Close() })
		return restarted
	}

	x.Run("source fails after restart", func(t *testing.T) {
		src, srcCmds := recordServer(t, "redis")
		defer src.Close()
		dst, dstCmds := recordServer(t, "valkey")
		defer dst.Close()

		s := restart(t, src, dst)
		exec, err := s.newSlotActionExecutor(sid)
		assert.Must(t, exec == nil)
		assert.Must(t, err != nil)
		assert.Must(t, strings.Contains(err.Error(), "slot-[100] rejected:"))
		assert.Must(t, strings.Contains(err.Error(), `server_name="redis"`))
		assert.Must(t, !sentMigration(srcCmds()))
		assert.Must(t, !sentMigration(dstCmds()))
		assert.Must(t, s.action.executor.Int64() == 0)
	})

	x.Run("target fails after restart", func(t *testing.T) {
		src, srcCmds := recordServer(t, "valkey")
		defer src.Close()
		dst, dstCmds := recordServer(t, "redis")
		defer dst.Close()

		s := restart(t, src, dst)
		exec, err := s.newSlotActionExecutor(sid)
		assert.Must(t, exec == nil)
		assert.Must(t, err != nil)
		assert.Must(t, strings.Contains(err.Error(), "slot-[100] rejected:"))
		assert.Must(t, strings.Contains(err.Error(), `server_name="redis"`))
		// The source passed admission (INFO + SLOTSINFO), but no migration
		// command may follow once the target is rejected.
		assert.Must(t, !sentMigration(srcCmds()))
		assert.Must(t, !sentMigration(dstCmds()))
		assert.Must(t, s.action.executor.Int64() == 0)
	})

	x.Run("positive resumed migration", func(t *testing.T) {
		src, _ := recordServer(t, "valkey")
		defer src.Close()
		dst, _ := recordServer(t, "valkey")
		defer dst.Close()

		s := restart(t, src, dst)
		exec, err := s.newSlotActionExecutor(sid)
		assert.MustNoError(t, err)
		assert.Must(t, exec != nil)
		assert.Must(t, s.action.executor.Int64() > 0)
	})
}

func TestSyncAction(x *testing.T) {
	t := openTopom(x)
	defer t.Close()

	s := newFakeServer(x)
	defer s.Close()

	const gid = 200
	const server1 = "server1:port"
	server2 := s.Addr

	reset := func() {
		g := &models.Group{Id: gid}
		g.Servers = []*models.GroupServer{
			&models.GroupServer{Addr: server1},
			&models.GroupServer{Addr: server2},
		}
		contextUpdateGroup(x, t, g)
	}

	reset()

	assert.MustNoError(x, t.SyncCreateAction(server2))
	assert.Must(x, t.SyncCreateAction(server2) != nil)
	g1 := getGroup(x, t, gid)
	assert.Must(x, len(g1.Servers) == 2)
	assert.Must(x, g1.Servers[1].Action.State == models.ActionPending)
	assert.MustNoError(x, t.SyncRemoveAction(server2))
	assert.Must(x, t.SyncRemoveAction(server1) != nil)

	reset()

	assert.MustNoError(x, t.SyncCreateAction(server2))
	addr2, err := t.SyncActionPrepare()
	assert.MustNoError(x, err)
	assert.Must(x, addr2 == server2)
	g2 := getGroup(x, t, gid)
	assert.Must(x, len(g2.Servers) == 2)
	assert.Must(x, g2.Servers[1].Action.State == models.ActionSyncing)

	reset()

	assert.MustNoError(x, t.SyncCreateAction(server2))
	exec3, err := t.newSyncActionExecutor(server2)
	assert.MustNoError(x, err)
	assert.Must(x, exec3 == nil)

	addr3, err := t.SyncActionPrepare()
	assert.MustNoError(x, err)
	assert.Must(x, addr3 == server2)

	exec4, err := t.newSyncActionExecutor(addr3)
	assert.MustNoError(x, err)
	assert.Must(x, exec4 != nil)
	assert.MustNoError(x, t.SyncActionComplete(server2, true))
	assert.MustNoError(x, t.SyncRemoveAction(server2))

	g3 := getGroup(x, t, gid)
	assert.Must(x, len(g3.Servers) == 2)
	assert.Must(x, g3.Servers[1].Action.State == models.ActionNothing)
}
