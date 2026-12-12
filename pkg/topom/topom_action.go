// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
	"github.com/CodisLabs/codis/pkg/utils/redis"
	"github.com/CodisLabs/codis/pkg/utils/sync2"
)

func (s *Topom) ProcessSlotAction() error {
	for s.IsOnline() {
		var (
			marks = make(map[int]bool)
			plans = make(map[int]bool)
		)
		var accept = func(m *models.SlotMapping) bool {
			if marks[m.GroupId] || marks[m.Action.TargetId] {
				return false
			}
			if plans[m.Id] {
				return false
			}
			return true
		}
		var update = func(m *models.SlotMapping) bool {
			if m.GroupId != 0 {
				marks[m.GroupId] = true
			}
			marks[m.Action.TargetId] = true
			plans[m.Id] = true
			return true
		}
		var parallel = max(1, s.config.MigrationParallelSlots)
		for parallel > len(plans) {
			_, ok, err := s.SlotActionPrepareFilter(accept, update)
			if err != nil {
				return err
			} else if !ok {
				break
			}
		}
		if len(plans) == 0 {
			return nil
		}
		var fut sync2.Future
		for sid, _ := range plans {
			fut.Add()
			go func(sid int) {
				log.Warnf("slot-[%d] process action", sid)
				var err = s.processSlotAction(sid)
				if err != nil {
					status := fmt.Sprintf("[ERROR] Slot[%04d]: %s", sid, err)
					s.action.progress.status.Store(status)
				} else {
					s.action.progress.status.Store("")
				}
				fut.Done(strconv.Itoa(sid), err)
			}(sid)
		}
		for _, v := range fut.Wait() {
			if v != nil {
				return v.(error)
			}
		}
		time.Sleep(time.Millisecond * 10)
	}
	return nil
}

func (s *Topom) processSlotAction(sid int) error {
	var db int = 0
	for s.IsOnline() {
		// Entering the action builds the per-migration state (mapping, masters,
		// batch options, admission verdict). That is the only part that touches
		// Topom.mu, and the admission network I/O runs after it is released.
		m, err := s.newSlotActionMigration(sid)
		if err != nil {
			return err
		}
		if m == nil {
			if !s.sleepFor(time.Second) {
				return nil
			}
			continue
		}
		complete, err := m.run(&db)
		if err != nil && strings.Contains(err.Error(), unconfirmedTargetError) {
			err = m.suspend(db, err)
		}
		if complete && err == nil {
			err = s.SlotActionComplete(sid)
		}
		m.close()
		if err != nil || complete {
			return err
		}
	}
	return nil
}

// slotActionMigration is one entry into a slot migration. It carries everything
// a batch needs so the batch loop never takes Topom.mu: the source and target
// masters, the parsed method and options, and the topology snapshot the
// migration was entered against.
type slotActionMigration struct {
	s      *Topom
	sid    int
	from   string
	dest   string
	groups [2]int

	method int
	option *redis.MigrateSlotAsyncOption

	// topo is the published topology the action was entered against. The batch
	// loop stops as soon as a topology write publishes a different snapshot, so
	// the action is re-read (and the admission re-checked) instead of migrating
	// on a stale mapping.
	topo *topoSnapshot

	finished bool
	counted  bool
	closed   bool
}

// newSlotActionMigration enters the slot action once. It reads the mapping and
// captures every batch parameter under Topom.mu, then runs the D12 admission
// check (a cache hit issues no RPC) after the lock is released. It returns
// (nil, nil) when the action cannot run right now: the slot action is disabled,
// or one of the groups is promoting.
func (s *Topom) newSlotActionMigration(sid int) (*slotActionMigration, error) {
	var (
		from, dest string
		method     int
		option     *redis.MigrateSlotAsyncOption
		finished   bool
	)

	s.mu.Lock()
	ctx, err := s.newContext()
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}

	m, err := ctx.getSlotMapping(sid)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}

	if err := ctx.checkProxyRouting(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	switch m.Action.State {

	case models.ActionMigrating:

		if migrationSuspended(ctx, m) {
			s.mu.Unlock()
			return nil, errors.New(m.Action.Blocked)
		}
		if s.action.disabled.IsTrue() || s.checkGroupAvailable(m.GroupId) != nil || s.checkGroupAvailable(m.Action.TargetId) != nil {
			s.mu.Unlock()
			return nil, nil
		}
		if ctx.isGroupPromoting(m.GroupId) {
			s.mu.Unlock()
			return nil, nil
		}
		if ctx.isGroupPromoting(m.Action.TargetId) {
			s.mu.Unlock()
			return nil, nil
		}

		from = ctx.getGroupMaster(m.GroupId)
		dest = ctx.getGroupMaster(m.Action.TargetId)

		method, _ = models.ParseForwardMethod(s.config.MigrationMethod)
		if method == models.ForwardSemiAsync {
			option = &redis.MigrateSlotAsyncOption{
				MaxBulks: s.config.MigrationAsyncMaxBulks,
				MaxBytes: s.config.MigrationAsyncMaxBytes.AsInt(),
				NumKeys:  s.config.MigrationAsyncNumKeys,
				Timeout: min(time.Second*5,
					s.config.MigrationTimeout.Duration()),
			}
		}

	case models.ActionFinished:

		finished = true

	default:

		s.mu.Unlock()
		return nil, errors.Errorf("slot-[%d] action state is invalid", m.Id)

	}
	mig := &slotActionMigration{
		s: s, sid: sid, from: from, dest: dest,
		method: method, option: option, topo: s.topo.Load(), finished: finished,
		groups: [2]int{m.GroupId, m.Action.TargetId},
	}
	if !finished {
		for _, gid := range mig.groups {
			if gid != 0 {
				s.groupOps[gid].migrating.Add(1)
			}
		}
		s.action.executor.Incr()
		mig.counted = true
	}
	s.mu.Unlock()
	if !finished {
		if err := s.checkSlotActionServers(sid, from, dest, false); err != nil {
			mig.close()
			return nil, err
		}
	}
	return mig, nil
}

// close releases the executor accounting of this entry. It is idempotent so
// both the single-batch executor and the batch loop can defer it.
func (m *slotActionMigration) close() {
	if m.closed {
		return
	}
	m.closed = true
	if m.counted {
		for _, gid := range m.groups {
			if gid != 0 {
				m.s.groupOps[gid].migrating.Add(-1)
			}
		}
		m.s.action.executor.Decr()
	}
}

// cancelled reports whether the migration must stop this entry. It only reads
// atomics: the user's cancel switch, and the topology version, which changes on
// every committed topology write.
func (m *slotActionMigration) cancelled() bool {
	if m.s.action.disabled.IsTrue() {
		return true
	}
	return m.s.topo.Load() != m.topo
}

// run executes migration batches until the slot is drained, the action is
// cancelled, or a topology write invalidates the captured version. It holds the
// reused source connection for the whole loop and takes no Topom.mu.
func (m *slotActionMigration) run(db *int) (bool, error) {
	if m.finished {
		return true, nil
	}

	var c *redis.Client
	if m.from != "" {
		var err error
		c, err = m.s.action.redisp.GetClient(m.from)
		if err != nil {
			serverAdmission.invalidate(m.from)
			return false, err
		}
		defer m.s.action.redisp.PutClient(c)
	}

	for m.s.IsOnline() {
		if m.cancelled() {
			return false, nil
		}

		n, nextdb, err := m.exec(c, *db)
		if err != nil {
			serverAdmission.invalidate(m.from)
			return false, err
		}
		log.Debugf("slot-[%d] action executor %d", m.sid, n)

		if n == 0 && nextdb == -1 {
			return true, nil
		}
		status := fmt.Sprintf("[OK] Slot[%04d]@DB[%d]=%d", m.sid, *db, n)
		m.s.action.progress.status.Store(status)

		if us := m.s.GetSlotActionInterval(); us != 0 {
			time.Sleep(time.Microsecond * time.Duration(us))
		}
		*db = nextdb
	}
	return false, nil
}

// exec runs one migration batch, exactly like the historical executor body: it
// selects the database, issues the synchronous or semi-async migration command,
// and walks the keyspace to the next non-empty database once the current one is
// drained.
func (m *slotActionMigration) exec(c *redis.Client, db int) (int, int, error) {
	if m.from == "" {
		return 0, -1, nil
	}
	if err := c.Select(db); err != nil {
		return 0, -1, err
	}
	var do func() (int, error)

	switch m.method {
	case models.ForwardSync:
		do = func() (int, error) {
			return c.MigrateSlot(m.sid, m.dest)
		}
	case models.ForwardSemiAsync:
		do = func() (int, error) {
			return c.MigrateSlotAsync(m.sid, m.dest, m.option)
		}
	default:
		log.Panicf("unknown forward method %d", int(m.method))
	}

	n, err := do()
	if err != nil {
		return 0, -1, err
	} else if n != 0 {
		return n, db, nil
	}

	nextdb := -1
	keyspace, err := c.InfoKeySpace()
	if err != nil {
		return 0, -1, err
	}
	for i := range keyspace {
		if (nextdb == -1 || i < nextdb) && db < i {
			nextdb = i
		}
	}
	return 0, nextdb, nil
}

func (s *Topom) ProcessSyncAction() error {
	addr, err := s.SyncActionPrepare()
	if err != nil || addr == "" {
		return err
	}
	log.Warnf("sync-[%s] process action", addr)

	var generation syncGeneration
	exec, err := s.syncExecutor(addr, &generation)
	if err != nil || exec == nil {
		return err
	}
	err = exec()
	if err != nil {
		log.WarnErrorf(err, "sync %s failed", addr)
	}
	return s.completeSyncAction(addr, err != nil, &generation)
}

const unconfirmedTargetError = "unconfirmed migration must be retried with the original target"

func migrationSuspended(ctx *context, m *models.SlotMapping) bool {
	return m.Action.Blocked != "" && (m.Action.OriginalTarget == "" || m.Action.OriginalTarget != ctx.getGroupMaster(m.Action.TargetId))
}

// 不能向新主重放旧主未确认的补删。保留原始目的地，让其他槽继续调度。
func (m *slotActionMigration) suspend(db int, cause error) error {
	s := m.s
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}
	slot, err := ctx.getSlotMapping(m.sid)
	if err != nil {
		return err
	}
	if slot.Action.State != models.ActionMigrating || slot.GroupId != m.groups[0] || slot.Action.TargetId != m.groups[1] {
		return cause
	}
	_, target, _ := strings.Cut(cause.Error(), unconfirmedTargetError)
	next := *slot
	next.Action.OriginalTarget = strings.TrimSpace(target)
	next.Action.Blocked = fmt.Sprintf("slot %d DB %d destination %s: %s", m.sid, db, m.dest, cause)
	defer s.dirtySlotsCache(m.sid)
	if err := s.storeUpdateSlotMapping(&next); err != nil {
		return err
	}
	return errors.New(next.Action.Blocked)
}
