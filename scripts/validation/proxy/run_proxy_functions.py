#!/usr/bin/env python3
"""Proxy-side functional checks on a validation cluster (etcd 3.7 line).

Covers the proxy features that are configured in ``proxy.toml`` rather than
through the dashboard: ``CLUSTER NODES`` compatibility (``all`` / ``self`` /
``disabled``), ``CLIENT LIST``, single-key Stream routing, the hot key cache
(with cross-proxy broadcast invalidation) and the session AUTH brute-force
guard. Config-file features are exercised by rewriting the proxy config and
restarting the proxy processes; every case restores the original config in
``finally``.

    python3 scripts/validation/proxy/run_proxy_functions.py --cluster <cluster.json>
"""

import argparse
import json
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import vlib

SCRIPT = "scripts/validation/proxy/run_proxy_functions.py"
FEATURE = "proxy-functions"
SCOPE = (
    "CLUSTER NODES compat modes, CLIENT LIST, single-key Stream commands, hot "
    "key cache with broadcast invalidation and the AUTH brute-force guard on "
    "the validation proxies; ACL, QPS limit and slot routing are covered by "
    "their own scripts"
)


def connect(cluster, index):
    proxy = cluster["proxies"][index]
    return vlib.Resp("127.0.0.1", proxy["port"], timeout=10)


def expect_error(case, client, args, needle=None, label=None):
    """Return the error text of a command that must fail."""
    try:
        reply = client.cmd(*args)
    except vlib.RedisError as err:
        text = str(err)
        if needle:
            needles = [needle] if isinstance(needle, str) else list(needle)
            if not any(item.lower() in text.lower() for item in needles):
                raise vlib.ValidationError("{} returned {!r}, expected one of {!r}".format(label or args, text, needles))
        return text
    raise vlib.ValidationError("{} returned {!r}, expected an error".format(label or args, reply))


def _covered_ranges(lines):
    """Sum the logical slot ranges of CLUSTER NODES lines ("connected 0-8191" / "connected 0-16383")."""
    total = 0
    for line in lines:
        tail = line.split()[-1]
        if "-" in tail:
            beg, end = tail.split("-", 1)
            total += int(end) - int(beg) + 1
        else:
            total += 1
    return total


def proxy_stats(cluster, index):
    return vlib.proxy_stats(cluster["proxies"][index]["admin_addr"])


def restart_all(ctx, note, set_values=None):
    for index in range(len(ctx["cluster"]["proxies"])):
        vlib.restart_proxy_with_config(
            ctx["cluster"], ctx["cluster_path"], index, ctx["repo"], note=note, set_values=set_values
        )


def restore_all(ctx, note):
    """Put the original proxy config files back and restart every proxy."""
    for index in range(len(ctx["cluster"]["proxies"])):
        conf = Path(ctx["cluster"]["proxies"][index]["conf"])
        conf.write_text(ctx["original_config"][index], encoding="utf-8")
        vlib.restart_proxy(ctx["cluster"], ctx["cluster_path"], index, ctx["repo"], note=note)


def snapshot_config(cluster, keys=None):
    """Return ``{index: original TOML text}`` so restore_all can put it back verbatim."""
    return {
        proxy["index"]: Path(proxy["conf"]).read_text(encoding="utf-8")
        for proxy in cluster["proxies"]
    }


TOUCHED_KEYS = [
    "cluster_nodes_compat",
    "codis_acl_enabled",
    "session_auth",
    "session_auth_bruteforce_enabled",
    "session_auth_bruteforce_max_failures",
    "session_auth_bruteforce_lock_duration",
    "hot_key_cache_enabled",
    "hot_key_cache_ttl",
    "hot_key_cache_keys",
    "hot_key_cache_broadcast_enabled",
]


# ---------------------------------------------------------------------------
# cases
# ---------------------------------------------------------------------------


def case_cluster_nodes_all(evidence, ctx):
    with evidence.case("proxy-cluster-nodes-all", "compat=all lists every registered proxy with 0-16383 and one myself") as case:
        cluster = ctx["cluster"]
        if not cluster["features"].get("proxy_online"):
            case.skip("cluster was started with --no-online")
            return
        expected = sorted(proxy["addr"] for proxy in cluster["proxies"])
        views = {}
        for proxy in cluster["proxies"]:
            deadline = time.time() + 15
            while time.time() < deadline:
                with connect(cluster, proxy["index"]) as client:
                    lines = [line for line in str(client.cmd("CLUSTER", "NODES")).splitlines() if line.strip()]
                addrs = sorted(line.split()[1].split("@")[0] for line in lines)
                if addrs == expected:
                    break
                time.sleep(0.5)
            myself = [line for line in lines if "myself" in line]
            if addrs != expected:
                raise vlib.ValidationError("proxy {} sees {!r}, expected {!r}".format(proxy["addr"], addrs, expected))
            if len(myself) != 1 or myself[0].split()[1].split("@")[0] != proxy["addr"]:
                raise vlib.ValidationError("myself line wrong on proxy {}: {!r}".format(proxy["addr"], myself))
            covered = _covered_ranges(lines)
            if covered != 16384:
                raise vlib.ValidationError("CLUSTER NODES covers {} of 16384 logical slots: {!r}".format(covered, lines))
            views[proxy["addr"]] = lines
        case.set(views=views)


def case_cluster_nodes_modes(evidence, ctx):
    with evidence.case("proxy-cluster-nodes-modes", "compat=self lists only this proxy; compat=disabled rejects CLUSTER NODES") as case:
        cluster = ctx["cluster"]
        proxy = cluster["proxies"][0]
        vlib.restart_proxy_with_config(
            cluster, ctx["cluster_path"], 0, ctx["repo"], note=SCRIPT, set_values={"cluster_nodes_compat": "self"}
        )
        with connect(cluster, 0) as client:
            lines = [line for line in str(client.cmd("CLUSTER", "NODES")).splitlines() if line.strip()]
        if len(lines) != 1 or "myself" not in lines[0] or proxy["addr"] not in lines[0]:
            raise vlib.ValidationError("compat=self returned {!r}".format(lines))
        case.step("compat=self", lines=lines)
        vlib.restart_proxy_with_config(
            cluster, ctx["cluster_path"], 0, ctx["repo"], note=SCRIPT, set_values={"cluster_nodes_compat": "disabled"}
        )
        with connect(cluster, 0) as client:
            text = expect_error(case, client, ["CLUSTER", "NODES"], "not allowed", label="CLUSTER NODES with compat=disabled")
        case.step("compat=disabled", error=text)
        vlib.restart_proxy_with_config(
            cluster, ctx["cluster_path"], 0, ctx["repo"], note=SCRIPT, set_values={"cluster_nodes_compat": "all"}
        )
        deadline = time.time() + 15
        while time.time() < deadline:
            with connect(cluster, 0) as client:
                lines = [line for line in str(client.cmd("CLUSTER", "NODES")).splitlines() if line.strip()]
            if len(lines) == len(cluster["proxies"]):
                break
            time.sleep(0.5)
        else:
            raise vlib.ValidationError("compat=all restored but sees {} nodes".format(len(lines)))


def case_cluster_unsupported(evidence, ctx):
    with evidence.case("proxy-cluster-unsupported", "CLUSTER SLOTS / INFO / KEYSLOT / SHARDS are rejected") as case:
        cluster = ctx["cluster"]
        replies = {}
        with connect(cluster, 0) as client:
            for sub in ("SLOTS", "INFO", "KEYSLOT", "SHARDS"):
                replies[sub] = expect_error(case, client, ["CLUSTER", sub], ["unsupported", "not allowed"], label="CLUSTER " + sub)
        case.set(replies=replies)


def case_client_list(evidence, ctx):
    with evidence.case("proxy-client-list", "CLIENT LIST and CLIENT INFO report the current proxy sessions") as case:
        cluster = ctx["cluster"]
        with connect(cluster, 0) as client:
            local = client.sock.getsockname()
            listing = str(client.cmd("CLIENT", "LIST"))
            info = str(client.cmd("CLIENT", "INFO")).strip()
            expect_error(case, client, ["CLIENT", "GETNAME"], label="CLIENT GETNAME")
        lines = [line for line in listing.splitlines() if line.strip()]
        if not lines:
            raise vlib.ValidationError("CLIENT LIST returned no rows")
        mine = [line for line in lines if "addr=127.0.0.1:{}".format(local[1]) in line]
        if not mine:
            raise vlib.ValidationError("own session 127.0.0.1:{} not in CLIENT LIST: {!r}".format(local[1], lines[:3]))
        for line in lines:
            for field in ("addr=", "id="):
                if field not in line:
                    raise vlib.ValidationError("CLIENT LIST row lacks {}: {!r}".format(field, line))
        if len(info.splitlines()) != 1 or info.split()[0] != mine[0].split()[0] or "db=0" not in info.split():
            raise vlib.ValidationError("CLIENT INFO did not identify the current session and DB")
        case.set(rows=len(lines), own=mine[0][:200], client_info=info[:200])


def case_stream(evidence, ctx):
    with evidence.case("proxy-stream-routing", "single-key Stream commands route by key; multi-tag reads and BLOCK are rejected") as case:
        cluster = ctx["cluster"]
        tag = "s{}".format(vlib.new_run_id())
        key = "stream:{{{}}}:k".format(tag)
        sibling = "stream:{{{}}}:sibling".format(tag)
        other = "stream:{{o{}}}:other".format(tag)
        with connect(cluster, 0) as client, connect(cluster, 1) as reader:
            client.cmd("DEL", key)
            client.cmd("DEL", sibling)
            client.cmd("DEL", other)
            first = client.cmd("XADD", key, "*", "field", "one")
            second = client.cmd("XADD", key, "*", "field", "two")
            length = client.cmd("XLEN", key)
            if length != 2:
                raise vlib.ValidationError("XLEN {} = {!r}".format(key, length))
            rows = reader.cmd("XRANGE", key, "-", "+")
            if len(rows) != 2 or rows[0][0] != first:
                raise vlib.ValidationError("XRANGE via the other proxy = {!r}".format(rows))
            read = reader.cmd("XREAD", "COUNT", "10", "STREAMS", key, "0")
            if not read or read[0][0] != key or len(read[0][1]) != 2:
                raise vlib.ValidationError("XREAD = {!r}".format(read))
            reader.cmd("XGROUP", "CREATE", key, "app", "0")
            groups = reader.cmd("XINFO", "GROUPS", key)
            if not groups or not any(dict(zip(g[::2], g[1::2])).get("name") == "app" for g in groups):
                raise vlib.ValidationError("XINFO GROUPS = {!r}".format(groups))
            consumed = reader.cmd("XREADGROUP", "GROUP", "app", "consumer-1", "COUNT", "10", "STREAMS", key, ">")
            if not consumed or len(consumed[0][1]) != 2:
                raise vlib.ValidationError("XREADGROUP = {!r}".format(consumed))
            client.cmd("XADD", sibling, "*", "field", "sib")
            same_tag = reader.cmd("XREAD", "STREAMS", key, sibling, "0", "0")
            if not same_tag or [row[0] for row in same_tag] != [key, sibling]:
                raise vlib.ValidationError("same-tag multi-stream XREAD = {!r}".format(same_tag))
            reader.cmd("XADD", other, "*", "field", "x")
            multi = expect_error(case, reader, ["XREAD", "STREAMS", key, other, "0", "0"], "CROSSSLOT", label="XREAD across hash tags")
            blocked = expect_error(case, reader, ["XREAD", "BLOCK", "10", "STREAMS", key, "0"], "unsupported blocking", label="XREAD BLOCK")
            client.cmd("DEL", key)
            client.cmd("DEL", sibling)
            client.cmd("DEL", other)
        case.set(ids=[first, second], same_tag_rows=len(same_tag), multi_stream_error=multi, block_error=blocked)


def case_hot_key_cache(evidence, ctx):
    with evidence.case(
        "proxy-hot-key-cache", "GET on an allowlisted key is served from the cache; a write on another proxy invalidates it"
    ) as case:
        cluster = ctx["cluster"]
        key = "hk:validation:{}".format(vlib.new_run_id())
        try:
            restart_all(
                ctx,
                SCRIPT,
                {
                    "hot_key_cache_enabled": True,
                    "hot_key_cache_ttl": "30s",
                    "hot_key_cache_max_entries": 1024,
                    "hot_key_cache_max_value_size": "64kb",
                    "hot_key_cache_keys": [key],
                    "hot_key_cache_broadcast_enabled": True,
                    "hot_key_cache_broadcast_timeout": "2s",
                },
            )
            with connect(cluster, 0) as writer:
                writer.cmd("SET", key, "v1")
            with connect(cluster, 1) as reader:
                first = reader.cmd("GET", key)
                second = reader.cmd("GET", key)
            if first != "v1" or second != "v1":
                raise vlib.ValidationError("reads = {!r}/{!r}".format(first, second))
            stats = proxy_stats(cluster, 1).get("hot_key_cache") or {}
            if not stats.get("enabled") or stats.get("hits", 0) < 1 or stats.get("stores", 0) < 1:
                raise vlib.ValidationError("proxy-1 hot_key_cache stats do not show a hit: {!r}".format(stats))
            case.step("cached on proxy 1", **{k: stats.get(k) for k in ("enabled", "hits", "misses", "stores")})
            with connect(cluster, 0) as writer:
                writer.cmd("SET", key, "v2")
            deadline = time.time() + 10
            observed = None
            while time.time() < deadline:
                with connect(cluster, 1) as reader:
                    observed = reader.cmd("GET", key)
                if observed == "v2":
                    break
                time.sleep(0.3)
            stats = proxy_stats(cluster, 1).get("hot_key_cache") or {}
            if observed != "v2":
                raise vlib.ValidationError("stale value {!r} after the broadcast; stats={!r}".format(observed, stats))
            case.set(invalidated_within_sec=round(10 - max(0, deadline - time.time()), 2), stats=stats)
        finally:
            restore_all(ctx, SCRIPT)


def case_auth_guard(evidence, ctx):
    with evidence.case(
        "proxy-auth-guard", "N wrong AUTHs lock the source IP; the lock lifts after lock_duration"
    ) as case:
        cluster = ctx["cluster"]
        try:
            restart_all(
                ctx,
                SCRIPT,
                {
                    "codis_acl_enabled": False,
                    "session_auth": "guard-password",
                    "session_auth_bruteforce_enabled": True,
                    "session_auth_bruteforce_max_failures": 3,
                    "session_auth_bruteforce_lock_duration": "2s",
                },
            )
            with connect(cluster, 0) as client:
                errors = []
                for _ in range(3):
                    errors.append(expect_error(case, client, ["AUTH", "wrong"], label="AUTH wrong"))
                locked = expect_error(case, client, ["AUTH", "guard-password"], "too many invalid AUTH", label="AUTH while locked")
                case.step("locked", wrong_errors=errors, locked_error=locked)
                stats = proxy_stats(cluster, 0).get("session_auth_bruteforce") or {}
                if stats.get("locks", 0) < 1 or stats.get("locked_ips") != 1:
                    raise vlib.ValidationError("guard stats after lock: {!r}".format(stats))
                deadline = time.time() + 10
                while time.time() < deadline:
                    time.sleep(0.5)
                    try:
                        if client.cmd("AUTH", "guard-password") == "OK":
                            break
                    except vlib.RedisError:
                        continue
                else:
                    raise vlib.ValidationError("AUTH still locked after lock_duration")
                client.cmd("SET", "guard:after", "ok")
                stats = proxy_stats(cluster, 0).get("session_auth_bruteforce") or {}
                if stats.get("unlocks", 0) < 1:
                    raise vlib.ValidationError("guard stats after unlock: {!r}".format(stats))
                case.set(stats=stats)
        finally:
            restore_all(ctx, SCRIPT)


# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------


def build_parser():
    parser = argparse.ArgumentParser(description="Run proxy-side functional checks and write Evidence JSON.")
    parser.add_argument("--repo", help="repository root (default: auto-detected)")
    parser.add_argument("--cluster", required=True, help="path to cluster.json")
    parser.add_argument("--output", help="evidence path (default: <repo>/.runtime/realmachine/run_proxy_functions-<run-id>.json)")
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
        else repo / ".runtime" / "realmachine" / "run_proxy_functions-{}.json".format(vlib.new_run_id())
    )
    ctx = {
        "repo": repo,
        "cluster": cluster,
        "cluster_path": cluster_path,
        "bin_dir": Path(cluster["bin_dir"]),
        "original_config": snapshot_config(cluster, TOUCHED_KEYS),
    }
    evidence = vlib.Evidence(SCRIPT, FEATURE, SCOPE, cluster_path=str(cluster_path))
    evidence.attach_repo(repo)
    evidence.note("config-file features are exercised by rewriting proxy TOML and restarting proxies; original values restored per case")

    cases = [
        case_cluster_nodes_all,
        case_cluster_nodes_modes,
        case_cluster_unsupported,
        case_client_list,
        case_stream,
        case_hot_key_cache,
        case_auth_guard,
    ]

    def run():
        for fn in cases:
            if fn.__name__.replace("case_", "") in args.skip:
                with evidence.case(fn.__name__.replace("case_", ""), fn.__doc__ or fn.__name__) as case:
                    case.skip("--skip")
                continue
            fn(evidence, ctx)
        return evidence.exit_code()

    return vlib.main_guard(evidence, run, output)


if __name__ == "__main__":
    sys.exit(main())
