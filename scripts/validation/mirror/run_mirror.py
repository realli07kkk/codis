#!/usr/bin/env python3
"""Real-machine functional validation for Proxy Command Mirror (phase 1).

Drives ``proxy.toml`` static mirror configuration against a running validation
cluster plus a disposable standalone Valkey 9.2.1 mirror target, using the
official ``redis`` Python SDK (``pip3 install -r scripts/validation/requirements.txt``).

Scope: correctness, filtering/trigger semantics, fault isolation & recovery,
and Codis ACL linkage (excluding P50/P99 latency benchmarks).

Cases:
  * mirror-precheck                - stats omitted when disabled, self-loop rejected, password redacted
  * mirror-baseline-write          - mode=write + trigger=success + AUTH + multi-DB + DBSIZE/value parity + ResetStats
  * mirror-filter-and-trigger      - denylist/local-reject, WRONGTYPE success vs dispatch, mode=all + hot key cache
  * mirror-fault-kill-recover      - SIGKILL mirror target during writes, zero client errors, stale drain & reconnect
  * mirror-fault-stop-backpressure - SIGSTOP freeze + bounded queue backpressure + mirror_io_timeout + SIGCONT recovery
  * mirror-acl-linkage             - codis_acl_enabled + trigger=success: NOPERM not mirrored, ForcedDB routes DB

Every case restores the original proxy-0 TOML config (and ACL state) in ``finally``.

Usage:
    python3 scripts/validation/mirror/run_mirror.py --cluster <cluster.json>
"""

import argparse
import hashlib
import json
import os
import shutil
import signal
import sys
import tempfile
import threading
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import vlib

try:
    import redis
except ImportError:
    redis = None

SCRIPT = "scripts/validation/mirror/run_mirror.py"
FEATURE = "proxy-mirror"
SCOPE = (
    "Proxy command mirror phase 1 (proxy.toml static config): zero-loss write "
    "baseline, AUTH & multi-DB, filter/trigger modes, SIGKILL/SIGSTOP fault "
    "isolation & recovery, and Codis ACL linkage; latency benchmarks are out of scope"
)
INSTALL_HINT = (
    "official Python Redis SDK is required: "
    "pip3 install -r scripts/validation/requirements.txt"
)

MIRROR_PASS = "mirror-validation-secret"


# ---------------------------------------------------------------------------
# helpers
# ---------------------------------------------------------------------------


def require(condition, message):
    if not condition:
        raise vlib.ValidationError(message)


def rclient(host, port, db=0, username=None, password=None, decode_responses=True, timeout=10):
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


def proxy_client(cluster, index=0, **kwargs):
    host, port = vlib.split_addr(vlib.connect_addr(cluster["proxies"][index]["addr"]))
    return rclient(host, port, **kwargs)


def master_clients(cluster, db=0):
    clients = []
    for group in cluster["groups"]:
        master = group["servers"][0]
        host, port = vlib.split_addr(vlib.connect_addr(master["addr"]))
        clients.append(rclient(host, port, db=db))
    return clients


def sum_masters_dbsize(cluster, db=0):
    total = 0
    for cli in master_clients(cluster, db=db):
        try:
            total += int(cli.dbsize())
        finally:
            cli.close()
    return total


def proxy_full_stats(cluster, index=0):
    return vlib.proxy_stats(cluster["proxies"][index]["admin_addr"])


def proxy_xauth(cluster, index=0):
    """Compute proxy xauth = rpc.NewXAuth(product_name, product_auth, token)."""
    admin = vlib.connect_addr(cluster["proxies"][index]["admin_addr"])
    url = "http://{}/proxy/model".format(admin)
    status, model = vlib.http_json("GET", url)
    require(status == 200 and isinstance(model, dict) and model.get("token"),
            "GET {} returned HTTP {}: {!r}".format(url, status, model))
    product_name = model.get("product_name") or cluster["product"]
    product_auth = cluster.get("product_auth") or ""
    raw = "Codis-XAuth-[{}]-[{}]-[{}]".format(product_name, product_auth, model["token"])
    return hashlib.sha256(raw.encode("utf-8")).hexdigest()[:32]


def proxy_simple_stats(cluster, index=0):
    admin = vlib.connect_addr(cluster["proxies"][index]["admin_addr"])
    url = "http://{}/api/proxy/stats/{}".format(admin, proxy_xauth(cluster, index))
    status, data = vlib.http_json("GET", url)
    require(status == 200 and isinstance(data, dict), "GET {} returned HTTP {}: {!r}".format(url, status, data))
    return data


def proxy_overview(cluster, index=0):
    admin = vlib.connect_addr(cluster["proxies"][index]["admin_addr"])
    url = "http://{}/proxy".format(admin)
    status, data = vlib.http_json("GET", url)
    require(status == 200 and isinstance(data, dict), "GET {} returned HTTP {}: {!r}".format(url, status, data))
    return data


def proxy_reset_stats(cluster, index=0):
    admin = vlib.connect_addr(cluster["proxies"][index]["admin_addr"])
    url = "http://{}/api/proxy/stats/reset/{}".format(admin, proxy_xauth(cluster, index))
    status, data = vlib.http_json("PUT", url)
    require(status == 200, "PUT {} returned HTTP {}: {!r}".format(url, status, data))
    return data


def mirror_stats(cluster, index=0):
    return proxy_full_stats(cluster, index).get("mirror")


def wait_mirror_drained(cluster, index=0, min_replies=0, timeout=15):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        last = mirror_stats(cluster, index) or {}
        if (
            int(last.get("queued") or 0) == 0
            and int(last.get("queued_bytes") or 0) == 0
            and int(last.get("inflight") or 0) == 0
            and int(last.get("replies") or 0) >= min_replies
        ):
            return last
        time.sleep(0.1)
    raise vlib.ValidationError("mirror did not drain within {}s (min_replies={}): {!r}".format(timeout, min_replies, last))


def wait_mirror_condition(cluster, predicate, desc, index=0, timeout=15):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        last = mirror_stats(cluster, index) or {}
        if predicate(last):
            return last
        time.sleep(0.15)
    raise vlib.ValidationError("mirror condition '{}' not met within {}s: {!r}".format(desc, timeout, last))


def restore_proxy0(ctx, note=SCRIPT):
    conf = Path(ctx["cluster"]["proxies"][0]["conf"])
    conf.write_text(ctx["original_proxy0_conf"], encoding="utf-8")
    vlib.restart_proxy(ctx["cluster"], ctx["cluster_path"], 0, ctx["repo"], note=note)


def restart_proxy0(ctx, set_values):
    # Reset from original config before applying overrides so earlier case keys never leak.
    conf = Path(ctx["cluster"]["proxies"][0]["conf"])
    conf.write_text(ctx["original_proxy0_conf"], encoding="utf-8")
    vlib.restart_proxy_with_config(
        ctx["cluster"], ctx["cluster_path"], 0, ctx["repo"], note=SCRIPT, set_values=set_values
    )


def put_acl(cluster, body):
    status, data = vlib.topom_json(cluster, "PUT", "/api/topom/acl/{xauth}", body=body)
    require(status == 200 and isinstance(data, dict), "PUT acl returned HTTP {}: {!r}".format(status, data))
    return data


class MirrorTarget(object):
    """Disposable standalone Valkey 9.2.1 (codis-enabled no) acting as mirror target."""

    def __init__(self, bin_dir, workdir, name, *, password=None, port=None):
        self.bin_path = Path(bin_dir) / "codis-server"
        self.name = name
        self.port = int(port) if port else vlib.free_port()
        self.password = password
        self.root = Path(workdir) / name
        self.data_dir = self.root / "data"
        self.data_dir.mkdir(parents=True, exist_ok=True)
        self.conf_path = self.root / "{}.conf".format(name)
        self.log_path = self.root / "{}.log".format(name)
        self.proc = None
        self.paused = False

        lines = [
            "port {}".format(self.port),
            "bind 127.0.0.1",
            "protected-mode no",
            "daemonize no",
            "codis-enabled no",
            "databases 16",
            'save ""',
            "appendonly no",
            "dir {}".format(self.data_dir),
        ]
        if password:
            lines.append('requirepass "{}"'.format(password))
        self.conf_path.write_text("\n".join(lines) + "\n", encoding="utf-8")

    @property
    def addr(self):
        return "127.0.0.1:{}".format(self.port)

    def start(self, timeout=15):
        self.proc = vlib.ManagedProcess(
            self.name,
            [self.bin_path, self.conf_path],
            cwd=self.root,
            log_path=self.log_path,
        ).start()
        self.paused = False
        deadline = time.time() + timeout
        last_err = None
        while time.time() < deadline:
            if not self.proc.is_running():
                rc = self.proc.proc.returncode if self.proc.proc is not None else None
                tail = vlib.read_text(self.log_path, limit=2000)
                raise vlib.ValidationError(
                    "mirror target {} exited (rc={}, bin={}, log={}): {}".format(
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
            time.sleep(0.1)
        raise vlib.ValidationError(
            "mirror target {} failed PING (bin={}, log={}): {}".format(
                self.name, self.bin_path, self.log_path, last_err
            )
        )

    def pause(self):
        if self.proc is not None and self.proc.is_running():
            os.kill(self.proc.pid, signal.SIGSTOP)
            self.paused = True

    def resume(self):
        if self.proc is not None and self.paused:
            try:
                os.kill(self.proc.pid, signal.SIGCONT)
            except OSError:
                pass
            self.paused = False

    def kill(self):
        self.resume()
        if self.proc is not None:
            if self.proc.proc is not None and self.proc.is_running():
                try:
                    self.proc.proc.kill()
                    self.proc.proc.wait(timeout=5)
                except OSError:
                    pass
            self.proc.stop()
            self.proc = None

    def stop(self):
        self.resume()
        if self.proc is not None:
            self.proc.stop()
            self.proc = None

    def client(self, db=0, timeout=10):
        return rclient("127.0.0.1", self.port, db=db, password=self.password, timeout=timeout)


def cleanup_cluster_keys(cluster, keys_by_db):
    for db, keys in keys_by_db.items():
        if not keys:
            continue
        cli = proxy_client(cluster, 0, db=db)
        try:
            for i in range(0, len(keys), 200):
                cli.delete(*keys[i : i + 200])
        except Exception:  # noqa: BLE001
            pass
        finally:
            cli.close()


# ---------------------------------------------------------------------------
# cases
# ---------------------------------------------------------------------------


def case_precheck(evidence, ctx):
    """Disabled mirror omits stats block; self-loop rejected; mirror_password redacted."""
    with evidence.case(
        "mirror-precheck",
        "disabled mirror omits stats block; self-loop config rejected; mirror_password redacted",
    ) as case:
        cluster = ctx["cluster"]
        stats_disabled = proxy_full_stats(cluster, 0)
        require(
            "mirror" not in stats_disabled or stats_disabled["mirror"] is None,
            "disabled proxy unexpectedly exposed mirror stats: {!r}".format(stats_disabled.get("mirror")),
        )

        # Verify self-loop rejection using a temporary proxy config (does not touch live cluster)
        tmp_dir = ctx["workdir"] / "self-loop"
        tmp_dir.mkdir(parents=True, exist_ok=True)
        bad_port = vlib.free_port()
        bad_admin = vlib.free_port()
        bad_conf = tmp_dir / "self-loop.toml"
        vlib.render_proxy_conf(
            bad_conf,
            product=cluster["product"],
            admin_port=bad_admin,
            proxy_port=bad_port,
            extra={
                "mirror_enabled": True,
                "mirror_addr": "127.0.0.1:{}".format(bad_port),
            },
        )
        res = vlib.run(
            [ctx["bin_dir"] / "codis-proxy", "-c", bad_conf],
            cwd=ctx["repo"],
            timeout=10,
            check=False,
        )
        combined = (res["stdout"] or "") + "\n" + (res["stderr"] or "")
        require(res["returncode"] != 0, "codis-proxy accepted self-loop mirror_addr!")
        require(
            "points at this proxy" in combined.lower() or "mirroring to itself" in combined.lower(),
            "unexpected self-loop error: {}".format(combined[:600]),
        )

        # Enable mirror with password and verify /proxy overview redacts mirror_password
        target = MirrorTarget(ctx["bin_dir"], ctx["workdir"], "precheck-target", password=MIRROR_PASS)
        try:
            target.start()
            restart_proxy0(
                ctx,
                {
                    "mirror_enabled": True,
                    "mirror_addr": target.addr,
                    "mirror_password": MIRROR_PASS,
                    "mirror_mode": "write",
                    "mirror_trigger": "success",
                },
            )
            ov = proxy_overview(cluster, 0)
            ov_text = json.dumps(ov)
            require(MIRROR_PASS not in ov_text, "mirror_password leaked in /proxy overview JSON!")
            mstats = mirror_stats(cluster, 0)
            require(
                isinstance(mstats, dict) and mstats.get("enabled") is True and mstats.get("addr") == target.addr,
                "mirror stats missing or wrong after enable: {!r}".format(mstats),
            )
            case.set(
                self_loop_rc=res["returncode"],
                self_loop_matched="points at this proxy",
                mirror_enabled_addr=mstats.get("addr"),
                password_redacted=True,
            )
        finally:
            target.stop()
            restore_proxy0(ctx)


def case_baseline_write(evidence, ctx):
    """Zero-loss write baseline: multi-type + Valkey PHSET/INCREX + multi-DB + AUTH + ResetStats."""
    with evidence.case(
        "mirror-baseline-write",
        "mode=write, trigger=success: zero-loss DBSIZE/value parity across DB 0 & DB 2, GET excluded, ResetStats",
    ) as case:
        cluster = ctx["cluster"]
        target = MirrorTarget(ctx["bin_dir"], ctx["workdir"], "baseline-target", password=MIRROR_PASS)
        prefix = "mir:base:{}".format(vlib.new_run_id())
        keys_by_db = {0: [], 2: []}
        try:
            target.start()
            restart_proxy0(
                ctx,
                {
                    "mirror_enabled": True,
                    "mirror_addr": target.addr,
                    "mirror_password": MIRROR_PASS,
                    "mirror_mode": "write",
                    "mirror_trigger": "success",
                    "mirror_queue_size": 4096,
                    "mirror_max_pipeline": 4096,
                },
            )

            before_db0 = sum_masters_dbsize(cluster, db=0)
            before_db2 = sum_masters_dbsize(cluster, db=2)

            p0 = proxy_client(cluster, 0, db=0)
            p2 = proxy_client(cluster, 0, db=2)
            try:
                # Write 200 string keys + INCR + MSET + DEL + hash/list/set/zset + Valkey PHSET/INCREX in DB 0
                pipe = p0.pipeline(transaction=False)
                for i in range(200):
                    k = "{}:s:{}".format(prefix, i)
                    keys_by_db[0].append(k)
                    pipe.set(k, "val-{}".format(i))
                pipe.execute()

                # Multi-key MSET (10 keys) + DEL (2 keys) -> net +8 keys
                mset_map = {"{}:m:{}".format(prefix, i): "mv-{}".format(i) for i in range(10)}
                keys_by_db[0].extend(mset_map.keys())
                p0.mset(mset_map)
                p0.delete("{}:m:8".format(prefix), "{}:m:9".format(prefix))

                # Counter + composite types + Valkey 9.2 commands
                k_cnt = "{}:cnt".format(prefix)
                k_hash = "{}:hash".format(prefix)
                k_list = "{}:list".format(prefix)
                k_set = "{}:set".format(prefix)
                k_zset = "{}:zset".format(prefix)
                k_ph = "{}:ph".format(prefix)
                k_inc = "{}:increx".format(prefix)
                keys_by_db[0].extend([k_cnt, k_hash, k_list, k_set, k_zset, k_ph, k_inc])

                for _ in range(5):
                    p0.incr(k_cnt)
                p0.hset(k_hash, mapping={"a": "1", "b": "2"})
                p0.rpush(k_list, "x", "y", "z")
                p0.sadd(k_set, "s1", "s2")
                p0.zadd(k_zset, {"z1": 1.5, "z2": 2.5})
                p0.execute_command("PHSET", k_ph, "/v1", "FIELDS", "1", "f", "ok")
                p0.execute_command("INCREX", k_inc, "BYINT", "7")

                # 50 read commands in DB 0 (must NOT be mirrored in mode=write)
                rpipe = p0.pipeline(transaction=False)
                for i in range(50):
                    rpipe.get("{}:s:{}".format(prefix, i))
                rpipe.execute()

                # 30 string keys in DB 2
                pipe2 = p2.pipeline(transaction=False)
                for i in range(30):
                    k = "{}:db2:{}".format(prefix, i)
                    keys_by_db[2].append(k)
                    pipe2.set(k, "d2-{}".format(i))
                pipe2.execute()
            finally:
                p0.close()
                p2.close()

            expected_db0_delta = 200 + 8 + 7  # 215 live keys
            expected_db2_delta = 30
            expected_write_cmds = 200 + 1 + 1 + 5 + 4 + 2 + 30  # 243 commands

            stats = wait_mirror_drained(cluster, 0, min_replies=expected_write_cmds, timeout=15)
            require(
                int(stats.get("dropped") or 0) == 0 and int(stats.get("lost") or 0) == 0,
                "unexpected drop/loss in baseline: {!r}".format(stats),
            )
            require(int(stats.get("redis_errors") or 0) == 0, "unexpected redis_errors: {!r}".format(stats))
            require(
                stats["commands"] == stats["written"] == stats["replies"],
                "counter invariant broken: {!r}".format(stats),
            )

            # Check StatsCmds vs Stats(0): GET must not appear in mirror.cmd; Stats(0) omits cmd
            cmds = {item["opstr"]: item["calls"] for item in (stats.get("cmd") or [])}
            require("GET" not in cmds, "GET was mirrored in mode=write: {!r}".format(cmds))
            require(cmds.get("SET", 0) >= 230 and cmds.get("MSET", 0) == 1, "mirror.cmd counts unexpected: {!r}".format(cmds))
            simple = proxy_simple_stats(cluster, 0).get("mirror") or {}
            require("cmd" not in simple or not simple.get("cmd"), "Stats(0) unexpectedly returned mirror.cmd")

            # Verify DBSIZE delta and values on mirror target (DB 0 and DB 2)
            after_db0 = sum_masters_dbsize(cluster, db=0)
            after_db2 = sum_masters_dbsize(cluster, db=2)
            m0 = target.client(db=0)
            m2 = target.client(db=2)
            try:
                require(
                    (after_db0 - before_db0) == expected_db0_delta and m0.dbsize() == expected_db0_delta,
                    "DB 0 DBSIZE mismatch: masters_delta={} mirror={} expected={}".format(
                        after_db0 - before_db0, m0.dbsize(), expected_db0_delta
                    ),
                )
                require(
                    (after_db2 - before_db2) == expected_db2_delta and m2.dbsize() == expected_db2_delta,
                    "DB 2 DBSIZE mismatch: masters_delta={} mirror={} expected={}".format(
                        after_db2 - before_db2, m2.dbsize(), expected_db2_delta
                    ),
                )
                # Value checks across all types
                for i in (0, 50, 199):
                    require(m0.get("{}:s:{}".format(prefix, i)) == "val-{}".format(i), "mirror string mismatch")
                require(m0.get("{}:m:0".format(prefix)) == "mv-0" and m0.exists("{}:m:9".format(prefix)) == 0, "mirror MSET/DEL mismatch")
                require(m0.get("{}:cnt".format(prefix)) == "5", "mirror INCR mismatch")
                require(m0.hgetall("{}:hash".format(prefix)) == {"a": "1", "b": "2"}, "mirror hash mismatch")
                require(m0.lrange("{}:list".format(prefix), 0, -1) == ["x", "y", "z"], "mirror list mismatch")
                require(m0.smembers("{}:set".format(prefix)) == {"s1", "s2"}, "mirror set mismatch")
                require(m0.zscore("{}:zset".format(prefix), "z2") == 2.5, "mirror zset mismatch")
                require(list(m0.execute_command("PHGET", "{}:ph".format(prefix), "/v1", "f")) == ["ok"], "mirror PHSET mismatch")
                require(m0.get("{}:increx".format(prefix)) == "7", "mirror INCREX mismatch")
                require(m2.get("{}:db2:29".format(prefix)) == "d2-29", "mirror DB 2 value mismatch")
            finally:
                m0.close()
                m2.close()

            # PUT /api/proxy/stats/reset/{xauth} resets cumulative counters while keeping conns
            proxy_reset_stats(cluster, 0)
            after_reset = mirror_stats(cluster, 0) or {}
            require(
                int(after_reset.get("commands") or 0) == 0
                and int(after_reset.get("written") or 0) == 0
                and int(after_reset.get("replies") or 0) == 0
                and not (after_reset.get("cmd") or []),
                "ResetStats did not clear mirror counters: {!r}".format(after_reset),
            )
            require(len(after_reset.get("conns") or []) >= 2, "ResetStats dropped conns snapshot: {!r}".format(after_reset))

            case.set(
                db0_keys=expected_db0_delta,
                db2_keys=expected_db2_delta,
                commands=stats["commands"],
                dropped=stats["dropped"],
                lost=stats["lost"],
                cmd_ops=cmds,
                reset_verified=True,
            )
        finally:
            cleanup_cluster_keys(cluster, keys_by_db)
            target.stop()
            restore_proxy0(ctx)


def case_filter_and_trigger(evidence, ctx):
    """Denylist/local-reject never mirrored; WRONGTYPE success vs dispatch; mode=all + hot key cache."""
    with evidence.case(
        "mirror-filter-and-trigger",
        "denylist/local-reject excluded; WRONGTYPE success vs dispatch; mode=all mirrors GET except hot key cache hits",
    ) as case:
        cluster = ctx["cluster"]
        target = MirrorTarget(ctx["bin_dir"], ctx["workdir"], "filter-target")
        prefix = "mir:flt:{}".format(vlib.new_run_id())
        str_key = "{}:str".format(prefix)
        hk_key = "{}:hk".format(prefix)
        miss_key = "{}:miss".format(prefix)
        keys_by_db = {0: [str_key, hk_key, miss_key]}
        try:
            target.start()

            # Part A: mode=write, trigger=success
            restart_proxy0(
                ctx,
                {
                    "mirror_enabled": True,
                    "mirror_addr": target.addr,
                    "mirror_mode": "write",
                    "mirror_trigger": "success",
                },
            )
            p = proxy_client(cluster, 0)
            try:
                p.set(str_key, "is-a-string")
                wait_mirror_drained(cluster, 0, min_replies=1)
                proxy_reset_stats(cluster, 0)

                # Local-rejected & denylist commands (must NEVER increment mirror.commands)
                for bad_args in (
                    ("MSET", "only_one_arg"),
                    ("XREAD", "BLOCK", "10", "STREAMS", "{}:s".format(prefix), "0"),
                ):
                    try:
                        p.execute_command(*bad_args)
                    except redis.RedisError:
                        pass
                p.ping()
                p.execute_command("SLOTSMAPPING")

                # Primary-rejected WRONGTYPE under trigger=success -> must NOT mirror
                try:
                    p.lpush(str_key, "bad-type")
                except redis.ResponseError:
                    pass
                time.sleep(0.3)
                st_success = mirror_stats(cluster, 0) or {}
                require(
                    int(st_success.get("commands") or 0) == 0,
                    "local-reject/denylist/WRONGTYPE mirrored under trigger=success: {!r}".format(st_success),
                )
            finally:
                p.close()

            # Part B: trigger=dispatch -> WRONGTYPE IS mirrored and increments redis_errors
            restart_proxy0(
                ctx,
                {
                    "mirror_enabled": True,
                    "mirror_addr": target.addr,
                    "mirror_mode": "write",
                    "mirror_trigger": "dispatch",
                },
            )
            p = proxy_client(cluster, 0)
            try:
                try:
                    p.lpush(str_key, "bad-type-dispatch")
                except redis.ResponseError:
                    pass
                st_dispatch = wait_mirror_condition(
                    cluster,
                    lambda s: int(s.get("redis_errors") or 0) >= 1 and int(s.get("replies") or 0) >= 1,
                    "redis_errors >= 1 under trigger=dispatch",
                )
            finally:
                p.close()

            # Part C: mode=all + hot_key_cache -> uncached GET mirrored, cached GET hit NOT mirrored
            restart_proxy0(
                ctx,
                {
                    "mirror_enabled": True,
                    "mirror_addr": target.addr,
                    "mirror_mode": "all",
                    "mirror_trigger": "success",
                    "hot_key_cache_enabled": True,
                    "hot_key_cache_ttl": "30s",
                    "hot_key_cache_keys": [hk_key],
                },
            )
            p = proxy_client(cluster, 0)
            try:
                p.set(hk_key, "hot-val")
                p.set(miss_key, "cold-val")
                # Prime hot key cache (1st GET misses cache -> forwarded -> mirrored)
                require(p.get(hk_key) == "hot-val", "prime GET failed")
                wait_mirror_drained(cluster, 0, min_replies=3)
                proxy_reset_stats(cluster, 0)

                # 5 cached GET hits (must NOT mirror) + 2 uncached GETs (MUST mirror)
                for _ in range(5):
                    require(p.get(hk_key) == "hot-val", "cached GET mismatch")
                for _ in range(2):
                    require(p.get(miss_key) == "cold-val", "uncached GET mismatch")
                st_all = wait_mirror_drained(cluster, 0, min_replies=2)
                time.sleep(0.2)
                st_all = mirror_stats(cluster, 0) or {}
                hk_stats = proxy_full_stats(cluster, 0).get("hot_key_cache") or {}
                require(int(hk_stats.get("hits") or 0) >= 5, "hot key cache did not hit: {!r}".format(hk_stats))
                require(
                    int(st_all.get("commands") or 0) == 2,
                    "mode=all expected exactly 2 uncached GETs mirrored (5 cache hits excluded), got {!r}".format(st_all),
                )
            finally:
                p.close()

            case.set(
                success_mode_commands=st_success.get("commands"),
                dispatch_mode_redis_errors=st_dispatch.get("redis_errors"),
                all_mode_uncached_gets=st_all.get("commands"),
                hot_key_cache_hits=hk_stats.get("hits"),
            )
        finally:
            cleanup_cluster_keys(cluster, keys_by_db)
            target.stop()
            restore_proxy0(ctx)


def case_fault_kill_recover(evidence, ctx):
    """SIGKILL mirror target during writes: 0 client errors, stale queue drained, clean reconnect."""
    with evidence.case(
        "mirror-fault-kill-recover",
        "SIGKILL mirror target: client sees 0 errors, stale queue drains after outage, reconnects cleanly",
    ) as case:
        cluster = ctx["cluster"]
        fixed_port = vlib.free_port()
        target = MirrorTarget(ctx["bin_dir"], ctx["workdir"], "kill-target-1", port=fixed_port)
        target2 = None
        prefix = "mir:kill:{}".format(vlib.new_run_id())
        written_keys = []
        client_errors = []
        try:
            target.start()
            restart_proxy0(
                ctx,
                {
                    "mirror_enabled": True,
                    "mirror_addr": target.addr,
                    "mirror_mode": "write",
                    "mirror_trigger": "success",
                    "mirror_dial_timeout": "500ms",
                    "mirror_io_timeout": "1s",
                    "mirror_ping_period": "1s",
                },
            )

            p = proxy_client(cluster, 0)
            try:
                # Phase 1: healthy write
                k_pre = "{}:pre".format(prefix)
                written_keys.append(k_pre)
                p.set(k_pre, "before-kill")
                wait_mirror_drained(cluster, 0, min_replies=1)

                # Phase 2: SIGKILL mirror target, continue writing from client -> MUST have 0 client errors
                target.kill()
                for i in range(60):
                    k = "{}:during:{}".format(prefix, i)
                    written_keys.append(k)
                    try:
                        p.set(k, "during-{}".format(i))
                    except Exception as err:  # noqa: BLE001
                        client_errors.append(str(err))
                require(not client_errors, "client saw errors during mirror outage: {!r}".format(client_errors[:5]))

                # Wait for >= 3 consecutive connect failures so stale queue is actively drained
                st_down = wait_mirror_condition(
                    cluster,
                    lambda s: (
                        int(s.get("connect_errors") or 0) >= 3
                        and int(s.get("queued") or 0) == 0
                        and (int(s.get("dropped") or 0) + int(s.get("lost") or 0)) > 0
                    ),
                    "connect_errors >= 3 and stale queue drained",
                    timeout=15,
                )

                # Phase 3: bring up a fresh empty mirror target on the same port
                target2 = MirrorTarget(ctx["bin_dir"], ctx["workdir"], "kill-target-2", port=fixed_port)
                target2.start()

                # Write new keys after recovery; wait until they appear on the recovered mirror
                post_keys = []
                for i in range(10):
                    k = "{}:post:{}".format(prefix, i)
                    written_keys.append(k)
                    post_keys.append(k)
                    p.set(k, "after-{}".format(i))

                mcli = target2.client()
                try:
                    deadline = time.time() + 15
                    while time.time() < deadline:
                        # Keep nudging with a fresh write if reconnect backoff was still sleeping
                        if mcli.get(post_keys[-1]) == "after-9":
                            break
                        time.sleep(0.3)
                        k_nudge = "{}:nudge".format(prefix)
                        if k_nudge not in written_keys:
                            written_keys.append(k_nudge)
                        p.set(k_nudge, "ok")
                    require(
                        mcli.get("{}:nudge".format(prefix)) == "ok" or mcli.get(post_keys[-1]) == "after-9",
                        "recovered mirror did not receive post-recovery writes; stats={!r}".format(mirror_stats(cluster, 0)),
                    )
                    # Stale outage writes must NOT have been replayed into the fresh mirror!
                    stale_replayed = sum(1 for i in range(60) if mcli.exists("{}:during:{}".format(prefix, i)) == 1)
                    require(
                        stale_replayed == 0,
                        "{} stale outage keys were unexpectedly replayed after recovery".format(stale_replayed),
                    )
                finally:
                    mcli.close()

                st_up = mirror_stats(cluster, 0) or {}
                require(int(st_up.get("reconnects") or 0) >= 1, "reconnects did not increment: {!r}".format(st_up))
            finally:
                p.close()

            case.set(
                client_errors=0,
                connect_errors_during_outage=st_down.get("connect_errors"),
                dropped_during_outage=st_down.get("dropped"),
                lost_during_outage=st_down.get("lost"),
                reconnects_after_recovery=st_up.get("reconnects"),
                stale_replayed=0,
            )
        finally:
            cleanup_cluster_keys(cluster, {0: written_keys})
            if target2 is not None:
                target2.stop()
            target.stop()
            restore_proxy0(ctx)


def case_fault_stop_backpressure(evidence, ctx):
    """SIGSTOP mirror target with tiny queue: 0 client errors, backpressure drops, io_timeout, SIGCONT recovery."""
    with evidence.case(
        "mirror-fault-stop-backpressure",
        "SIGSTOP frozen mirror + small queue: 0 client errors, backpressure drops, io_timeout, SIGCONT recovery",
    ) as case:
        cluster = ctx["cluster"]
        target = MirrorTarget(ctx["bin_dir"], ctx["workdir"], "stop-target")
        prefix = "mir:stop:{}".format(vlib.new_run_id())
        written_keys = []
        try:
            target.start()
            restart_proxy0(
                ctx,
                {
                    "mirror_enabled": True,
                    "mirror_addr": target.addr,
                    "mirror_mode": "write",
                    "mirror_trigger": "success",
                    "mirror_queue_size": 4,
                    "mirror_max_pipeline": 4,
                    "mirror_io_timeout": "1s",
                    "mirror_dial_timeout": "1s",
                },
            )
            p = proxy_client(cluster, 0)
            try:
                k_init = "{}:init".format(prefix)
                written_keys.append(k_init)
                p.set(k_init, "ok")
                wait_mirror_drained(cluster, 0, min_replies=1)

                # Freeze mirror target (TCP accepts/buffers but never replies)
                target.pause()
                t0 = time.monotonic()
                for i in range(100):
                    k = "{}:bp:{}".format(prefix, i)
                    written_keys.append(k)
                    p.set(k, "x" * 256)
                elapsed_ms = round((time.monotonic() - t0) * 1000, 1)

                st_frozen = wait_mirror_condition(
                    cluster,
                    lambda s: int(s.get("dropped") or 0) > 0 and bool(s.get("last_error")),
                    "dropped > 0 and last_error set under SIGSTOP",
                    timeout=10,
                )

                # Resume mirror target and confirm mirroring recovers cleanly
                target.resume()
                mcli = target.client()
                try:
                    k_rec = "{}:recovered".format(prefix)
                    written_keys.append(k_rec)
                    deadline = time.time() + 15
                    while time.time() < deadline:
                        p.set(k_rec, "back-online")
                        if mcli.get(k_rec) == "back-online":
                            break
                        time.sleep(0.3)
                    require(
                        mcli.get(k_rec) == "back-online",
                        "mirror did not recover after SIGCONT; stats={!r}".format(mirror_stats(cluster, 0)),
                    )
                finally:
                    mcli.close()
            finally:
                p.close()

            case.set(
                client_100_writes_ms=elapsed_ms,
                dropped=st_frozen.get("dropped"),
                lost=st_frozen.get("lost"),
                last_error=st_frozen.get("last_error"),
            )
        finally:
            cleanup_cluster_keys(cluster, {0: written_keys})
            target.stop()
            restore_proxy0(ctx)


def case_acl_linkage(evidence, ctx):
    """codis_acl_enabled + trigger=success: NOPERM writes never mirror; ForcedDB writes route to bound DB."""
    with evidence.case(
        "mirror-acl-linkage",
        "codis_acl_enabled + trigger=success: NOPERM rejected writes not mirrored; ForcedDB routes to bound DB",
    ) as case:
        cluster = ctx["cluster"]
        target = MirrorTarget(ctx["bin_dir"], ctx["workdir"], "acl-target")
        prefix = "mir:acl:{}".format(vlib.new_run_id())
        k_denied = "{}:denied".format(prefix)
        k_db2 = "{}:db2".format(prefix)
        acl_enabled = False
        try:
            target.start()
            restart_proxy0(
                ctx,
                {
                    "codis_acl_enabled": True,
                    "mirror_enabled": True,
                    "mirror_addr": target.addr,
                    "mirror_mode": "write",
                    "mirror_trigger": "success",
                },
            )

            view = put_acl(
                cluster,
                {
                    "enabled": True,
                    "users": [
                        {
                            "name": "mir_reader",
                            "enabled": True,
                            "new_password": "mir-reader-pass",
                            "rules": ["+@read", "~*"],
                        },
                        {
                            "name": "mir_db2",
                            "enabled": True,
                            "new_password": "mir-db2-pass",
                            "rules": ["+@all", "~*"],
                            "db": 2,
                        },
                    ],
                },
            )
            acl_enabled = True
            require(
                view.get("sync_status") == "ready",
                "PUT acl did not finish syncing proxies: {!r}".format(view),
            )
            proxy_reset_stats(cluster, 0)

            # 1) Read-only user tries to SET -> NOPERM on primary, ZERO mirrored commands
            r_cli = proxy_client(cluster, 0, username="mir_reader", password="mir-reader-pass")
            try:
                noperm_exc = None
                try:
                    r_cli.set(k_denied, "must-not-mirror")
                except redis.ResponseError as err:
                    noperm_exc = err
                require(noperm_exc is not None, "read-only user SET unexpectedly succeeded")
                noperm_err = str(noperm_exc)
                noperm_type = type(noperm_exc).__name__
                # The proxy relays the engine's reply verbatim, so the wire frame is
                # "-NOPERM User ... has no permissions to run the 'set' command".
                # redis-py >= 6 lifts that leading error code into a dedicated
                # exception subclass and strips it from the message, so match on
                # either the subclass name, a residual "NOPERM" token, or the
                # human-readable body.
                require(
                    noperm_type == "NoPermissionError"
                    or "noperm" in noperm_err.lower()
                    or "has no permissions" in noperm_err.lower(),
                    "expected NOPERM, got {}: {!r}".format(noperm_type, noperm_err),
                )
            finally:
                r_cli.close()

            time.sleep(0.3)
            st_after_noperm = mirror_stats(cluster, 0) or {}
            m0 = target.client(db=0)
            try:
                require(
                    int(st_after_noperm.get("commands") or 0) == 0 and m0.dbsize() == 0,
                    "NOPERM write leaked to mirror: stats={!r} dbsize={}".format(st_after_noperm, m0.dbsize()),
                )
            finally:
                m0.close()

            # 2) DB-bound user (db=2) runs SELECT 0 then SET -> primary and mirror BOTH land in DB 2!
            u_cli = proxy_client(cluster, 0, db=0, username="mir_db2", password="mir-db2-pass")
            try:
                u_cli.execute_command("SELECT", "0")
                u_cli.set(k_db2, "forced-db2-val")
            finally:
                u_cli.close()

            wait_mirror_drained(cluster, 0, min_replies=1)
            m0 = target.client(db=0)
            m2 = target.client(db=2)
            try:
                require(m0.exists(k_db2) == 0, "ForcedDB write leaked into mirror DB 0")
                require(m2.get(k_db2) == "forced-db2-val", "ForcedDB write missing from mirror DB 2")
            finally:
                m0.close()
                m2.close()

            case.set(
                acl_revision=view["revision"],
                noperm_error=noperm_err,
                noperm_exception=noperm_type,
                commands_after_noperm=st_after_noperm.get("commands"),
                forced_db_mirror_db2="forced-db2-val",
            )
        finally:
            if acl_enabled:
                try:
                    put_acl(cluster, {"enabled": False, "users": []})
                except Exception:  # noqa: BLE001
                    pass
            cleanup_cluster_keys(cluster, {0: [k_denied], 2: [k_db2]})
            target.stop()
            restore_proxy0(ctx)


# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------


ALL_CASES = (
    ("precheck", case_precheck),
    ("baseline", case_baseline_write),
    ("filter", case_filter_and_trigger),
    ("kill", case_fault_kill_recover),
    ("stop", case_fault_stop_backpressure),
    ("acl", case_acl_linkage),
)


def build_parser():
    parser = argparse.ArgumentParser(
        description="Run Proxy Command Mirror (phase 1) functional validation and write Evidence JSON."
    )
    parser.add_argument("--repo", help="repository root (default: auto-detected)")
    parser.add_argument("--cluster", required=True, help="path to cluster.json")
    parser.add_argument(
        "--output",
        help="evidence path (default: <repo>/.runtime/realmachine/run_mirror-<run-id>.json)",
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
    parser.add_argument("--keep-temp", action="store_true", help="keep temporary mirror target directories")
    return parser


def main(argv=None):
    args = build_parser().parse_args(argv)
    repo = vlib.find_repo(args.repo)
    cluster_path = Path(args.cluster).expanduser().resolve()
    cluster = vlib.load_cluster(cluster_path)
    run_id = vlib.new_run_id()
    output = (
        Path(args.output).expanduser().resolve()
        if args.output
        else repo / ".runtime" / "realmachine" / "run_mirror-{}.json".format(run_id)
    )
    evidence = vlib.Evidence(SCRIPT, FEATURE, SCOPE, cluster_path=str(cluster_path))
    evidence.attach_repo(repo)

    if redis is None:
        def missing_sdk():
            with evidence.case("mirror-sdk-check", "official Python redis SDK is installed") as case:
                case.blocked(INSTALL_HINT)
            return evidence.exit_code()

        return vlib.main_guard(evidence, missing_sdk, output)

    bin_dir = Path(cluster["bin_dir"])
    output.parent.mkdir(parents=True, exist_ok=True)
    workdir = Path(tempfile.mkdtemp(prefix="codis-mirror-val-", dir=str(output.parent)))
    ctx = {
        "repo": repo,
        "cluster": cluster,
        "cluster_path": cluster_path,
        "bin_dir": bin_dir,
        "workdir": workdir,
        "original_proxy0_conf": Path(cluster["proxies"][0]["conf"]).read_text(encoding="utf-8"),
    }
    evidence.note("redis-py version: {}".format(getattr(redis, "__version__", "unknown")))

    def run():
        try:
            vlib.require_binaries(bin_dir, ["codis-server", "codis-proxy"])
            only_set = set(args.only or ())
            skip_set = set(args.skip or ())
            for short_name, fn in ALL_CASES:
                if only_set and short_name not in only_set:
                    continue
                if short_name in skip_set:
                    with evidence.case("mirror-" + short_name, "skipped by --skip") as case:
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
