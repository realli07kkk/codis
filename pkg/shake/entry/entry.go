package entry

import (
	"strings"

	"github.com/CodisLabs/codis/pkg/shake/client/proto"
	"github.com/CodisLabs/codis/pkg/shake/commands"
)

type Entry struct {
	// 仅由单任务 worker 使用，控制字段不进入 RESP。
	Snapshot    bool     `json:"-"`
	Transaction []*Entry `json:"-"`
	Applied     func()   `json:"-"`
	DbId        int      // required
	Argv        []string // required

	CmdName    string
	Group      string
	Keys       []string
	KeyIndexes []int
	Slots      []int

	// Barrier marks a synchronization marker rather than a command to forward
	// (K5). It is a control marker, not a command: the worker pipeline forwards
	// it to the writer without parsing, filtering, Lua-transforming or counting
	// it, and the file writer never exports it. A multi-connection writer
	// drains every write lane of the target shard when it sees one, so
	// everything enqueued before the marker is applied before anything enqueued
	// after it. The JSON tag keeps the exported representation unchanged.
	Barrier bool `json:"-"`

	// KeepAlive marks the periodic no-key PING the worker sends to keep the
	// target connection healthy (K5). Without it a key-less command would take
	// the global-command barrier path and drain every lane of every target
	// shard. The writer instead round-robins it over the lanes, which keeps
	// every connection warm while preserving all real ordering guarantees
	// because it carries no data. The JSON tag keeps it out of the exported
	// representation.
	KeepAlive bool `json:"-"`

	// SerializedSize is the byte length of the last payload produced by
	// Serialize. It is a single-owner scratch field: only the file export path
	// (one goroutine per entry) may rely on it, and its value is part of the
	// JSON export. It must never be written on the write hot path: a key-less
	// command is broadcast to every target shard, so the same Entry pointer is
	// touched by several writer goroutines at once (see writer.writerLane,
	// which carries the serialized size in the reply slot instead).
	SerializedSize int64
}

func NewEntry() *Entry {
	e := new(Entry)
	return e
}

// BarrierCmdName is the placeholder command carried by a barrier entry. The
// worker pipeline forwards a Barrier entry straight to the writer, so the argv
// only exists to keep the entry well formed; the writer recognises Barrier and
// never sends it to the target.
const BarrierCmdName = "PING"

// NewBarrierEntry builds the phase-boundary marker the sync reader emits
// between the RDB snapshot and the incremental AOF replay. It keeps DbId (the
// last snapshot database) so database-scoped filters treat the marker like the
// data around it.
func NewBarrierEntry(dbId int) *Entry {
	return &Entry{
		DbId:    dbId,
		Argv:    []string{BarrierCmdName},
		CmdName: BarrierCmdName,
		Group:   "connection",
		Barrier: true,
	}
}

// NewKeepAliveEntry builds the periodic no-key PING the worker sends to keep
// the target connection alive. KeepAlive tells the writer to round-robin it
// over the lanes instead of taking the global-command barrier (which would
// drain every lane of every target shard once per second).
func NewKeepAliveEntry() *Entry {
	return &Entry{
		Argv:      []string{BarrierCmdName},
		CmdName:   BarrierCmdName,
		Group:     "connection",
		KeepAlive: true,
	}
}

func (e *Entry) String() string {
	str := strings.Join(e.Argv, " ")
	if len(str) > 100 {
		str = str[:100] + "..."
	}
	return str
}

// Serialize encodes Argv as a RESP array into a freshly allocated slice. The
// buffer is sized exactly, so the whole payload costs one allocation instead of
// the previous bytes.Buffer + proto.Writer + []interface{} triple allocation.
// It records the length in SerializedSize for the JSON file export; that field
// is only ever written here, on the single-goroutine file export path, never on
// the multi-shard write hot path (see WriteTo).
func (e *Entry) Serialize() []byte {
	buf := make([]byte, 0, proto.StringSliceSize(e.Argv))
	buf = proto.AppendStringSlice(buf, e.Argv)
	e.SerializedSize = int64(len(buf))
	return buf
}

// WriteTo encodes Argv as a RESP array directly into w (normally the
// proto.Writer wrapping the connection's bufio.Writer) without allocating. The
// wire bytes are identical to Serialize.
//
// WriteTo returns the byte count to the caller and leaves the Entry untouched:
// the writer needs the size before the bytes are written, but it must travel
// with the reply slot (writer.pendingReply) rather than be stored on the shared
// Entry. A key-less entry is broadcast to every target shard, so several lanes
// write the same Entry concurrently; a field write here would race with the
// reply goroutines that read it. Nothing else may set SerializedSize on the hot
// path either.
func (e *Entry) WriteTo(w *proto.Writer) (int64, error) {
	return w.WriteStringSlice(e.Argv)
}

// Parse decodes the command metadata and computes the Redis Cluster CRC16 slot
// of every key. Use it only when something downstream reads Slots; otherwise
// ParseWithoutSlots avoids the per-key hash work.
func (e *Entry) Parse() {
	e.ParseWithoutSlots()
	e.ComputeSlots()
}

// ParseWithoutSlots decodes CmdName, Group, Keys and KeyIndexes but leaves
// Slots untouched. The filter (allow_db / block_command / key patterns), the
// status counters and the Codis static writer route on this metadata only, so
// targets that never read Slots (standalone, or Codis routing via CodisSlot)
// can skip the CRC16 pass entirely.
func (e *Entry) ParseWithoutSlots() {
	e.CmdName, e.Group, e.Keys, e.KeyIndexes = commands.CalcKeys(e.Argv)
}

// ComputeSlots fills Slots with the Redis Cluster CRC16 slot of every key. It
// is the second half of Parse and must run whenever a consumer reads Slots:
// the native cluster writer (routing), the slot filters (allow_slot /
// block_slot) and a Lua function (the SLOTS global).
func (e *Entry) ComputeSlots() {
	e.Slots = commands.CalcSlots(e.Keys)
}
