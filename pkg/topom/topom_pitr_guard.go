package topom

import (
	stdcontext "context"
	stderrors "errors"
	"io"
	"net"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/redis"
)

// 维护标记与组成员一起持久化，Dashboard 重启也不能恢复自动升主。
func (d *topomPitrDeps) checkMaintenance(parent stdcontext.Context, job *PitrJob, reserve bool) error {
	if !localPitrAddress(parent, job.ServerAddr) {
		return errors.New("cannot verify PITR process on a remote host")
	}
	if err := parent.Err(); err != nil {
		return err
	}
	s := d.topom
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}
	if err := ctx.checkProxyRouting(); err != nil {
		return err
	}
	gid := job.GroupID
	if err := s.checkGroupAvailable(gid); err != nil {
		return err
	}
	if job.ID == "" || ctx.getGroupMaster(gid) != job.ServerAddr || ctx.isGroupPromoting(gid) || len(ctx.sentinel.Servers) > 0 || len(s.pendingSlots) > 0 {
		return errors.New("PITR requires a stable group without Sentinel or pending dispatch")
	}
	for _, m := range ctx.getSlotMappingsByGroupId(gid) {
		if m.Action.State != models.ActionNothing {
			return errors.New("PITR conflicts with slot migration")
		}
	}
	g := ctx.group[gid]
	members := make([]string, 0, len(g.Servers))
	for _, x := range g.Servers {
		if x.Action.State == models.ActionPending || x.Action.State == models.ActionSyncing {
			return errors.New("PITR conflicts with replication action")
		}
		members = append(members, x.Addr)
	}
	// 第一次只读取成员和版本。文件检查期间释放拓扑锁，进入维护前重新核对。
	if !reserve {
		d.members, d.version = members, s.groupOps[gid].version
		return nil
	}
	if d.version != s.groupOps[gid].version || !slices.Equal(d.members, members) {
		return errors.New("PITR group changed during preflight")
	}
	if err := parent.Err(); err != nil {
		return err
	}
	defer s.dirtyGroupCache(gid)
	g.PitrJobID = job.ID
	if err := s.storeUpdateGroup(g); err != nil {
		return err
	}
	d.version = s.groupOps[gid].version
	return s.resyncSlotMappingsByGroupId(ctx, gid)
}

func (s *Topom) endPitrMaintenance(id string, orphan bool) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}
	for gid, g := range ctx.group {
		if id == "" || g.PitrJobID != id {
			continue
		}
		defer s.dirtyGroupCache(gid)
		g.PitrJobID = ""
		if err := s.resyncSlotMappingsByGroupId(ctx, gid); err != nil {
			g.PitrJobID = id
			_ = s.resyncSlotMappingsByGroupId(ctx, gid)
			return err
		}
		if err := s.storeUpdateGroup(g); err != nil {
			g.PitrJobID = id
			_ = s.resyncSlotMappingsByGroupId(ctx, gid)
			return err
		}
		return nil
	}
	if orphan {
		return errors.Errorf("pitr job %s not found", id)
	}
	return nil
}

func (d *topomPitrDeps) verifyGroup(job *PitrJob) error {
	s := d.topom
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}
	g := ctx.group[job.GroupID]
	if g == nil || g.PitrJobID != job.ID || ctx.getGroupMaster(g.Id) != job.ServerAddr || s.groupOps[g.Id].version != d.version ||
		ctx.isGroupPromoting(g.Id) || len(ctx.sentinel.Servers) != 0 || len(g.Servers) != len(d.members) {
		return errors.New("PITR group changed, aborting recovery")
	}
	for i, x := range g.Servers {
		if x.Addr != d.members[i] {
			return errors.New("PITR membership changed")
		}
	}
	return nil
}

func localPitrAddress(ctx stdcontext.Context, addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		return false
	}
	local, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, ip := range ips {
		if ip.IP.IsLoopback() {
			continue
		}
		if !slices.ContainsFunc(local, func(a net.Addr) bool {
			n, ok := a.(*net.IPNet)
			return ok && n.IP.Equal(ip.IP)
		}) {
			return false
		}
	}
	return true
}

func (d *topomPitrDeps) Shutdown(ctx stdcontext.Context, addr string) error {
	if !localPitrAddress(ctx, addr) {
		return errors.New("cannot verify PITR process on a remote host")
	}
	err := d.withClient(addr, func(c *redis.Client) error {
		info, err := c.InfoOnly()
		if err != nil {
			return err
		}
		pid, err := strconv.Atoi(info["process_id"])
		if err != nil || pid <= 0 || syscall.Kill(pid, 0) != nil || info["role"] != "master" {
			return errors.New("cannot verify local PITR master process")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		d.pid = pid
		_, err = c.Do("SHUTDOWN", "NOSAVE")
		return err
	})
	if err != nil && !stderrors.Is(err, io.EOF) {
		return errors.Errorf("shutdown failed: %w", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		err = d.verifyStopped(ctx, addr)
		if err == nil || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// 连接失败本身不能证明进程已经停止。还要排除进程管理器自动重启的情况。
func (d *topomPitrDeps) verifyStopped(ctx stdcontext.Context, addr string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.pid <= 0 || !stderrors.Is(syscall.Kill(d.pid, 0), syscall.ESRCH) {
		return errors.New("PITR process exit unconfirmed")
	}
	dialer := net.Dialer{Timeout: 300 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if conn != nil {
		conn.Close()
	}
	if !stderrors.Is(err, syscall.ECONNREFUSED) {
		return errors.New("PITR listener stop unconfirmed")
	}
	return nil
}
