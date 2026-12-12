#!/usr/bin/env python3
"""Bring up one Codis validation cluster and record it in cluster.json.

The cluster runs on the etcd 3.7 line: by default the script starts a
single-member etcd next to the other processes (``--etcd-endpoints`` points it
at an existing etcd instead, ``--etcd-config`` supplies the connection file
for an authenticated / TLS deployment). Started processes (etcd /
codis-server / codis-dashboard / codis-proxy / codis-fe) keep running after
this script exits; stop them with ``scripts/validation/env/teardown_cluster.py``.
"""

import argparse
import json
import os
import secrets
import shutil
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import vlib

REQUIRED_BINARIES = [
    "codis-admin",
    "codis-dashboard",
    "codis-proxy",
    "codis-server",
    "codis-fe",
    "valkey-cli",
    "valkey-check-aof",
]

SLOT_COUNT = 1024
ETCD_MEMBER_NAME = "codis-validation"


# ---------------------------------------------------------------------------
# ports
# ---------------------------------------------------------------------------


class PortAllocator(object):
    """Hand out cluster ports, either automatically or from ``--port-base``."""

    def __init__(self, base=0):
        self._next = int(base) if base else 0
        self._used = set()

    def take(self):
        if self._next:
            for _ in range(4000):
                port = self._next
                self._next += 1
                if port in self._used:
                    continue
                if vlib.port_is_open(port):
                    vlib.log("port {} is already in use, skipping".format(port))
                    continue
                self._used.add(port)
                return port
            raise vlib.ValidationError("no free port found above the given --port-base")
        for _ in range(200):
            port = vlib.free_port()
            if port not in self._used:
                self._used.add(port)
                return port
        raise vlib.ValidationError("cannot allocate a free port")

    def take_fixed(self, port, flag):
        """Reserve an operator-chosen port (``--dashboard-port`` / ``--fe-port``)."""
        port = int(port)
        if port in self._used:
            raise vlib.ValidationError(
                "{} {} was already allocated to another component".format(flag, port)
            )
        if vlib.port_is_open(port):
            raise vlib.ValidationError("{} {} is already in use".format(flag, port))
        self._used.add(port)
        return port


# ---------------------------------------------------------------------------
# helpers
# ---------------------------------------------------------------------------


def wait_redis_pong(host, port, timeout=40):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            with vlib.Resp(host, port, timeout=3) as client:
                if client.cmd("PING") == "PONG":
                    return True
        except (OSError, vlib.RedisError) as err:
            last = str(err)
        time.sleep(0.2)
    raise vlib.ValidationError(
        "redis {}:{} did not answer PING within {}s: {}".format(host, port, timeout, last)
    )


def wait_replica_linked(host, port, timeout=90):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            with vlib.Resp(host, port, timeout=3) as client:
                info = client.cmd("INFO", "replication")
            link = None
            for line in str(info).splitlines():
                if line.startswith("master_link_status:"):
                    link = line.split(":", 1)[1].strip()
                    break
            if link == "up":
                return True
            last = link
        except (OSError, vlib.RedisError) as err:
            last = str(err)
        time.sleep(0.3)
    raise vlib.ValidationError(
        "replica {}:{} master_link_status stayed {!r} for {}s".format(
            host, port, last, timeout
        )
    )


def wait_dashboard_ready(repo, admin_port, timeout=90):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        result = vlib.admin_cmd(repo, admin_port, "--slots-status", timeout=15, check=False)
        if result["returncode"] == 0:
            return True
        last = result
        time.sleep(0.5)
    raise vlib.ValidationError(
        "codis-dashboard admin 127.0.0.1:{} never answered --slots-status: {}".format(
            admin_port, json.dumps(last, sort_keys=True)[:1000] if last else "no attempt"
        )
    )


def wait_slots_ready(repo, admin_port, timeout=90):
    """Wait until every one of the 1024 slots is assigned and unlocked."""
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        result = vlib.admin_cmd(
            repo, admin_port, "--slots-status", timeout=20, check=False, truncate=False
        )
        if result["returncode"] == 0:
            try:
                slots = json.loads(result["stdout"])
            except ValueError:
                slots = None
            if isinstance(slots, list) and len(slots) == SLOT_COUNT:
                bad = [
                    slot
                    for slot in slots
                    if slot.get("locked")
                    or not slot.get("backend_addr_group_id")
                    or slot.get("migrate_from")
                ]
                if not bad:
                    return slots
                last = "{} unassigned/locked slots, e.g. {}".format(
                    len(bad), json.dumps(bad[:2], sort_keys=True)
                )
            else:
                last = "unexpected --slots-status payload"
        else:
            last = "codis-admin exit {}".format(result["returncode"])
        time.sleep(0.5)
    raise vlib.ValidationError("slots never became ready: {}".format(last))


def _sh_quote(value):
    return "'" + str(value).replace("'", "'\\''") + "'"


def write_pitr_restart_script(path, repo, masters, default_probe="127.0.0.1"):
    """Render the PITR restart hook.

    codis-dashboard executes ``pitr_restart_command`` as ``sh -c <cmd>`` and
    passes no server identity (pkg/topom/topom_pitr_run.go, stepRestart), so the
    hook probes every master port and restarts whichever one is not answering.
    ``nohup ... >> log 2>&1 < /dev/null &`` keeps the new server out of the
    dashboard's output pipe so the dashboard call returns immediately.
    """
    lines = [
        "#!/bin/sh",
        "# Generated by scripts/validation/env/setup_cluster.py -- do not edit.",
        "#",
        "# codis-dashboard runs pitr_restart_command as `sh -c <cmd>` with no",
        "# server identity, so this hook probes every master port and restarts",
        "# the one that stopped answering PING.",
        "set -u",
        "REPO={}".format(_sh_quote(str(repo))),
        'CLI="$REPO/bin/valkey-cli"',
        'SRV="$REPO/bin/codis-server"',
        'cd "$REPO" || exit 1',
        'case "$("$SRV" --version)" in',
        '    "Valkey server v={} "*) ;;'.format(vlib.VALKEY_VERSION),
        '    *) echo "Expected Valkey codis-server" >&2; exit 1 ;;',
        'esac',
        "",
        "restart_if_down() {",
        '    port="$1"',
        '    conf="$2"',
        '    log="$3"',
        '    probe="$4"',
        '    out=$("$CLI" -h "$probe" -p "$port" --raw PING 2>/dev/null)',
        '    if [ "$out" = "PONG" ]; then',
        "        return 0",
        "    fi",
        '    echo "[pitr-restart] $(date -u +%Y-%m-%dT%H:%M:%SZ) port $port is down, restarting $conf"',
        '    mkdir -p "$(dirname "$log")"',
        '    nohup "$SRV" "$conf" >> "$log" 2>&1 < /dev/null &',
        "    return 0",
        "}",
        "",
    ]
    for master in masters:
        probe = master.get("probe") or default_probe
        lines.append(
            "restart_if_down {} {} {} {}".format(
                int(master["port"]),
                _sh_quote(master["conf"]),
                _sh_quote(master["log"]),
                _sh_quote(probe),
            )
        )
    lines.extend(["", "exit 0", ""])
    target = Path(path)
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text("\n".join(lines), encoding="utf-8")
    os.chmod(str(target), 0o755)
    return target


def split_slots(total, groups):
    """Split ``total`` slots into ``groups`` contiguous [beg, end] ranges."""
    per = total // groups
    ranges = []
    for index in range(groups):
        beg = index * per
        end = (index + 1) * per - 1 if index < groups - 1 else total - 1
        ranges.append((beg, end))
    return ranges


# ---------------------------------------------------------------------------
# etcd
# ---------------------------------------------------------------------------


def wait_etcd_ready(binary, client_url, timeout=60):
    """Wait until ``etcdctl endpoint health`` succeeds on the local member."""
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        health = vlib.etcd_health(binary, client_url)
        if health is None:
            # No etcdctl next to the binary: fall back to a TCP probe.
            host, port = vlib.split_addr(client_url.split("://", 1)[-1])
            try:
                vlib.wait_tcp("{}:{}".format(host, port), timeout=5)
                time.sleep(1.0)
                return {"ok": True, "detail": "tcp probe only (etcdctl not found)"}
            except vlib.ValidationError as err:
                last = str(err)
        elif health["ok"]:
            return health
        else:
            last = health["detail"]
        time.sleep(0.5)
    raise vlib.ValidationError(
        "etcd {} did not become healthy within {}s: {}".format(client_url, timeout, last)
    )


def check_coordinator(admin, endpoints, config, product, user=None):
    report = vlib.etcd_preflight(admin, endpoints, config, product, user)
    if product is not None and report["namespace_keys"]:
        raise vlib.ValidationError(
            "product namespace {}/{}/ already holds {} key(s); pick another --product".format(
                vlib.ETCD_PRODUCT_PREFIX, product, report["namespace_keys"]
            )
        )
    return report


# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------


def build_parser():
    parser = argparse.ArgumentParser(
        description="Start one Codis validation cluster (etcd 3.7 line) and write cluster.json."
    )
    parser.add_argument("--repo", help="repository root (default: auto-detected)")
    parser.add_argument(
        "--workdir",
        help="working directory (default: <repo>/.runtime/realmachine/<run-id>)",
    )
    parser.add_argument("--product", default="codis-validation", help="Codis product name")
    parser.add_argument("--groups", type=int, default=2, help="number of server groups")
    parser.add_argument(
        "--replicas", type=int, default=1, help="replicas per group (0 disables replication)"
    )
    parser.add_argument("--proxies", type=int, default=2, help="number of codis-proxy processes")
    parser.add_argument("--fe", dest="fe", action="store_true", help="start codis-fe (default)")
    parser.add_argument("--no-fe", dest="fe", action="store_false", help="do not start codis-fe")
    parser.add_argument(
        "--fe-static",
        action="store_true",
        help="give codis-fe a static dashboard list instead of etcd discovery",
    )
    parser.add_argument("--aof", dest="aof", action="store_true", help="enable AOF (default)")
    parser.add_argument(
        "--no-aof", dest="aof", action="store_false", help="disable AOF and PITR"
    )
    parser.add_argument(
        "--rdb-export",
        dest="rdb_export",
        action="store_true",
        help="enable RDB HTTP export on servers (default)",
    )
    parser.add_argument(
        "--no-rdb-export",
        dest="rdb_export",
        action="store_false",
        help="disable RDB HTTP export and dashboard remote fetch",
    )
    parser.add_argument(
        "--etcd-bin",
        help="etcd binary (or directory holding etcd/etcdctl); default: $ETCD_BIN, PATH, .runtime/tools",
    )
    parser.add_argument(
        "--etcd-endpoints",
        help="use an existing etcd instead of starting one (comma separated client URLs)",
    )
    parser.add_argument(
        "--etcd-config",
        help="etcd connection file (credentials/TLS) handed to every component via --etcd-config",
    )
    parser.add_argument(
        "--etcd-user",
        help="legacy preflight credentials; prefer the connection file or CODIS_ETCDCTL_USER",
    )
    parser.add_argument(
        "--no-namespace-check",
        action="store_true",
        help="skip the 'product namespace must be empty' pre-check",
    )
    parser.add_argument(
        "--online",
        dest="online",
        action="store_true",
        help="enable proxy online registration + CLUSTER NODES compat=all (default)",
    )
    parser.add_argument(
        "--no-online",
        dest="online",
        action="store_false",
        help="disable proxy online registration (CLUSTER NODES compat=disabled)",
    )
    parser.add_argument(
        "--proxy-extra",
        action="append",
        default=[],
        metavar="KEY=VALUE",
        help="extra raw TOML line appended to every proxy config (repeatable)",
    )
    parser.add_argument("--bind", default="127.0.0.1", help="codis-server bind address")
    parser.add_argument(
        "--listen",
        default="127.0.0.1",
        help="dashboard/proxy/fe bind address (default: 127.0.0.1; use 0.0.0.0 to expose them)",
    )
    parser.add_argument(
        "--dashboard-port",
        type=int,
        default=0,
        help="fixed dashboard admin port (0 = pick a free port)",
    )
    parser.add_argument(
        "--fe-port",
        type=int,
        default=0,
        help="fixed codis-fe port (0 = pick a free port)",
    )
    parser.add_argument(
        "--port-base",
        type=int,
        default=0,
        help="allocate ports sequentially from this number (0 = pick free ports)",
    )
    parser.add_argument(
        "--keep-on-failure",
        action="store_true",
        help="keep the workdir and write cluster.json with status=failed",
    )
    parser.add_argument("--output", help="cluster.json path (default: <workdir>/cluster.json)")
    parser.set_defaults(fe=True, aof=True, rdb_export=True, online=True)
    return parser


def main(argv=None):
    args = build_parser().parse_args(argv)

    repo = vlib.find_repo(args.repo)
    bin_dir = repo / "bin"
    run_id = vlib.new_run_id()
    workdir = (
        Path(args.workdir).expanduser().resolve()
        if args.workdir
        else repo / ".runtime" / "realmachine" / run_id
    )
    output = Path(args.output).expanduser().resolve() if args.output else workdir / "cluster.json"

    conf_dir = workdir / "conf"
    logs_dir = workdir / "logs"
    data_dir = workdir / "data"
    etcd_dir = workdir / "etcd"

    rdb_export_auth = secrets.token_hex(32) if args.rdb_export else ""
    etcd_binary = vlib.find_etcd_binary(args.etcd_bin, repo)
    etcd_config_file = Path(args.etcd_config).expanduser().resolve() if args.etcd_config else None
    shake_bin = bin_dir / "codis-shake"
    # Every component gets the same --etcd-config connection file; for a local
    # etcd it is rendered below, for an external one it is the caller's file.
    local_etcd_config = workdir / "conf" / "etcd.toml"

    cluster = {
        "schema": 2,
        "run_id": run_id,
        "product": args.product,
        "repo": str(repo),
        "workdir": str(workdir),
        "status": "failed",
        "error": None,
        "coordinator": {
            "type": "etcd",
            "mode": "external" if args.etcd_endpoints is not None or etcd_config_file else "local",
            "endpoints": [],
            "config_file": str(etcd_config_file) if etcd_config_file else None,
            "binary": str(etcd_binary) if etcd_binary else None,
            "version": vlib.etcd_version(etcd_binary) if etcd_binary else None,
            "data_dir": None,
            "peer_url": None,
            "pid": None,
            "log": None,
            "command": None,
            "namespace_keys_before": None,
        },
        "dashboard": None,
        "fe": None,
        "proxies": [],
        "groups": [],
        "features": {
            "aof": bool(args.aof),
            "rdb_export": bool(args.rdb_export),
            "rdb_export_auth": rdb_export_auth,
            "pitr": bool(args.aof),
            "pitr_restart_command": "",
            "proxy_online": bool(args.online),
            "data_migration": shake_bin.is_file(),
        },
        "xauth": vlib.xauth_for(args.product),
        "listen": args.listen,
        "bin_dir": str(bin_dir),
        "notes": [],
    }

    ports = PortAllocator(args.port_base)
    processes = []

    def start(name, command, log_path):
        proc = vlib.ManagedProcess(name, command, repo, log_path).start()
        processes.append(proc)
        return proc

    def stop_all():
        stopped = []
        for proc in reversed(processes):
            try:
                stopped.append(proc.stop())
            except Exception as err:  # noqa: BLE001 - cleanup must not mask the cause
                stopped.append({"name": proc.name, "status": "cleanup_failed", "error": str(err)})
        return stopped

    try:
        vlib.require_binaries(bin_dir, REQUIRED_BINARIES)
        if args.groups < 1:
            raise vlib.ValidationError("--groups must be >= 1")
        if args.replicas < 0:
            raise vlib.ValidationError("--replicas must be >= 0")
        if args.proxies < 0:
            raise vlib.ValidationError("--proxies must be >= 0")
        if args.online and args.proxies < 1:
            raise vlib.ValidationError("--online needs at least one proxy")
        if etcd_config_file and not etcd_config_file.is_file():
            raise vlib.ValidationError("--etcd-config file not found: {}".format(etcd_config_file))

        for directory in (conf_dir, logs_dir, data_dir):
            directory.mkdir(parents=True, exist_ok=True)

        vlib.log("workdir {}".format(workdir))
        vlib.log(
            "starting {} group(s) x (1 master + {} replica(s)), aof={} rdb_export={} online={}".format(
                args.groups, args.replicas, args.aof, args.rdb_export, args.online
            )
        )

        # 0. etcd --------------------------------------------------------------
        coordinator = cluster["coordinator"]
        if coordinator["mode"] == "local":
            if etcd_binary is None:
                raise vlib.ValidationError(
                    "no etcd binary found: install etcd 3.7.x (https://github.com/etcd-io/etcd/releases), "
                    "put it on PATH, set ETCD_BIN, or unpack it under .runtime/tools/; "
                    "or point --etcd-endpoints at an existing etcd"
                )
            client_port = ports.take()
            peer_port = ports.take()
            client_url = "http://127.0.0.1:{}".format(client_port)
            peer_url = "http://127.0.0.1:{}".format(peer_port)
            etcd_dir.mkdir(parents=True, exist_ok=True)
            etcd_log = logs_dir / "etcd.log"
            etcd_command = vlib.local_etcd_command(
                etcd_binary,
                name=ETCD_MEMBER_NAME,
                client_url=client_url,
                peer_url=peer_url,
                data_dir=etcd_dir / "data",
            )
            etcd_proc = start("etcd", etcd_command, etcd_log)
            coordinator.update(
                {
                    "endpoints": [client_url],
                    "client_port": client_port,
                    "peer_port": peer_port,
                    "data_dir": str(etcd_dir / "data"),
                    "peer_url": peer_url,
                    "pid": etcd_proc.pid,
                    "log": str(etcd_log),
                    "command": " ".join(str(item) for item in etcd_command),
                }
            )
            wait_etcd_ready(etcd_binary, client_url)
            vlib.log("etcd {} ready at {}".format(coordinator["version"], client_url))
            vlib.render_etcd_config(local_etcd_config, endpoints=coordinator["endpoints"])
            etcd_config_file = local_etcd_config
            coordinator["config_file"] = str(etcd_config_file)

        report = check_coordinator(
            bin_dir / "codis-admin", args.etcd_endpoints, etcd_config_file,
            None if args.no_namespace_check else args.product, args.etcd_user,
        )
        coordinator.update(
            endpoints=report["endpoints"], cluster_id=report["cluster_id"], versions=report["versions"],
            namespace_keys_before=report["namespace_keys"], namespace_check="skipped" if args.no_namespace_check else "passed",
        )
        if args.no_namespace_check:
            cluster["notes"].append("namespace pre-check explicitly skipped with --no-namespace-check")
        if not etcd_config_file:
            # 仅给出外部地址时也为 Dashboard、Proxy 和 FE 生成同一连接文件。
            vlib.render_etcd_config(local_etcd_config, endpoints=coordinator["endpoints"])
            etcd_config_file = local_etcd_config
            coordinator["config_file"] = str(etcd_config_file)
        connection_args = ["--etcd-config", etcd_config_file]
        if args.etcd_config and not report["file_endpoints"]:
            # 仅含认证或证书的文件需要显式地址；Proxy 此时用 --etcd 自动上线。
            connection_args.append("--etcd=" + ",".join(coordinator["endpoints"]))
        coordinator["connection_args"] = [str(x) for x in connection_args]
        vlib.log("verified etcd cluster {} at {}".format(report["cluster_id"], coordinator["endpoints"]))

        # 1. codis-server instances -----------------------------------------
        replica_host = "127.0.0.1"
        if args.bind not in ("127.0.0.1", "0.0.0.0"):
            cluster["notes"].append(
                "codis-server binds {} but replicas replicate from 127.0.0.1; "
                "add 127.0.0.1 to the bind list if replication fails".format(args.bind)
            )

        for gid in range(1, args.groups + 1):
            group = {"gid": gid, "servers": []}
            master_port = ports.take()
            for index in range(args.replicas + 1):
                role = "master" if index == 0 else "replica"
                port = master_port if index == 0 else ports.take()
                server_data = data_dir / "redis-{}".format(port)
                server_data.mkdir(parents=True, exist_ok=True)
                conf = conf_dir / "redis-{}.conf".format(port)
                log_path = logs_dir / "redis-{}.log".format(port)
                pidfile = data_dir / "redis-{}.pid".format(port)
                vlib.render_redis_conf(
                    conf,
                    port,
                    server_data,
                    bind=args.bind,
                    pidfile=pidfile,
                    aof=args.aof,
                    rdb_export_auth=rdb_export_auth or None,
                    replicaof="{} {}".format(replica_host, master_port) if role == "replica" else None,
                )
                proc = start(
                    "codis-server:{}".format(port), [bin_dir / "codis-server", conf], log_path
                )
                server = {
                    "addr": "127.0.0.1:{}".format(port),
                    "host": "127.0.0.1",
                    "port": port,
                    "role": role,
                    "conf": str(conf),
                    "dir": str(server_data),
                    "pidfile": str(pidfile),
                    "log": str(log_path),
                    "pid": proc.pid,
                    "aof": bool(args.aof),
                    "rdb_export": bool(args.rdb_export),
                }
                group["servers"].append(server)
            cluster["groups"].append(group)

        for group in cluster["groups"]:
            for server in group["servers"]:
                wait_redis_pong(server["host"], server["port"])
        vlib.log("all codis-server instances answered PING")

        for group in cluster["groups"]:
            for server in group["servers"]:
                if server["role"] == "replica":
                    wait_replica_linked(server["host"], server["port"])
        vlib.log("replicas report master_link_status:up")

        # 2. dashboard -------------------------------------------------------
        dashboard_port = (
            ports.take_fixed(args.dashboard_port, "--dashboard-port")
            if args.dashboard_port
            else ports.take()
        )
        dashboard_listen = "{}:{}".format(args.listen, dashboard_port)
        dashboard_addr = vlib.connect_addr(dashboard_listen)
        masters = [
            {
                "port": group["servers"][0]["port"],
                "conf": group["servers"][0]["conf"],
                "log": group["servers"][0]["log"],
                "probe": "127.0.0.1" if args.bind == "0.0.0.0" else args.bind,
            }
            for group in cluster["groups"]
        ]
        restart_script = write_pitr_restart_script(conf_dir / "pitr-restart.sh", repo, masters)
        restart_command = "sh {}".format(restart_script)
        cluster["features"]["pitr_restart_command"] = restart_command

        dashboard_conf = conf_dir / "dashboard.toml"
        vlib.render_dashboard_conf(
            dashboard_conf,
            admin_port=dashboard_port,
            coordinator_addr=coordinator["endpoints"],
            product=args.product,
            workdir=workdir,
            listen=args.listen,
            pitr_enabled=bool(args.aof),
            pitr_restart_command=restart_command,
            rdb_workspace=workdir / "rdb-analysis",
            rdb_remote_fetch_auth=rdb_export_auth or None,
            data_migration_enabled=shake_bin.is_file(),
            data_migration_shake_bin=str(shake_bin),
        )
        if not shake_bin.is_file():
            cluster["notes"].append("bin/codis-shake is missing: data migration disabled on the dashboard")
        dashboard_command = [bin_dir / "codis-dashboard", "-c", dashboard_conf]
        dashboard_command.extend(connection_args)
        dashboard_log = logs_dir / "dashboard.log"
        dashboard_proc = start("codis-dashboard", dashboard_command, dashboard_log)
        dashboard_host, _ = vlib.split_addr(dashboard_addr)
        cluster["dashboard"] = {
            "addr": dashboard_addr,
            "listen": dashboard_listen,
            "host": dashboard_host,
            "port": dashboard_port,
            "conf": str(dashboard_conf),
            "log": str(dashboard_log),
            "pid": dashboard_proc.pid,
            "command": " ".join(str(item) for item in dashboard_command),
        }
        vlib.wait_tcp(dashboard_addr, timeout=60)
        wait_dashboard_ready(repo, dashboard_port)
        vlib.log("dashboard ready on {} (listen {})".format(dashboard_addr, dashboard_listen))

        # 3. groups and slots ------------------------------------------------
        admin = lambda *a, **kw: vlib.admin_cmd(repo, dashboard_port, *a, **kw)  # noqa: E731
        for group in cluster["groups"]:
            gid = group["gid"]
            admin("--create-group", "--gid={}".format(gid))
            for server in group["servers"]:
                admin("--group-add", "--gid={}".format(gid), "--addr={}".format(server["addr"]))
        for (beg, end), group in zip(split_slots(SLOT_COUNT, len(cluster["groups"])), cluster["groups"]):
            admin(
                "--slots-assign",
                "--beg={}".format(beg),
                "--end={}".format(end),
                "--gid={}".format(group["gid"]),
                "--confirm",
            )
        wait_slots_ready(repo, dashboard_port)
        vlib.log("groups created and all {} slots assigned".format(SLOT_COUNT))

        # --slots-assign marks the receiving groups out_of_sync; hand the
        # replication config and the slot mappings to the dashboard so the
        # cluster view is clean (every group synced, no pending server action).
        for group in cluster["groups"]:
            for server in group["servers"]:
                admin("--sync-action", "--create", "--addr={}".format(server["addr"]))
        admin("--resync-group", "--all")
        vlib.wait_groups_synced(cluster, timeout=90)
        vlib.log("group replication configs and slot mappings resynced")

        # 4. proxies ---------------------------------------------------------
        for index in range(args.proxies):
            admin_port = ports.take()
            proxy_port = ports.take()
            proxy_conf = conf_dir / "proxy-{}.toml".format(index)
            proxy_log = logs_dir / "proxy-{}.log".format(index)
            vlib.render_proxy_conf(
                proxy_conf,
                admin_port=admin_port,
                proxy_port=proxy_port,
                product=args.product,
                listen=args.listen,
                acl_enabled=True,
                etcd_register_online=bool(args.online),
                cluster_nodes_compat="all" if args.online else "disabled",
                extra=list(args.proxy_extra),
            )
            proxy_listen = "{}:{}".format(args.listen, proxy_port)
            admin_listen = "{}:{}".format(args.listen, admin_port)
            proxy_addr = vlib.connect_addr(proxy_listen)
            admin_addr = vlib.connect_addr(admin_listen)
            proxy_host, _ = vlib.split_addr(proxy_addr)
            proxy_command = [
                bin_dir / "codis-proxy",
                "-c",
                proxy_conf,
                # A 0.0.0.0 listener otherwise makes the product advertise its
                # hostname / first interface IP; the dashboard must be able to
                # reach the admin RPC, so advertise the connectable host.
                "--host-admin={}".format(admin_addr),
                "--host-proxy={}".format(proxy_addr),
            ]
            if not any(str(item).startswith("--etcd=") for item in connection_args):
                proxy_command.append("--dashboard={}".format(cluster["dashboard"]["addr"]))
            proxy_command.extend(connection_args)
            proc = start("codis-proxy-{}".format(index), proxy_command, proxy_log)
            entry = {
                "index": index,
                "addr": proxy_addr,
                "listen": proxy_listen,
                "host": proxy_host,
                "port": proxy_port,
                "admin_addr": admin_addr,
                "admin_listen": admin_listen,
                "admin_port": admin_port,
                "conf": str(proxy_conf),
                "log": str(proxy_log),
                "pid": proc.pid,
                "command": " ".join(str(item) for item in proxy_command),
            }
            cluster["proxies"].append(entry)
            vlib.wait_tcp(admin_addr, timeout=60)
            stats = vlib.wait_proxy_online(entry["admin_addr"], timeout=120)
            vlib.log(
                "proxy {} (admin {}) online, fillslots={}".format(
                    proxy_port, admin_port, len(stats.get("slots") or [])
                )
            )

        # 5. codis-fe --------------------------------------------------------
        if args.fe:
            fe_port = (
                ports.take_fixed(args.fe_port, "--fe-port")
                if args.fe_port
                else ports.take()
            )
            fe_listen = "{}:{}".format(args.listen, fe_port)
            fe_addr = vlib.connect_addr(fe_listen)
            assets_dir = bin_dir / "assets"
            if not assets_dir.is_dir():
                assets_dir = repo / "cmd" / "fe" / "assets"
            fe_log = logs_dir / "fe.log"
            fe_command = [bin_dir / "codis-fe", "--listen={}".format(fe_listen)]
            if args.fe_static:
                fe_list = conf_dir / "fe-dashboard-list.json"
                fe_list.write_text(
                    json.dumps([{"name": args.product, "dashboard": cluster["dashboard"]["addr"]}]) + "\n",
                    encoding="utf-8",
                )
                fe_command.extend(["--dashboard-list={}".format(fe_list), "--assets-dir={}".format(assets_dir)])
            else:
                fe_command.extend(connection_args)
                fe_command.append("--assets-dir={}".format(assets_dir))
            fe_proc = start("codis-fe", fe_command, fe_log)
            fe_url = "http://{}".format(fe_addr)
            vlib.wait_http_ok(fe_url + "/list", timeout=60)
            status, body = vlib.http_json("GET", fe_url + "/list", timeout=10)
            text = body if isinstance(body, str) else json.dumps(body)
            if args.product not in text:
                raise vlib.ValidationError(
                    "codis-fe /list did not advertise product {!r}: {}".format(
                        args.product, text[:500]
                    )
                )
            fe_host, _ = vlib.split_addr(fe_addr)
            cluster["fe"] = {
                "addr": fe_addr,
                "listen": fe_listen,
                "host": fe_host,
                "port": fe_port,
                "url": fe_url,
                "log": str(fe_log),
                "pid": fe_proc.pid,
                "discovery": "static" if args.fe_static else "etcd",
            }
            vlib.log("codis-fe ready at {} ({} discovery)".format(fe_url, cluster["fe"]["discovery"]))

        # 6. record ----------------------------------------------------------
        cluster["status"] = "ready"
        cluster["notes"].append(
            "pitr_restart_command runs `sh -c` with no server identity, so "
            "conf/pitr-restart.sh probes every master port and restarts the one "
            "that stopped answering PING"
        )
        cluster["notes"].append(
            "dashboard/proxy/fe listeners bind {}; cluster.json keeps 127.0.0.1 "
            "connect addresses and records each listener in listen".format(args.listen)
        )
        cluster["notes"].append(
            "coordinator is etcd 3.7 ({} mode); proxies register online records under {}/{}/online-proxies/".format(
                coordinator["mode"], vlib.ETCD_PRODUCT_PREFIX, args.product
            )
        )
        vlib.save_cluster(cluster, output)

        vlib.log("cluster ready: {}".format(output))
        vlib.log(
            "dashboard={} proxy={} fe={} servers={}".format(
                cluster["dashboard"]["addr"],
                ",".join(proxy["addr"] for proxy in cluster["proxies"]) or "-",
                cluster["fe"]["url"] if cluster["fe"] else "-",
                ",".join(
                    server["addr"] for group in cluster["groups"] for server in group["servers"]
                ),
            )
        )
        return 0

    except Exception as err:  # noqa: BLE001 - every failure must be recorded
        cluster["status"] = "failed"
        cluster["error"] = "{}: {}".format(type(err).__name__, err)
        vlib.log("setup failed: {}".format(cluster["error"]))
        stopped = stop_all()
        cluster["stopped"] = stopped
        if args.keep_on_failure:
            try:
                vlib.save_cluster(cluster, output)
                vlib.log("kept workdir {} and wrote {}".format(workdir, output))
            except Exception as write_err:  # noqa: BLE001
                vlib.log("failed to write {}: {}".format(output, write_err))
        else:
            shutil.rmtree(str(workdir), ignore_errors=True)
            vlib.log("removed workdir {}".format(workdir))
        return 1


if __name__ == "__main__":
    sys.exit(main())
