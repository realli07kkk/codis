package migration

import (
	"bufio"
	"context"
	"encoding/gob"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/log"
)

// 清库任务先落一份已过滤和转码的全量数据。每个源分片只读取到全量结束，
// 增量继续由 reader 按顺序暂存，所有源分片成功后才允许清空目标。
func stageSnapshot(ctx context.Context, pipes []commandPipeline, channels []chan *entry.Entry, dst nodes) error {
	files := make([]*os.File, len(channels))
	barriers := make([]*entry.Entry, len(channels))
	errs := make([]error, len(channels))
	var wg sync.WaitGroup
	defer func() {
		for _, f := range files {
			if f != nil {
				_ = f.Close()
			}
		}
	}()
	for i, ch := range channels {
		wg.Go(func() {
			f, err := os.CreateTemp(".", "snapshot-*")
			if err != nil {
				errs[i] = err
				return
			}
			files[i] = f
			// 避免进程异常退出后留下明文副本。
			if err = os.Remove(f.Name()); err != nil {
				errs[i] = err
				return
			}
			buf := bufio.NewWriterSize(f, 256<<10)
			enc := gob.NewEncoder(buf)
			for e := range ch {
				if ctx.Err() != nil {
					errs[i] = ctx.Err()
					return
				}
				if e.Barrier {
					barriers[i] = e
					break
				}
				ok, err := pipes[i].prepare(e, false)
				if err != nil {
					errs[i] = err
					return
				}
				if !ok {
					e.Acknowledge()
					continue
				}
				err = enc.Encode(e)
				e.Acknowledge()
				if err != nil {
					errs[i] = err
					return
				}
			}
			if !pipes[i].spec.OneShot() && barriers[i] == nil {
				errs[i] = fmt.Errorf("missing snapshot barrier")
				return
			}
			if err = buf.Flush(); err == nil {
				err = f.Sync()
			}
			if err == nil {
				_, err = f.Seek(0, io.SeekStart)
			}
			errs[i] = err
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	if err := verifySnapshot(ctx, pipes[0].spec.Target, dst, files); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	log.Warnf("all source snapshots ready, empty_db_before_sync enabled")
	pipes[0].w.Write(&entry.Entry{Argv: []string{"FLUSHALL"}, CmdName: "FLUSHALL"})
	replay := entry.NewBudget(256 << 20)
	for i, f := range files {
		dec := gob.NewDecoder(bufio.NewReaderSize(f, 256<<10))
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			var e entry.Entry
			if err := dec.Decode(&e); err == io.EOF {
				break
			} else if err != nil {
				return err
			}
			replay.Reserve(&e)
			pipes[i].write(&e)
		}
	}
	for i, b := range barriers {
		if b != nil {
			pipes[i].w.Write(b)
		}
	}
	return nil
}

// 清库之前，按实际目标节点和 DB 检查 ACL。DRYRUN 只看命令名、参数个数及 key，
// 不必再把整份 DUMP 和业务内容发到目标。分批收应答，检查完所有分片再开始清库。
func verifySnapshot(ctx context.Context, ep Endpoint, dst nodes, files []*os.File) error {
	type probe struct {
		c           *client.Redis
		db, pending int
	}
	probes := make([]probe, len(dst.addresses))
	user := ep.Username
	if user == "" || ep.Password == "" {
		user = "default"
	}
	flush := func(p *probe) error {
		if p.pending == 0 {
			return nil
		}
		p.c.Flush()
		for ; p.pending > 0; p.pending-- {
			reply, err := p.c.Receive()
			if err != nil || reply != "OK" {
				return fmt.Errorf("target %s ACL DRYRUN or SELECT failed for snapshot, refused FLUSHALL (db %d, err=%v)", p.c.Peer(), p.db, err)
			}
		}
		return nil
	}
	var router [16384]int
	for i, slots := range dst.slots {
		for _, slot := range slots {
			router[slot] = i
		}
	}
	for i, addr := range dst.addresses {
		if ep.Kind == EndpointStatic {
			for _, r := range ep.Shards[i].Slots {
				for slot := r.Start; slot <= r.End; slot++ {
					router[slot] = i
				}
			}
		}
		c := connect(ctx, ep, addr)
		defer c.Close()
		if infoValue(c.DoWithStringReply("INFO", "server"), "run_id") != dst.identities[i] {
			return fmt.Errorf("target %s changed during snapshot", addr)
		}
		if !dst.dryRun[i] {
			log.Warnf("target %s has no ACL DRYRUN, cannot precheck write permissions", addr)
			continue
		}
		probes[i].c = c
		c.Send("ACL", "DRYRUN", user, "FLUSHALL")
		if reply, err := c.Receive(); err != nil || reply != "OK" {
			return fmt.Errorf("target %s ACL DRYRUN FLUSHALL failed: %v", addr, err)
		}
	}
	hasKeys := false
	for _, f := range files {
		dec := gob.NewDecoder(bufio.NewReaderSize(f, 256<<10))
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			var e entry.Entry
			if err := dec.Decode(&e); err == io.EOF {
				break
			} else if err != nil {
				return err
			}
			selected := probes
			if len(e.Keys) > 0 {
				hasKeys = true
				var shard int
				switch ep.Kind {
				case EndpointCluster:
					shard = router[e.Slots[0]]
				case EndpointStatic:
					shard = router[CodisSlot(e.Keys[0])]
				}
				selected = probes[shard : shard+1]
			}
			args := append([]string{"ACL", "DRYRUN", user}, e.Argv...)
			if e.CmdName == "RESTORE" {
				args[6] = ""
			}
			for i := range selected {
				p := &selected[i]
				if p.c == nil {
					continue
				}
				if p.db != e.DbId {
					p.c.SendNoFlush("SELECT", strconv.Itoa(e.DbId))
					p.db = e.DbId
					p.pending++
				}
				p.c.SendStringsNoFlush(args)
				p.pending++
				if p.pending >= 256 {
					if err := flush(p); err != nil {
						return err
					}
				}
			}
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
	}
	if !hasKeys {
		return fmt.Errorf("refused FLUSHALL: snapshot contains no keys after filtering")
	}
	for i := range probes {
		if err := flush(&probes[i]); err != nil {
			return err
		}
	}
	return nil
}
