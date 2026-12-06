package reader

import (
	"context"
	"fmt"
	"sync"

	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/log"
	"github.com/CodisLabs/codis/pkg/shake/rdb"
	"github.com/CodisLabs/codis/pkg/shake/utils"

	"github.com/dustin/go-humanize"
)

type RdbReaderOptions struct {
	Filepath string `mapstructure:"filepath" default:""`
}

type rdbReader struct {
	ch chan *entry.Entry

	// stat is written by ParseRDB (via updateFunc) and read by the status
	// goroutine, so every access must hold statMu.
	statMu sync.Mutex
	stat   struct {
		Name          string `json:"name"`
		Status        string `json:"status"`
		Filepath      string `json:"filepath"`
		FileSizeBytes int64  `json:"file_size_bytes"`
		FileSizeHuman string `json:"file_size_human"`
		FileSentBytes int64  `json:"file_sent_bytes"`
		FileSentHuman string `json:"file_sent_human"`
		Percent       string `json:"percent"`
	}
}

func NewRDBReader(opts *RdbReaderOptions) Reader {
	absolutePath := utils.GetAbsPath(opts.Filepath)
	r := new(rdbReader)
	r.stat.Name = "rdb_reader"
	r.stat.Status = "init"
	r.stat.Filepath = absolutePath
	r.stat.FileSizeBytes = int64(utils.GetFileSize(absolutePath))
	r.stat.FileSizeHuman = humanize.Bytes(uint64(r.stat.FileSizeBytes))
	return r
}

func (r *rdbReader) StartRead(ctx context.Context) []chan *entry.Entry {
	log.Infof("[%s] start read", r.stat.Name)
	r.ch = make(chan *entry.Entry, 1024)
	updateFunc := func(offset int64) {
		r.statMu.Lock()
		r.stat.FileSentBytes = offset
		r.stat.FileSentHuman = humanize.Bytes(uint64(offset))
		r.stat.Percent = fmt.Sprintf("%.2f%%", float64(offset)/float64(r.stat.FileSizeBytes)*100)
		r.stat.Status = fmt.Sprintf("[%s] rdb file synced: %s", r.stat.Name, r.stat.Percent)
		r.statMu.Unlock()
	}
	rdbLoader := rdb.NewLoader(r.stat.Name, updateFunc, r.stat.Filepath, r.ch)

	go func() {
		_ = rdbLoader.ParseRDB(ctx)
		log.Infof("[%s] rdb file parse done", r.stat.Name)
		close(r.ch)
	}()

	return []chan *entry.Entry{r.ch}
}

func (r *rdbReader) Status() interface{} {
	r.statMu.Lock()
	s := r.stat
	r.statMu.Unlock()
	return s
}

func (r *rdbReader) StatusString() string {
	r.statMu.Lock()
	defer r.statMu.Unlock()
	return r.stat.Status
}

func (r *rdbReader) StatusConsistent() bool {
	r.statMu.Lock()
	defer r.statMu.Unlock()
	return r.stat.FileSentBytes == r.stat.FileSizeBytes
}
