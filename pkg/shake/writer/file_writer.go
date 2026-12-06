package writer

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type FileType string

const (
	AOF  FileType = "aof"
	CMD  FileType = "cmd"
	JSON FileType = "json"
)

var FileTypes = []FileType{CMD, AOF, JSON}

type FileWriterOptions struct {
	Filepath string `mapstructure:"filepath" default:""`
	FileType string `mapstructure:"type" default:"cmd"`
}

type fileWriterStat struct {
	EntryCount int64 `json:"entry_count"`
}

type fileWriter struct {
	fileType FileType
	path     string
	DbId     int
	ch       chan *entry.Entry
	chWg     sync.WaitGroup
	// EntryCount is updated with sync/atomic by processWrite.
	stat fileWriterStat
}

func (w *fileWriter) Write(e *entry.Entry) {
	w.ch <- e
}

func (w *fileWriter) Close() {
	close(w.ch)
	w.chWg.Wait()
}

func (w *fileWriter) Status() interface{} {
	return fileWriterStat{EntryCount: atomic.LoadInt64(&w.stat.EntryCount)}
}

func (w *fileWriter) StatusString() string {
	return fmt.Sprintf("exported entry count=%d", atomic.LoadInt64(&w.stat.EntryCount))
}

func (w *fileWriter) StatusConsistent() bool {
	return true
}

func NewFileWriter(ctx context.Context, opts *FileWriterOptions) Writer {
	absolutePath, err := filepath.Abs(opts.Filepath)
	if err != nil {
		log.Panicf("NewFileWriter path=[%s]: filepath.Abs error: %s", opts.Filepath, err.Error())
	}
	log.Infof("NewFileWriter absolute path=[%s],type=[%s]", absolutePath, opts.FileType)
	w := &fileWriter{
		fileType: FileType(opts.FileType),
		DbId:     0,
		path:     absolutePath,
		ch:       make(chan *entry.Entry),
	}
	w.stat.EntryCount = 0
	return w
}

func (w *fileWriter) StartWrite(ctx context.Context) (ch chan *entry.Entry) {
	w.chWg = sync.WaitGroup{}
	w.chWg.Add(1)
	go w.processWrite(ctx)
	return w.ch

}

func (w *fileWriter) processWrite(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	file, err := os.Create(w.path)
	if err != nil {
		log.Panicf("create file failed: %v", err)
		return
	}
	defer file.Close()
	writer := bufio.NewWriter(file)
	// ctxDone disables the cancellation case after the first signal, exactly
	// like writerLane.processWrite: a cancelled context must not discard queued
	// exports before the close, but it must also not busy-spin the select on the
	// already-closed channel until w.ch is closed. Setting it to nil leaves the
	// loop blocked on the ticker / w.ch, which is the zero-CPU path.
	ctxDone := ctx.Done()
	for {
		select {
		case <-ctxDone:
			ctxDone = nil
		case <-ticker.C:
			writer.Flush()
		case e, ok := <-w.ch:
			if !ok {
				w.chWg.Done()
				writer.Flush()
				return
			}
			// A K5 barrier entry is a writer-side control marker, not a
			// command: it must never be exported to a file nor counted.
			if e.Barrier {
				continue
			}
			atomic.AddInt64(&w.stat.EntryCount, 1)
			w.writeEntry(writer, e)
		}
	}
}

func (w *fileWriter) writeEntry(writer *bufio.Writer, e *entry.Entry) {
	// Defence in depth: the writer is never asked to export a control marker.
	if e.Barrier {
		return
	}
	switch w.fileType {
	case CMD:
		writer.WriteString(strings.Join(e.Argv, " ") + "\n")
	case AOF:
		writer.Write(e.Serialize())
	case JSON:
		// compute SerializeSize for json result
		e.Serialize()
		json, _ := json.Marshal(e)
		writer.Write(json)
		writer.WriteString("\n")
	}
}
