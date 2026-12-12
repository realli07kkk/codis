package types

import (
	"io"

	"github.com/CodisLabs/codis/pkg/shake/rdb/structure"
)

// Consume 读取单个对象的原始编码边界。正常 RESTORE 不必同时构造每个成员的写命令。
func Consume(rd io.Reader, typ byte, key string, valkey bool) {
	switch typ {
	case rdbTypeString, rdbTypeHashZipmap, rdbTypeListZiplist, rdbTypeSetIntset, rdbTypeZSetZiplist, rdbTypeHashZiplist, rdbTypeHashListpack, rdbTypeZSetListpack, rdbTypeSetListpack:
		structure.SkipString(rd)
	case rdbTypeList, rdbTypeSet, rdbTypeListQuicklist, rdbTypeListQuicklist2, rdbTypeHash, rdbTypeZSet2:
		for n := structure.ReadLength(rd); n > 0; n-- {
			if typ == rdbTypeListQuicklist2 {
				structure.ReadLength(rd)
			}
			structure.SkipString(rd)
			if typ == rdbTypeHash {
				structure.SkipString(rd)
			}
			if typ == rdbTypeZSet2 {
				structure.ReadUint64(rd)
			}
		}
	case rdbTypeStreamListpacks, rdbTypeStreamListpacks2, rdbTypeStreamListpacks3, rdbTypeStreamListpacks4:
		ConsumeStream(rd, typ)
		if typ == rdbTypeStreamListpacks4 {
			ConsumeIDMP(rd)
		}
	default:
		for range ParseObject(rd, typ, key, valkey).Rewrite() {
		}
	}
}

// ConsumeStream 保留 listpack、消费组和 PEL 的原始编码，不用 XADD/XCLAIM 重建。
func ConsumeStream(rd io.Reader, typ byte) {
	for n := structure.ReadLength(rd); n > 0; n-- {
		structure.SkipString(rd)
		structure.SkipString(rd)
	}
	for range 3 {
		structure.ReadLength(rd)
	}
	if typ >= rdbTypeStreamListpacks2 {
		for range 5 {
			structure.ReadLength(rd)
		}
	}
	for groups := structure.ReadLength(rd); groups > 0; groups-- {
		structure.SkipString(rd)
		structure.ReadLength(rd)
		structure.ReadLength(rd)
		if typ >= rdbTypeStreamListpacks2 {
			structure.ReadLength(rd)
		}
		for pending := structure.ReadLength(rd); pending > 0; pending-- {
			structure.ReadBytes(rd, 24)
			structure.ReadLength(rd)
		}
		for consumers := structure.ReadLength(rd); consumers > 0; consumers-- {
			structure.SkipString(rd)
			structure.ReadUint64(rd)
			if typ >= rdbTypeStreamListpacks3 {
				structure.ReadUint64(rd)
			}
			for n := structure.ReadLength(rd); n > 0; n-- {
				structure.ReadBytes(rd, 16)
			}
		}
	}
}

// ConsumeIDMP 返回 Redis 8.6 的附加信息能否无损省略。默认值见 Redis config.c。
func ConsumeIDMP(rd io.Reader) bool {
	duration, size := structure.ReadLength(rd), structure.ReadLength(rd)
	producers := structure.ReadLength(rd)
	for i := uint64(0); i < producers; i++ {
		structure.SkipString(rd)
		for n := structure.ReadLength(rd); n > 0; n-- {
			structure.SkipString(rd)
			structure.ReadLength(rd)
			structure.ReadLength(rd)
		}
	}
	added, duplicates := structure.ReadLength(rd), structure.ReadLength(rd)
	return duration == 100 && size == 100 && producers == 0 && added == 0 && duplicates == 0
}
