#!/usr/bin/env python3
"""Data-migration console functional checks on a validation cluster.

Starts disposable source/target Redis instances next to the validation
cluster (a standalone codis-server and a single-node cluster-mode
codis-server), drives the dashboard ``/api/topom/data-migration/*`` API for
the supported source × target × mode combinations and checks the data on the
other side (through the proxy for Codis targets, directly for standalone
targets). Jobs left behind by an earlier interrupted run (name prefix
``validation-``) are stopped and removed up front so the script is
repeatable. Every job and every process it started is removed in ``finally``.

    python3 scripts/validation/migration/run_migration.py --cluster <cluster.json>
"""

import argparse
import json
import shutil
import sys
import time
import zlib
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import vlib

SCRIPT = "scripts/validation/migration/run_migration.py"
FEATURE = "data-migration"
SCOPE = (
    "dashboard data-migration API and codis-shake workers: standalone / "
    "cluster-mode Redis / Codis sources and targets x scan / rdb / sync, job "
    "lifecycle (stop, remove, log, concurrency limit) and data verification; "
    "the FE page is covered by browser/tests/migration.spec.js"
)
TERMINAL = ("succeeded", "failed", "stopped")
#: Every job this script creates starts with this name prefix; anything else
#: in the registry belongs to the operator and is never touched.
JOB_PREFIX = "validation-"


# ---------------------------------------------------------------------------
# API helpers
# ---------------------------------------------------------------------------


def jobs(cluster):
    status, data = vlib.topom_json(cluster, "GET", "/api/topom/data-migration/jobs/{xauth}")
    if status != 200 or not isinstance(data, list):
        raise vlib.ValidationError("GET jobs returned HTTP {}: {}".format(status, vlib.cause_text(data)))
    return data


def create(cluster, body, expect_ok=True):
    status, data = vlib.topom_json(cluster, "PUT", "/api/topom/data-migration/create/{xauth}", body=body)
    if expect_ok:
        if status != 200 or not isinstance(data, dict) or not data.get("id"):
            raise vlib.ValidationError("create returned HTTP {}: {}".format(status, vlib.cause_text(data)))
        return data["id"]
    if status == 200:
        raise vlib.ValidationError("create accepted {!r}: {}".format(body.get("name"), data))
    return status, vlib.cause_text(data)


def get_job(cluster, job_id):
    status, data = vlib.topom_json(cluster, "GET", "/api/topom/data-migration/get/{xauth}/" + job_id)
    if status != 200 or not isinstance(data, dict):
        raise vlib.ValidationError("GET job {} returned HTTP {}: {}".format(job_id, status, vlib.cause_text(data)))
    return data


def wait_job(cluster, job_id, timeout=180, until=None):
    """Poll a job until ``until(job)`` holds; terminal states stop the poll."""
    deadline = time.time() + timeout
    job = None
    while time.time() < deadline:
        job = get_job(cluster, job_id)
        if until is None and job.get("state") in TERMINAL:
            return job
        if until is not None and until(job):
            return job
        if job.get("state") in TERMINAL and until is not None:
            raise vlib.ValidationError("job {} reached {} before the expected phase: {}".format(job_id, job.get("state"), json.dumps(job.get("error"))))
        time.sleep(0.5)
    raise vlib.ValidationError("job {} did not reach the expected state within {}s: {!r}".format(job_id, timeout, _summary(job)))


def wait_terminal(cluster, job_id, timeout=45):
    """Poll a job until its state is terminal and return the snapshot."""
    deadline = time.time() + timeout
    job = get_job(cluster, job_id)
    while time.time() < deadline:
        if job.get("state") in TERMINAL:
            return job
        time.sleep(0.3)
        job = get_job(cluster, job_id)
    raise vlib.ValidationError("job {} did not become terminal within {}s: {!r}".format(job_id, timeout, _summary(job)))


def _summary(job):
    keep = ("state", "phase", "error", "exit_code", "pid")
    summary = {k: job.get(k) for k in keep if k in job}
    summary["stats"] = job.get("stats")
    return summary


def stop_job(cluster, job_id, expect_ok=True):
    status, data = vlib.topom_json(cluster, "PUT", "/api/topom/data-migration/stop/{xauth}/" + job_id)
    if expect_ok and status != 200:
        raise vlib.ValidationError("stop {} returned HTTP {}: {}".format(job_id, status, vlib.cause_text(data)))
    return status, data


def remove_job(cluster, job_id, expect_ok=True):
    status, data = vlib.topom_json(cluster, "PUT", "/api/topom/data-migration/remove/{xauth}/" + job_id)
    if expect_ok and status != 200:
        raise vlib.ValidationError("remove {} returned HTTP {}: {}".format(job_id, status, vlib.cause_text(data)))
    return status, data


def cleanup_job(case, cluster, job_id):
    """Best-effort removal of a job created by this script."""
    if not job_id:
        return
    try:
        job = get_job(cluster, job_id)
        if job.get("state") not in TERMINAL:
            stop_job(cluster, job_id, expect_ok=False)
            wait_terminal(cluster, job_id, timeout=30)
        remove_job(cluster, job_id, expect_ok=False)
    except Exception as err:  # noqa: BLE001 - cleanup must not mask the cause
        case.step("cleanup of job {} failed".format(job_id), error=str(err))


def prune_validation_jobs(case, cluster):
    """Stop and remove every ``validation-*`` job an earlier run left behind.

    A non-terminal job is stopped first (``remove`` refuses it with
    "not terminal"), then removed once its state settles. Returns the list of
    removed ``{id, name, state}`` records.
    """
    removed = []
    for job in jobs(cluster):
        name = str(job.get("name") or "")
        if not name.startswith(JOB_PREFIX):
            continue
        job_id = job["id"]
        state = job.get("state")
        if state not in TERMINAL:
            stop_job(cluster, job_id, expect_ok=False)
            state = wait_terminal(cluster, job_id).get("state")
            if case is not None:
                case.step("stopped a stale running job", name=name, id=job_id, state=state)
        status, data = remove_job(cluster, job_id, expect_ok=False)
        if status != 200:
            raise vlib.ValidationError("remove stale job {} ({}): HTTP {} {}".format(job_id, name, status, vlib.cause_text(data)))
        removed.append({"id": job_id, "name": name, "state": state})
        if case is not None:
            case.step("removed a stale job", name=name, id=job_id, state=state)
    return removed


# ---------------------------------------------------------------------------
# disposable redis instances
# ---------------------------------------------------------------------------


class ExtraServer(object):
    """A codis-server started outside the product (plain or cluster mode)."""

    def __init__(self, cluster, workdir, name, port, cluster_mode=False):
        self.cluster = cluster
        self.name = name
        self.port = port
        self.cluster_mode = cluster_mode
        self.addr = "127.0.0.1:{}".format(port)
        self.dir = Path(workdir) / name
        self.dir.mkdir(parents=True, exist_ok=True)
        self.conf = self.dir / "{}.conf".format(name)
        self.log = self.dir / "{}.log".format(name)
        self.cluster_info = None
        self.bus_port = None
        extra = []
        if cluster_mode:
            # Without cluster-port Redis takes the cluster bus port as
            # client port + 10000; the macOS ephemeral range (49152+) would
            # push that over 65535 and the server refuses to start.
            self.bus_port = vlib.free_port()
            extra = [
                "cluster-enabled yes",
                "cluster-port {}".format(self.bus_port),
                "cluster-config-file nodes-{}.conf".format(port),
                "cluster-node-timeout 15000",
                "cluster-require-full-coverage no",
            ]
        vlib.render_redis_conf(self.conf, port, self.dir, extra=extra)
        if cluster_mode:
            # codis-server (Redis 8) refuses to start otherwise:
            # "codis-enabled and cluster-enabled are mutually exclusive".
            text = self.conf.read_text(encoding="utf-8")
            self.conf.write_text(text.replace("codis-enabled yes", "codis-enabled no"), encoding="utf-8")
        self.proc = None

    def start(self):
        repo = self.cluster["repo"]
        self.proc = vlib.ManagedProcess(
            self.name, [Path(self.cluster["bin_dir"]) / "codis-server", self.conf], repo, self.log
        ).start()
        deadline = time.time() + 40
        while time.time() < deadline:
            try:
                with vlib.Resp("127.0.0.1", self.port, timeout=3) as client:
                    if client.cmd("PING") == "PONG":
                        break
            except (OSError, vlib.RedisError):
                pass
            time.sleep(0.3)
        else:
            raise vlib.ValidationError("{} did not answer PING".format(self.name))
        if self.cluster_mode:
            self.cluster_info = self._assign_slots()
        return self

    def _assign_slots(self):
        """Own every slot, then wait for ``cluster_state:ok`` (takes ~1s)."""
        with vlib.Resp("127.0.0.1", self.port, timeout=10) as client:
            try:
                client.cmd("CLUSTER", "ADDSLOTS", *[str(i) for i in range(16384)])
            except vlib.RedisError as err:
                # A reused nodes-<port>.conf already owns the slots.
                if "already busy" not in str(err).lower():
                    raise vlib.ValidationError("CLUSTER ADDSLOTS failed: {}".format(err))
            deadline = time.time() + 10
            info = ""
            while time.time() < deadline:
                info = str(client.cmd("CLUSTER", "INFO"))
                if "cluster_state:ok" in info:
                    return info
                time.sleep(0.3)
            raise vlib.ValidationError(
                "cluster-mode source stayed unhealthy for 10s: {}".format(" | ".join(info.splitlines()[:4]))
            )

    def stop(self):
        if self.proc is not None:
            return self.proc.stop()
        return None

    def resp(self):
        return vlib.Resp("127.0.0.1", self.port, timeout=10)


def write_keys(client, prefix, count, start=0):
    expire_at = int(time.time() * 1000) + 3600000
    for i in range(start, start + count):
        if i % 5 == 0:
            client.cmd("HSET", "{}{}".format(prefix, i), "field", "value-{}".format(i))
        else:
            client.cmd("SET", "{}{}".format(prefix, i), "value-{}".format(i))
        if i % 11 == 0 and client.cmd("PEXPIREAT", "{}{}".format(prefix, i), expire_at) != 1:
            raise vlib.ValidationError("failed to set seed expiration for key {}".format(i))


def delete_keys(client, prefix, count, start=0):
    for i in range(start, start + count):
        client.cmd("DEL", "{}{}".format(prefix, i))


def delete_via(case, factory, prefix, count, start=0):
    """Best-effort key cleanup over an extra connection (never masks a failure)."""
    try:
        with factory() as client:
            delete_keys(client, prefix, count, start)
    except Exception as err:  # noqa: BLE001 - cleanup must not mask the cause
        case.step("best-effort key cleanup failed", error=str(err))


def keys_present(client, prefix, count, start=0):
    """核对每个种子 key 的存在性、类型和内容，避免旧值通过回归。"""
    missing = []
    for i in range(start, start + count):
        key = "{}{}".format(prefix, i)
        if int(client.cmd("EXISTS", key)) != 1:
            missing.append(key)
            continue
        value = client.cmd("HGET", key, "field") if i % 5 == 0 else client.cmd("GET", key)
        if value != "value-{}".format(i):
            raise vlib.ValidationError("mismatched value for test key {}".format(key))
    return missing


def snapshot_keys(client, prefix):
    """只读取本用例的 key。SCAN 可重复返回同一项，同一节点内按 key 去重。"""
    result = {}
    cursor = 0
    while True:
        cursor, keys = client.cmd("SCAN", cursor, "MATCH", prefix + "*", "COUNT", 512)
        for key in keys:
            kind = client.cmd("TYPE", key)
            if kind == "hash":
                value = client.cmd("HGETALL", key)
            elif kind == "string":
                value = client.cmd("GET", key)
            else:
                raise vlib.ValidationError("unexpected type {} for {}".format(kind, key))
            result[key] = (kind, value, client.cmd("PEXPIRETIME", key))
        if int(cursor) == 0:
            return result


def verify_keysets(cluster, other, prefix, count):
    """停写后直连两侧，核对全部样本、绝对到期时间和 Codis 分片归属。"""
    status, topology = vlib.topom_json(cluster, "GET", "/api/topom/data-migration/topology/codis/{xauth}")
    if status != 200 or not isinstance(topology, dict) or not topology.get("complete"):
        raise vlib.ValidationError("cannot verify data without a complete Codis topology")
    with other.resp() as client:
        standalone = snapshot_keys(client, prefix)
    codis = {}
    for group in topology["groups"]:
        host, port = vlib.split_addr(group["master"])
        with vlib.Resp(host, port, timeout=10) as client:
            shard = snapshot_keys(client, prefix)
        for key, record in shard.items():
            # 验证脚本生成的 key 不含 hash tag，与 pkg/proxy.Hash 的输入相同。
            slot = zlib.crc32(key.encode("utf-8")) % 1024
            if key in codis or not any(r["start"] <= slot <= r["end"] for r in group["slots"]):
                raise vlib.ValidationError("duplicate or misplaced key {} on group {}".format(key, group["group_id"]))
            codis[key] = record
    expected = {"{}{}".format(prefix, i) for i in range(count)}
    for side, actual in (("standalone/cluster", standalone), ("codis", codis)):
        if set(actual) != expected:
            raise vlib.ValidationError("{} missing {} extra {}".format(
                side, sorted(expected - set(actual))[:5], sorted(set(actual) - expected)[:5]))
    for key, record in standalone.items():
        if codis[key] != record:
            raise vlib.ValidationError("type, value or absolute expiry mismatch for {}".format(key))


def wait_keys_present(client, prefix, count, start=0, timeout=60):
    deadline = time.time() + timeout
    missing = None
    while time.time() < deadline:
        missing = keys_present(client, prefix, count, start)
        if not missing:
            return
        time.sleep(0.5)
    raise vlib.ValidationError("{} keys missing, e.g. {}".format(len(missing), missing[:5]))


# ---------------------------------------------------------------------------
# cases
# ---------------------------------------------------------------------------


def case_precheck(evidence, ctx):
    with evidence.case("migration-precheck", "feature enabled, stale jobs pruned, Codis topology preview complete") as case:
        cluster = ctx["cluster"]
        if not cluster["features"].get("data_migration"):
            raise vlib.ValidationError("bin/codis-shake is missing; setup_cluster disabled data migration")
        stale = prune_validation_jobs(case, cluster)
        listing = jobs(cluster)
        status, preview = vlib.topom_json(cluster, "GET", "/api/topom/data-migration/topology/codis/{xauth}")
        if status != 200 or not isinstance(preview, dict) or not preview.get("complete"):
            raise vlib.ValidationError("topology preview: HTTP {} {!r}".format(status, preview if status != 200 else {k: preview.get(k) for k in ("complete", "unassigned_slots", "slot_actions")}))
        group_ids = sorted(group["group_id"] for group in preview.get("groups") or [])
        expected = sorted(group["gid"] for group in cluster["groups"])
        if group_ids != expected:
            raise vlib.ValidationError("preview groups {!r} != {!r}".format(group_ids, expected))
        case.set(stale_jobs=stale, existing_jobs=len(listing), preview_groups=group_ids, unassigned_slots=preview.get("unassigned_slots"))


def case_rejects(evidence, ctx):
    with evidence.case("migration-rejects", "invalid create requests are refused with HTTP 800 and create nothing") as case:
        cluster = ctx["cluster"]
        before = len(jobs(cluster))
        rejects = {}
        rejects["same-address"] = create(cluster, {"name": "same", "source": {"address": "127.0.0.1:1"}, "target": {"address": "127.0.0.1:1"}}, expect_ok=False)[1]
        rejects["missing-name"] = create(cluster, {"name": "", "source": {"address": "127.0.0.1:1"}}, expect_ok=False)[1]
        rejects["bad-mode"] = create(cluster, {"name": "bad-mode", "mode": "copy", "source": {"address": "127.0.0.1:1"}, "target": {"kind": "codis"}}, expect_ok=False)[1]
        rejects["bad-address"] = create(cluster, {"name": "bad-addr", "source": {"address": "localhost"}, "target": {"kind": "codis"}}, expect_ok=False)[1]
        for label, text in rejects.items():
            if not text:
                raise vlib.ValidationError("reject {} carried no cause".format(label))
        if len(jobs(cluster)) != before:
            raise vlib.ValidationError("a rejected create still produced a job")
        case.set(rejects=rejects)


def case_standalone_to_codis(evidence, ctx, mode, count):
    case_id = "migration-standalone-to-codis-{}".format(mode)
    with evidence.case(case_id, "standalone -> codis (current topology), mode={}, {} keys".format(mode, count)) as case:
        cluster = ctx["cluster"]
        source = ctx["standalone"]
        prefix = "mig:{}:{}:".format(mode, vlib.new_run_id())
        total = count + (20 if mode == "sync" else 0)
        with source.resp() as client:
            write_keys(client, prefix, count)
        job_id = None
        try:
            job_id = create(
                cluster,
                {
                    "name": "validation-standalone-to-codis-{}".format(mode),
                    "mode": mode,
                    "source": {"kind": "standalone", "address": source.addr},
                    "target": {"kind": "codis", "codis_scope": "current"},
                    "filter": {"allow_key_prefix": [prefix]},
                },
            )
            case.set(job_id=job_id)
            if mode == "sync":
                job = wait_job(cluster, job_id, timeout=180, until=lambda j: j.get("state") == "running" and (j.get("stats") or {}).get("consistent") is True)
                case.step("sync caught up", **_summary(job))
                with source.resp() as client:
                    write_keys(client, prefix, 20, start=count)
                with ctx["proxy"]() as client:
                    wait_keys_present(client, prefix, total, timeout=60)
                case.step("live writes reached the Codis side", keys=total)
                stop_job(cluster, job_id)
                job = wait_job(cluster, job_id, timeout=60)
                if job.get("state") != "stopped" or job.get("exit_code") != 0 or job.get("error"):
                    raise vlib.ValidationError("sync job ended {} after stop: {!r}".format(job.get("state"), _summary(job)))
            else:
                job = wait_job(cluster, job_id, timeout=300)
                if job.get("state") != "succeeded":
                    raise vlib.ValidationError("{} job ended {!r}".format(mode, _summary(job)))
            with ctx["proxy"]() as client:
                missing = keys_present(client, prefix, total)
            if missing:
                raise vlib.ValidationError("{} keys missing on the Codis side, e.g. {}".format(len(missing), missing[:5]))
            verify_keysets(cluster, source, prefix, total)
            case.set(job=_summary(job), keys=total)
        finally:
            cleanup_job(case, cluster, job_id)
            with source.resp() as client:
                delete_keys(client, prefix, total)
            delete_via(case, ctx["proxy"], prefix, total)


def case_codis_to_standalone(evidence, ctx, count):
    with evidence.case("migration-codis-to-standalone-scan", "codis (current topology) -> standalone, mode=scan with a key-prefix filter") as case:
        cluster = ctx["cluster"]
        target = ctx["standalone"]
        prefix = "mig:out:{}:".format(vlib.new_run_id())
        with ctx["proxy"]() as client:
            write_keys(client, prefix, count)
        job_id = None
        try:
            job_id = create(
                cluster,
                {
                    "name": "validation-codis-to-standalone-scan",
                    "mode": "scan",
                    "source": {"kind": "codis", "codis_scope": "current"},
                    "target": {"kind": "standalone", "address": target.addr},
                    "filter": {"allow_key_prefix": [prefix]},
                },
            )
            case.set(job_id=job_id)
            job = wait_job(cluster, job_id, timeout=300)
            if job.get("state") != "succeeded":
                raise vlib.ValidationError("scan job ended {!r}".format(_summary(job)))
            with target.resp() as client:
                missing = keys_present(client, prefix, count)
            if missing:
                raise vlib.ValidationError("{} keys missing on the standalone target, e.g. {}".format(len(missing), missing[:5]))
            verify_keysets(cluster, target, prefix, count)
            case.set(job=_summary(job), keys=count)
        finally:
            cleanup_job(case, cluster, job_id)
            with target.resp() as client:
                delete_keys(client, prefix, count)
            delete_via(case, ctx["proxy"], prefix, count)


def case_cluster_to_codis(evidence, ctx, count):
    with evidence.case("migration-cluster-to-codis-scan", "single-node cluster-mode Redis -> codis, mode=scan") as case:
        cluster = ctx["cluster"]
        source = ctx["cluster_source"]
        if source is None:
            case.blocked(
                "cluster-mode source could not be started: {}; log tail: {}".format(
                    ctx.get("cluster_source_error"), ctx.get("cluster_source_log") or "(no log)"
                )
            )
            return
        prefix = "mig:clu:{}:".format(vlib.new_run_id())
        with source.resp() as client:
            write_keys(client, prefix, count)
        job_id = None
        try:
            job_id = create(
                cluster,
                {
                    "name": "validation-cluster-to-codis-scan",
                    "mode": "scan",
                    "source": {"kind": "cluster", "address": source.addr},
                    "target": {"kind": "codis", "codis_scope": "current"},
                    "filter": {"allow_key_prefix": [prefix]},
                },
            )
            case.set(job_id=job_id)
            case.step("cluster-mode source healthy", info=source.cluster_info)
            job = wait_job(cluster, job_id, timeout=300)
            if job.get("state") != "succeeded":
                raise vlib.ValidationError("cluster scan job ended {!r}".format(_summary(job)))
            with ctx["proxy"]() as client:
                missing = keys_present(client, prefix, count)
            if missing:
                raise vlib.ValidationError("{} keys missing on the Codis side, e.g. {}".format(len(missing), missing[:5]))
            verify_keysets(cluster, source, prefix, count)
            case.set(job=_summary(job), keys=count, shards=(job.get("stats") or {}).get("shards"))
        finally:
            cleanup_job(case, cluster, job_id)
            if source is not None:
                with source.resp() as client:
                    delete_keys(client, prefix, count)
            delete_via(case, ctx["proxy"], prefix, count)


def case_lifecycle(evidence, ctx):
    with evidence.case("migration-lifecycle", "stop is a no-op on terminal jobs, remove refuses running jobs, log endpoint pages, concurrency limit") as case:
        cluster = ctx["cluster"]
        source = ctx["standalone"]
        prefix = "mig:life:{}:".format(vlib.new_run_id())
        with source.resp() as client:
            write_keys(client, prefix, 10)
        one = create(cluster, {"name": "validation-lifecycle-once", "mode": "scan", "source": {"kind": "standalone", "address": source.addr}, "target": {"kind": "codis"}, "filter": {"allow_key_prefix": [prefix]}})
        job = wait_job(cluster, one, timeout=120)
        if job.get("state") != "succeeded":
            raise vlib.ValidationError("one-shot job ended {!r}".format(_summary(job)))
        status, _ = stop_job(cluster, one, expect_ok=False)
        if status != 200:
            raise vlib.ValidationError("stop on a terminal job returned HTTP {}".format(status))
        status, data = vlib.topom_json(cluster, "GET", "/api/topom/data-migration/log/{xauth}/{}?offset=0&max_bytes=4096".replace("{}", one))
        if status != 200 or not isinstance(data, dict) or "text" not in data:
            raise vlib.ValidationError("log endpoint returned HTTP {} {!r}".format(status, data if status != 200 else sorted(data or {})))
        case.step("log endpoint", file=data.get("file"), size=data.get("size"), truncated=data.get("truncated"))
        running = []
        try:
            for n in range(2):
                job_id = create(cluster, {"name": "validation-lifecycle-sync-{}".format(n), "mode": "sync", "source": {"kind": "standalone", "address": source.addr}, "target": {"kind": "codis"}, "filter": {"allow_key_prefix": [prefix]}})
                running.append(job_id)
                wait_job(cluster, job_id, timeout=180, until=lambda j: j.get("state") == "running")
            status, text = create(cluster, {"name": "validation-lifecycle-over-limit", "mode": "sync", "source": {"kind": "standalone", "address": source.addr}, "target": {"kind": "codis"}}, expect_ok=False)
            if "too many running" not in text.lower():
                raise vlib.ValidationError("third concurrent job rejected with {!r}, expected the concurrency limit".format(text))
            case.step("concurrency limit enforced", rejected=text)
            status, data = remove_job(cluster, running[0], expect_ok=False)
            text = vlib.cause_text(data)
            if "not terminal" not in text.lower():
                raise vlib.ValidationError("remove on a running job returned HTTP {} {!r}".format(status, text))
            case.step("remove running refused", rejected=text)
        finally:
            for job_id in running:
                cleanup_job(case, cluster, job_id)
        remove_job(cluster, one)
        if any(j.get("id") == one for j in jobs(cluster)):
            raise vlib.ValidationError("removed job {} still listed".format(one))
        with source.resp() as client:
            delete_keys(client, prefix, 10)
        with ctx["proxy"]() as client:
            delete_keys(client, prefix, 10)
        case.set(one_shot=one, running=running)


# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------


def build_parser():
    parser = argparse.ArgumentParser(description="Run data-migration functional checks and write Evidence JSON.")
    parser.add_argument("--repo", help="repository root (default: auto-detected)")
    parser.add_argument("--cluster", required=True, help="path to cluster.json")
    parser.add_argument("--output", help="evidence path (default: <repo>/.runtime/realmachine/run_migration-<run-id>.json)")
    parser.add_argument("--keys", type=int, default=300, help="keys per one-shot scenario (default 300)")
    parser.add_argument("--skip", action="append", default=[], help="skip a case id (repeatable)")
    return parser


def main(argv=None):
    args = build_parser().parse_args(argv)
    repo = vlib.find_repo(args.repo)
    cluster_path = Path(args.cluster).expanduser().resolve()
    cluster = vlib.load_cluster(cluster_path)
    output = (
        Path(args.output).expanduser().resolve()
        if args.output
        else repo / ".runtime" / "realmachine" / "run_migration-{}.json".format(vlib.new_run_id())
    )
    workdir = Path(cluster["workdir"]) / "migration" / vlib.new_run_id()
    evidence = vlib.Evidence(SCRIPT, FEATURE, SCOPE, cluster_path=str(cluster_path))
    evidence.attach_repo(repo)

    def proxy():
        return vlib.Resp("127.0.0.1", cluster["proxies"][0]["port"], timeout=10)

    ctx = {
        "repo": repo,
        "cluster": cluster,
        "cluster_path": cluster_path,
        "bin_dir": Path(cluster["bin_dir"]),
        "proxy": proxy,
        "standalone": None,
        "cluster_source": None,
        "cluster_source_error": None,
        "cluster_source_log": None,
    }
    servers = []

    def start_servers():
        ctx["standalone"] = ExtraServer(cluster, workdir, "standalone", vlib.free_port())
        servers.append(ctx["standalone"])
        ctx["standalone"].start()
        if "cluster-source" in args.skip:
            return
        source = ExtraServer(cluster, workdir, "cluster-source", vlib.free_port(), cluster_mode=True)
        servers.append(source)
        try:
            source.start()
            ctx["cluster_source"] = source
        except Exception as err:  # noqa: BLE001 - the cluster source is optional
            ctx["cluster_source_error"] = "{}: {}".format(type(err).__name__, err)
            ctx["cluster_source_log"] = (vlib.read_text(source.log, limit=2000) or "").strip().replace("\n", " | ")[-600:]
            evidence.note("cluster-mode source unavailable: {}".format(ctx["cluster_source_error"]))

    def run():
        start_servers()
        count = args.keys
        plan = [
            ("precheck", lambda: case_precheck(evidence, ctx)),
            ("rejects", lambda: case_rejects(evidence, ctx)),
            ("standalone-to-codis-scan", lambda: case_standalone_to_codis(evidence, ctx, "scan", count)),
            ("standalone-to-codis-rdb", lambda: case_standalone_to_codis(evidence, ctx, "rdb", count)),
            ("standalone-to-codis-sync", lambda: case_standalone_to_codis(evidence, ctx, "sync", count)),
            ("codis-to-standalone-scan", lambda: case_codis_to_standalone(evidence, ctx, count)),
            ("cluster-to-codis-scan", lambda: case_cluster_to_codis(evidence, ctx, count)),
            ("lifecycle", lambda: case_lifecycle(evidence, ctx)),
        ]
        for case_id, fn in plan:
            if case_id in args.skip or case_id.replace("migration-", "") in args.skip:
                with evidence.case("migration-" + case_id, case_id) as case:
                    case.skip("--skip")
                continue
            fn()
        return evidence.exit_code()

    def guarded():
        try:
            return run()
        finally:
            try:
                leftover = prune_validation_jobs(None, cluster)
                if leftover:
                    evidence.note("removed {} leftover validation job(s) after the run".format(len(leftover)))
            except Exception as err:  # noqa: BLE001 - the sweep must not mask the run result
                evidence.note("leftover job cleanup failed: {}: {}".format(type(err).__name__, err))
            stopped = []
            for server in reversed(servers):
                try:
                    stopped.append(server.stop())
                except Exception as err:  # noqa: BLE001
                    stopped.append({"name": server.name, "status": "cleanup_failed", "error": str(err)})
            evidence.note("disposable servers stopped: {}".format(json.dumps([s.get("status") for s in stopped])))
            if workdir.is_dir():
                shutil.rmtree(str(workdir), ignore_errors=True)

    return vlib.main_guard(evidence, guarded, output)


if __name__ == "__main__":
    sys.exit(main())
