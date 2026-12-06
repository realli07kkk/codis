package reader

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/entry"
)

// TestSyncStandaloneReaderStatConcurrent updates the reader stat from the
// receive/send goroutines while the status goroutine and the replconf-ack
// goroutine read it, exactly like syncStandaloneReader does at runtime. Run
// with -race: it fails if the statMu synchronization is removed.
func TestSyncStandaloneReaderStatConcurrent(t *testing.T) {
	r := new(syncStandaloneReader)
	r.ch = make(chan *entry.Entry, 1024)
	r.stat.Status = kHandShake

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// receiveAOF()/sendRDB()/sendAOF() writers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			r.updateStat(func(s *syncStandaloneReaderStat) {
				s.AofReceivedBytes++
				s.AofReceivedOffset++
				s.AofSentOffset++
				s.RdbSentBytes++
				s.Status = kSyncAof
			})
		}
	}()

	// sendReplconfAck() read.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = r.snapshotStat().AofReceivedOffset
		}
	}()

	// status.Init() ticker readers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = r.Status()
			_ = r.StatusString()
			_ = r.StatusConsistent()
		}
	}()

	time.Sleep(100 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// TestSyncStandaloneReaderStatusJSON pins the status-port JSON contract: the
// synchronization added around stat must not change the serialized shape.
func TestSyncStandaloneReaderStatusJSON(t *testing.T) {
	r := new(syncStandaloneReader)
	r.ch = make(chan *entry.Entry, 1024)
	r.stat = syncStandaloneReaderStat{
		Name:              "reader_127.0.0.1_6379",
		Address:           "127.0.0.1:6379",
		Dir:               "/tmp/x",
		Status:            kSyncAof,
		RdbFileSizeBytes:  100,
		RdbReceivedBytes:  50,
		RdbSentBytes:      40,
		AofReceivedOffset: 10,
		AofSentOffset:     5,
		AofReceivedBytes:  200,
	}

	got, err := json.Marshal(r.Status())
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	want := `{"name":"reader_127.0.0.1_6379","address":"127.0.0.1:6379","dir":"/tmp/x","status":"syncing aof",` +
		`"rdb_file_size_bytes":100,"rdb_file_size_human":"100 B","rdb_received_bytes":50,"rdb_received_human":"50 B",` +
		`"rdb_sent_bytes":40,"rdb_sent_human":"40 B","aof_received_offset":10,"aof_sent_offset":5,` +
		`"aof_received_bytes":200,"aof_received_human":"200 B",` +
		`"rdb_streaming":false,"rdb_stream_fallback":false}`
	if string(got) != want {
		t.Fatalf("status JSON changed:\n got: %s\nwant: %s", got, want)
	}
}
