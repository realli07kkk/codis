#!/usr/bin/env python3
"""Real-machine functional acceptance checks for the Valkey 9.2.1 codis-server engine (A0-A8).

``extern/valkey-9.2.1/`` does not carry the legacy Redis 8 Codis Tcl suites, so
``redis8/run_functional_gate.py --gate valkey`` skips ``tcl-codis``. This script
fills that gap on Linux real machines using the official ``redis`` Python SDK
(``pip3 install -r scripts/validation/requirements.txt``).

Scope: functional correctness and engine/Go integration for A0-A8 (excluding
performance benchmarks and 30-minute soak tests):

  * valkey-a0-config-and-guards       (A0) CONFIG GET/SET/REWRITE + startup guards
  * valkey-a1-slot-hash-and-tagindex  (A1) 1000-key SLOTSHASHKEY parity, DB 15, SWAPDB, RELOAD
  * valkey-a1-replication-swapdb      (A1) repl-diskless-load swapdb full sync + tag index
  * valkey-a2-sync-migration-wrapper  (A2) SLOTSMGRT* sync family, handshake failure, EXEC-WRAPPER
  * valkey-a3-async-migration-fence   (A3) SLOTSMGRT*-ASYNC family, -DUMP, key-aware fence, ACK abort
  * valkey-a3-async-retry             (A3) partial ACK, lost reply, retry after delete/expiry
  * valkey-a4-slotsrestore-types-ttl  (A4) 7 object types (incl. HFE/btree/Path Hash), corrupt payload, AOF TTL
  * valkey-a5-mixed-rdb-export-parse  (A5) VALKEY081 export, rate-limit, mixed v81 RDB dashboard analysis
  * valkey-a6-iothreads-coexistence   (A6) io-threads 4 active + RDB export + RESP + async migration + pubsub
  * valkey-a7-proxy-valkey-commands   (A7) 14 Valkey commands via proxy, MSETEX reject, slot migration
  * valkey-a8-node-admission          (A8) bare Valkey rejected by dashboard admission + valkey_version stats

Usage:
    python3 scripts/validation/valkey/run_valkey_engine.py --cluster <cluster.json>
    python3 scripts/validation/valkey/run_valkey_engine.py --standalone-only
"""

import argparse
import hashlib
import json
import os
import re
import shutil
import socket
import sys
import tempfile
import threading
import time
import zlib
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import vlib

try:
    import redis
except ImportError:
    redis = None

SCRIPT = "scripts/validation/valkey/run_valkey_engine.py"
FEATURE = "valkey9-codis-server"
SCOPE = (
    "Valkey 9.2.1 codis-server engine acceptance A0-A8 (functional & integration, "
    "excluding performance benchmarks and long soak tests)"
)
INSTALL_HINT = (
    "official Python Redis SDK is required: "
    "pip3 install -r scripts/validation/requirements.txt"
)

VALKEY_VERSION = "9.2.1"
EXPORT_PATH = "/codis/rdb/latest"
EXPORT_HEADER = "X-Codis-RDB-Auth"
EXPORT_SECRET = "valkey-engine-export-secret"
TERMINAL_RDB_STATUSES = ("done", "error", "canceled")
DEFAULT_RDB_OPTIONS = {
    "top_n": 100,
    "max_depth": 3,
    "prefix_separators": [":"],
    "regex": "",
    "include_expired": False,
}


# ---------------------------------------------------------------------------
# helpers
# ---------------------------------------------------------------------------


def require(condition, message):
    if not condition:
        raise vlib.ValidationError(message)


def rclient(host, port, db=0, password=None, username=None, decode_responses=True, timeout=10):
    kwargs = dict(
        host=host,
        port=int(port),
        db=int(db),
        username=username,
        password=password,
        decode_responses=decode_responses,
        socket_connect_timeout=timeout,
        socket_timeout=timeout,
        protocol=2,
    )
    try:
        return redis.Redis(lib_name=None, lib_version=None, **kwargs)
    except TypeError:
        kwargs.pop("protocol", None)
        return redis.Redis(**kwargs)


def addr_client(addr, **kwargs):
    host, port = vlib.split_addr(vlib.connect_addr(addr))
    return rclient(host, port, **kwargs)


def codis_hash_slot(key):
    """Reference Codis hash slot: IEEE CRC32 of first ``{...}`` tag (or full key) & 0x3ff."""
    raw = key.encode("utf-8") if isinstance(key, str) else bytes(key)
    beg = raw.find(b"{")
    if beg >= 0:
        end = raw.find(b"}", beg + 1)
        if end >= 0:
            raw = raw[beg + 1 : end]
    return zlib.crc32(raw) & 0x3FF


def to_text(value):
    if isinstance(value, bytes):
        return value.decode("utf-8", errors="replace")
    return str(value)


def normalize_list(value):
    if isinstance(value, (list, tuple)):
        return [normalize_list(item) for item in value]
    if isinstance(value, bytes):
        return value.decode("utf-8", errors="replace")
    return value


def expect_redis_error(fn, needle=None, label="command"):
    try:
        reply = fn()
    except redis.RedisError as err:
        text = str(err)
        if needle:
            needles = [needle] if isinstance(needle, str) else list(needle)
            if not any(item.lower() in text.lower() for item in needles):
                raise vlib.ValidationError(
                    "{} raised {!r}, expected one of {!r}".format(label, text, needles)
                )
        return text
    raise vlib.ValidationError("{} returned {!r}, expected RedisError".format(label, reply))


class ValkeyInstance(object):
    """Disposable ``bin/codis-server`` process managed for one case."""

    def __init__(
        self,
        bin_dir,
        workdir,
        name,
        *,
        codis_enabled=True,
        extra=None,
        aof=False,
        rdb_export_auth=None,
        password=None,
    ):
        self.bin_path = Path(bin_dir) / "codis-server"
        self.name = name
        self.port = vlib.free_port()
        self.password = password
        self.root = Path(workdir) / name
        self.data_dir = self.root / "data"
        self.data_dir.mkdir(parents=True, exist_ok=True)
        self.conf_path = self.root / "{}.conf".format(name)
        self.log_path = self.root / "{}.log".format(name)
        self.pidfile = self.root / "{}.pid".format(name)
        self.proc = None

        lines = [
            "port {}".format(self.port),
            "bind 127.0.0.1",
            "protected-mode no",
            "daemonize no",
            "codis-enabled {}".format("yes" if codis_enabled else "no"),
            "enable-debug-command local",
            "databases 16",
            'save ""',
            "dir {}".format(self.data_dir),
            "dbfilename dump-{}.rdb".format(self.port),
            "pidfile {}".format(self.pidfile),
            "repl-diskless-sync-delay 0",
        ]
        if password:
            lines.append('requirepass "{}"'.format(password))
        if aof:
            lines.extend(["appendonly yes", "appendfsync always", "aof-timestamp-enabled yes"])
        else:
            lines.append("appendonly no")
        if rdb_export_auth:
            lines.extend([
                "codis-rdb-export-enabled yes",
                'codis-rdb-export-auth "{}"'.format(rdb_export_auth),
            ])
        else:
            lines.append("codis-rdb-export-enabled no")
        for line in extra or ():
            lines.append(str(line))
        self.conf_path.write_text("\n".join(lines) + "\n", encoding="utf-8")

    @property
    def addr(self):
        return "127.0.0.1:{}".format(self.port)

    @property
    def rdb_path(self):
        return self.data_dir / "dump-{}.rdb".format(self.port)

    def start(self, timeout=20):
        self.proc = vlib.ManagedProcess(
            self.name,
            [self.bin_path, self.conf_path],
            cwd=self.root,
            log_path=self.log_path,
        ).start()
        deadline = time.time() + timeout
        last_err = None
        while time.time() < deadline:
            if not self.proc.is_running():
                rc = self.proc.proc.returncode if self.proc.proc is not None else None
                tail = vlib.read_text(self.log_path, limit=2000)
                raise vlib.ValidationError(
                    "{} exited prematurely (rc={}, bin={}, log={}): {}".format(
                        self.name, rc, self.bin_path, self.log_path, tail
                    )
                )
            try:
                cli = self.client(timeout=2)
                if cli.ping():
                    cli.close()
                    return self
            except (redis.RedisError, OSError) as err:
                last_err = err
            time.sleep(0.15)
        raise vlib.ValidationError(
            "{} did not answer PING within {}s (bin={}, log={}): {}".format(
                self.name, timeout, self.bin_path, self.log_path, last_err
            )
        )

    def stop(self):
        if self.proc is not None:
            self.proc.stop()
            self.proc = None

    def kill(self):
        if self.proc is not None:
            if self.proc.proc is not None and self.proc.is_running():
                try:
                    self.proc.proc.kill()
                    self.proc.proc.wait(timeout=5)
                except OSError:
                    pass
            self.proc.stop()
            self.proc = None

    def client(self, **kwargs):
        if self.password is not None and "password" not in kwargs:
            kwargs["password"] = self.password
        return rclient("127.0.0.1", self.port, **kwargs)


def run_startup_expect_fail(bin_dir, workdir, name, extra_lines, expected_needle):
    """Run ``codis-server`` expecting a non-zero config rejection on startup."""
    root = Path(workdir) / name
    root.mkdir(parents=True, exist_ok=True)
    port = vlib.free_port()
    conf = root / "{}.conf".format(name)
    lines = [
        "port {}".format(port),
        "bind 127.0.0.1",
        "protected-mode no",
        "daemonize no",
        "dir {}".format(root),
    ] + list(extra_lines)
    conf.write_text("\n".join(lines) + "\n", encoding="utf-8")
    result = vlib.run(
        [Path(bin_dir) / "codis-server", conf],
        cwd=root,
        timeout=15,
        check=False,
    )
    combined = (result["stdout"] or "") + "\n" + (result["stderr"] or "")
    require(
        result["returncode"] != 0,
        "{} unexpectedly started with rc=0 (expected failure containing {!r})".format(name, expected_needle),
    )
    require(
        expected_needle.lower() in combined.lower(),
        "{} failed without {!r}: {}".format(name, expected_needle, combined[:600]),
    )
    return {"returncode": result["returncode"], "matched": expected_needle}


def save_and_wait(cli, timeout=30):
    cli.bgsave()
    deadline = time.time() + timeout
    while time.time() < deadline:
        info = cli.info("persistence")
        if info.get("rdb_bgsave_in_progress") == 0 and info.get("rdb_last_bgsave_status") == "ok":
            return info
        time.sleep(0.15)
    raise vlib.ValidationError("BGSAVE did not finish within {}s".format(timeout))


def export_rdb(addr, secret=None, timeout=60):
    url = "http://{}{}".format(vlib.connect_addr(addr), EXPORT_PATH)
    headers = {EXPORT_HEADER: secret} if secret is not None else None
    return vlib.http_raw("GET", url, headers=headers, timeout=timeout)


def seed_seven_types(cli, prefix):
    """Seed 7 distinct Valkey 9.2 types (incl. HFE, btree zset, Path Hash, TTL)."""
    keys = {
        "string": "{}:str".format(prefix),
        "list": "{}:list".format(prefix),
        "hash_hfe": "{}:hash".format(prefix),
        "set": "{}:set".format(prefix),
        "zset_btree": "{}:zset".format(prefix),
        "path_hash": "{}:ph".format(prefix),
        "ttl_key": "{}:ttl".format(prefix),
    }
    pipe = cli.pipeline(transaction=False)
    pipe.set(keys["string"], "valkey9-string-value")
    pipe.rpush(keys["list"], "item-1", "item-2", "item-3")
    pipe.hset(keys["hash_hfe"], mapping={"f1": "v1", "f2": "v2", "f_exp": "ephemeral"})
    pipe.sadd(keys["set"], "m1", "m2", "m3")
    pipe.zadd(keys["zset_btree"], {"member-{:03d}".format(i): float(i) for i in range(220)})
    pipe.set(keys["ttl_key"], "expires-later", px=120000)
    pipe.execute()

    # Hash field TTL (Valkey 9.2 HPEXPIRE -> RDB_TYPE_HASH_2)
    hfe_res = cli.execute_command("HPEXPIRE", keys["hash_hfe"], "120000", "FIELDS", "1", "f_exp")
    require(normalize_list(hfe_res) == [1], "HPEXPIRE returned {!r}".format(hfe_res))

    # Path Hash (Valkey 9.2 PHSET -> RDB_TYPE_PATH_HASH)
    cli.execute_command(
        "PHSET", keys["path_hash"], "/api/v1", "FIELDS", "2", "worker", "alpha", "gen", "1"
    )
    cli.execute_command(
        "PHSET", keys["path_hash"], "/api/v2", "FIELDS", "1", "worker", "beta"
    )

    zset_enc = to_text(cli.object("encoding", keys["zset_btree"]))
    require(zset_enc == "btree", "expected 220-member zset encoding=btree, got {!r}".format(zset_enc))
    return keys


def verify_seven_types(cli, keys, *, check_ttl=True):
    require(cli.get(keys["string"]) == "valkey9-string-value", "string mismatch")
    require(cli.lrange(keys["list"], 0, -1) == ["item-1", "item-2", "item-3"], "list mismatch")
    require(
        cli.hgetall(keys["hash_hfe"]) == {"f1": "v1", "f2": "v2", "f_exp": "ephemeral"},
        "hash mismatch",
    )
    f_ttl = normalize_list(cli.execute_command("HPTTL", keys["hash_hfe"], "FIELDS", "2", "f1", "f_exp"))
    require(f_ttl[0] == -1 and f_ttl[1] > 0, "hash field TTL mismatch: {!r}".format(f_ttl))
    require(cli.smembers(keys["set"]) == {"m1", "m2", "m3"}, "set mismatch")
    require(cli.zcard(keys["zset_btree"]) == 220, "zset cardinality mismatch")
    require(cli.zscore(keys["zset_btree"], "member-219") == 219.0, "zset score mismatch")
    ph_v1 = normalize_list(cli.execute_command("PHGET", keys["path_hash"], "/api/v1", "worker", "gen"))
    ph_v2 = normalize_list(cli.execute_command("PHGET", keys["path_hash"], "/api/v2", "worker"))
    require(ph_v1 == ["alpha", "1"], "Path Hash /api/v1 mismatch: {!r}".format(ph_v1))
    require(ph_v2 == ["beta"], "Path Hash /api/v2 mismatch: {!r}".format(ph_v2))
    require(cli.get(keys["ttl_key"]) == "expires-later", "ttl_key value mismatch")
    if check_ttl:
        pttl = cli.pttl(keys["ttl_key"])
        require(1000 < pttl <= 120000, "ttl_key PTTL out of range: {}".format(pttl))


# ---------------------------------------------------------------------------
# A0 - A8 cases
# ---------------------------------------------------------------------------


def case_a0_config_and_guards(evidence, ctx):
    """A0: codis-* config defaults, immutable check, CONFIG REWRITE reload, and startup guards."""
    with evidence.case(
        "valkey-a0-config-and-guards",
        "A0: codis-* defaults, immutable reject, CONFIG REWRITE reload, mutual-exclusion guards",
    ) as case:
        bin_dir = ctx["bin_dir"]
        workdir = ctx["workdir"] / "a0"
        workdir.mkdir(parents=True, exist_ok=True)

        # Startup mutual-exclusion and validation guards
        guards = {
            "cluster_mutex": run_startup_expect_fail(
                bin_dir,
                workdir,
                "guard-cluster",
                ["codis-enabled yes", "cluster-enabled yes"],
                "codis-enabled and cluster-enabled are mutually exclusive",
            ),
            "export_no_auth": run_startup_expect_fail(
                bin_dir,
                workdir,
                "guard-export-auth",
                ["codis-enabled yes", "codis-rdb-export-enabled yes"],
                "codis-rdb-export-auth must be set",
            ),
            "forkless_mutex": run_startup_expect_fail(
                bin_dir,
                workdir,
                "guard-forkless",
                ["codis-enabled yes", "forkless-infrastructure-enabled yes"],
                "forkless-infrastructure-enabled is not supported when codis-enabled is yes",
            ),
        }
        case.step("startup guards passed", guards=guards)

        inst = ValkeyInstance(bin_dir, workdir, "a0-server")
        try:
            inst.start()
            cli = inst.client()
            info = cli.info("server")
            require(info.get("server_name") == "valkey", "server_name={}".format(info.get("server_name")))
            require(
                str(info.get("valkey_version", "")).startswith(VALKEY_VERSION),
                "valkey_version={}".format(info.get("valkey_version")),
            )

            cfg = cli.config_get("codis-*")
            expected_keys = {
                "codis-enabled": "yes",
                "codis-migration-auth-user": "",
                "codis-migration-auth-pass": "",
                "codis-rdb-export-enabled": "no",
                "codis-rdb-export-auth": "",
                "codis-rdb-export-rate-limit": "0",
            }
            for key, expected in expected_keys.items():
                require(cfg.get(key) == expected, "CONFIG GET {} = {!r}, want {!r}".format(key, cfg.get(key), expected))

            imm_err = expect_redis_error(
                lambda: cli.config_set("codis-enabled", "no"),
                "immutable",
                label="CONFIG SET codis-enabled no",
            )
            cli.config_set("codis-rdb-export-rate-limit", "1mb")
            cli.config_rewrite()
            cli.close()
            inst.stop()

            # Restart with rewritten config and confirm rate-limit persisted.
            inst.start()
            cli2 = inst.client()
            reloaded = cli2.config_get("codis-rdb-export-rate-limit")
            require(
                reloaded.get("codis-rdb-export-rate-limit") == "1048576",
                "after CONFIG REWRITE + restart, rate-limit={!r}".format(reloaded),
            )
            cli2.close()
            case.set(
                server_name=info.get("server_name"),
                valkey_version=info.get("valkey_version"),
                codis_defaults=cfg,
                immutable_error=imm_err,
                reloaded_rate_limit=reloaded.get("codis-rdb-export-rate-limit"),
            )
        finally:
            inst.stop()


def case_a1_slot_hash_and_tagindex(evidence, ctx):
    """A1: 1000-key SLOTSHASHKEY parity, DB 15, SWAPDB, FLUSHDB ASYNC, DEBUG RELOAD."""
    with evidence.case(
        "valkey-a1-slot-hash-and-tagindex",
        "A1: 1000-key SLOTSHASHKEY CRC32 parity, DB 15 ops, SWAPDB/FLUSHDB/RELOAD tag index assert",
    ) as case:
        workdir = ctx["workdir"] / "a1"
        inst = ValkeyInstance(ctx["bin_dir"], workdir, "a1-server")
        try:
            inst.start()
            cli0 = inst.client(db=0)

            # 1000-key SLOTSHASHKEY parity against IEEE CRC32 reference
            keys = []
            for i in range(400):
                keys.append("plain:key:{}".format(i))
            for i in range(400):
                keys.append("prefix:{{tag:{}}}:item:{}".format(i % 80, i))
            for i in range(50):
                keys.append("empty:{{}}:{}".format(i))
            for i in range(50):
                keys.append("multi:{{first:{}}}:{{second:{}}}:{}".format(i, i, i))
            for i in range(50):
                keys.append("unclosed:{{open:{}".format(i))
            for i in range(25):
                keys.append("中文:{{标签:{}}}:🚀:{}".format(i, i))
            for i in range(25):
                keys.append("{{longtag:{}}}:{}".format(i, "x" * 512))
            require(len(keys) == 1000, "expected 1000 test keys")

            slots = cli0.execute_command("SLOTSHASHKEY", *keys)
            mismatches = []
            for key, got in zip(keys, slots):
                want = codis_hash_slot(key)
                if int(got) != want:
                    mismatches.append((key, int(got), want))
            require(not mismatches, "SLOTSHASHKEY mismatches ({}): {!r}".format(len(mismatches), mismatches[:5]))
            case.step("1000-key SLOTSHASHKEY parity ok", mismatches=0)

            # Populate DB 0 and DB 15, verify SLOTSINFO / SLOTSSCAN / SLOTSCHECK / TAGINDEX-ASSERT
            pipe = cli0.pipeline(transaction=False)
            for idx in range(200):
                pipe.set("{{grp:{}}}:k{}".format(idx % 20, idx), "v{}".format(idx))
            for idx in range(50):
                pipe.set("untagged:{}".format(idx), "u{}".format(idx))
            pipe.execute()

            cli15 = inst.client(db=15)
            pipe15 = cli15.pipeline(transaction=False)
            for idx in range(40):
                pipe15.set("{{db15:{}}}:k{}".format(idx % 5, idx), "d15-{}".format(idx))
            pipe15.execute()

            info15 = cli15.execute_command("SLOTSINFO")
            total15 = sum(int(pair[1]) for pair in info15)
            require(total15 == 40, "DB 15 SLOTSINFO sum={}, want 40".format(total15))
            sample_slot = int(info15[0][0])
            scan_cur, scan_keys = cli15.execute_command("SLOTSSCAN", sample_slot, 0, "COUNT", 100)
            require(int(scan_cur) == 0 and len(scan_keys) == int(info15[0][1]), "DB 15 SLOTSSCAN mismatch")
            require(to_text(cli15.execute_command("SLOTSCHECK")) == "OK", "DB 15 SLOTSCHECK failed")
            assert15 = to_text(cli15.execute_command("DEBUG", "CODIS-TAGINDEX-ASSERT"))
            require(assert15.startswith("OK keys=40 tagged=40"), "DB 15 tagindex assert: {!r}".format(assert15))

            # SWAPDB 0 <-> 15
            cli0.swapdb(0, 15)
            assert0_after = to_text(cli0.execute_command("DEBUG", "CODIS-TAGINDEX-ASSERT"))
            assert15_after = to_text(cli15.execute_command("DEBUG", "CODIS-TAGINDEX-ASSERT"))
            require(assert0_after.startswith("OK keys=40 tagged=40"), "DB 0 after SWAPDB: {!r}".format(assert0_after))
            require(
                assert15_after.startswith("OK keys=250 tagged=200"),
                "DB 15 after SWAPDB: {!r}".format(assert15_after),
            )

            # DEBUG RELOAD (RDB reload rebuilds tag index)
            cli0.execute_command("DEBUG", "RELOAD")
            assert0_reload = to_text(cli0.execute_command("DEBUG", "CODIS-TAGINDEX-ASSERT"))
            assert15_reload = to_text(cli15.execute_command("DEBUG", "CODIS-TAGINDEX-ASSERT"))
            require(assert0_reload.startswith("OK keys=40 tagged=40"), "DB 0 after RELOAD: {!r}".format(assert0_reload))
            require(
                assert15_reload.startswith("OK keys=250 tagged=200"),
                "DB 15 after RELOAD: {!r}".format(assert15_reload),
            )

            # FLUSHDB ASYNC clears tag index cleanly
            cli15.flushdb(asynchronous=True)
            deadline = time.time() + 10
            while time.time() < deadline:
                if cli15.dbsize() == 0:
                    break
                time.sleep(0.1)
            assert15_flush = to_text(cli15.execute_command("DEBUG", "CODIS-TAGINDEX-ASSERT"))
            require(
                assert15_flush.startswith("OK keys=0 tagged=0"),
                "DB 15 after FLUSHDB ASYNC: {!r}".format(assert15_flush),
            )
            cli0.close()
            cli15.close()
            case.set(
                hash_keys_checked=1000,
                db0_after_swapdb=assert0_after,
                db15_after_swapdb=assert15_after,
                db15_after_reload=assert15_reload,
                db15_after_flush_async=assert15_flush,
            )
        finally:
            inst.stop()


def case_a1_replication_swapdb(evidence, ctx):
    """A1: repl-diskless-load swapdb full sync preserves tag index and discards old tempDb."""
    with evidence.case(
        "valkey-a1-replication-swapdb",
        "A1: full replication with repl-diskless-load swapdb keeps tag index consistent",
    ) as case:
        workdir = ctx["workdir"] / "a1-repl"
        master = ValkeyInstance(ctx["bin_dir"], workdir, "master", extra=["repl-diskless-sync yes"])
        replica = ValkeyInstance(ctx["bin_dir"], workdir, "replica", extra=["repl-diskless-load swapdb"])
        try:
            master.start()
            replica.start()
            mcli = master.client()
            rcli = replica.client()

            pipe_m = mcli.pipeline(transaction=False)
            for i in range(600):
                pipe_m.set("{{mtag:{}}}:k{}".format(i % 60, i), "mv{}".format(i))
            for i in range(100):
                pipe_m.set("mplain:{}".format(i), "mp{}".format(i))
            pipe_m.execute()

            pipe_r = rcli.pipeline(transaction=False)
            for i in range(150):
                pipe_r.set("{{stale:{}}}:old{}".format(i % 15, i), "old")
            pipe_r.execute()

            rcli.replicaof("127.0.0.1", master.port)
            deadline = time.time() + 30
            repl_info = {}
            while time.time() < deadline:
                repl_info = rcli.info("replication")
                if repl_info.get("master_link_status") == "up" and rcli.dbsize() == 700:
                    break
                time.sleep(0.2)
            require(
                repl_info.get("master_link_status") == "up" and rcli.dbsize() == 700,
                "replica did not finish swapdb full sync: dbsize={} repl={!r}".format(rcli.dbsize(), repl_info),
            )
            require(rcli.exists("{stale:0}:old0") == 0, "stale key survived swapdb full sync")
            tag_assert = to_text(rcli.execute_command("DEBUG", "CODIS-TAGINDEX-ASSERT"))
            require(
                tag_assert.startswith("OK keys=700 tagged=600"),
                "replica tag index after swapdb full sync: {!r}".format(tag_assert),
            )
            require(to_text(rcli.execute_command("SLOTSCHECK")) == "OK", "replica SLOTSCHECK failed")
            mcli.sadd("wrapped:set", "a", "b", "c", "d", "e")
            mcli.execute_command("SLOTSMGRT-EXEC-WRAPPER", "wrapped:set", "SPOP", "wrapped:set", 2)
            require(mcli.execute_command("WAIT", 1, 5000) == 1, "replica did not ACK wrapped SPOP")
            remaining = mcli.smembers("wrapped:set")
            require(len(remaining) == 3 and remaining == rcli.smembers("wrapped:set"), "wrapped SPOP diverged")
            mcli.close()
            rcli.close()
            case.set(replica_dbsize=700, replica_tagindex_assert=tag_assert)
        finally:
            replica.stop()
            master.stop()


def case_a2_sync_migration_wrapper(evidence, ctx):
    """A2: synchronous migration family, handshake failure safety, and EXEC-WRAPPER statuses."""
    with evidence.case(
        "valkey-a2-sync-migration-wrapper",
        "A2: SLOTSMGRT* sync family, target AUTH/SELECT failure keeps source, EXEC-WRAPPER -1/0/2",
    ) as case:
        workdir = ctx["workdir"] / "a2"
        src = ValkeyInstance(ctx["bin_dir"], workdir, "src")
        dst = ValkeyInstance(ctx["bin_dir"], workdir, "dst", password="dst-secret")
        dst_db1 = ValkeyInstance(ctx["bin_dir"], workdir, "dst-1db", extra=["databases 1"])
        try:
            src.start()
            dst.start()
            dst_db1.start()
            scli = src.client()
            dcli = dst.client(password="dst-secret")

            # Seed tagged and plain keys
            scli.set("{t1}:a", "va")
            scli.set("{t1}:b", "vb")
            scli.set("{t1}:c", "vc")
            scli.set("one:k", "vone")
            tag_slot = codis_hash_slot("{t1}:a")

            # 1) Wrong auth -> error, source keys intact
            auth_err = expect_redis_error(
                lambda: scli.execute_command("SLOTSMGRTONE", "127.0.0.1", dst.port, 5000, "one:k"),
                ["auth", "select", "NOAUTH", "slotsrestore"],
                label="SLOTSMGRTONE without auth",
            )
            require(scli.exists("one:k") == 1, "source key deleted on auth failure")
            require(dcli.exists("one:k") == 0, "target received key despite auth failure")

            # 2) SELECT failure on 1-DB target -> source DB 1 key intact, target DB 0 untouched
            scli1 = src.client(db=1)
            scli1.set("db1:only", "stay-here")
            sel_err = expect_redis_error(
                lambda: scli1.execute_command("SLOTSMGRTONE", "127.0.0.1", dst_db1.port, 5000, "db1:only"),
                "select failed",
                label="SLOTSMGRTONE to 1-db target from db1",
            )
            require(scli1.exists("db1:only") == 1, "source db1 key deleted on select failure")
            d1cli = dst_db1.client(db=0)
            require(d1cli.exists("db1:only") == 0, "target db0 received db1 key on select failure")
            d1cli.close()
            scli1.close()

            # 3) Configure migration auth and migrate ONE / TAGONE / SLOT / TAGSLOT
            scli.config_set("codis-migration-auth-pass", "dst-secret")
            moved_one = int(scli.execute_command("SLOTSMGRTONE", "127.0.0.1", dst.port, 5000, "one:k"))
            require(moved_one == 1 and scli.exists("one:k") == 0 and dcli.get("one:k") == "vone", "SLOTSMGRTONE failed")

            moved_tag = int(scli.execute_command("SLOTSMGRTTAGONE", "127.0.0.1", dst.port, 5000, "{t1}:a"))
            require(moved_tag == 3, "SLOTSMGRTTAGONE moved {}, want 3".format(moved_tag))
            for k, v in (("{t1}:a", "va"), ("{t1}:b", "vb"), ("{t1}:c", "vc")):
                require(scli.exists(k) == 0 and dcli.get(k) == v, "TAGONE key {} mismatch".format(k))

            # SLOTSMGRTSLOT and SLOTSMGRTTAGSLOT
            scli.set("{ts}:1", "1")
            scli.set("{ts}:2", "2")
            ts_slot = codis_hash_slot("{ts}:1")
            res_tagslot = normalize_list(
                scli.execute_command("SLOTSMGRTTAGSLOT", "127.0.0.1", dst.port, 5000, ts_slot)
            )
            require(res_tagslot == [2, 0], "SLOTSMGRTTAGSLOT returned {!r}".format(res_tagslot))

            scli.set("slotonly:1", "s1")
            s_slot = codis_hash_slot("slotonly:1")
            res_slot = normalize_list(
                scli.execute_command("SLOTSMGRTSLOT", "127.0.0.1", dst.port, 5000, s_slot)
            )
            require(res_slot == [1, 0], "SLOTSMGRTSLOT returned {!r}".format(res_slot))

            # 4) SLOTSMGRT-EXEC-WRAPPER statuses: -1 (unknown/bad), 0 (missing), 2 (executed)
            w_bad = normalize_list(dcli.execute_command("SLOTSMGRT-EXEC-WRAPPER", "one:k", "NO_SUCH_CMD"))
            require(int(w_bad[0]) == -1, "wrapper unknown cmd status={!r}".format(w_bad))

            w_miss = normalize_list(dcli.execute_command("SLOTSMGRT-EXEC-WRAPPER", "missing:key", "GET", "missing:key"))
            require(int(w_miss[0]) == 0, "wrapper missing key status={!r}".format(w_miss))

            w_ok = normalize_list(dcli.execute_command("SLOTSMGRT-EXEC-WRAPPER", "one:k", "SET", "one:k", "vone-wrapped"))
            require(int(w_ok[0]) == 2 and dcli.get("one:k") == "vone-wrapped", "wrapper exec status={!r}".format(w_ok))

            require(to_text(scli.execute_command("SLOTSCHECK")) == "OK", "src SLOTSCHECK failed")
            require(to_text(dcli.execute_command("SLOTSCHECK")) == "OK", "dst SLOTSCHECK failed")
            scli.close()
            dcli.close()
            case.set(
                auth_error=auth_err,
                select_error=sel_err,
                tagslot=res_tagslot,
                slot=res_slot,
                wrapper_statuses={"bad": w_bad[0], "missing": w_miss[0], "ok": w_ok[0]},
                tag_slot=tag_slot,
            )
        finally:
            dst_db1.stop()
            dst.stop()
            src.stop()


def case_a3_async_migration_fence(evidence, ctx):
    """A3: async migration family, -DUMP, key-aware fence (status 1 vs 2), ACK abort preserves source."""
    with evidence.case(
        "valkey-a3-async-migration-fence",
        "A3: SLOTSMGRT*-ASYNC family, -DUMP, key-aware wrapper status 1/2, ACK abort keeps source",
    ) as case:
        workdir = ctx["workdir"] / "a3"
        src = ValkeyInstance(ctx["bin_dir"], workdir, "src")
        dst = ValkeyInstance(ctx["bin_dir"], workdir, "dst")
        try:
            src.start()
            dst.start()
            scli = src.client()
            dcli = dst.client()

            # 1) Normal ONE-ASYNC & TAGONE-ASYNC & SLOT-ASYNC & TAGSLOT-ASYNC
            for i in range(4):
                scli.set("async:one:{}".format(i), "v{}".format(i))
            moved = int(
                scli.execute_command(
                    "SLOTSMGRTONE-ASYNC", "127.0.0.1", dst.port, 5000, 100, 65536,
                    "async:one:0", "async:one:1", "async:one:2", "async:one:3",
                )
            )
            require(moved == 4, "SLOTSMGRTONE-ASYNC moved {}, want 4".format(moved))
            for i in range(4):
                require(scli.exists("async:one:{}".format(i)) == 0 and dcli.get("async:one:{}".format(i)) == "v{}".format(i),
                        "async:one:{} mismatch".format(i))

            for i in range(3):
                scli.set("{{atag}}:{}".format(i), "tv{}".format(i))
            t_slot = codis_hash_slot("{atag}:0")
            res_ts = normalize_list(
                scli.execute_command("SLOTSMGRTTAGSLOT-ASYNC", "127.0.0.1", dst.port, 5000, 100, 65536, t_slot, 10)
            )
            require(res_ts == [3, 0], "SLOTSMGRTTAGSLOT-ASYNC returned {!r}".format(res_ts))

            # 2) -DUMP variant (offline, no connection needed; returns binary DUMP payload)
            scli.set("dump:k", "dump-val", px=60000)
            scli_raw = src.client(decode_responses=False)
            try:
                dumped = scli_raw.execute_command("SLOTSMGRTONE-ASYNC-DUMP", 5000, 100, "dump:k")
            finally:
                scli_raw.close()
            require(isinstance(dumped, list) and len(dumped) >= 2, "ASYNC-DUMP returned {!r}".format(dumped))
            require(scli.exists("dump:k") == 1, "ASYNC-DUMP must not delete source key")
            scli.delete("dump:k")

            # 3) Key-aware fence (status 1 on migrating key / same-tag key, status 2 on unrelated key)
            #    and ACK failure (SIGKILL dst mid-flight) preserves all source keys.
            pipe = scli.pipeline(transaction=False)
            for i in range(60):
                pipe.set("{{fence}}:k{}".format(i), "x" * 2048)
            # 同 tag 的既有键、新键和无关键分别检查围栏。
            pipe.set("{fence}:other", "seed-sametag")
            pipe.set("unrelated:key", "stay-writable")
            pipe.execute()

            # Freeze dst with CLIENT PAUSE WRITE so the async batch stays in flight.
            dcli.execute_command("CLIENT", "PAUSE", 15000, "WRITE")
            mig_error = []
            mig_done = threading.Event()

            def run_async_batch():
                c = src.client(timeout=20)
                try:
                    c.execute_command(
                        "SLOTSMGRTTAGONE-ASYNC", "127.0.0.1", dst.port, 10000, 200, 262144, "{fence}:k0"
                    )
                except redis.RedisError as err:
                    mig_error.append(str(err))
                finally:
                    c.close()
                    mig_done.set()

            thread = threading.Thread(target=run_async_batch, daemon=True)
            thread.start()

            # Wait until STATUS reports an active migration with sending_msgs > 0
            deadline = time.time() + 10
            status_map = {}
            while time.time() < deadline:
                raw_status = normalize_list(scli.execute_command("SLOTSMGRT-ASYNC-STATUS"))
                if isinstance(raw_status, list) and len(raw_status) >= 2:
                    status_map = dict(zip(raw_status[0::2], raw_status[1::2]))
                    if int(status_map.get("sending_msgs", 0) or 0) > 0:
                        break
                time.sleep(0.05)
            require(
                int(status_map.get("sending_msgs", 0) or 0) > 0,
                "async migration did not enter inflight state: {!r}".format(status_map),
            )

            # Key-aware fence assertions
            w_inflight = normalize_list(
                scli.execute_command("SLOTSMGRT-EXEC-WRAPPER", "{fence}:k0", "SET", "{fence}:k0", "blocked")
            )
            w_sametag = normalize_list(
                scli.execute_command("SLOTSMGRT-EXEC-WRAPPER", "{fence}:other", "SET", "{fence}:other", "blocked")
            )
            w_unrelated = normalize_list(
                scli.execute_command("SLOTSMGRT-EXEC-WRAPPER", "unrelated:key", "SET", "unrelated:key", "updated")
            )
            require(int(w_inflight[0]) == 1, "expected status=1 for migrating key, got {!r}".format(w_inflight))
            require(int(w_sametag[0]) == 1, "expected status=1 for same-tag key, got {!r}".format(w_sametag))
            wrapper = "SLOTSMGRT-EXEC-WRAPPER"
            script = "return redis.call('SET',KEYS[1],'overwritten')"
            sha = scli.script_load(script)
            for cmd, body in (("EVAL", script), ("EVALSHA", sha)):
                result = scli.execute_command(wrapper, "{fence}:k0", cmd, body, 1, "{fence}:k0")
                require(result[0] == 1, "{} bypassed migration fence: {!r}".format(cmd, result))
            result = scli.execute_command(wrapper, "unrelated:key", "EVAL", script.replace("KEYS[1]", "KEYS[2]"),
                                          2, "unrelated:key", "{fence}:k0")
            require(result[0] == 1, "second script key escaped the fence")
            result = scli.execute_command(wrapper, "{fence}:k0", "EVAL_RO", "return 42", 1, "{fence}:k0")
            require(result == [2, 42], "read-only script was fenced")
            result = scli.execute_command(wrapper, "{fence}:new", "SET", "{fence}:new", "blocked")
            require(result[0] == 1, "missing same-tag key escaped the fence")
            expect_redis_error(lambda: scli.execute_command("SWAPDB", 1, 0), "migration", "SWAPDB")
            require(scli.execute_command("SWAPDB", 1, 2), "unrelated DBs should still swap")
            require(scli.get("{fence}:k0") == "x" * 2048, "fenced script changed source")
            require(
                int(w_unrelated[0]) == 2 and scli.get("unrelated:key") == "updated",
                "expected status=2 for unrelated key, got {!r}".format(w_unrelated),
            )

            # Kill dst while batch is paused -> initiator gets error, all 60 source keys survive!
            dcli.close()
            dst.kill()
            require(mig_done.wait(timeout=15), "async initiator did not return after dst kill")
            require(len(mig_error) == 1, "expected async migration error after dst kill, got none")
            surviving = sum(1 for i in range(60) if scli.exists("{{fence}}:k{}".format(i)) == 1)
            require(surviving == 60, "ACK abort lost source keys: {}/60 survived".format(surviving))

            # Idle FENCE and CANCEL
            require(to_text(scli.execute_command("SLOTSMGRT-ASYNC-FENCE")) == "OK", "idle FENCE failed")
            scli.execute_command("SLOTSMGRT-ASYNC-CANCEL")
            require(to_text(scli.execute_command("SLOTSCHECK")) == "OK", "src SLOTSCHECK failed")
            scli.close()

            case.set(
                one_async_moved=moved,
                tagslot_async=res_ts,
                dump_messages=len(dumped),
                fence_statuses={
                    "migrating": w_inflight[0],
                    "same_tag": w_sametag[0],
                    "unrelated": w_unrelated[0],
                },
                abort_error=mig_error[0],
                surviving_source_keys=surviving,
            )
        finally:
            dst.stop()
            src.stop()


def read_migration_frame(stream):
    """保留 DUMP 的二进制数据，读一条源端实际发送的 RESP2 命令。"""
    header = stream.readline()
    require(header.startswith(b"*"), "expected migration command, got {!r}".format(header))
    argv = []
    for _ in range(int(header[1:])):
        header = stream.readline()
        require(header.startswith(b"$"), "expected bulk header, got {!r}".format(header))
        argv.append(stream.read(int(header[1:])))
        require(stream.read(2) == b"\r\n", "incomplete migration bulk")
    return argv


def send_partial_ack(conn, source, parts):
    """以源端已收到的字节数为界拆包，避免依赖 TCP 发包时序。"""
    address = "{}:{}".format(*conn.getsockname())
    received = 0
    for part in parts[:-1]:
        conn.sendall(part)
        received += len(part)
        deadline = time.monotonic() + 3
        while time.monotonic() < deadline:
            if any(c["addr"] == address and int(c["qbuf"]) == received for c in source.client_list()):
                break
            time.sleep(0.01)
        else:
            raise vlib.ValidationError("source did not retain {} bytes of partial ACK".format(received))
    conn.sendall(parts[-1])


@contextmanager
def accept_migration(relay, source, worker, migrate, select_ack=(b"+OK\r\n",)):
    # 每次都走建连和 SELECT，避免复用上一次刚关闭、尚未读到 EOF 的连接。
    source.execute_command("SLOTSMGRT-ASYNC-CANCEL")
    batch = worker.submit(source.execute_command, *migrate)
    conn, _ = relay.accept()
    with conn, conn.makefile("rb") as stream:
        conn.settimeout(5)
        require(read_migration_frame(stream) == [b"SLOTSRESTORE-ASYNC-SELECT", b"3"], "wrong DB")
        send_partial_ack(conn, source, select_ack)
        yield batch, conn, read_migration_frame(stream)


def check_async_refill(source, target, relay, worker, migrate, key):
    """保留首个 ACK，在迭代期间查询围栏并让其余键过期。"""
    keys = ["{{invoice}}:k{}".format(i) for i in range(1025)]
    source.execute_command("DEBUG", "SET-ACTIVE-EXPIRE", 0)
    try:
        source.mset(dict.fromkeys(keys, "v"))
        with accept_migration(relay, source, worker, migrate) as (batch, conn, frame):
            first = frame[2].decode()
            require(first in keys and target.execute_command(*frame)[1] == b"0", "initial restore failed")
            pipe = source.pipeline(transaction=False)
            for name in keys:
                pipe.execute_command("SLOTSMGRT-EXEC-WRAPPER", name, "SET", name, "blocked")
            require(all(reply[0] == 1 for reply in pipe.execute()), "batch fence changed during iteration")
            # 测试直接给尚未发送的键设置 TTL，保证过期由 ACK 补发路径处理。
            pipe = source.pipeline(transaction=True)
            for name in keys:
                if name != first:
                    pipe.pexpire(name, 10)
            pipe.execute()
            time.sleep(0.05)
            conn.sendall(b"+OK\r\n")
            require(batch.result() == [1, 0], "lazy expiry during ACK refill left keys")
            require(source.ping() and source.dbsize() == 0, "source did not finish ACK refill")
    finally:
        source.execute_command("DEBUG", "SET-ACTIVE-EXPIRE", 1)

    # 目标已经写入，但 ACK 到达前源端暂停复制。重试必须补删已过期的键。
    source.set(key, "expiring")
    with accept_migration(relay, source, worker, migrate) as (batch, conn, frame):
        require(target.execute_command(*frame)[1] == b"0", "restore before pause failed")
        source.execute_command("CLIENT", "PAUSE", 2000, "WRITE")
        source.execute_command("CLIENT", "UNPAUSE")
        expect_redis_error(batch.result, "paused", "paused source")
    source.pexpire(key, 10)
    time.sleep(0.05)
    require(source.execute_command("SLOTSMGRT-EXEC-WRAPPER", key, "GET", key) == [2, None],
            "expired source exposed stale target")
    with accept_migration(relay, source, worker, migrate) as (batch, conn, frame):
        require(frame[1] == b"delete" and target.execute_command(*frame)[1] == b"0", "missing expiry repair")
        conn.sendall(b"+OK\r\n")
        require(batch.result() == [0, 0] and target.get(key) is None, "expired target survived retry")

    # 同一次读取收到的额外 ACK 不能提前提交。后续写入以源端新值为准。
    source.set(key, "before")
    with accept_migration(relay, source, worker, migrate) as (batch, conn, frame):
        require(target.execute_command(*frame)[1] == b"0", "restore before surplus ACK failed")
        conn.sendall(b"+OK\r\n+OK\r\n")
        expect_redis_error(batch.result, "unexpected ack", "surplus ACK")
    require(source.get(key) == "before", "surplus ACK deleted the source")
    source.execute_command("SLOTSMGRT-EXEC-WRAPPER", key, "SET", key, "after")
    with accept_migration(relay, source, worker, migrate) as (batch, conn, frame):
        require(target.execute_command(*frame)[1] == b"0", "retry restore failed")
        conn.sendall(b"+OK\r\n")
        require(batch.result() == [1, 0] and target.get(key) == b"after", "retry did not send latest value")


def case_a3_async_retry(evidence, ctx):
    with evidence.case("valkey-a3-async-retry", "A3: split ACK, lost final ACK and retry after deletion") as case:
        workdir = ctx["workdir"] / "a3-retry"
        src = ValkeyInstance(ctx["bin_dir"], workdir, "src", aof=True, extra=["aof-use-rdb-preamble no"])
        dst = ValkeyInstance(ctx["bin_dir"], workdir, "dst", aof=True)
        replica = ValkeyInstance(ctx["bin_dir"], workdir, "replica", extra=["repl-diskless-load swapdb"])
        try:
            src.start()
            dst.start()
            source = src.client(db=3)
            target = dst.client(db=3, decode_responses=False)
            key = "{invoice}:item\0x"
            slot = codis_hash_slot(key)
            wrapper = "SLOTSMGRT-EXEC-WRAPPER"
            source.set(key, "old")
            with socket.create_server(("127.0.0.1", 0)) as relay, ThreadPoolExecutor(max_workers=1) as worker:
                relay.settimeout(5)
                host, port = relay.getsockname()
                migrate = ("SLOTSMGRTTAGSLOT-ASYNC", host, port, 5000, 1, 1024, slot, 10)
                # 先确认事务在入队时拒绝，避免 EXEC 在阻塞后触发断言。
                for command in (migrate, ("SLOTSMGRT-ASYNC-FENCE",)):
                    pipe = source.pipeline(transaction=True)
                    pipe.execute_command(*command)
                    expect_redis_error(pipe.execute, "transaction", label=command[0])
                require(source.execute_command("SLOTSMGRT-ASYNC-STATUS") is None, "transaction started migration")

                # 目标已执行，故意丢弃最后一次 ACK。重试必须经过同一个地址。
                split = [b"*3\r\n", b"$22\r\nSLOTSRESTORE-ASYNC-ACK\r\n", b"$1\r\n0\r\n", b"$2\r\nO", b"K\r\n"]
                with accept_migration(relay, source, worker, migrate, split) as (first, conn, frame):
                    require(frame[1] == b"object" and frame[2] == key.encode(), "missing object")
                    require(target.execute_command(*frame)[1] == b"0", "restore failed")
                    require(target.get(key) == b"old", "target did not commit before disconnect")
                expect_redis_error(first.result, "connection closed", "lost ACK")
                require(source.execute_command(wrapper, key, "DEL", key) == [2, 1], "source delete failed")
                require(source.execute_command(wrapper, key, "GET", key) == [2, None], "stale target exposed")
                require("db3" in source.info("keyspace"), "empty DB with pending delete was skipped")
                expect_redis_error(lambda: source.execute_command("SWAPDB", 3, 4), "migration", "pending SWAPDB")
                expect_redis_error(lambda: source.execute_command("SLOTSMGRTSLOT", host, port, 5000, slot),
                                   "async migration", "sync during repair")
                expect_redis_error(lambda: source.execute_command(migrate[0], host, dst.port, *migrate[3:]),
                                   "original target", "retry to unrelated server")

                # 仅有恢复记录的 DB 也要随 AOF 重放、RDB 重载和全量同步恢复。
                for reload_kind in ("AOF", "RDB", "rewrite"):
                    if reload_kind == "RDB":
                        source.execute_command("DEBUG", "RELOAD")
                    else:
                        if reload_kind == "rewrite":
                            source.bgrewriteaof()
                            deadline = time.monotonic() + 10
                            while source.info("persistence")["aof_rewrite_in_progress"] and time.monotonic() < deadline:
                                time.sleep(0.05)
                            info = source.info("persistence")
                            require(not info["aof_rewrite_in_progress"] and info["aof_last_bgrewrite_status"] == "ok",
                                    "AOF rewrite failed")
                        source.close()
                        src.stop()
                        src.start()
                        source = src.client(db=3)
                    require(source.execute_command(wrapper, key, "GET", key) == [2, None],
                            "pending delete lost after {}".format(reload_kind))
                replica.start()
                follower = replica.client(db=3)
                follower.replicaof(host, src.port)
                deadline = time.monotonic() + 15
                while time.monotonic() < deadline and follower.info("replication").get("master_link_status") != "up":
                    time.sleep(0.1)
                require("db3" in follower.info("keyspace"), "full sync lost pending delete")

                with accept_migration(relay, source, worker, migrate, [b"+O", b"K\r", b"\n"]) as (retry, conn, frame):
                    require(frame == [b"SLOTSRESTORE-ASYNC", b"delete", key.encode()], "missing repair delete")
                    require(target.execute_command(*frame)[1] == b"0", "retry delete failed")
                    send_partial_ack(conn, source, [b"*3\r\n$22\r\nSLOTSRESTORE-ASYNC-ACK\r\n$",
                                                    b"1\r\n0\r", b"\n$1\r\n1\r\n"])
                    require(retry.result() == [0, 0], "retry returned wrong counts")
                require(target.get(key) is None, "deleted value survived at destination")
                require(source.execute_command(wrapper, key, "GET", key)[0] == 0, "handoff did not complete")
                require("db3" not in source.info("keyspace"), "pending state survived retry")
                require(source.execute_command("WAIT", 1, 5000) == 1, "replica did not ACK retry")
                require("db3" not in follower.info("keyspace"), "replica retained pending delete")
                follower.close()
                check_async_refill(source, target, relay, worker, migrate, key)
            source.close()
            src.stop()
            src.start()
            source = src.client(db=3)
            require(source.execute_command(wrapper, key, "GET", key)[0] == 0, "AOF lost successful retry")
            require(source.dbsize() == 0 and "db3" not in source.info("keyspace"), "AOF retained old recovery state")
            source.close()
            target.close()
            dst.stop()
            dst.start()
            target = dst.client(db=3)
            require(target.get(key) == "after", "target AOF replay lost the updated value")
            target.close()
            case.set(lost_ack_repaired=True, split_ack=True, transaction_guard=True, recovery_reloaded=True,
                     lazy_expiry=True, pause_repaired=True, surplus_ack_rejected=True)
        finally:
            replica.stop()
            dst.stop()
            src.stop()


def case_a4_slotsrestore_types_ttl(evidence, ctx):
    """A4: SLOTSRESTORE 7 Valkey types, duplicate key overwrite, corrupt payload, AOF absolute TTL."""
    with evidence.case(
        "valkey-a4-slotsrestore-types-ttl",
        "A4: SLOTSRESTORE 7 types (HFE/btree/Path Hash), duplicate overwrite, corrupt reject, AOF abs TTL",
    ) as case:
        workdir = ctx["workdir"] / "a4"
        src = ValkeyInstance(ctx["bin_dir"], workdir, "src")
        dst = ValkeyInstance(ctx["bin_dir"], workdir, "dst", aof=True)
        try:
            src.start()
            dst.start()
            scli = src.client()
            scli_raw = src.client(decode_responses=False)
            dcli = dst.client()
            dcli_raw = dst.client(decode_responses=False)

            keys = seed_seven_types(scli, "a4")

            # Migrate all 7 keys via SLOTSRESTORE batch
            restore_args = []
            for key in keys.values():
                payload = scli_raw.dump(key)
                require(payload is not None, "DUMP {} returned None".format(key))
                pttl = scli.pttl(key)
                restore_args.extend([key.encode("utf-8"), max(0, pttl), payload])
            reply = dcli_raw.execute_command("SLOTSRESTORE", *restore_args)
            require(to_text(reply) == "OK", "SLOTSRESTORE returned {!r}".format(reply))
            verify_seven_types(dcli, keys, check_ttl=True)

            # Duplicate key in one SLOTSRESTORE batch: second entry replaces first and clears TTL
            p1 = scli_raw.dump(keys["string"])
            scli.set("a4:dup2", "second-val")
            p2 = scli_raw.dump("a4:dup2")
            dcli_raw.execute_command("SLOTSRESTORE", b"a4:dup", 60000, p1, b"a4:dup", 0, p2)
            require(dcli.get("a4:dup") == "second-val" and dcli.pttl("a4:dup") == -1, "duplicate SLOTSRESTORE mismatch")

            # Corrupt payload rejected cleanly and server stays alive
            corrupt_err = expect_redis_error(
                lambda: dcli_raw.execute_command("SLOTSRESTORE", b"a4:corrupt", 0, b"not-a-valid-dump-payload"),
                "checksum",
                label="corrupt SLOTSRESTORE",
            )
            require(dcli.ping() is True, "dst died after corrupt SLOTSRESTORE")

            # 内层 SPOP 自行传播 SREM，脚本传播实际写命令，外层均不能重复传播。
            members = {"a", "b", "c", "d", "e"}
            dcli.sadd("wrapped:set", *members)
            status, popped = dcli.execute_command("SLOTSMGRT-EXEC-WRAPPER", "wrapped:set", "SPOP", "wrapped:set", 2)
            remaining = members - set(popped)
            require(status == 2 and len(remaining) == 3 and dcli.smembers("wrapped:set") == remaining,
                    "wrapped SPOP changed the wrong members")
            dcli.set("wrapped:n", "0")
            result = dcli.execute_command("SLOTSMGRT-EXEC-WRAPPER", "wrapped:n", "EVAL",
                                          "return redis.call('INCR',KEYS[1])", 1, "wrapped:n")
            require(result == [2, 1], "wrapped EVAL failed")

            # Record PEXPIRETIME before restart, sleep 1.2s, restart dst from AOF, verify absolute expiry unchanged
            expire_before = int(dcli.execute_command("PEXPIRETIME", keys["ttl_key"]))
            dcli.close()
            dcli_raw.close()
            time.sleep(1.2)
            dst.stop()
            dst.start()
            dcli2 = dst.client()
            verify_seven_types(dcli2, keys, check_ttl=True)
            require(dcli2.smembers("wrapped:set") == remaining, "AOF replayed wrapped SPOP twice")
            require(dcli2.get("wrapped:n") == "1", "AOF replayed wrapped EVAL twice")
            expire_after = int(dcli2.execute_command("PEXPIRETIME", keys["ttl_key"]))
            require(
                abs(expire_after - expire_before) <= 5,
                "AOF replay shifted PEXPIRETIME: before={} after={}".format(expire_before, expire_after),
            )
            require(to_text(dcli2.execute_command("SLOTSCHECK")) == "OK", "dst SLOTSCHECK after AOF reload failed")
            dcli2.close()
            scli.close()
            scli_raw.close()
            case.set(
                types_verified=list(keys.keys()),
                corrupt_error=corrupt_err,
                pexpiretime_before=expire_before,
                pexpiretime_after=expire_after,
            )
        finally:
            dst.stop()
            src.stop()


def case_a5_mixed_rdb_export_parse(evidence, ctx):
    """A5: VALKEY081 export, rate-limit, valkey-check-rdb, and dashboard mixed v81 RDB analysis."""
    with evidence.case(
        "valkey-a5-mixed-rdb-export-parse",
        "A5: VALKEY081 export + rate-limit + mixed v81 RDB (HFE/btree/Path Hash/stream) dashboard analysis",
    ) as case:
        workdir = ctx["workdir"] / "a5"
        inst = ValkeyInstance(ctx["bin_dir"], workdir, "a5-export", rdb_export_auth=EXPORT_SECRET)
        created_job_id = None
        try:
            inst.start()
            cli = inst.client()
            keys = seed_seven_types(cli, "a5")
            # Add a Stream + ~1.5 MB incompressible payload so RDB stays > 1 MB and rate-limit is observable
            cli.xadd("a5:stream", {"seq": "1", "msg": "hello"})
            cli.xadd("a5:stream", {"seq": "2", "msg": "world"})
            cli_raw = inst.client(decode_responses=False)
            try:
                for i in range(6):
                    cli_raw.set("a5:blob:{}".format(i), os.urandom(262144))
            finally:
                cli_raw.close()
            expected_keys = cli.dbsize()

            # Before BGSAVE: 404; wrong auth: 403
            st_403, _, _ = export_rdb(inst.addr, "wrong-secret")
            require(st_403 == 403, "expected 403 on wrong auth, got {}".format(st_403))
            st_404, _, _ = export_rdb(inst.addr, EXPORT_SECRET)
            require(st_404 == 404, "expected 404 before BGSAVE, got {}".format(st_404))

            save_and_wait(cli)

            # Unlimited export: verify VALKEY081 header, exact byte match with disk RDB, valkey-check-rdb
            t0 = time.monotonic()
            st_200, body, _ = export_rdb(inst.addr, EXPORT_SECRET)
            unlimited_sec = round(time.monotonic() - t0, 3)
            require(st_200 == 200, "expected 200 export, got {}".format(st_200))
            magic = body[:9].decode("ascii", errors="replace")
            require(re.fullmatch(r"VALKEY\d{3}", magic), "unexpected RDB header magic {!r}".format(magic))
            disk_bytes = inst.rdb_path.read_bytes()
            require(
                hashlib.sha256(body).hexdigest() == hashlib.sha256(disk_bytes).hexdigest(),
                "exported RDB sha256 differs from BGSAVE file",
            )

            check_rdb = ctx["bin_dir"] / "valkey-check-rdb"
            if check_rdb.is_file():
                res = vlib.run([check_rdb, inst.rdb_path], cwd=workdir, timeout=30, check=False)
                require(res["returncode"] == 0, "valkey-check-rdb failed: {}".format(res["stderr"]))

            # Runtime CONFIG SET codis-rdb-export-rate-limit takes effect (rate strictly < body size)
            rate_bps = max(1024, len(body) // 2)  # target ~2 seconds
            cli.config_set("codis-rdb-export-rate-limit", str(rate_bps))
            t1 = time.monotonic()
            st_rl, body_rl, _ = export_rdb(inst.addr, EXPORT_SECRET)
            limited_sec = round(time.monotonic() - t1, 3)
            require(st_rl == 200 and body_rl == body, "rate-limited export corrupted body")
            require(
                limited_sec >= 0.8,
                "rate limit {} B/s did not throttle {} B transfer (elapsed {}s)".format(rate_bps, len(body), limited_sec),
            )
            cli.close()

            # If a live cluster with dashboard is provided, upload this mixed v81 RDB and verify parser counts!
            dashboard_summary = None
            cluster = ctx.get("cluster")
            if cluster:
                boundary = "----ValkeyMixedRDB{}".format(vlib.new_run_id())
                options_json = json.dumps(DEFAULT_RDB_OPTIONS).encode("utf-8")
                parts = [
                    b"--" + boundary.encode() + b"\r\n"
                    b'Content-Disposition: form-data; name="options"\r\n'
                    b"Content-Type: application/json\r\n\r\n" + options_json + b"\r\n",
                    b"--" + boundary.encode() + b"\r\n"
                    b'Content-Disposition: form-data; name="file"; filename="valkey92-mixed.rdb"\r\n'
                    b"Content-Type: application/octet-stream\r\n\r\n" + body + b"\r\n",
                    b"--" + boundary.encode() + b"--\r\n",
                ]
                payload = b"".join(parts)
                url = vlib.topom_url(cluster, "/api/topom/rdb-analysis/upload/{xauth}")
                import urllib.request

                req = urllib.request.Request(
                    url,
                    data=payload,
                    method="POST",
                    headers={"Content-Type": "multipart/form-data; boundary=" + boundary},
                )
                with urllib.request.urlopen(req, timeout=60) as resp:
                    up_data = json.loads(resp.read().decode("utf-8"))
                created_job_id = up_data["id"]
                deadline = time.time() + 60
                job = None
                while time.time() < deadline:
                    st_j, job = vlib.topom_json(
                        cluster, "GET", "/api/topom/rdb-analysis/{xauth}/" + created_job_id
                    )
                    require(st_j == 200, "GET rdb job returned HTTP {}".format(st_j))
                    if job.get("status") in TERMINAL_RDB_STATUSES:
                        break
                    time.sleep(0.3)
                require(
                    job and job.get("status") == "done",
                    "mixed v81 RDB analysis did not succeed: {!r}".format(job),
                )
                objects_read = int(job.get("objects_read") or 0)
                require(
                    objects_read == expected_keys,
                    "dashboard RDB parser objects_read={}, expected {} (INFO keyspace)".format(
                        objects_read, expected_keys
                    ),
                )
                dashboard_summary = {
                    "job_id": created_job_id,
                    "objects_read": objects_read,
                    "file_size": job.get("file_size"),
                }

            case.set(
                magic=magic,
                rdb_bytes=len(body),
                expected_keys=expected_keys,
                unlimited_sec=unlimited_sec,
                rate_limit_bps=rate_bps,
                limited_sec=limited_sec,
                dashboard_analysis=dashboard_summary,
            )
        finally:
            if created_job_id and ctx.get("cluster"):
                try:
                    vlib.topom_json(
                        ctx["cluster"], "PUT", "/api/topom/rdb-analysis/remove/{xauth}/" + created_job_id
                    )
                except Exception:  # noqa: BLE001
                    pass
            inst.stop()


def case_a6_iothreads_coexistence(evidence, ctx):
    """A6 (functional): io-threads 4 active + RDB export + RESP traffic + async migration + pubsub."""
    with evidence.case(
        "valkey-a6-iothreads-coexistence",
        "A6: io-threads 4 active with concurrent RDB export, RESP traffic, async migration, and PubSub",
    ) as case:
        workdir = ctx["workdir"] / "a6"
        src = ValkeyInstance(
            ctx["bin_dir"],
            workdir,
            "io-src",
            rdb_export_auth=EXPORT_SECRET,
            extra=["io-threads 4", "io-threads-always-active yes"],
        )
        dst = ValkeyInstance(ctx["bin_dir"], workdir, "io-dst", extra=["io-threads 4"])
        try:
            src.start()
            dst.start()
            scli = src.client()
            dcli = dst.client()

            srv_info = scli.info("server")
            require(
                int(srv_info.get("io_threads_active", 0)) == 1,
                "io_threads_active={}, expected 1".format(srv_info.get("io_threads_active")),
            )

            # Seed keys for RDB export and async migration
            pipe = scli.pipeline(transaction=False)
            for i in range(400):
                pipe.set("{{iomig}}:k{}".format(i), "payload-" + ("x" * 512))
            for i in range(200):
                pipe.set("iokeep:{}".format(i), "keep-{}".format(i))
            pipe.execute()
            save_and_wait(scli)

            # Concurrent workers: RESP reader/writer, HTTP RDB export, PubSub, and async migration
            errors = []
            pubsub_received = []
            stop_evt = threading.Event()

            def resp_worker():
                c = src.client(timeout=10)
                try:
                    idx = 0
                    while not stop_evt.is_set() and idx < 300:
                        k = "io:live:{}".format(idx % 50)
                        c.set(k, str(idx))
                        got = c.get(k)
                        if got != str(idx):
                            errors.append("resp mismatch on {}: {}".format(k, got))
                            return
                        idx += 1
                except Exception as err:  # noqa: BLE001
                    errors.append("resp_worker: {}".format(err))
                finally:
                    c.close()

            def export_worker():
                try:
                    for _ in range(3):
                        st, body, _ = export_rdb(src.addr, EXPORT_SECRET, timeout=30)
                        if st != 200 or not body.startswith(b"VALKEY"):
                            errors.append("export_worker: status={} magic={!r}".format(st, body[:9]))
                            return
                except Exception as err:  # noqa: BLE001
                    errors.append("export_worker: {}".format(err))

            def pubsub_worker():
                sub_cli = src.client(timeout=10)
                pub_cli = src.client(timeout=10)
                ps = sub_cli.pubsub(ignore_subscribe_messages=True)
                try:
                    ps.subscribe("valkey:a6:chan")
                    time.sleep(0.1)
                    for i in range(20):
                        pub_cli.publish("valkey:a6:chan", "msg-{}".format(i))
                    deadline = time.time() + 10
                    while len(pubsub_received) < 20 and time.time() < deadline:
                        msg = ps.get_message(timeout=0.5)
                        if msg and msg.get("type") == "message":
                            pubsub_received.append(msg.get("data"))
                    if len(pubsub_received) < 20:
                        errors.append("pubsub received {}/20 messages".format(len(pubsub_received)))
                except Exception as err:  # noqa: BLE001
                    errors.append("pubsub_worker: {}".format(err))
                finally:
                    ps.close()
                    sub_cli.close()
                    pub_cli.close()

            threads = [
                threading.Thread(target=resp_worker, daemon=True),
                threading.Thread(target=resp_worker, daemon=True),
                threading.Thread(target=export_worker, daemon=True),
                threading.Thread(target=pubsub_worker, daemon=True),
            ]
            for t in threads:
                t.start()

            # Run async slot migration concurrently while IO threads serve RESP/export/pubsub
            mig_slot = codis_hash_slot("{iomig}:k0")
            moved_total = 0
            while True:
                res = normalize_list(
                    scli.execute_command("SLOTSMGRTTAGSLOT-ASYNC", "127.0.0.1", dst.port, 10000, 100, 131072, mig_slot, 100)
                )
                moved_total += int(res[0])
                if int(res[1]) == 0:
                    break

            stop_evt.set()
            for t in threads:
                t.join(timeout=20)

            require(not errors, "concurrent io-threads errors: {!r}".format(errors))
            require(moved_total == 400, "moved_total={}, want 400".format(moved_total))
            require(dcli.dbsize() == 400, "dst dbsize={}, want 400".format(dcli.dbsize()))
            require(to_text(scli.execute_command("SLOTSCHECK")) == "OK", "src SLOTSCHECK failed")
            require(to_text(dcli.execute_command("SLOTSCHECK")) == "OK", "dst SLOTSCHECK failed")
            after_server = scli.info("server")
            after_stats = scli.info("stats")
            scli.close()
            dcli.close()
            case.set(
                io_threads_active=after_server.get("io_threads_active"),
                io_threaded_reads_processed=after_stats.get("io_threaded_reads_processed"),
                io_threaded_writes_processed=after_stats.get("io_threaded_writes_processed"),
                async_moved=moved_total,
                pubsub_received=len(pubsub_received),
            )
        finally:
            dst.stop()
            src.stop()


def case_a7_proxy_valkey_commands(evidence, ctx):
    """A7: 14 Valkey 9.2 commands through proxy, MSETEX reject, slot placement & migration."""
    with evidence.case(
        "valkey-a7-proxy-valkey-commands",
        "A7: 14 Valkey 9.2 commands routed via proxy, MSETEX rejected, intact across slot migration",
    ) as case:
        cluster = ctx.get("cluster")
        if not cluster:
            case.skip("--standalone-only (no cluster provided)")
            return

        pcli = addr_client(cluster["proxies"][0]["addr"])
        tag = "v9a7-{}".format(vlib.new_run_id())
        str_key = "{{{}}}:str".format(tag)
        ph_key = "{{{}}}:ph".format(tag)
        slot_id = codis_hash_slot(str_key)
        created_keys = [str_key, ph_key]

        try:
            # 1) INCREX + DELIFEQ
            inc1 = normalize_list(pcli.execute_command("INCREX", str_key, "BYINT", "5"))
            inc2 = normalize_list(pcli.execute_command("INCREX", str_key, "BYINT", "3"))
            require(pcli.get(str_key) == "8", "INCREX result mismatch: get={!r} replies={!r}/{!r}".format(
                pcli.get(str_key), inc1, inc2
            ))
            require(int(pcli.execute_command("DELIFEQ", str_key, "wrong")) == 0, "DELIFEQ deleted wrong value")
            require(int(pcli.execute_command("DELIFEQ", str_key, "8")) == 1, "DELIFEQ failed on matching value")
            require(pcli.exists(str_key) == 0, "key still exists after DELIFEQ")

            # 2) All 12 Path Hash commands
            pcli.execute_command("PHSET", ph_key, "/svc/a", "FIELDS", "2", "f1", "v1", "f2", "v2")
            pcli.execute_command(
                "PHMSET", ph_key,
                "/svc/b", "FIELDS", "1", "k", "vb",
                "/svc/b/sub", "FIELDS", "1", "k", "vsub",
            )
            require(
                normalize_list(pcli.execute_command("PHGET", ph_key, "/svc/a", "f1", "f2")) == ["v1", "v2"],
                "PHGET mismatch",
            )
            phmget = normalize_list(
                pcli.execute_command("PHMGET", ph_key, "/svc/a", "FIELDS", "1", "f1", "/svc/b", "FIELDS", "1", "k")
            )
            require(phmget == ["v1", "vb"], "PHMGET mismatch: {!r}".format(phmget))
            phgetall = normalize_list(pcli.execute_command("PHGETALL", ph_key, "/svc/a"))
            require(dict(zip(phgetall[0::2], phgetall[1::2])) == {"f1": "v1", "f2": "v2"}, "PHGETALL mismatch")
            require(int(pcli.execute_command("PHPATHCOUNT", ph_key)) == 3, "PHPATHCOUNT != 3")
            require(int(pcli.execute_command("PHPATHEXISTS", ph_key, "/svc/b/sub")) == 1, "PHPATHEXISTS != 1")
            pscan = normalize_list(pcli.execute_command("PHPATHSCAN", ph_key, "0"))
            require(isinstance(pscan, list) and len(pscan) == 2 and len(pscan[1]) >= 1, "PHPATHSCAN: {!r}".format(pscan))
            prefixes = normalize_list(pcli.execute_command("PHPREFIXES", ph_key, "/svc/b/sub/leaf"))
            require("/svc/b" in prefixes and "/svc/b/sub" in prefixes, "PHPREFIXES: {!r}".format(prefixes))
            fscan = normalize_list(pcli.execute_command("PHSCAN", ph_key, "/svc/a", "0"))
            require(isinstance(fscan, list) and len(fscan) == 2 and "f1" in fscan[1], "PHSCAN: {!r}".format(fscan))

            # 3) Verify placement on owning master
            stats = vlib.topom_stats(cluster)
            owner_gid = None
            for slot in stats.get("slots") or []:
                if slot.get("id") == slot_id:
                    owner_gid = slot.get("group_id")
                    break
            require(owner_gid is not None, "slot {} owner not found".format(slot_id))
            other_gids = [g["gid"] for g in cluster["groups"] if g["gid"] != owner_gid]
            for g in cluster["groups"]:
                m = g["servers"][0]
                mc = addr_client(m["addr"])
                exists = mc.exists(ph_key)
                mc.close()
                if g["gid"] == owner_gid:
                    require(exists == 1, "ph_key missing on owning group {}".format(owner_gid))
                else:
                    require(exists == 0, "ph_key leaked to non-owning group {}".format(g["gid"]))

            # 4) Migrate the slot to another group and re-read Path Hash via proxy
            def _slot_owner(slots, sid):
                for slot in slots:
                    if slot.get("id") == sid:
                        return slot.get("backend_addr_group_id", slot.get("group_id"))
                return None

            migrated_to = None
            if other_gids:
                target_gid = other_gids[0]
                admin_port = cluster["dashboard"]["port"]
                vlib.admin_cmd(
                    ctx["repo"], admin_port, "--slot-action", "--create", "--sid={}".format(slot_id), "--gid={}".format(target_gid)
                )
                vlib.wait_slot_actions_drained(
                    ctx["repo"], admin_port, timeout=60, expect=lambda slots: _slot_owner(slots, slot_id) == target_gid
                )
                migrated_to = target_gid
                require(
                    normalize_list(pcli.execute_command("PHGET", ph_key, "/svc/a", "f1", "f2")) == ["v1", "v2"],
                    "PHGET after slot migration failed",
                )
                # Migrate back to keep topology tidy
                vlib.admin_cmd(
                    ctx["repo"], admin_port, "--slot-action", "--create", "--sid={}".format(slot_id), "--gid={}".format(owner_gid)
                )
                vlib.wait_slot_actions_drained(
                    ctx["repo"], admin_port, timeout=60, expect=lambda slots: _slot_owner(slots, slot_id) == owner_gid
                )
                vlib.admin_cmd(ctx["repo"], admin_port, "--resync-group", "--all")
                vlib.wait_groups_synced(cluster, timeout=60)

            # 5) PHDEL / PHPATHDEL
            pcli.execute_command("PHDEL", ph_key, "/svc/a", "f2")
            require(
                normalize_list(pcli.execute_command("PHGET", ph_key, "/svc/a", "f1", "f2")) == ["v1", None],
                "PHDEL mismatch",
            )
            pcli.execute_command("PHPATHDEL", ph_key, "/svc/b", "WITHSUBPATHS")
            require(int(pcli.execute_command("PHPATHCOUNT", ph_key)) == 1, "PHPATHDEL WITHSUBPATHS mismatch")

            # 6) MSETEX explicitly rejected without breaking the connection
            msetex_err = expect_redis_error(
                lambda: pcli.execute_command("MSETEX", "2", "a7:m1", "1", "a7:m2", "2", "EX", "60"),
                "not allowed",
                label="MSETEX via proxy",
            )
            require(pcli.ping() is True, "proxy connection broke after MSETEX rejection")

            case.set(
                slot_id=slot_id,
                owner_gid=owner_gid,
                migrated_to=migrated_to,
                commands_verified=14,
                msetex_error=msetex_err,
            )
        finally:
            try:
                pcli.delete(*created_keys)
            except Exception:  # noqa: BLE001
                pass
            pcli.close()


def case_a8_node_admission(evidence, ctx):
    """A8: dashboard rejects bare Valkey (codis-enabled no) on group-add; stats show valkey_version."""
    with evidence.case(
        "valkey-a8-node-admission",
        "A8: bare Valkey (codis-enabled no) rejected by dashboard admission; stats expose valkey_version",
    ) as case:
        cluster = ctx.get("cluster")
        if not cluster:
            case.skip("--standalone-only (no cluster provided)")
            return

        workdir = ctx["workdir"] / "a8"
        bare = ValkeyInstance(ctx["bin_dir"], workdir, "bare-valkey", codis_enabled=False)
        try:
            bare.start()
            admin_port = cluster["dashboard"]["port"]
            gid = cluster["groups"][0]["gid"]
            res = vlib.admin_cmd(
                ctx["repo"],
                admin_port,
                "--group-add",
                "--gid={}".format(gid),
                "--addr={}".format(bare.addr),
                check=False,
            )
            combined = (res["stdout"] or "") + "\n" + (res["stderr"] or "")
            require(res["returncode"] != 0, "dashboard accepted bare Valkey {!r}!".format(bare.addr))
            require(
                "slotsinfo" in combined.lower() or "codis mode is disabled" in combined.lower(),
                "unexpected rejection message for bare Valkey: {}".format(combined[:600]),
            )

            # Confirm bare node did not enter group models and valkey_version is visible on existing servers
            stats = vlib.topom_stats(cluster)
            models = (stats.get("group") or {}).get("models") or []
            all_addrs = [s.get("server") for m in models for s in (m.get("servers") or [])]
            require(bare.addr not in all_addrs, "bare Valkey leaked into group models!")

            server_stats = (stats.get("group") or {}).get("stats") or {}
            versions = {}
            for addr, st in server_stats.items():
                st = st or {}
                info = st.get("stats") or {}
                top_ver = st.get("valkey_version")
                info_ver = info.get("valkey_version")
                versions[addr] = {"valkey_version": top_ver, "info_valkey_version": info_ver}
                require(
                    str(top_ver or "").startswith(VALKEY_VERSION),
                    "server {} RedisStats.valkey_version={!r}, want prefix {}".format(addr, top_ver, VALKEY_VERSION),
                )
                require(
                    str(info_ver or "").startswith(VALKEY_VERSION),
                    "server {} stats.valkey_version={!r}, want prefix {}".format(addr, info_ver, VALKEY_VERSION),
                )

            case.set(
                bare_addr=bare.addr,
                rejection_message=combined.strip()[:400],
                cluster_valkey_versions=versions,
            )
        finally:
            bare.stop()


# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------


ALL_CASES = (
    ("a0", case_a0_config_and_guards),
    ("a1-hash", case_a1_slot_hash_and_tagindex),
    ("a1-repl", case_a1_replication_swapdb),
    ("a2", case_a2_sync_migration_wrapper),
    ("a3", case_a3_async_migration_fence),
    ("a3-retry", case_a3_async_retry),
    ("a4", case_a4_slotsrestore_types_ttl),
    ("a5", case_a5_mixed_rdb_export_parse),
    ("a6", case_a6_iothreads_coexistence),
    ("a7", case_a7_proxy_valkey_commands),
    ("a8", case_a8_node_admission),
)


def build_parser():
    parser = argparse.ArgumentParser(
        description="Run Valkey 9.2.1 codis-server engine acceptance checks (A0-A8) and write Evidence JSON."
    )
    parser.add_argument("--repo", help="repository root (default: auto-detected)")
    parser.add_argument(
        "--cluster",
        help="path to cluster.json (needed for A5 dashboard analysis, A7 proxy commands, A8 admission)",
    )
    parser.add_argument(
        "--standalone-only",
        action="store_true",
        help="run only engine-level cases (A0-A6 without dashboard); skips A7 and A8",
    )
    parser.add_argument(
        "--output",
        help="evidence path (default: <repo>/.runtime/realmachine/run_valkey_engine-<run-id>.json)",
    )
    parser.add_argument(
        "--only",
        action="append",
        choices=[name for name, _ in ALL_CASES],
        default=[],
        help="run only selected case short names (repeatable)",
    )
    parser.add_argument(
        "--skip",
        action="append",
        choices=[name for name, _ in ALL_CASES],
        default=[],
        help="skip selected case short names (repeatable)",
    )
    parser.add_argument("--keep-temp", action="store_true", help="keep temporary instance directories")
    return parser


def main(argv=None):
    args = build_parser().parse_args(argv)
    repo = vlib.find_repo(args.repo)
    cluster_path = Path(args.cluster).expanduser().resolve() if args.cluster else None
    cluster = vlib.load_cluster(cluster_path) if cluster_path else None
    if not cluster and not args.standalone_only:
        raise SystemExit("pass --cluster <cluster.json> or --standalone-only")

    run_id = vlib.new_run_id()
    output = (
        Path(args.output).expanduser().resolve()
        if args.output
        else repo / ".runtime" / "realmachine" / "run_valkey_engine-{}.json".format(run_id)
    )
    evidence = vlib.Evidence(
        SCRIPT, FEATURE, SCOPE, cluster_path=str(cluster_path) if cluster_path else None
    )
    evidence.attach_repo(repo)

    if redis is None:
        def missing_sdk():
            with evidence.case("valkey-sdk-check", "official Python redis SDK is installed") as case:
                case.blocked(INSTALL_HINT)
            return evidence.exit_code()

        return vlib.main_guard(evidence, missing_sdk, output)

    bin_dir = Path(cluster["bin_dir"]) if cluster else (repo / "bin")
    output.parent.mkdir(parents=True, exist_ok=True)
    workdir = Path(tempfile.mkdtemp(prefix="codis-valkey-engine-", dir=str(output.parent)))
    ctx = {
        "repo": repo,
        "cluster": cluster,
        "cluster_path": cluster_path,
        "bin_dir": bin_dir,
        "workdir": workdir,
    }
    evidence.note("redis-py version: {}".format(getattr(redis, "__version__", "unknown")))

    def run():
        try:
            vlib.require_binaries(bin_dir, ["codis-server"])
            only_set = set(args.only or ())
            skip_set = set(args.skip or ())
            for short_name, fn in ALL_CASES:
                if only_set and short_name not in only_set:
                    continue
                if short_name in skip_set:
                    with evidence.case("valkey-" + short_name, "skipped by --skip") as case:
                        case.skip("--skip")
                    continue
                fn(evidence, ctx)
            return evidence.exit_code()
        finally:
            if not args.keep_temp:
                shutil.rmtree(workdir, ignore_errors=True)

    return vlib.main_guard(evidence, run, output)


if __name__ == "__main__":
    sys.exit(main())
