package writer

import (
	"context"
	"sync"

	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/log"
	"github.com/CodisLabs/codis/pkg/shake/utils"
)

const KeySlots = 16384

type RedisClusterWriter struct {
	addresses []string
	writers   []Writer
	router    [KeySlots]Writer
	ch        chan *entry.Entry
	chWg      sync.WaitGroup
}

func NewRedisClusterWriter(ctx context.Context, opts *RedisWriterOptions) Writer {
	addresses, slots := utils.GetRedisClusterNodes(ctx, opts.Address, opts.Username, opts.Password, opts.Tls, opts.TlsConfig, false)
	return NewRedisClusterWriterWithNodes(ctx, opts, addresses, slots)
}

// 使用已经校验过的同一份拓扑，避免二次发现时写到其他实例。
func NewRedisClusterWriterWithNodes(ctx context.Context, opts *RedisWriterOptions, addresses []string, slots [][]int) Writer {
	rw := new(RedisClusterWriter)
	rw.loadClusterNodes(ctx, opts, addresses, slots)
	rw.ch = make(chan *entry.Entry, 1024)
	log.Infof("redisClusterWriter connected to redis cluster successful. addresses=%v", rw.addresses)
	return rw
}

func (r *RedisClusterWriter) Close() {
	r.chWg.Wait()
	close(r.ch)
	for _, writer := range r.writers {
		writer.Close()
	}
}

func (r *RedisClusterWriter) loadClusterNodes(ctx context.Context, opts *RedisWriterOptions, addresses []string, slots [][]int) {
	r.addresses = addresses
	for i, address := range addresses {
		theOpts := *opts
		theOpts.Address = address
		redisWriter := NewRedisStandaloneWriter(ctx, &theOpts)
		r.writers = append(r.writers, redisWriter)
		for _, s := range slots[i] {
			if r.router[s] != nil {
				log.Panicf("redisClusterWriter: slot %d already occupied", s)
			}
			r.router[s] = redisWriter
		}
	}

	for i := 0; i < KeySlots; i++ {
		if r.router[i] == nil {
			log.Panicf("redisClusterWriter: slot %d not occupied", i)
		}
	}
}

func (r *RedisClusterWriter) StartWrite(ctx context.Context) chan *entry.Entry {
	chs := make(map[string]chan *entry.Entry, len(r.writers))
	for _, w := range r.writers {
		stat := w.Status().(redisStandaloneWriterStat)
		chs[stat.Name] = w.StartWrite(ctx)
	}

	return nil
}

func (r *RedisClusterWriter) Write(entry *entry.Entry) {
	if len(entry.Slots) == 0 {
		Broadcast(r.writers, entry)
		return
	}
	lastSlot := -1
	for _, slot := range entry.Slots {
		if lastSlot == -1 {
			lastSlot = slot
		}
		if slot != lastSlot {
			log.Panicf("CROSSSLOT Keys in request don't hash to the same slot. cmd=%s", entry.CmdName)
		}
	}
	r.router[lastSlot].Write(entry)
}

func (r *RedisClusterWriter) Consistent() bool {
	for _, writer := range r.writers {
		if !writer.StatusConsistent() {
			return false
		}
	}
	return true
}

func (r *RedisClusterWriter) Status() interface{} {
	stat := make([]interface{}, 0, len(r.writers))
	for _, writer := range r.writers {
		stat = append(stat, writer.Status())
	}
	return stat
}

func (r *RedisClusterWriter) StatusString() string {
	return "[redis_cluster_writer] writing to redis cluster"
}

func (r *RedisClusterWriter) StatusConsistent() bool {
	for _, writer := range r.writers {
		if !writer.StatusConsistent() {
			return false
		}
	}
	return true
}
