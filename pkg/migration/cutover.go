package migration

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/reader"
)

type replicationProgress interface {
	Progress() (string, int64, bool)
	SetCutoverOffset(int64)
}

// 停写后逐分片固定源端位置。目标的确认必须覆盖完整命令，不能以本地 AOF 预读位置为准。
func waitForCutover(s *Spec, src nodes, r reader.Reader) error {
	readers := []reader.Reader{r}
	if group, ok := r.(*staticClusterReader); ok {
		readers = group.readers
	}
	deadline := time.Now().Add(12 * time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	// 先固定所有源的位置，再等待。读副本时仍需追到对应主节点的停写位置。
	ends := make([]int64, len(readers))
	for i, rd := range readers {
		p := rd.(replicationProgress)
		replID, _, ready := p.Progress()
		if !ready {
			return fmt.Errorf("source %s snapshot not acknowledged", src.addresses[i])
		}
		c := connect(ctx, s.Source, src.primaries[i])
		if err := c.SetDeadline(deadline); err != nil {
			c.Close()
			return err
		}
		c.Send("INFO", "replication")
		reply, err := c.Receive()
		c.Close()
		if err != nil {
			return err
		}
		info, _ := reply.(string)
		key := "master_repl_offset"
		switch infoValue(info, "role") {
		case "master":
		case "slave", "replica":
			if src.primaries[i] != src.addresses[i] || infoValue(info, "master_link_status") != "up" {
				return fmt.Errorf("source %s primary changed or disconnected", src.primaries[i])
			}
			key = "slave_repl_offset"
		default:
			return fmt.Errorf("source %s replication role unavailable", src.primaries[i])
		}
		end, err := strconv.ParseInt(infoValue(info, key), 10, 64)
		if err != nil || end < 0 || replID == "" || infoValue(info, "master_replid") != replID {
			return fmt.Errorf("source %s replication history changed or unavailable", src.addresses[i])
		}
		p.SetCutoverOffset(end)
		ends[i] = end
	}
	for i, end := range ends {
		p := readers[i].(replicationProgress)
		for {
			_, applied, ready := p.Progress()
			if ready && applied >= end {
				break
			}
			if ctx.Err() != nil {
				return fmt.Errorf("source %s offset %d not acknowledged (applied %d)", src.addresses[i], end, applied)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return nil
}
