package types

import (
	"io"
	"strconv"

	"github.com/CodisLabs/codis/pkg/shake/rdb/structure"
)

// PathHashObject rewrites a Valkey 9.2 path hash (RDB_TYPE_PATH_HASH, code 23).
// Format: path_count, then per path: path, field_count and field/value pairs.
// The same code is RDB_TYPE_HASH_LISTPACK_EX_PRE_GA on Redis 7.4 rc, which is
// why ParseObject only selects this type when the VALKEY magic was read.
type PathHashObject struct {
	key  string
	rd   io.Reader
	cmdC chan RedisCmd
}

func (o *PathHashObject) LoadFromBuffer(rd io.Reader, key string, typeByte byte) {
	o.key = key
	o.rd = rd
	o.cmdC = make(chan RedisCmd)
}

func (o *PathHashObject) Rewrite() <-chan RedisCmd {
	go func() {
		defer close(o.cmdC)
		o.cmdC <- RedisCmd{"del", o.key}
		pathCount := int(structure.ReadLength(o.rd))
		for i := 0; i < pathCount; i++ {
			path := structure.ReadString(o.rd)
			fieldCount := int(structure.ReadLength(o.rd))
			cmd := RedisCmd{"phset", o.key, path, "fields", strconv.Itoa(fieldCount)}
			for j := 0; j < fieldCount; j++ {
				field := structure.ReadString(o.rd)
				value := structure.ReadString(o.rd)
				cmd = append(cmd, field, value)
			}
			o.cmdC <- cmd
		}
	}()
	return o.cmdC
}
