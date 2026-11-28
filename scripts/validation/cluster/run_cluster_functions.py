#!/usr/bin/env python3
"""Whole-cluster functional checks on a validation cluster (etcd 3.7 line).

The script drives the dashboard/proxy/admin surfaces a release relies on after
a feature iteration: the topology view, key routing (hash tag, multi-db, key
placement on the owning master and its replica), slot migration — including a
range migration under continuous client load — rebalance, and the proxy online
registry that backs ``CLUSTER NODES``. It does not inject coordinator faults;
those belong to the etcd 3.7 acceptance record (A6).

    python3 scripts/validation/cluster/run_cluster_functions.py --cluster <cluster.json>
"""

import argparse
import json
import sys
import threading
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import vlib

SCRIPT = "scripts/validation/cluster/run_cluster_functions.py"
FEATURE = "cluster-functions"
SCOPE = (
    "topology view, key routing and placement, single/range slot migration "
    "(with background load), rebalance and proxy online registry on one "
    "validation cluster; coordinator fault injection, ACL/QPS/PITR/RDB and "
    "data migration are covered by their own scripts"
)
SLOT_COUNT = 1024
RANGE_MIGRATION_SLOTS = 32
LOAD_KEYS = 200


# ---------------------------------------------------------------------------
# helpers
# ---------------------------------------------------------------------------


def proxy_resp(cluster, index=0, db=None):
    client = vlib.Resp("127.0.0.1", cluster["proxies"][index]["port"], timeout=10)
    if db is not None:
        client.cmd("SELECT", str(db))
    return client


def masters(cluster):
    return [group["servers"][0] for group in cluster["groups"]]


def master_for_group(cluster, gid):
    for group in cluster["groups"]:
        if group["gid"] == gid:
            return group["servers"][0]
    raise vlib.ValidationError("group {} not found".format(gid))


def slot_hashes(cluster, keys):
    """Return ``{key: slot}`` using ``SLOTSHASHKEY`` on the first master."""
    master = masters(cluster)[0]
    with vlib.Resp("127.0.0.1", master["port"], timeout=10) as client:
        reply = client.cmd("SLOTSHASHKEY", *keys)
    # The server answers an array of integers; be lenient about a single int.
    values = reply if isinstance(reply, list) else [reply]
    flat = []
    for value in values:
        flat.extend(value if isinstance(value, list) else [value])
    if len(flat) != len(keys):
        raise vlib.ValidationError("unexpected SLOTSHASHKEY reply {!r}".format(reply))
    return dict(zip(keys, [int(slot) for slot in flat]))


def slot_owner(stats, slot_id):
    for slot in stats.get("slots") or []:
        if slot.get("id") == slot_id:
            return slot.get("group_id")
    return None


def exists_on(cluster, addr, key, db=0):
    host, port = vlib.split_addr(addr)
    with vlib.Resp("127.0.0.1", port, timeout=10) as client:
        if db:
            client.cmd("SELECT", str(db))
        return int(client.cmd("EXISTS", key)) == 1


def wait_value(cluster, index, key, expected, db=None, timeout=30):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            with proxy_resp(cluster, index, db=db) as client:
                last = client.cmd("GET", key)
            if last == expected:
                return last
        except (OSError, vlib.RedisError) as err:
            last = str(err)
        time.sleep(0.3)
    raise vlib.ValidationError("GET {} did not return {!r} within {}s: {!r}".format(key, expected, timeout, last))


class LoadGenerator(object):
    """SET/GET loop on a fixed key set through one proxy; counts errors."""

    def __init__(self, cluster, index, keys, interval=0.005):
        self.cluster = cluster
        self.index = index
        self.keys = keys
        self.interval = interval
        self.stop = threading.Event()
        self.ops = 0
        self.errors = []
        self.thread = threading.Thread(target=self._run)
        self.thread.daemon = True

    def start(self):
        self.thread.start()
        return self

    def finish(self, timeout=15):
        self.stop.set()
        self.thread.join(timeout=timeout)
        return {"ops": self.ops, "errors": len(self.errors), "error_samples": self.errors[:5]}

    def _run(self):
        counter = 0
        client = None
        while not self.stop.is_set():
            if client is None:
                try:
                    client = proxy_resp(self.cluster, self.index)
                except OSError as err:
                    self.errors.append("connect: {}".format(err))
                    time.sleep(0.2)
                    continue
            key = self.keys[counter % len(self.keys)]
            try:
                client.cmd("SET", key, "load-{}".format(counter))
                client.cmd("GET", key)
                self.ops += 1
            except (OSError, vlib.RedisError) as err:
                self.errors.append("{}".format(err))
                try:
                    client.close()
                except Exception:  # noqa: BLE001
                    pass
                client = None
            counter += 1
            time.sleep(self.interval)
        if client is not None:
            client.close()


def keys_by_slot_range(cluster, stats, source_gid, prefix, beg, end, inside, outside, batch=400, max_rounds=60):
    """Return ``(keys_inside, keys_outside)``.

    ``keys_inside`` hash into ``[beg, end]`` (the range being migrated);
    ``keys_outside`` hash into slots owned by ``source_gid`` but outside the
    range, so they must stay on the source master.
    """
    inside_keys, outside_keys = [], []
    counter = 0
    for _ in range(max_rounds):
        candidates = ["{}{}".format(prefix, counter + i) for i in range(batch)]
        counter += batch
        hashes = slot_hashes(cluster, candidates)
        for key in candidates:
            slot = hashes[key]
            if beg <= slot <= end:
                if len(inside_keys) < inside:
                    inside_keys.append(key)
            elif slot_owner(stats, slot) == source_gid and len(outside_keys) < outside:
                outside_keys.append(key)
        if len(inside_keys) >= inside and len(outside_keys) >= outside:
            return inside_keys, outside_keys
    raise vlib.ValidationError(
        "could only generate {}/{} in-range and {}/{} out-of-range keys".format(
            len(inside_keys), inside, len(outside_keys), outside
        )
    )


def contiguous_run(slots, gid, length):
    """Return ``(beg, end)`` of the first contiguous run of ``length`` slots owned by ``gid``."""
    owned = sorted(slot["id"] for slot in slots if slot.get("group_id") == gid)
    run_start = None
    previous = None
    for sid in owned:
        if run_start is None or sid != previous + 1:
            run_start = sid
        if sid - run_start + 1 >= length:
            return run_start, sid
        previous = sid
    raise vlib.ValidationError("no contiguous run of {} slots owned by group {}".format(length, gid))


def dead_registered_proxies(cluster):
    """Return the admin addresses of topom-registered proxies whose port is closed."""
    dead = []
    for model in vlib.topom_stats(cluster).get("proxy", {}).get("models") or []:
        host, port = vlib.split_addr(model["admin_addr"])
        if not vlib.port_is_open(port, host=host, timeout=1):
            dead.append(model["admin_addr"])
    return dead


def settle(repo, admin_port, cluster, expect, timeout):
    """wait_slot_actions_drained with the dead-proxy diagnosis appended on failure."""
    try:
        return vlib.wait_slot_actions_drained(repo, admin_port, timeout=timeout, expect=expect)
    except vlib.ValidationError as err:
        dead = dead_registered_proxies(cluster)
        if dead:
            raise vlib.ValidationError("{} (registered but unreachable proxies: {})".format(err, dead))
        raise


def group_slot_counts(stats):
    return _counts(stats.get("slots") or [])


def _counts(slots):
    """Slot count per group; --slots-status says backend_addr_group_id, /api/topom/stats says group_id."""
    counts = {}
    for slot in slots:
        gid = slot.get("backend_addr_group_id", slot.get("group_id"))
        counts[gid] = counts.get(gid, 0) + 1
    return counts


def _owner(slots, slot_id):
    for slot in slots:
        if slot.get("id") == slot_id:
            return slot.get("backend_addr_group_id", slot.get("group_id"))
    return None


# ---------------------------------------------------------------------------
# cases
# ---------------------------------------------------------------------------


def case_precheck(evidence, ctx):
    with evidence.case("cluster-precheck", "dashboard answers, groups synced, 1024 slots assigned, proxies online") as case:
        cluster = ctx["cluster"]
        if cluster.get("status") != "ready":
            raise vlib.ValidationError("cluster status is {!r}".format(cluster.get("status")))
        status, data = vlib.topom_json(cluster, "GET", "/api/topom/xping/{xauth}")
        if status != 200:
            raise vlib.ValidationError("xping returned HTTP {}: {}".format(status, vlib.cause_text(data)))
        stats = vlib.wait_groups_synced(cluster, timeout=60)
        problems = vlib.group_problems(stats)
        if problems:
            raise vlib.ValidationError("group problems: {}".format("; ".join(problems)))
        slots = vlib.slots_status(ctx["repo"], cluster["dashboard"]["port"])
        unassigned = [slot for slot in slots if not slot.get("backend_addr_group_id") or slot.get("locked")]
        if len(slots) != SLOT_COUNT or unassigned:
            raise vlib.ValidationError("{} slots, {} unassigned/locked".format(len(slots), len(unassigned)))
        online = []
        for proxy in cluster["proxies"]:
            vlib.wait_proxy_online(proxy["admin_addr"], timeout=60)
            online.append(proxy["addr"])
        # A proxy that stays registered after its process died blocks every
        # slot action (the dashboard keeps resyncing it), so treat it as a
        # broken cluster state rather than a migration failure.
        dead = dead_registered_proxies(cluster)
        if dead:
            raise vlib.ValidationError(
                "registered but unreachable proxies {}: remove them with "
                "`codis-admin --dashboard=<addr> --remove-proxy --addr=<admin> --force`".format(dead)
            )
        case.set(
            groups=[group["id"] for group in stats["group"]["models"]],
            proxies_online=online,
            coordinator=cluster["coordinator"]["type"],
            etcd_mode=cluster["coordinator"].get("mode"),
        )


def case_topology_view(evidence, ctx):
    with evidence.case("cluster-topology-view", "topom stats mirror cluster.json: groups, servers, roles, replication") as case:
        cluster = ctx["cluster"]
        stats = vlib.topom_stats(cluster)
        models = {group["id"]: group for group in stats["group"]["models"]}
        expected = {group["gid"]: group for group in cluster["groups"]}
        if set(models) != set(expected):
            raise vlib.ValidationError("group ids {!r} != {!r}".format(sorted(models), sorted(expected)))
        roles = {}
        for gid, group in expected.items():
            servers = [server["server"] for server in models[gid]["servers"]]
            wanted = [server["addr"] for server in group["servers"]]
            if servers != wanted:
                raise vlib.ValidationError("group {} servers {!r} != {!r}".format(gid, servers, wanted))
            for position, server in enumerate(group["servers"]):
                info = (stats["group"]["stats"].get(server["addr"]) or {}).get("stats") or {}
                role = info.get("role")
                roles[server["addr"]] = role
                wanted_role = "master" if position == 0 else "slave"
                if role != wanted_role:
                    raise vlib.ValidationError("{} role {!r}, expected {!r}".format(server["addr"], role, wanted_role))
                if position > 0 and info.get("master_link_status") != "up":
                    raise vlib.ValidationError("{} master_link_status={!r}".format(server["addr"], info.get("master_link_status")))
        proxy_models = stats["proxy"]["models"]
        if len(proxy_models) != len(cluster["proxies"]):
            raise vlib.ValidationError("topom lists {} proxies, cluster.json has {}".format(len(proxy_models), len(cluster["proxies"])))
        case.set(roles=roles, proxies=[p["proxy_addr"] for p in proxy_models], slot_action=stats.get("slot_action"))


def case_routing(evidence, ctx):
    with evidence.case("cluster-routing", "plain / hash-tag / multi-db keys land on the owning master, replicas follow") as case:
        cluster = ctx["cluster"]
        if len(cluster["groups"]) < 2:
            case.skip("needs at least 2 groups")
            return
        stats = vlib.topom_stats(cluster)
        keys = ["route:plain:a", "route:plain:b", "{route-tag}:a", "{route-tag}:b", "route:db1"]
        hashes = slot_hashes(cluster, keys)
        if hashes["{route-tag}:a"] != hashes["{route-tag}:b"]:
            raise vlib.ValidationError("hash tag keys landed in different slots: {!r}".format(hashes))
        owners = {key: slot_owner(stats, slot) for key, slot in hashes.items()}
        placement = []
        for key, slot in hashes.items():
            db = 1 if key == "route:db1" else 0
            value = "value-{}".format(slot)
            with proxy_resp(cluster, 0, db=db) as client:
                client.cmd("SET", key, value)
                read = client.cmd("GET", key)
            if read != value:
                raise vlib.ValidationError("GET {} returned {!r}".format(key, read))
            gid = owners[key]
            owner = master_for_group(cluster, gid)
            others = [master for master in masters(cluster) if master["addr"] != owner["addr"]]
            on_owner = exists_on(cluster, owner["addr"], key, db=db)
            on_others = [exists_on(cluster, master["addr"], key, db=db) for master in others]
            if not on_owner or any(on_others):
                raise vlib.ValidationError(
                    "key {} (slot {}, group {}) placement owner={} others={}".format(key, slot, gid, on_owner, on_others)
                )
            group = next(g for g in cluster["groups"] if g["gid"] == gid)
            replicas = [s for s in group["servers"] if s["role"] == "replica"]
            on_replica = all(exists_on(cluster, replica["addr"], key, db=db) for replica in replicas)
            if replicas and not on_replica:
                raise vlib.ValidationError("key {} not replicated to {}".format(key, [r["addr"] for r in replicas]))
            placement.append({"key": key, "slot": slot, "group": gid, "db": db, "owner": owner["addr"], "replicated": on_replica})
        case.set(placement=placement)


def case_migrate_single(evidence, ctx):
    with evidence.case("cluster-slot-migrate-single", "one slot moves to another group; key follows, source emptied") as case:
        cluster = ctx["cluster"]
        repo = ctx["repo"]
        admin_port = cluster["dashboard"]["port"]
        if len(cluster["groups"]) < 2:
            case.skip("needs at least 2 groups")
            return
        key = "mig:single:{}".format(vlib.new_run_id())
        with proxy_resp(cluster) as client:
            client.cmd("SET", key, "single")
        slot = slot_hashes(cluster, [key])[key]
        stats = vlib.topom_stats(cluster)
        source_gid = slot_owner(stats, slot)
        target_gid = next(g["gid"] for g in cluster["groups"] if g["gid"] != source_gid)
        source = master_for_group(cluster, source_gid)
        target = master_for_group(cluster, target_gid)
        started = time.monotonic()
        vlib.admin_cmd(repo, admin_port, "--slot-action", "--create", "--sid={}".format(slot), "--gid={}".format(target_gid))
        settle(repo, admin_port, cluster, lambda slots: _owner(slots, slot) == target_gid, 120)
        duration = round(time.monotonic() - started, 3)
        with proxy_resp(cluster) as client:
            read = client.cmd("GET", key)
        if read != "single":
            raise vlib.ValidationError("key unreadable after migration: {!r}".format(read))
        still_on_source = exists_on(cluster, source["addr"], key)
        on_target = exists_on(cluster, target["addr"], key)
        if still_on_source or not on_target:
            raise vlib.ValidationError("after migration source={} target={}".format(still_on_source, on_target))
        new_owner = _owner(vlib.slots_status(repo, admin_port), slot)
        if new_owner != target_gid:
            raise vlib.ValidationError("slot {} now owned by {!r}, expected {}".format(slot, new_owner, target_gid))
        case.set(key=key, slot=slot, from_gid=source_gid, to_gid=target_gid, duration_sec=duration)


def case_migrate_range_under_load(evidence, ctx):
    with evidence.case(
        "cluster-slot-migrate-range-under-load", "a 32-slot range migrates while clients keep reading/writing those slots"
    ) as case:
        cluster = ctx["cluster"]
        repo = ctx["repo"]
        admin_port = cluster["dashboard"]["port"]
        if len(cluster["groups"]) < 2:
            case.skip("needs at least 2 groups")
            return
        stats = vlib.topom_stats(cluster)
        counts = group_slot_counts(stats)
        # Move a range away from the group that holds the most slots (after the
        # single-slot case the split is already uneven), towards the other one.
        source_gid = max(counts, key=lambda gid: counts[gid])
        target_gid = next(g["gid"] for g in cluster["groups"] if g["gid"] != source_gid)
        beg, end = contiguous_run(stats["slots"], source_gid, RANGE_MIGRATION_SLOTS)
        # Key names are ours, so generate exactly the keys we need: LOAD_KEYS
        # keys whose slot lies inside the range (migrated under load) and
        # LOAD_KEYS // 2 keys outside it (must stay on the source).
        prefix = "mig:load:{}:".format(vlib.new_run_id())
        in_range, outside = keys_by_slot_range(
            cluster, stats, source_gid, prefix, beg, end, LOAD_KEYS, LOAD_KEYS // 2
        )
        keys = in_range + outside
        case.set(range=[beg, end], from_gid=source_gid, to_gid=target_gid, load_keys=len(in_range), outside_keys=len(outside))
        source = master_for_group(cluster, source_gid)
        target = master_for_group(cluster, target_gid)
        with proxy_resp(cluster) as client:
            for key in keys:
                client.cmd("SET", key, "v")
        load = LoadGenerator(cluster, 0, in_range).start()
        try:
            started = time.monotonic()
            vlib.admin_cmd(repo, admin_port, "--slots-assign", "--beg={}".format(beg), "--end={}".format(end), "--gid={}".format(target_gid), "--confirm")
            settle(
                repo,
                admin_port,
                cluster,
                lambda slots: all(_owner(slots, sid) == target_gid for sid in range(beg, end + 1)),
                300,
            )
            duration = round(time.monotonic() - started, 3)
        finally:
            result = load.finish()
        if result["errors"]:
            raise vlib.ValidationError("{} client errors during migration: {}".format(result["errors"], result["error_samples"]))
        missing = [key for key in in_range if not exists_on(cluster, target["addr"], key)]
        if missing:
            raise vlib.ValidationError("{} keys missing on the target master, e.g. {}".format(len(missing), missing[:3]))
        moved_outside = [key for key in outside if not exists_on(cluster, source["addr"], key)]
        if moved_outside:
            raise vlib.ValidationError("{} keys outside the range left the source, e.g. {}".format(len(moved_outside), moved_outside[:3]))
        counts = group_slot_counts(vlib.topom_stats(cluster))
        case.set(load=result, duration_sec=duration, slot_counts=counts)


def case_rebalance(evidence, ctx):
    with evidence.case("cluster-rebalance", "rebalance spreads the 1024 slots evenly again") as case:
        cluster = ctx["cluster"]
        repo = ctx["repo"]
        admin_port = cluster["dashboard"]["port"]
        if len(cluster["groups"]) < 2:
            case.skip("needs at least 2 groups")
            return
        before = group_slot_counts(vlib.topom_stats(cluster))
        preview = vlib.admin_cmd(repo, admin_port, "--rebalance", timeout=30)
        started = time.monotonic()
        vlib.admin_cmd(repo, admin_port, "--rebalance", "--confirm", timeout=30)

        def balanced(slots):
            counts = _counts(slots)
            return len(counts) == len(cluster["groups"]) and all(
                abs(count - SLOT_COUNT // len(cluster["groups"])) <= 1 for count in counts.values()
            )

        final_slots = settle(repo, admin_port, cluster, balanced, 300)
        after = _counts(final_slots)
        # Slot actions mark the receiving groups out_of_sync; hand the slot
        # mappings back to the dashboard so the cluster view is clean again
        # for the steps that follow (codis-ha refuses an out_of_sync cluster).
        vlib.admin_cmd(repo, admin_port, "--resync-group", "--all", timeout=60)
        vlib.wait_groups_synced(cluster, timeout=90)
        case.set(
            before=before,
            after=after,
            preview=preview["stdout"].strip()[:800],
            duration_sec=round(time.monotonic() - started, 3),
            resynced=True,
        )


def case_proxy_registry(evidence, ctx):
    with evidence.case("cluster-proxy-online-registry", "every proxy holds an online record; CLUSTER NODES (compat=all) lists them all") as case:
        cluster = ctx["cluster"]
        if not cluster["features"].get("proxy_online"):
            case.skip("cluster was started with --no-online")
            return
        coordinator = cluster["coordinator"]
        prefix = "{}/{}/online-proxies/".format(vlib.ETCD_PRODUCT_PREFIX, cluster["product"])
        keys = []
        if coordinator.get("mode") == "local":
            keys = vlib.etcdctl_keys(coordinator.get("binary"), coordinator["endpoints"], prefix)
            if len(keys) != len(cluster["proxies"]):
                raise vlib.ValidationError("{} online records for {} proxies: {!r}".format(len(keys), len(cluster["proxies"]), keys))
        else:
            case.step("external etcd without etcdctl credentials: registry keys not enumerated")
        stats = vlib.topom_stats(cluster)
        if len(stats["proxy"]["models"]) != len(cluster["proxies"]):
            raise vlib.ValidationError("topom lists {} proxies".format(len(stats["proxy"]["models"])))
        expected_addrs = sorted(proxy["addr"] for proxy in cluster["proxies"])
        for proxy in cluster["proxies"]:
            with proxy_resp(cluster, proxy["index"]) as client:
                lines = client.cmd("CLUSTER", "NODES")
            lines = [line for line in str(lines).splitlines() if line.strip()]
            addrs = sorted(line.split()[1].split("@")[0] for line in lines)
            myself = [line for line in lines if "myself" in line]
            if addrs != expected_addrs or len(myself) != 1 or myself[0].split()[1].split("@")[0] != proxy["addr"]:
                raise vlib.ValidationError("proxy {} CLUSTER NODES = {!r}".format(proxy["addr"], lines))
        case.set(registry_keys=keys, proxies=expected_addrs)


def case_proxy_remove_readd(evidence, ctx):
    with evidence.case(
        "cluster-proxy-remove-readd", "a removed proxy exits; restarting it with --dashboard re-onlines it"
    ) as case:
        cluster = ctx["cluster"]
        repo = ctx["repo"]
        admin_port = cluster["dashboard"]["port"]
        if len(cluster["proxies"]) < 2:
            case.skip("needs at least 2 proxies")
            return
        proxy = cluster["proxies"][1]
        # RemoveProxy asks the proxy to shut down first. That RPC can time out
        # ("proxy-[token] shutdown failed") even though the process is exiting,
        # so use --force and make sure the model really drops the proxy.
        vlib.admin_cmd(repo, admin_port, "--remove-proxy", "--addr={}".format(proxy["admin_addr"]), "--force", timeout=60)
        if not vlib.wait_port_closed(proxy["admin_port"], timeout=20):
            stopped = vlib.stop_pid(proxy.get("pid"), "codis-proxy-1", expect_substring=[proxy["conf"], str(repo)])
            case.step("proxy had to be stopped after --remove-proxy --force", **stopped)
            if not vlib.wait_port_closed(proxy["admin_port"], timeout=15):
                raise vlib.ValidationError("proxy admin {} still listening after --remove-proxy".format(proxy["admin_addr"]))
        deadline = time.time() + 30
        while time.time() < deadline:
            listed = [p["admin_addr"] for p in vlib.topom_stats(cluster)["proxy"]["models"]]
            if proxy["admin_addr"] not in listed:
                break
            # still registered although the process is gone: remove again
            vlib.admin_cmd(repo, admin_port, "--remove-proxy", "--addr={}".format(proxy["admin_addr"]), "--force", timeout=60, check=False)
            time.sleep(1)
        else:
            raise vlib.ValidationError("proxy {} still registered after --remove-proxy --force: {!r}".format(proxy["admin_addr"], listed))
        # The peers refresh their CLUSTER NODES view every cluster_nodes_refresh_period.
        deadline = time.time() + 15
        while time.time() < deadline:
            with proxy_resp(cluster, 0) as client:
                remaining = [line for line in str(client.cmd("CLUSTER", "NODES")).splitlines() if line.strip()]
            if len(remaining) == len(cluster["proxies"]) - 1:
                break
            time.sleep(0.5)
        else:
            raise vlib.ValidationError("CLUSTER NODES after removal = {!r}".format(remaining))
        case.step("proxy removed and exited", remaining_nodes=len(remaining))
        restarted = vlib.restart_proxy(cluster, ctx["cluster_path"], proxy["index"], repo, note=SCRIPT)
        deadline = time.time() + 30
        while time.time() < deadline:
            models = vlib.topom_stats(cluster)["proxy"]["models"]
            if any(p["admin_addr"] == proxy["admin_addr"] for p in models):
                break
            time.sleep(0.3)
        else:
            raise vlib.ValidationError("proxy {} not re-listed after restart".format(proxy["admin_addr"]))
        with proxy_resp(cluster, proxy["index"]) as client:
            client.cmd("SET", "proxy:readd", "ok")
            read = client.cmd("GET", "proxy:readd")
        if read != "ok":
            raise vlib.ValidationError("re-onlined proxy cannot serve traffic: {!r}".format(read))
        deadline = time.time() + 15
        while time.time() < deadline:
            with proxy_resp(cluster, proxy["index"]) as client:
                nodes = [line for line in str(client.cmd("CLUSTER", "NODES")).splitlines() if line.strip()]
            if len(nodes) == len(cluster["proxies"]):
                break
            time.sleep(0.5)
        else:
            raise vlib.ValidationError("CLUSTER NODES after re-add = {!r}".format(nodes))
        case.set(proxy=proxy["admin_addr"], restarted=restarted)


# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------


def build_parser():
    parser = argparse.ArgumentParser(description="Run whole-cluster functional checks and write Evidence JSON.")
    parser.add_argument("--repo", help="repository root (default: auto-detected)")
    parser.add_argument("--cluster", required=True, help="path to cluster.json")
    parser.add_argument("--output", help="evidence path (default: <repo>/.runtime/realmachine/run_cluster_functions-<run-id>.json)")
    parser.add_argument("--skip", action="append", default=[], help="skip a case id or group (repeatable)")
    parser.add_argument("--only", action="append", default=[], help="run only these case ids (repeatable)")
    return parser


def main(argv=None):
    args = build_parser().parse_args(argv)
    repo = vlib.find_repo(args.repo)
    cluster_path = Path(args.cluster).expanduser().resolve()
    cluster = vlib.load_cluster(cluster_path)
    output = (
        Path(args.output).expanduser().resolve()
        if args.output
        else repo / ".runtime" / "realmachine" / "run_cluster_functions-{}.json".format(vlib.new_run_id())
    )
    ctx = {"repo": repo, "cluster": cluster, "cluster_path": cluster_path, "bin_dir": Path(cluster["bin_dir"])}
    evidence = vlib.Evidence(SCRIPT, FEATURE, SCOPE, cluster_path=str(cluster_path))
    evidence.attach_repo(repo)
    evidence.note("coordinator: etcd 3.7 ({})".format(cluster.get("coordinator", {}).get("mode")))

    cases = [
        case_precheck,
        case_topology_view,
        case_routing,
        case_migrate_single,
        case_migrate_range_under_load,
        case_rebalance,
        case_proxy_registry,
        case_proxy_remove_readd,
    ]

    def run():
        for fn in cases:
            short = fn.__name__.replace("case_", "").replace("_", "-")
            if args.only and short not in args.only and "cluster-" + short not in args.only:
                continue
            if fn.__name__ in args.skip or fn.__name__.replace("case_", "") in args.skip:
                with evidence.case(fn.__name__.replace("case_", ""), fn.__doc__ or fn.__name__) as case:
                    case.skip("--skip")
                continue
            fn(evidence, ctx)
        return evidence.exit_code()

    return vlib.main_guard(evidence, run, output)


if __name__ == "__main__":
    sys.exit(main())
