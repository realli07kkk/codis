package proto

import (
	"encoding"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

type writer interface {
	io.Writer
	io.ByteWriter
	// WriteString implement io.StringWriter.
	WriteString(s string) (n int, err error)
}

type Writer struct {
	writer

	lenBuf []byte
	numBuf []byte
}

func NewWriter(wr writer) *Writer {
	return &Writer{
		writer: wr,

		lenBuf: make([]byte, 64),
		numBuf: make([]byte, 64),
	}
}

func (w *Writer) WriteArgs(args []interface{}) error {
	if err := w.WriteByte(RespArray); err != nil {
		return err
	}

	if _, err := w.writeLen(len(args)); err != nil {
		return err
	}

	for _, arg := range args {
		if err := w.WriteArg(arg); err != nil {
			return err
		}
	}

	return nil
}

// WriteStringSlice writes argv as a RESP array of bulk strings directly into the
// underlying writer. For a []string it produces exactly the same bytes as
// WriteArgs with the same arguments, but without the intermediate
// []interface{}, bytes.Buffer and proto.Writer allocations.
//
// It returns the number of bytes written before the first error.
func (w *Writer) WriteStringSlice(argv []string) (int64, error) {
	var total int64

	if err := w.WriteByte(RespArray); err != nil {
		return total, err
	}
	total++

	n, err := w.writeLen(len(argv))
	total += int64(n)
	if err != nil {
		return total, err
	}

	for _, arg := range argv {
		if err := w.WriteByte(RespString); err != nil {
			return total, err
		}
		total++

		n, err := w.writeLen(len(arg))
		total += int64(n)
		if err != nil {
			return total, err
		}

		n, err = w.WriteString(arg)
		total += int64(n)
		if err != nil {
			return total, err
		}

		n, err = w.crlf()
		total += int64(n)
		if err != nil {
			return total, err
		}
	}

	return total, nil
}

// AppendStringSlice appends the RESP array encoding of argv to dst and returns
// the extended slice. The bytes are identical to what WriteStringSlice writes.
func AppendStringSlice(dst []byte, argv []string) []byte {
	dst = append(dst, RespArray)
	dst = appendDecimal(dst, len(argv))
	dst = append(dst, '\r', '\n')
	for _, arg := range argv {
		dst = append(dst, RespString)
		dst = appendDecimal(dst, len(arg))
		dst = append(dst, '\r', '\n')
		dst = append(dst, arg...)
		dst = append(dst, '\r', '\n')
	}
	return dst
}

// StringSliceSize returns the exact number of bytes WriteStringSlice writes for
// argv, so callers such as Entry.Serialize can size a single allocation.
func StringSliceSize(argv []string) int {
	size := 1 + decimalLen(len(argv)) + 2
	for _, arg := range argv {
		size += 1 + decimalLen(len(arg)) + 2 + len(arg) + 2
	}
	return size
}

func appendDecimal(dst []byte, n int) []byte {
	var buf [20]byte
	return append(dst, strconv.AppendUint(buf[:0], uint64(n), 10)...)
}

func decimalLen(n int) int {
	if n <= 0 {
		return 1
	}
	l := 0
	for ; n > 0; n /= 10 {
		l++
	}
	return l
}

func (w *Writer) writeLen(n int) (int, error) {
	w.lenBuf = strconv.AppendUint(w.lenBuf[:0], uint64(n), 10)
	w.lenBuf = append(w.lenBuf, '\r', '\n')
	return w.Write(w.lenBuf)
}

func (w *Writer) WriteArg(v interface{}) error {
	switch v := v.(type) {
	case nil:
		return w.string("")
	case string:
		return w.string(v)
	case []byte:
		return w.bytes(v)
	case int:
		return w.int(int64(v))
	case int8:
		return w.int(int64(v))
	case int16:
		return w.int(int64(v))
	case int32:
		return w.int(int64(v))
	case int64:
		return w.int(v)
	case uint:
		return w.uint(uint64(v))
	case uint8:
		return w.uint(uint64(v))
	case uint16:
		return w.uint(uint64(v))
	case uint32:
		return w.uint(uint64(v))
	case uint64:
		return w.uint(v)
	case float32:
		return w.float(float64(v))
	case float64:
		return w.float(v)
	case bool:
		if v {
			return w.int(1)
		}
		return w.int(0)
	case time.Time:
		w.numBuf = v.AppendFormat(w.numBuf[:0], time.RFC3339Nano)
		return w.bytes(w.numBuf)
	case time.Duration:
		return w.int(v.Nanoseconds())
	case encoding.BinaryMarshaler:
		b, err := v.MarshalBinary()
		if err != nil {
			return err
		}
		return w.bytes(b)
	case net.IP:
		return w.bytes(v)
	default:
		return fmt.Errorf(
			"redis: can't marshal %T (implement encoding.BinaryMarshaler)", v)
	}
}

func (w *Writer) bytes(b []byte) error {
	if err := w.WriteByte(RespString); err != nil {
		return err
	}

	if _, err := w.writeLen(len(b)); err != nil {
		return err
	}

	if _, err := w.Write(b); err != nil {
		return err
	}

	_, err := w.crlf()
	return err
}

func (w *Writer) string(s string) error {
	return w.bytes(stringToBytes(s))
}

func (w *Writer) uint(n uint64) error {
	w.numBuf = strconv.AppendUint(w.numBuf[:0], n, 10)
	return w.bytes(w.numBuf)
}

func (w *Writer) int(n int64) error {
	w.numBuf = strconv.AppendInt(w.numBuf[:0], n, 10)
	return w.bytes(w.numBuf)
}

func (w *Writer) float(f float64) error {
	w.numBuf = strconv.AppendFloat(w.numBuf[:0], f, 'f', -1, 64)
	return w.bytes(w.numBuf)
}

func (w *Writer) crlf() (int, error) {
	if err := w.WriteByte('\r'); err != nil {
		return 0, err
	}
	if err := w.WriteByte('\n'); err != nil {
		return 1, err
	}
	return 2, nil
}
