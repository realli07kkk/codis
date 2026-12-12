package writer

import (
	"sync/atomic"

	"github.com/CodisLabs/codis/pkg/shake/entry"
)

// Broadcast 等所有目标分片都经过同一屏障才推进源分片的确认位置。
func Broadcast(writers []Writer, e *entry.Entry) {
	if e.Applied != nil {
		var left atomic.Int64
		left.Store(int64(len(writers)))
		applied := e.Applied
		copy := *e
		copy.Applied = func() {
			if left.Add(-1) == 0 {
				applied()
			}
		}
		e = &copy
	}
	for _, w := range writers {
		w.Write(e)
	}
}
