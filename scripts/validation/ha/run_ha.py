#!/usr/bin/env python3
"""End-to-end codis-ha checks on a validation cluster (etcd 3.7 line).

codis-ha is a single loop that polls ``/api/topom/stats`` every ``--interval``
seconds and acts on what it sees: it removes proxies and servers whose stats
are missing/erroring and it promotes a replica when the master of a group with
replicas stops answering. This script verifies that loop against real
processes: it starts ``bin/codis-ha``, SIGKILLs the master of group 1, keeps
client traffic on a key of that group, waits for the replica to be promoted and
for the dead master to leave the topology, then brings the killed server back as
a replica and proves the group is synced again. It is written so that it can run
again on the same cluster: the second run kills the server that the first run
promoted and restores it the same way.

    python3 scripts/validation/ha/run_ha.py --cluster <cluster.json>

No module internals are fault-injected: the failure signal is a real master
process that stops existing, which is what codis-ha is meant to survive.

The restore at the end is an operator action, so it runs with codis-ha stopped:
the dashboard reports a transient stats error for a server that is still
loading its dataset, and ``Maintains`` removes every error-state slave.
"""

import argparse
import json
import os
import signal
import subprocess
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import vlib

SCRIPT = "scripts/validation/ha/run_ha.py"
FEATURE = "codis-ha"
SCOPE = (
    "codis-ha whole-process behaviour on one validation cluster: dashboard "
    "discovery, master promotion after a SIGKILLed master, client recovery "
    "through the proxy, removal of the dead master from the topology and the "
    "operator-side restore of that server as a replica; coordinator fault "
    "injection, codis-ha unit behaviour and the dashboard proxy/server repair "
    "paths are covered elsewhere"
)
TARGET_GID = 1
INTERVAL = 1
HA_MARKERS = ("topom =", "set dashboard")
HA_START_TIMEOUT = 30
PROMOTE_TIMEOUT = 180
RESTORE_TIMEOUT = 90
LINK_TIMEOUT = 60
POLL_INTERVAL = 0.5
PROBE_KEYS = 64
REPL_TIMEOUT_SEC = 5


# ---------------------------------------------------------------------------
# helpers
# ---------------------------------------------------------------------------


def stats_for(stats, addr):
    """Return the Redis INFO excerpt the dashboard cached for ``addr``."""
    info = ((stats.get("group") or {}).get("stats") or {}).get(addr) or {}
    return info.get("stats") or {}


def group_model(stats, gid):
    for group in (stats.get("group") or {}).get("models") or []:
        if group.get("id") == gid:
            return group
    return None


def group_servers(stats, gid):
    """Server order of group ``gid`` (index 0 is the master)."""
    group = group_model(stats, gid)
    if not group:
        return []
    return [server["server"] for server in group.get("servers") or []]


def cluster_group(cluster, gid):
    for group in cluster.get("groups") or []:
        if group.get("gid") == gid:
            return group
    raise vlib.ValidationError("group {} not found in cluster.json".format(gid))


def cluster_server(cluster, addr):
    for group in cluster.get("groups") or []:
        for server in group.get("servers") or []:
            if server.get("addr") == addr:
                return server
    raise vlib.ValidationError("{} not found in cluster.json".format(addr))


def ps_command(pid):
    try:
        result = subprocess.run(
            ["ps", "-o", "command=", "-p", str(pid)],
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            timeout=10,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if result.returncode != 0:
        return None
    return result.stdout.decode("utf-8", "replace").strip() or None


def command_matches_server(command, server):
    """codis-server rewrites its process title to ``codis-server <addr>``."""
    if not command:
        return False
    tokens = [server.get("conf"), server.get("addr")]
    return any(token and token in command for token in tokens)


def live_pid(server):
    """Pid of the running codis-server for ``server``, guarded by its conf/addr."""
    candidates = []
    if server.get("pidfile"):
        pidfile_pid = vlib.read_pidfile(server["pidfile"])
        if pidfile_pid:
            candidates.append(pidfile_pid)
    if server.get("pid"):
        try:
            candidates.append(int(server["pid"]))
        except (TypeError, ValueError):
            pass
    for pid in candidates:
        # A promoted/restarted server writes its new pid to the pidfile; the
        # conf/addr check rules out a pid that a different process now owns.
        if command_matches_server(ps_command(pid), server):
            return pid
    return None


def process_table():
    """Return ``[(pid, command)]`` for every process we are allowed to look at."""
    try:
        result = subprocess.run(
            ["ps", "-axo", "pid=,command="],
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            timeout=20,
        )
    except (OSError, subprocess.SubprocessError):
        return []
    rows = []
    for line in result.stdout.decode("utf-8", "replace").splitlines():
        line = line.strip()
        pid, _, command = line.partition(" ")
        try:
            rows.append((int(pid), command.strip()))
        except ValueError:
            continue
    return rows


def ha_pids(dashboard_addr):
    """codis-ha processes that point at *this* cluster's dashboard."""
    return [
        pid
        for pid, command in process_table()
        if "codis-ha" in command and str(dashboard_addr) in command
    ]


def file_size(path):
    try:
        return Path(path).stat().st_size
    except OSError:
        return 0


def read_from(path, offset=0):
    try:
        with Path(path).open("rb") as handle:
            handle.seek(offset)
            return handle.read().decode("utf-8", "replace")
    except OSError:
        return ""


def redis_info(addr, section="replication"):
    host, port = vlib.split_addr(addr)
    with vlib.Resp(host, port, timeout=5) as client:
        text = client.cmd("INFO", section)
    fields = {}
    for line in str(text or "").splitlines():
        if line.startswith("#") or ":" not in line:
            continue
        key, value = line.split(":", 1)
        fields[key.strip()] = value.strip()
    return fields


def wait_link_up(addr, master_addr, timeout=LINK_TIMEOUT):
    """Wait until ``addr`` replicates from ``master_addr`` with a healthy link."""
    host, port = vlib.split_addr(master_addr)
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            fields = redis_info(addr)
        except (OSError, vlib.RedisError) as err:
            last = "{}: {}".format(type(err).__name__, err)
            time.sleep(POLL_INTERVAL)
            continue
        last = "role={} master={}:{} link={} sync={}".format(
            fields.get("role"),
            fields.get("master_host"),
            fields.get("master_port"),
            fields.get("master_link_status"),
            fields.get("master_sync_in_progress"),
        )
        if (
            fields.get("role") == "slave"
            and fields.get("master_host") == host
            and fields.get("master_port") == str(int(port))
            and fields.get("master_link_status") == "up"
            and fields.get("master_sync_in_progress", "0") == "0"
        ):
            return fields
        time.sleep(POLL_INTERVAL)
    raise vlib.ValidationError(
        "{} did not replicate from {} within {}s (last: {})".format(addr, master_addr, timeout, last)
    )


def pick_group_key(cluster, gid):
    """Return ``(key, slot)`` of a key whose slot is owned by group ``gid``.

    ``SLOTSHASHKEY`` is asked from the group's master (the proxy answers the
    same mapping); the slot is then resolved through ``topom_stats.slots``.
    """
    stats = vlib.topom_stats(cluster)
    servers = group_servers(stats, gid)
    owners = {slot["id"]: slot.get("group_id") for slot in stats.get("slots") or []}
    keys = ["ha:live"] + ["ha:live:{}".format(index) for index in range(PROBE_KEYS)]
    sources = list(servers[:1]) + [cluster["proxies"][0]["addr"]]
    reply = None
    answered = None
    for addr in sources:
        host, port = vlib.split_addr(addr)
        try:
            with vlib.Resp(host, port, timeout=10) as client:
                reply = client.cmd("SLOTSHASHKEY", *keys)
            answered = addr
            break
        except (OSError, vlib.RedisError):
            reply = None
    slots = [int(slot) for slot in (reply or [])]
    if len(slots) != len(keys):
        raise vlib.ValidationError(
            "unexpected SLOTSHASHKEY reply from {}: {!r}".format(sources, reply)
        )
    for key, slot in zip(keys, slots):
        if owners.get(slot) == gid:
            return key, slot, answered
    raise vlib.ValidationError("none of {} probe keys belongs to group {}".format(len(keys), gid))


def proxy_set_get(cluster, key, value, index=0, timeout=2):
    """SET then GET one key through the proxy; raises on a proxy/backend error."""
    proxy = cluster["proxies"][index]
    with vlib.Resp("127.0.0.1", proxy["port"], timeout=timeout) as client:
        client.cmd("SET", key, value)
        return client.cmd("GET", key)


def wait_proxy_value(cluster, key, expected, index=0, timeout=30):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            last = proxy_set_get(cluster, key, expected, index=index, timeout=5)
            if last == expected:
                return last
        except (OSError, vlib.RedisError) as err:
            last = "{}: {}".format(type(err).__name__, err)
        time.sleep(POLL_INTERVAL)
    raise vlib.ValidationError(
        "proxy could not serve {} after the failover within {}s: {!r}".format(key, timeout, last)
    )


def point_at_master(conf_path, master_addr):
    """Rewrite the ``replicaof`` line of a codis-server conf in place.

    Only the ``replicaof``/``slaveof`` lines are touched, so ``port``, ``dir``,
    ``pidfile`` and the AOF settings of the server stay as they were.
    """
    host, port = vlib.split_addr(master_addr)
    path = Path(conf_path)
    lines = path.read_text(encoding="utf-8", errors="replace").splitlines()
    kept = [
        line
        for line in lines
        if not line.strip().lower().startswith(("replicaof", "slaveof"))
    ]
    replicaof = "replicaof {} {}".format(host, int(port))
    for position, line in enumerate(kept):
        if line.strip().startswith("# Generated by CONFIG REWRITE"):
            kept.insert(position, replicaof)
            break
    else:
        kept.append(replicaof)
    path.write_text("\n".join(kept) + "\n", encoding="utf-8")
    return {"conf": str(path), "replicaof": replicaof}


def start_ha(ctx):
    """Start ``bin/codis-ha`` towards this cluster's dashboard."""
    cluster = ctx["cluster"]
    log_path = Path(cluster["workdir"]) / "logs" / "codis-ha.log"
    command = [
        Path(ctx["bin_dir"]) / "codis-ha",
        "--dashboard={}".format(cluster["dashboard"]["addr"]),
        "--interval={}".format(INTERVAL),
    ]
    # The log is appended to across runs: remember where this run starts so
    # discovery markers and promote lines are read per run, not cumulatively.
    offset = file_size(log_path)
    proc = vlib.ManagedProcess("codis-ha", command, ctx["repo"], log_path).start()
    ctx["ha"].update({"proc": proc, "log": log_path, "pid": proc.pid, "offset": offset})
    return proc


def ha_running(ctx):
    proc = ctx["ha"].get("proc")
    return proc is not None and proc.is_running()


def stop_ha(ctx):
    """Stop the codis-ha started by this script and make sure no stray is left."""
    cluster = ctx["cluster"]
    dashboard_addr = cluster["dashboard"]["addr"]
    proc = ctx["ha"].get("proc")
    result = proc.stop(timeout=10) if proc is not None else {"name": "codis-ha", "status": "not_started"}
    ctx["ha"]["proc"] = None
    pids = ha_pids(dashboard_addr)
    stray = []
    for pid in pids:
        stray.append(vlib.stop_pid(pid, "codis-ha", expect_substring=[dashboard_addr, "codis-ha"]))
    remaining = ha_pids(dashboard_addr)
    result["stray_pids"] = pids
    result["stray_stopped"] = stray
    result["remaining"] = remaining
    result["ok"] = not remaining and result.get("status") in ("stopped", "not_running", "not_started")
    return result


def wait_ha_log(ctx, markers, timeout=HA_START_TIMEOUT):
    """Wait until the codis-ha log shows one of ``markers`` while the process lives."""
    log_path = Path(ctx["ha"]["log"])
    offset = ctx["ha"].get("offset", 0)
    deadline = time.time() + timeout
    text = ""
    while time.time() < deadline:
        text = read_from(log_path, offset)
        hit = [marker for marker in markers if marker in text]
        if hit:
            return hit[0]
        if not ha_running(ctx):
            raise vlib.ValidationError(
                "codis-ha exited before logging {!r}: {}".format(markers, text[-800:])
            )
        time.sleep(POLL_INTERVAL)
    raise vlib.ValidationError(
        "codis-ha log {} did not show {!r} within {}s (tail: {})".format(
            log_path, markers, timeout, text[-800:]
        )
    )


def update_cluster(cluster, cluster_path, gid, promoted, restored_pid):
    """Record the new group order in cluster.json so a second run and teardown see it."""
    group = cluster_group(cluster, gid)
    entries = {server["addr"]: server for server in group["servers"]}
    promoted_entry = entries.get(promoted)
    restored_entry = next((server for server in group["servers"] if server["addr"] != promoted), None)
    if promoted_entry is None or restored_entry is None:
        raise vlib.ValidationError(
            "cluster.json group {} does not hold both {} and the killed master".format(gid, promoted)
        )
    promoted_entry["role"] = "master"
    restored_entry["role"] = "replica"
    # Both servers are long-lived and both may have been restarted since
    # setup_cluster wrote their pids, so refresh them from the pidfiles.
    for entry in (promoted_entry, restored_entry):
        pid = vlib.read_pidfile(entry.get("pidfile")) if entry.get("pidfile") else None
        if pid:
            entry["pid"] = int(pid)
    if restored_pid:
        restored_entry["pid"] = int(restored_pid)
    group["servers"] = [promoted_entry, restored_entry]
    vlib.save_cluster(cluster, cluster_path)
    return [
        {"addr": server["addr"], "role": server.get("role"), "pid": server.get("pid")}
        for server in group["servers"]
    ]


# ---------------------------------------------------------------------------
# failover and restore: shared by the cases and by the exit guard
# ---------------------------------------------------------------------------


def wait_dead_master_removed(cluster, gid, master, timeout=60):
    """Wait until group ``gid`` lists only the promoted replica (HA ran group-del)."""
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            stats = vlib.topom_stats(cluster)
        except vlib.ValidationError as err:
            last = str(err)
            time.sleep(POLL_INTERVAL)
            continue
        last = group_servers(stats, gid)
        if master not in last:
            return stats
        time.sleep(POLL_INTERVAL)
    raise vlib.ValidationError(
        "codis-ha did not drop the dead master {} from group {} within {}s: {!r}".format(
            master, gid, timeout, last
        )
    )


def restore_group(ctx, report=None):
    """Bring the killed master back as a replica and re-add it to its group."""
    note = report or (lambda message, **data: None)
    cluster = ctx["cluster"]
    cluster_path = Path(ctx["cluster_path"])
    repo = Path(ctx["repo"])
    admin_port = cluster["dashboard"]["port"]
    gid = ctx["ha"]["gid"]
    promoted = ctx["ha"]["replica"]
    dead = ctx["ha"]["master"]
    server = cluster_server(cluster, dead)

    # 1. the failover itself must be complete: the dead master is gone.
    wait_dead_master_removed(cluster, gid, dead, timeout=60)
    note("group {} lists only the promoted master {}".format(gid, promoted))

    # 2. make sure nothing survives on the killed server's port.
    still_up = live_pid(server)
    if still_up or vlib.port_is_open(server["port"], host=server["host"], timeout=1):
        stopped = vlib.stop_pid(
            still_up,
            "codis-server:{}".format(server["port"]),
            expect_substring=[server["conf"], server["addr"]],
        )
        note("stopped a surviving codis-server on the killed master's port", **stopped)
        if not vlib.wait_port_closed(server["port"], host=server["host"], timeout=15):
            raise vlib.ValidationError("port {} stayed open after the kill".format(server["port"]))

    # 3. same conf (port/dir/pidfile/AOF kept), now following the new master.
    written = point_at_master(server["conf"], promoted)
    note("rewrote the conf of the killed master", **written)

    # 4. start it and wait for a healthy replication link.
    proc = vlib.ManagedProcess(
        "codis-server:{}".format(server["port"]),
        [Path(ctx["bin_dir"]) / "codis-server", server["conf"]],
        repo,
        server["log"],
    ).start()
    ctx["ha"]["restore_proc"] = proc
    vlib.wait_tcp(server["addr"], timeout=30)
    fields = wait_link_up(server["addr"], promoted, timeout=LINK_TIMEOUT)
    note(
        "restarted server follows the new master",
        addr=server["addr"],
        pid=proc.pid,
        role=fields.get("role"),
        link=fields.get("master_link_status"),
    )

    # 5. hand it back to the dashboard as a replica of the same group.
    if dead in group_servers(vlib.topom_stats(cluster), gid):
        note("{} is still registered in group {}, no --group-add needed".format(dead, gid))
    else:
        vlib.admin_cmd(repo, admin_port, "--group-add", "--gid={}".format(gid), "--addr={}".format(dead))
        note("group-add accepted the restored server", gid=gid, addr=dead)
    vlib.admin_cmd(repo, admin_port, "--sync-action", "--create", "--addr={}".format(dead))
    vlib.admin_cmd(repo, admin_port, "--resync-group", "--all", timeout=60, check=False)
    stats = vlib.wait_groups_synced(cluster, timeout=RESTORE_TIMEOUT)

    # 6. assert the group is back to master + replica.
    servers = group_servers(stats, gid)
    if servers != [promoted, dead]:
        raise vlib.ValidationError(
            "group {} servers {!r} != [promoted {!r}, restored {!r}]".format(gid, servers, promoted, dead)
        )
    roles = {addr: stats_for(stats, addr).get("role") for addr in servers}
    if roles != {promoted: "master", dead: "slave"}:
        raise vlib.ValidationError("group {} roles {!r}".format(gid, roles))
    link = stats_for(stats, dead).get("master_link_status")
    if link != "up":
        raise vlib.ValidationError("{} master_link_status={!r} after restore".format(dead, link))
    recorded = update_cluster(cluster, cluster_path, gid, promoted, proc.pid)
    note("group {} restored and synced".format(gid), servers=servers, roles=roles, cluster_json=recorded)
    remaining = [group for group in stats["group"]["models"] if len(group["servers"]) != 2]
    if remaining:
        raise vlib.ValidationError(
            "groups that are not one master + one replica after the restore: {!r}".format(
                [group["id"] for group in remaining]
            )
        )
    return {
        "gid": gid,
        "servers": servers,
        "roles": roles,
        "master_link_status": link,
        "restored_pid": proc.pid,
        "cluster_json": recorded,
        "groups": [group["id"] for group in stats["group"]["models"]],
    }


def topology_restored(cluster, gid):
    """True when group ``gid`` is master+replica with a healthy link."""
    try:
        stats = vlib.topom_stats(cluster)
    except vlib.ValidationError:
        return False
    servers = group_servers(stats, gid)
    if len(servers) != 2:
        return False
    roles = [stats_for(stats, addr).get("role") for addr in servers]
    if roles != ["master", "slave"]:
        return False
    return stats_for(stats, servers[1]).get("master_link_status") == "up"


# ---------------------------------------------------------------------------
# cases
# ---------------------------------------------------------------------------


def case_precheck(evidence, ctx):
    with evidence.case(
        "ha-precheck",
        "bin/codis-ha runs, every group has a replica, groups are synced and the dashboard answers",
    ) as case:
        cluster = ctx["cluster"]
        if cluster.get("status") != "ready":
            raise vlib.ValidationError("cluster status is {!r}".format(cluster.get("status")))
        ha_bin = Path(ctx["bin_dir"]) / "codis-ha"
        if not ha_bin.is_file():
            raise vlib.ValidationError("{} is missing (build bin/codis-ha first)".format(ha_bin))
        version = vlib.run([str(ha_bin), "--version"], cwd=ctx["repo"], timeout=30, check=False)
        if version["returncode"] != 0 or "version" not in version["stdout"]:
            raise vlib.ValidationError(
                "codis-ha --version failed: rc={} stdout={!r} stderr={!r}".format(
                    version["returncode"], version["stdout"][:300], version["stderr"][:300]
                )
            )
        case.step("codis-ha --version", stdout=version["stdout"].strip(), binary=str(ha_bin))

        stats = vlib.topom_stats(cluster)
        groups = stats["group"]["models"]
        ids = [group["id"] for group in groups]
        if not ids:
            case.blocked("the dashboard lists no group")
            return
        single = [group["id"] for group in groups if len(group["servers"]) < 2]
        if single:
            case.blocked("groups {} have no replica to promote".format(single))
            return
        if not cluster.get("proxies"):
            case.blocked("cluster has no proxy: client traffic cannot be probed")
            return
        stats = vlib.wait_groups_synced(cluster, timeout=90)
        problems = vlib.group_problems(stats)
        if problems:
            raise vlib.ValidationError("group problems: {}".format("; ".join(problems)))
        case.step(
            "topom stats readable and every group synced",
            groups=ids,
            servers={group["id"]: [server["server"] for server in group["servers"]] for group in groups},
        )

        # A codis-ha left behind by an earlier run would fight this script.
        stray = ha_pids(cluster["dashboard"]["addr"])
        if stray:
            stopped = [vlib.stop_pid(pid, "codis-ha", expect_substring=[cluster["dashboard"]["addr"]]) for pid in stray]
            case.step("stopped a codis-ha left behind by an earlier run", pids=stray, stopped=stopped)
        case.set(groups=ids, dashboard=cluster["dashboard"]["addr"], proxies=len(cluster["proxies"]))


def case_process_starts(evidence, ctx):
    with evidence.case(
        "ha-process-starts", "codis-ha discovers the dashboard, logs it and keeps running"
    ) as case:
        cluster = ctx["cluster"]
        if ha_running(ctx):
            case.step("codis-ha already running from an earlier case", pid=ctx["ha"].get("pid"))
        else:
            proc = start_ha(ctx)
            case.step("started codis-ha", pid=proc.pid, command=" ".join(proc.args), log=str(proc.log_path))
        marker = wait_ha_log(ctx, HA_MARKERS, timeout=HA_START_TIMEOUT)
        if not ha_running(ctx):
            raise vlib.ValidationError("codis-ha is not running after logging {!r}".format(marker))
        case.step("dashboard discovered in the codis-ha log", marker=marker, pid=ctx["ha"].get("pid"))
        case.set(
            pid=ctx["ha"].get("pid"),
            log=str(ctx["ha"]["log"]),
            markers=[m for m in HA_MARKERS if m in read_from(ctx["ha"]["log"], ctx["ha"].get("offset", 0))],
            interval_sec=INTERVAL,
        )


def case_promotes_replica(evidence, ctx):
    with evidence.case(
        "ha-promotes-replica",
        "a SIGKILLed master is replaced by its replica while proxied traffic keeps flowing",
    ) as case:
        cluster = ctx["cluster"]
        gid = TARGET_GID
        if not ha_running(ctx):
            start_ha(ctx)
            case.step("started codis-ha for this case", pid=ctx["ha"].get("pid"))
        stats = vlib.topom_stats(cluster)
        model = group_model(stats, gid)
        if model is None:
            raise vlib.ValidationError("group {} is missing from the dashboard".format(gid))
        servers = [server["server"] for server in model["servers"]]
        if len(servers) < 2:
            case.blocked("group {} has a single server {}: no replica to promote".format(gid, servers))
            return
        master = servers[0]
        replicas = servers[1:]
        if stats_for(stats, master).get("role") != "master":
            raise vlib.ValidationError(
                "group {} index 0 is {} with role {!r}".format(gid, master, stats_for(stats, master).get("role"))
            )
        for addr in replicas:
            if stats_for(stats, addr).get("role") != "slave":
                raise vlib.ValidationError(
                    "group {} replica {} reports role {!r}".format(gid, addr, stats_for(stats, addr).get("role"))
                )
        # codis-ha picks the replica with the shortest down time, so with more
        # than one replica the promoter is only known after the fact.
        ctx["ha"].update({"gid": gid, "master": master, "replica": replicas[0]})
        case.set(gid=gid, master=master, replicas=replicas, servers=servers)
        case.step("recorded the failover pair", master=master, replicas=replicas)

        # A replica decides its master is gone after repl-timeout; shortening it
        # keeps the case fast on top of the codis-ha interval.
        relaxed = {}
        for addr in replicas:
            host, port = vlib.split_addr(addr)
            with vlib.Resp(host, port, timeout=10) as client:
                relaxed[addr] = client.cmd("CONFIG", "SET", "repl-timeout", str(REPL_TIMEOUT_SEC))
        case.step(
            "shortened the replicas' replication timeout",
            replicas=relaxed,
            repl_timeout=REPL_TIMEOUT_SEC,
        )

        key, slot, slot_source = pick_group_key(cluster, gid)
        case.step("picked a probe key owned by the group", key=key, slot=slot, slot_source=slot_source)
        proxy_set_get(cluster, key, "before-failover", timeout=5)

        server = cluster_server(cluster, master)
        pid = live_pid(server)
        if pid is None:
            raise vlib.ValidationError(
                "no live codis-server process for {} (conf {})".format(master, server.get("conf"))
            )
        log_offset = file_size(ctx["ha"]["log"])
        os.kill(pid, signal.SIGKILL)
        case.step("SIGKILLed the master", addr=master, pid=pid, conf=server["conf"])
        if not vlib.wait_port_closed(server["port"], host=server["host"], timeout=15):
            raise vlib.ValidationError("master port {} stayed open after SIGKILL".format(server["port"]))
        ctx["ha"]["killed"] = {
            "server": server,
            "pid": pid,
            "log_offset": log_offset,
            "key": key,
            "slot": slot,
        }

        started = time.monotonic()
        promote_sec = None
        promoted = None
        errors = 0
        samples = 0
        first_error = None
        seen_promotion = False
        while time.monotonic() - started < PROMOTE_TIMEOUT:
            # Client traffic on a key of the failed group, through the proxy.
            samples += 1
            try:
                proxy_set_get(cluster, key, "during-failover", timeout=2)
            except (OSError, vlib.RedisError) as err:
                errors += 1
                if first_error is None:
                    first_error = "{}: {}".format(type(err).__name__, err)
            try:
                now = vlib.topom_stats(cluster)
            except vlib.ValidationError:
                now = None
            if now is not None:
                current = group_servers(now, gid)
                if current and current[0] in replicas and master not in current:
                    promote_sec = round(time.monotonic() - started, 2)
                    promoted = current[0]
                    break
                if not seen_promotion and current and current[0] in replicas and master in current:
                    seen_promotion = True
                    case.step(
                        "promotion observed, waiting for the dead master to be dropped",
                        at_sec=round(time.monotonic() - started, 2),
                        servers=current,
                    )
            time.sleep(POLL_INTERVAL)
        else:
            raise vlib.ValidationError(
                "group {} was not promoted to one of {} within {}s (last servers: {!r})".format(
                    gid, replicas, PROMOTE_TIMEOUT, group_servers(vlib.topom_stats(cluster), gid)
                )
            )
        ctx["ha"]["replica"] = promoted

        case.step(
            "codis-ha promoted the replica and dropped the dead master",
            promoted=promoted,
            promote_sec=promote_sec,
            probe_errors=errors,
            probes=samples,
        )
        stats = vlib.topom_stats(cluster)
        roles = {addr: stats_for(stats, addr).get("role") for addr in group_servers(stats, gid)}
        if roles.get(promoted) != "master":
            raise vlib.ValidationError("{} reports role {!r} after promotion".format(promoted, roles.get(promoted)))
        if master in group_servers(stats, gid):
            raise vlib.ValidationError("{} is still listed in group {}".format(master, gid))
        wait_proxy_value(cluster, key, "after-failover", timeout=30)
        case.step("proxied SET/GET works again on the promoted master", key=key, slot=slot)

        fresh = read_from(ctx["ha"]["log"], log_offset)
        marker = "try to promote group-[{}] with slave {}".format(gid, promoted)
        if marker not in fresh:
            raise vlib.ValidationError(
                "codis-ha log after the kill does not contain {!r}: {}".format(marker, fresh[-800:])
            )
        case.set(
            promoted=promoted,
            promote_sec=promote_sec,
            probes=samples,
            probe_errors=errors,
            first_probe_error=first_error,
            promote_log_line=marker,
            roles=roles,
            servers=group_servers(stats, gid),
            repl_timeout_sec=REPL_TIMEOUT_SEC,
            key=key,
            slot=slot,
        )


def case_restores_topology(evidence, ctx):
    with evidence.case(
        "ha-restores-topology",
        "the killed master returns as a replica of the promoted server and the group is synced again",
    ) as case:
        cluster = ctx["cluster"]
        if not ctx["ha"].get("killed"):
            case.blocked("no failover happened in this run: nothing to restore")
            return
        # codis-ha removes a server whose stats report an error, and the
        # dashboard briefly reports one while the re-added server is loading the
        # dataset from its new master. Restoring is an operator action, so the
        # loop is stopped first and its status recorded.
        stopped = stop_ha(ctx)
        case.step("stopped codis-ha before restoring the replica", **stopped)
        if not stopped.get("ok"):
            raise vlib.ValidationError("codis-ha did not stop cleanly: {}".format(json.dumps(stopped, sort_keys=True)))

        report = restore_group(ctx, report=case.step)
        stats = vlib.topom_stats(cluster)
        problems = vlib.group_problems(stats)
        if problems:
            raise vlib.ValidationError("group problems after restore: {}".format("; ".join(problems)))
        if ha_pids(cluster["dashboard"]["addr"]):
            raise vlib.ValidationError("a codis-ha process is still running")
        case.set(**report)
        case.set(codis_ha_stop=stopped, group_problems=[])


# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------


def build_parser():
    parser = argparse.ArgumentParser(
        description="Run codis-ha end-to-end failover checks and write Evidence JSON."
    )
    parser.add_argument("--repo", help="repository root (default: auto-detected)")
    parser.add_argument("--cluster", required=True, help="path to cluster.json")
    parser.add_argument(
        "--output",
        help="evidence path (default: <repo>/.runtime/realmachine/run_ha-<run-id>.json)",
    )
    parser.add_argument("--skip", action="append", default=[], help="skip a case id (repeatable)")
    parser.add_argument("--only", action="append", default=[], help="run only these case ids (repeatable)")
    return parser


CASES = (
    ("ha-precheck", case_precheck),
    ("ha-process-starts", case_process_starts),
    ("ha-promotes-replica", case_promotes_replica),
    ("ha-restores-topology", case_restores_topology),
)


def finalize(evidence, ctx):
    """Exit guard: stop codis-ha and finish a restore that a failing case left open."""
    try:
        stopped = stop_ha(ctx)
        evidence.note("codis-ha stop at exit: {}".format(json.dumps(stopped, sort_keys=True)))
    except Exception as err:  # noqa: BLE001 - the guard must not mask the real cause
        evidence.note("could not stop codis-ha at exit: {}: {}".format(type(err).__name__, err))

    gid = ctx["ha"].get("gid") or TARGET_GID
    restored = topology_restored(ctx["cluster"], gid)
    if restored:
        evidence.note("group {} is master + replica with master_link_status up".format(gid))
        return
    if not ctx["ha"].get("killed"):
        evidence.note("group {} is not master + replica but this run did not kill a master".format(gid))
        return
    if not (ctx["ha"].get("master") and ctx["ha"].get("replica")):
        evidence.note(
            "group {} is not restored and the failover pair is unknown: fix it by hand".format(gid)
        )
        return
    evidence.note("group {} was not restored by the cases: running the restore once more".format(gid))
    try:
        report = restore_group(ctx)
    except Exception as err:  # noqa: BLE001 - restore failure is reported, not raised
        evidence.note("restore in the exit guard failed: {}: {}".format(type(err).__name__, err))
        return
    evidence.note("restore in the exit guard finished: {}".format(json.dumps(report, sort_keys=True)))


def main(argv=None):
    args = build_parser().parse_args(argv)
    repo = vlib.find_repo(args.repo)
    cluster_path = Path(args.cluster).expanduser().resolve()
    cluster = vlib.load_cluster(cluster_path)
    output = (
        Path(args.output).expanduser().resolve()
        if args.output
        else repo / ".runtime" / "realmachine" / "run_ha-{}.json".format(vlib.new_run_id())
    )
    ctx = {
        "repo": repo,
        "cluster": cluster,
        "cluster_path": cluster_path,
        "bin_dir": Path(cluster.get("bin_dir") or (repo / "bin")),
        "ha": {},
    }
    evidence = vlib.Evidence(SCRIPT, FEATURE, SCOPE, cluster_path=str(cluster_path))
    evidence.attach_repo(repo)
    evidence.note(
        "cluster {} (product {}) at {}".format(cluster.get("run_id"), cluster.get("product"), cluster_path)
    )

    def run():
        try:
            for case_id, fn in CASES:
                if args.only and case_id not in args.only:
                    continue
                if case_id in args.skip:
                    with evidence.case(case_id, "skipped by --skip") as case:
                        case.skip("--skip")
                    continue
                fn(evidence, ctx)
        finally:
            finalize(evidence, ctx)
        return evidence.exit_code()

    return vlib.main_guard(evidence, run, output)


if __name__ == "__main__":
    sys.exit(main())
