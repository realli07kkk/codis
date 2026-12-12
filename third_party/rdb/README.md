# RDB parser fork

This directory is a minimal fork of `github.com/hdt3213/rdb v1.3.2` (MIT,
see `LICENSE`), vendored through the module replace in the repository root.

Codis uses this fork to parse Valkey snapshots and previously saved Redis
files. The decoder works independently of the embedded server build.

- Recognize the `VALKEY` header through RDB v81, including `HASH_2` and Path Hash objects.
- Accept `REDIS` snapshots through RDB v13.
- Decode `RDB_TYPE_STREAM_LISTPACKS_4` (type 26) and consume the IDMP metadata added in Redis 8.6.
- Skip Redis `RDB_OPCODE_KEY_META` (243) module metadata.
- Skip `RDB_OPCODE_SLOT_INFO` (244) in both snapshot formats.
- Expose the stream element count for RDB analysis.

The package surface used by Codis remains `github.com/hdt3213/rdb/parser` and
`github.com/hdt3213/rdb/model`. The upstream project is
https://github.com/hdt3213/rdb.
