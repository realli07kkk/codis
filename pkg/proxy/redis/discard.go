package redis

import (
	"bufio"
	"fmt"
)

// DiscardReply 消费一条完整 RESP2 响应，只保留顶层类型和有限长度的错误摘要。
// 数组通过待消费元素数展开，嵌套深度和返回值大小不影响栈与缓冲区大小。
func (d *Decoder) DiscardReply(errorLimit int) (RespType, []byte, error) {
	if d.Err != nil {
		return 0, nil, ErrFailedDecoder
	}
	var root RespType
	var summary []byte
	for remaining := int64(1); remaining > 0; remaining-- {
		b, err := d.br.ReadByte()
		if err != nil {
			d.Err = err
			break
		}
		typ := RespType(b)
		if root == 0 {
			root = typ
			if root == TypeError {
				summary, d.Err = d.discardLine(max(0, errorLimit))
				break
			}
		}
		switch typ {
		case TypeString, TypeError, TypeInt:
			_, d.Err = d.discardLine(0)
		case TypeBulkBytes:
			d.Err = d.discardBulk()
		case TypeArray:
			var count int64
			count, d.Err = d.decodeInt()
			if d.Err == nil && (count < -1 || count > MaxArrayLen) {
				d.Err = ErrBadArrayLen
			}
			remaining += max(count, 0)
		default:
			d.Err = fmt.Errorf("bad resp type %s", typ)
		}
		if d.Err != nil {
			break
		}
	}
	if d.Err != nil {
		return 0, nil, d.Err
	}
	return root, summary, nil
}

func (d *Decoder) discardBulk() error {
	n, err := d.decodeInt()
	if err != nil || n == -1 {
		return err
	}
	if n < 0 || n > MaxBulkBytesLen {
		return ErrBadBulkBytesLen
	}
	if err := d.br.Discard(int(n)); err != nil {
		return err
	}
	for _, want := range []byte{'\r', '\n'} {
		got, err := d.br.ReadByte()
		if err != nil {
			return err
		}
		if got != want {
			return ErrBadCRLFEnd
		}
	}
	return nil
}

func (d *Decoder) discardLine(limit int) ([]byte, error) {
	var prefix []byte
	var last byte
	var size int
	for {
		chunk, err := d.br.ReadSlice('\n')
		size += len(chunk)
		prefix = append(prefix, chunk[:min(len(chunk), limit-len(prefix))]...)
		switch err {
		case bufio.ErrBufferFull:
			last = chunk[len(chunk)-1]
		case nil:
			if len(chunk) >= 2 {
				last = chunk[len(chunk)-2]
			}
			if size < 2 || last != '\r' {
				return nil, ErrBadCRLFEnd
			}
			return prefix[:min(len(prefix), size-2)], nil
		default:
			return nil, err
		}
	}
}
