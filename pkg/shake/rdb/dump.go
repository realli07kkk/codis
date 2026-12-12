package rdb

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strconv"

	"github.com/CodisLabs/codis/pkg/shake/rdb/structure"
	"github.com/CodisLabs/codis/pkg/shake/rdb/types"
	"github.com/CodisLabs/codis/pkg/shake/utils"
)

func makeDump(typ byte, value []byte, version uint16) string {
	b := make([]byte, 1, len(value)+11)
	b[0] = typ
	b = append(b, value...)
	b = binary.LittleEndian.AppendUint16(b, version)
	return string(binary.LittleEndian.AppendUint64(b, utils.CalcCRC64(b)))
}

// ConvertDump 仅转换两端有等价编码的对象。Redis 12..79 和 Valkey 80+
// 存在相同类型号、不同数据布局的情况，不能直接修改版本号跳过检查。
func ConvertDump(raw string, targetValkey bool) (string, error) {
	if len(raw) < 11 {
		return "", fmt.Errorf("invalid DUMP length %d", len(raw))
	}
	version := binary.LittleEndian.Uint16([]byte(raw[len(raw)-10:]))
	valkey := version >= 80
	if version == 0 {
		return "", fmt.Errorf("invalid DUMP version")
	}
	if version <= 11 || valkey == targetValkey {
		return raw, nil
	}
	b := []byte(raw)
	if utils.CalcCRC64(b[:len(b)-8]) != binary.LittleEndian.Uint64(b[len(b)-8:]) {
		return "", fmt.Errorf("DUMP checksum mismatch")
	}
	typ, data := b[0], b[1:len(b)-10]
	switch {
	case typ <= 21 && typ != 6 && typ != 7 && typ != 8:
		// 字符串、集合、列表及 Stream v1..v3 的对象编码共用 RDB 11。
		return makeDump(typ, data, 11), nil
	case !valkey && typ == 26:
		rd := bytes.NewReader(data)
		types.ConsumeStream(rd, typ)
		end := len(data) - rd.Len()
		if !types.ConsumeIDMP(rd) || rd.Len() != 0 {
			return "", fmt.Errorf("Valkey cannot represent Redis Stream IDMP metadata")
		}
		return makeDump(21, data[:end], 11), nil
	case valkey && typ == 22 || !valkey && typ >= 22 && typ <= 25:
		return convertHash(data, typ, valkey)
	default:
		return "", fmt.Errorf("incompatible DUMP type %d version %d for target engine", typ, version)
	}
}

func appendLength(dst []byte, n uint64) []byte {
	switch {
	case n < 64:
		return append(dst, byte(n))
	case n < 16384:
		return binary.BigEndian.AppendUint16(dst, 0x4000|uint16(n))
	case n <= 0xffffffff:
		return binary.BigEndian.AppendUint32(append(dst, 0x80), uint32(n))
	default:
		return binary.BigEndian.AppendUint64(append(dst, 0x81), n)
	}
}

func appendString(dst []byte, s string) []byte {
	return append(appendLength(dst, uint64(len(s))), s...)
}

// Redis 的哈希 TTL 是相对最小过期时间的变长整数，Valkey 使用绝对毫秒值和 -1。
func convertHash(data []byte, typ byte, valkey bool) (string, error) {
	rd := bytes.NewReader(data)
	type field struct {
		name, value string
		expires     int64
	}
	var fields []field
	var minExpiry int64
	if typ == 24 || typ == 25 {
		minExpiry = int64(structure.ReadUint64(rd))
	}
	if !valkey && (typ == 23 || typ == 25) {
		items := structure.ReadListpack(rd)
		if len(items)%3 != 0 {
			return "", fmt.Errorf("invalid hash field listpack")
		}
		for i := 0; i < len(items); i += 3 {
			ts, err := strconv.ParseInt(items[i+2], 10, 64)
			if err != nil {
				return "", err
			}
			fields = append(fields, field{items[i], items[i+1], ts})
		}
	} else {
		for n := structure.ReadLength(rd); n > 0; n-- {
			var f field
			if !valkey {
				f.expires = int64(structure.ReadLength(rd))
				if typ == 24 && f.expires > 0 {
					f.expires += minExpiry - 1
				}
			}
			f.name = structure.ReadString(rd)
			f.value = structure.ReadString(rd)
			if valkey {
				f.expires = int64(structure.ReadUint64(rd))
				if f.expires > 0 && (minExpiry == 0 || f.expires < minExpiry) {
					minExpiry = f.expires
				}
			}
			fields = append(fields, f)
		}
	}
	if rd.Len() != 0 {
		return "", fmt.Errorf("trailing bytes after hash")
	}
	var out []byte
	if valkey && minExpiry != 0 {
		out = binary.LittleEndian.AppendUint64(out, uint64(minExpiry))
	}
	out = appendLength(out, uint64(len(fields)))
	for _, f := range fields {
		if valkey && minExpiry != 0 {
			var ttl int64
			if f.expires > 0 {
				ttl = f.expires - minExpiry + 1
			}
			out = appendLength(out, uint64(ttl))
		}
		out = appendString(out, f.name)
		out = appendString(out, f.value)
		if !valkey {
			if f.expires == 0 {
				f.expires = -1
			}
			out = binary.LittleEndian.AppendUint64(out, uint64(f.expires))
		}
	}
	if !valkey {
		return makeDump(22, out, 80), nil
	}
	if minExpiry == 0 {
		return makeDump(4, out, 11), nil
	}
	return makeDump(24, out, 12), nil
}
