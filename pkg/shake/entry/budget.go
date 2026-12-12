package entry

import "sync"

// Budget 对大载荷按字节反压。小命令仍由有界 channel 限制。
// 每个源分片独立持有额度，避免某个分片的增量阻塞其他分片的全量结束。
type Budget struct {
	cond        *sync.Cond
	used, limit int64
}

func NewBudget(limit int64) *Budget {
	if limit <= 0 {
		return nil
	}
	return &Budget{cond: sync.NewCond(new(sync.Mutex)), limit: limit}
}

func (b *Budget) Send(ch chan *Entry, e *Entry) {
	b.Reserve(e)
	ch <- e
}

// 从 reader 入队起持有，直到 writer 收到应答、被过滤或安全暂存。
// 超出预算的单个值可以独占预算，避免永远无法入队。
func (b *Budget) Reserve(e *Entry) {
	if b == nil || e.Barrier {
		return
	}
	var n int64
	for _, arg := range e.Argv {
		n += int64(len(arg))
	}
	for _, sub := range e.Transaction {
		for _, arg := range sub.Argv {
			n += int64(len(arg))
		}
	}
	if n < 4096 {
		return
	}
	b.cond.L.Lock()
	for b.used > 0 && n+b.used > b.limit {
		b.cond.Wait()
	}
	b.used += n
	b.cond.L.Unlock()
	e.Applied = func() {
		b.cond.L.Lock()
		b.used -= n
		b.cond.Broadcast()
		b.cond.L.Unlock()
	}
}

func (e *Entry) Acknowledge() {
	if e.Applied != nil {
		e.Applied()
	}
}
