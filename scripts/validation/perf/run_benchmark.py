#!/usr/bin/env python3
"""Performance baseline for one Codis validation cluster (valkey-benchmark).

Default cases: ``perf-precheck``, ``perf-direct``, ``perf-proxy`` and
``perf-summary``. Every case is recorded in one Evidence JSON document; the
exit code follows the evidence status (0 passed, 1 failed, 2 blocked/skipped).

The script only measures and records: proxy vs direct throughput and p99
latency ratios are reported without any pass/fail threshold (see ``SCOPE``),
because a meaningful performance verdict needs a dedicated Linux real machine
and a fixed baseline. **On macOS the numbers only prove that the harness works;
they are not Linux performance conclusions.**

``--extended`` adds the V0-Pre / V3 measurement matrix of the design's §9
acceptance table (``doc/performance_10x_optimization_design_zh.md`` §9) as
planned in ``doc/validation/performance_10x_zh.md``: multi-shard direct,
single-proxy vs all-proxy capacity, proxy ``cpu.pprof`` / ``allocs.pprof``
capture, 100-key MGET/MSET through a small redis-py generator, the
QPS/ACL/HotKeyCache/Mirror scenario matrix and an optional
``memtier_benchmark`` case. Extended cases are opt-in so the default run keeps
the four original case ids, evidence file name and data keys.

It needs a cluster from ``scripts/validation/env/setup_cluster.py``; the script
never starts or stops cluster processes, except for the two static-config
scenarios (HotKeyCache / Mirror), which restart proxy 0 through
``vlib.restart_proxy`` and restore its original TOML in ``finally``.
"""

import argparse
import os
import random
import re
import shutil
import sys
import threading
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import vlib

try:
    import redis
except ImportError:
    redis = None

SCRIPT = "scripts/validation/perf/run_benchmark.py"
FEATURE = "performance-baseline"
SCOPE = (
    "throughput/latency baseline recorded without pass-fail thresholds; "
    "macOS numbers only validate the harness and are not Linux performance conclusions"
)
SCOPE_EXTENDED = SCOPE + (
    "; extended matrix: multi-shard direct, single-proxy vs all-proxy capacity, "
    "proxy cpu/allocs pprof capture, 100-key MGET/MSET, QPS/ACL/HotKeyCache/Mirror "
    "scenarios and optional memtier_benchmark; still no pass-fail thresholds"
)

PRECHECK_TIMEOUT = 10
DEFAULT_TESTS = "get,set"
INSTALL_HINT = "pip3 install -r scripts/validation/requirements.txt"

MULTIKEY_BATCH = 100
MULTIKEY_KEY_PREFIX = "perf:mk:"
HOTKEY_KEY_PREFIX = "perf:hk:"
HOTKEY_KEY_COUNT = 100
HOTKEY_TTL = "30s"
MEMTIER_TEST_SECONDS = 10
MIRROR_DRAIN_TIMEOUT = 15
ACL_BENCH_USER = "perfbench"
ACL_BENCH_PASSWORD = "perf-bench-pass"

SECTION_RE = re.compile(r"^======\s*(.+?)\s*======$")
THROUGHPUT_RE = re.compile(r"throughput summary:\s*([0-9.]+)\s*requests per second")
LATENCY_RE = re.compile(r"latency summary \(msec\):")

CASES = ("perf-precheck", "perf-direct", "perf-proxy", "perf-summary")

EXTENDED_CASES = (
    "perf-direct-shards",
    "perf-proxy-single",
    "perf-proxy-multi",
    "perf-pprof",
    "perf-multikey-100",
    "perf-scenario-qps",
    "perf-scenario-acl",
    "perf-scenario-hotkey",
    "perf-scenario-mirror",
    "perf-memtier",
    "perf-extended-summary",
)

ALL_CASES = CASES + EXTENDED_CASES


def build_parser():
    parser = argparse.ArgumentParser(
        description="Run valkey-benchmark against one Codis cluster and write Evidence JSON."
    )
    parser.add_argument("--repo", help="repository root (default: auto-detected)")
    parser.add_argument(
        "--cluster",
        help="cluster.json written by setup_cluster.py (required unless --list is used)",
    )
    parser.add_argument(
        "--output",
        help="evidence path (default: <repo>/.runtime/realmachine/run_benchmark-<run-id>.json)",
    )
    parser.add_argument("--n", type=int, default=100000, help="total requests per test (default 100000)")
    parser.add_argument("--c", type=int, default=50, help="parallel clients (default 50)")
    parser.add_argument("--pipeline", type=int, default=16, help="pipeline depth (-P, default 16)")
    parser.add_argument(
        "--data-size",
        type=int,
        default=None,
        help="payload size in bytes (-d); unset keeps valkey-benchmark's default of 3",
    )
    parser.add_argument("--tests", default=DEFAULT_TESTS, help="valkey-benchmark -t list (default get,set)")
    parser.add_argument(
        "--timeout", type=int, default=600, help="timeout of each benchmark run in seconds (default 600)"
    )
    parser.add_argument(
        "--only",
        nargs="+",
        action="append",
        metavar="CASE",
        help="run only these cases (space or comma separated, repeatable); cases: "
        + ", ".join(ALL_CASES),
    )
    parser.add_argument(
        "--skip",
        nargs="+",
        action="append",
        metavar="CASE",
        help="skip these cases (space or comma separated, repeatable)",
    )
    parser.add_argument(
        "--extended",
        action="store_true",
        help="also run the V0-Pre/V3 extended cases (default: only the 4 baseline cases): "
        + ", ".join(EXTENDED_CASES),
    )
    parser.add_argument(
        "--list",
        action="store_true",
        help="print the resolved case ids (one per line) and exit; --cluster is not needed",
    )
    parser.add_argument(
        "--pprof-seconds",
        type=int,
        default=10,
        help="cpu.pprof capture window in seconds (default 10)",
    )
    parser.add_argument("--pprof-proxy", type=int, default=0, help="proxy index to profile (default 0)")
    parser.add_argument(
        "--multikey-keyspace",
        type=int,
        default=10000,
        help="fixed key space of the 100-key MGET/MSET generator (default 10000)",
    )
    parser.add_argument(
        "--multikey-ops",
        type=int,
        default=2000,
        help="MGET/MSET operations per phase and target (default 2000, each op = 100 keys)",
    )
    parser.add_argument(
        "--multikey-clients", type=int, default=8, help="redis-py connections of the multikey generator (default 8)"
    )
    parser.add_argument(
        "--scenario-qps-limit",
        type=int,
        default=1000000,
        help="QPS limit used by perf-scenario-qps (default 1000000: high enough not to cap the proxy)",
    )
    return parser


def resolve_selection(only, skip, extended=False):
    """Return the ordered list of case ids to run."""
    selected = set(ALL_CASES) if extended else set(CASES)
    wanted = _flatten(only)
    if wanted:
        unknown = sorted(set(wanted) - set(ALL_CASES))
        if unknown:
            raise ValueError(
                "unknown --only case(s): {}; known: {}".format(", ".join(unknown), ", ".join(ALL_CASES))
            )
        selected = set(wanted)
    dropped = _flatten(skip)
    if dropped:
        unknown = sorted(set(dropped) - set(ALL_CASES))
        if unknown:
            raise ValueError(
                "unknown --skip case(s): {}; known: {}".format(", ".join(unknown), ", ".join(ALL_CASES))
            )
        selected -= set(dropped)
    if not selected:
        raise ValueError("no case left to run after --only/--skip")
    return [case_id for case_id in ALL_CASES if case_id in selected]


def _flatten(values):
    items = []
    for value in values or []:
        if isinstance(value, (list, tuple)):
            items.extend(_flatten(value))
            continue
        for part in str(value).split(","):
            part = part.strip()
            if part:
                items.append(part)
    return items


def requested_tests(tests):
    """Return the upper-cased section titles valkey-benchmark will print."""
    return [part.strip().upper() for part in str(tests).split(",") if part.strip()]


def section_titles(sections, tests):
    """Section titles to report: the requested ones, or every printed section."""
    return requested_tests(tests) or list(sections)


def record(case, result, log_path):
    case.set(
        command=" ".join(result["command"]),
        cwd=result["cwd"],
        returncode=result["returncode"],
        duration_sec=result["duration_sec"],
        log=str(log_path),
    )
    return result


def endpoint(entry, default_host="127.0.0.1"):
    """Return ``(host, port)`` of a cluster server/proxy entry."""
    host = entry.get("host")
    port = entry.get("port")
    if host is None or port is None:
        host, port = vlib.split_addr(entry.get("addr"))
    return host or default_host, int(port)


def proxy_endpoint(cluster):
    proxies = cluster.get("proxies") or []
    if not proxies:
        raise vlib.ValidationError("cluster.json has no proxies")
    return endpoint(proxies[0])


def master_endpoint(cluster):
    groups = cluster.get("groups") or []
    if not groups:
        raise vlib.ValidationError("cluster.json has no groups")
    servers = groups[0].get("servers") or []
    if not servers:
        raise vlib.ValidationError("cluster.json group 1 has no servers")
    return endpoint(servers[0])


def ping(host, port, timeout=PRECHECK_TIMEOUT):
    with vlib.Resp(host, port, timeout=timeout) as client:
        return client.cmd("PING")


def parse_benchmark(text):
    """Parse the ``====== <CMD> ======`` sections of valkey-benchmark output.

    Returns ``{title: {"throughput_rps", "latency", "columns"}}`` where
    ``latency`` maps the table header names (avg/min/p50/p95/p99/max) to the
    measured milliseconds on the same line beneath the header.
    """
    sections = {}
    current = None
    state = "idle"
    for raw in str(text or "").splitlines():
        line = raw.strip()
        match = SECTION_RE.match(line)
        if match:
            title = match.group(1).strip()
            current = {"throughput_rps": None, "latency": {}, "columns": []}
            sections[title] = current
            state = "section"
            continue
        if current is None:
            continue
        match = THROUGHPUT_RE.search(line)
        if match:
            current["throughput_rps"] = float(match.group(1))
            state = "section"
            continue
        if LATENCY_RE.search(line):
            state = "latency_header"
            continue
        if state == "latency_header":
            columns = line.split()
            if columns and {"avg", "p50", "p99"} & set(columns):
                current["columns"] = columns
                state = "latency_values"
            continue
        if state == "latency_values":
            tokens = line.split()
            if len(tokens) == len(current["columns"]):
                try:
                    values = [float(token) for token in tokens]
                except ValueError:
                    continue
                current["latency"] = dict(zip(current["columns"], values))
                state = "idle"
    return sections


def benchmark_command(
    bin_dir,
    host,
    port,
    n,
    c,
    pipeline,
    tests,
    *,
    user=None,
    password=None,
    duration=None,
    keyspace=None,
    custom=None,
    data_size=None
):
    """Build the valkey-benchmark argv.

    The no-keyword form is the historical command line (``-t`` / ``-n`` /
    ``-c`` / ``-P`` in that order); the optional keywords add ACL credentials,
    ``--duration``, ``-d`` / ``-r`` and a custom command after those flags.
    """
    command = [
        str(Path(bin_dir) / "valkey-benchmark"),
        "-h",
        str(host),
        "-p",
        str(int(port)),
    ]
    if tests:
        command.extend(["-t", str(tests)])
    if duration:
        command.extend(["--duration", str(int(duration))])
    else:
        command.extend(["-n", str(int(n))])
    command.extend(["-c", str(int(c)), "-P", str(int(pipeline))])
    if data_size is not None:
        command.extend(["-d", str(int(data_size))])
    if keyspace is not None:
        command.extend(["-r", str(int(keyspace))])
    if user is not None:
        command.extend(["--user", str(user), "-a", str(password or "")])
    elif password is not None:
        command.extend(["-a", str(password)])
    if custom:
        command.extend(str(item) for item in custom)
    return command


def validate_sections(result, timeout, label, tests):
    """Raise ValidationError unless ``result`` carries a usable section per test."""
    if result["timed_out"]:
        raise vlib.ValidationError("valkey-benchmark {} timed out after {}s".format(label, timeout))
    if result["returncode"] != 0:
        raise vlib.ValidationError(
            "valkey-benchmark {} exited {}: {}".format(
                label, result["returncode"], (result["stderr"] or result["stdout"]).strip()[-1000:]
            )
        )
    sections = parse_benchmark(result["stdout"])
    titles = section_titles(sections, tests)
    if not titles:
        raise vlib.ValidationError("valkey-benchmark {} printed no result section".format(label))
    missing = []
    for title in titles:
        entry = sections.get(title)
        if entry is None:
            missing.append(title)
        elif not entry["throughput_rps"]:
            missing.append("{} (no throughput summary)".format(title))
    if missing:
        raise vlib.ValidationError(
            "valkey-benchmark {} output has no usable result for: {}".format(label, ", ".join(missing))
        )
    return sections


def simplify(sections, tests):
    """Keep throughput / avg / p50 / p99 per requested (or printed) section."""
    simplified = {}
    for title in section_titles(sections, tests):
        entry = sections.get(title)
        if entry is None:
            continue
        simplified[title] = {
            "throughput_rps": entry["throughput_rps"],
            "avg_ms": entry["latency"].get("avg"),
            "p50_ms": entry["latency"].get("p50"),
            "p99_ms": entry["latency"].get("p99"),
        }
    return simplified


def run_benchmark(case, repo, workdir, name, host, port, args, measured):
    """Run one valkey-benchmark and parse its sections into ``measured``."""
    log_path = workdir / "benchmark-{}.log".format(name)
    case.set(log=str(log_path))
    command = benchmark_command(
        repo / "bin", host, port, args.n, args.c, args.pipeline, args.tests, data_size=args.data_size
    )
    case.step(
        "running valkey-benchmark against {}:{}".format(host, port),
        n=args.n,
        c=args.c,
        pipeline=args.pipeline,
        tests=args.tests,
    )
    result = record(
        case,
        vlib.run(command, cwd=repo, timeout=args.timeout, check=False, log_path=log_path, truncate=False),
        log_path,
    )
    try:
        sections = validate_sections(result, args.timeout, name, args.tests)
    except vlib.ValidationError as err:
        case.fail(str(err))
        return
    measured[name] = sections
    case.set(
        sections={
            title: {
                "throughput_rps": entry["throughput_rps"],
                "avg_ms": entry["latency"].get("avg"),
                "p99_ms": entry["latency"].get("p99"),
            }
            for title, entry in sections.items()
        }
    )
    for title in requested_tests(args.tests):
        entry = sections[title]
        case.step(
            "{} parsed".format(title),
            throughput_rps=entry["throughput_rps"],
            avg_ms=entry["latency"].get("avg"),
            p99_ms=entry["latency"].get("p99"),
        )


def case_precheck(evidence, repo, cluster):
    with evidence.case("perf-precheck", "valkey-benchmark present; proxy and group 1 master answer PING") as case:
        binary = repo / "bin" / "valkey-benchmark"
        case.set(benchmark_binary=str(binary), exists=binary.is_file())
        if not binary.is_file():
            case.blocked("{} is missing; run make build-all first".format(binary))
            return
        if cluster.get("status") != "ready":
            case.blocked(
                "cluster {} is not ready (status={!r}, error={})".format(
                    evidence.cluster_path, cluster.get("status"), cluster.get("error")
                )
            )
            return
        targets = {}
        problems = []
        for name, resolve in (("proxy", proxy_endpoint), ("master", master_endpoint)):
            try:
                host, port = resolve(cluster)
            except (vlib.ValidationError, TypeError, ValueError) as err:
                problems.append("{}: {}".format(name, err))
                continue
            targets[name] = "{}:{}".format(host, port)
            try:
                reply = ping(host, port)
            except (OSError, vlib.RedisError) as err:
                problems.append("{} {}: {}".format(name, targets[name], err))
                continue
            if reply != "PONG":
                problems.append("{} {} answered {!r}".format(name, targets[name], reply))
        case.set(targets=targets)
        if problems:
            case.fail("; ".join(problems))
            return
        case.step("proxy and master answered PING", targets=targets)


def case_perf_summary(evidence, measured, tests):
    with evidence.case("perf-summary", "proxy vs direct throughput and p99 latency") as case:
        case.set(no_thresholds=True, scope=SCOPE)
        missing_runs = [name for name in ("direct", "proxy") if not measured.get(name)]
        if missing_runs:
            case.skip(
                "missing usable measurement(s): {}; run perf-direct and perf-proxy first".format(
                    ", ".join(missing_runs)
                )
            )
            return
        comparisons = []
        problems = []
        for title in requested_tests(tests):
            direct = measured["direct"].get(title) or {}
            proxy = measured["proxy"].get(title) or {}
            direct_rps = direct.get("throughput_rps")
            proxy_rps = proxy.get("throughput_rps")
            direct_p99 = (direct.get("latency") or {}).get("p99")
            proxy_p99 = (proxy.get("latency") or {}).get("p99")
            entry = {
                "command": title,
                "direct_rps": direct_rps,
                "proxy_rps": proxy_rps,
                "direct_avg_ms": (direct.get("latency") or {}).get("avg"),
                "proxy_avg_ms": (proxy.get("latency") or {}).get("avg"),
                "direct_p99_ms": direct_p99,
                "proxy_p99_ms": proxy_p99,
                "throughput_ratio_proxy_over_direct": (
                    round(proxy_rps / direct_rps, 4) if direct_rps and proxy_rps else None
                ),
                "p99_ratio_proxy_over_direct": (
                    round(proxy_p99 / direct_p99, 4) if direct_p99 and proxy_p99 else None
                ),
            }
            comparisons.append(entry)
            if not direct_rps or not proxy_rps:
                problems.append("{} has a zero/absent throughput".format(title))
        case.set(comparisons=comparisons)
        table = [
            "{:<8} {:>12} {:>12} {:>10} {:>10} {:>12} {:>10} {:>9}".format(
                "command",
                "direct_rps",
                "proxy_rps",
                "ratio_tp",
                "direct_p99",
                "proxy_p99",
                "ratio_p99",
                "avg_d/p",
            ),
        ]
        for entry in comparisons:
            table.append(
                "{:<8} {:>12.2f} {:>12.2f} {:>10} {:>10} {:>12} {:>10} {:>9}".format(
                    entry["command"],
                    entry["direct_rps"] or 0.0,
                    entry["proxy_rps"] or 0.0,
                    entry["throughput_ratio_proxy_over_direct"] if entry["throughput_ratio_proxy_over_direct"] is not None else "-",
                    entry["direct_p99_ms"] if entry["direct_p99_ms"] is not None else "-",
                    entry["proxy_p99_ms"] if entry["proxy_p99_ms"] is not None else "-",
                    entry["p99_ratio_proxy_over_direct"] if entry["p99_ratio_proxy_over_direct"] is not None else "-",
                    "{}/{}".format(
                        entry["direct_avg_ms"] if entry["direct_avg_ms"] is not None else "-",
                        entry["proxy_avg_ms"] if entry["proxy_avg_ms"] is not None else "-",
                    ),
                )
            )
        table.append(
            "ratios are proxy/direct (>1.0 means the proxy is faster for throughput, slower for p99); "
            "no threshold is applied"
        )
        case.set(table=[line for line in table])
        for line in table:
            vlib.log(line)
        if problems:
            case.fail("; ".join(problems))


# ---------------------------------------------------------------------------
# extended helpers
# ---------------------------------------------------------------------------


def addr_text(host, port):
    return "{}:{}".format(host, int(port))


def proxy_endpoint_at(cluster, index):
    proxies = cluster.get("proxies") or []
    if not proxies:
        raise vlib.ValidationError("cluster.json has no proxies")
    if index < 0 or index >= len(proxies):
        raise vlib.ValidationError(
            "cluster.json has {} proxies, index {} is out of range".format(len(proxies), index)
        )
    return endpoint(proxies[index])


def group_masters(cluster):
    """Return ``[(group_id, host, port)]`` for every group's master."""
    shards = []
    for group in cluster.get("groups") or []:
        servers = group.get("servers") or []
        if not servers:
            continue
        master = next((server for server in servers if server.get("role") == "master"), servers[0])
        host, port = endpoint(master)
        shards.append((int(group.get("id", len(shards) + 1)), host, port))
    return shards


def fingerprint(bin_dir):
    """Return size + sha256 of the binaries an A/B comparison must pin."""
    digests = {}
    for name in ("codis-proxy", "codis-server", "valkey-benchmark", "valkey-cli"):
        path = Path(bin_dir) / name
        entry = {"path": str(path), "exists": path.is_file()}
        if entry["exists"]:
            entry["size"] = path.stat().st_size
            entry["sha256"] = vlib.sha256_file(path)
        digests[name] = entry
    return digests


def attach_context(case, ctx):
    """Record the A/B-relevant context (bin dir, binary digests, HEAD) on a case."""
    case.set(bin_dir=str(ctx["bin_dir"]), binaries=ctx["binaries"], head_commit=(ctx["head"] or {}).get("commit"))


def aggregate(simplified_by_target):
    """Sum throughput across targets and take the worst p99/p50/avg."""
    totals = {}
    for simplified in simplified_by_target.values():
        for title, entry in simplified.items():
            bucket = totals.setdefault(
                title,
                {"throughput_rps_sum": 0.0, "avg_ms_max": None, "p50_ms_max": None, "p99_ms_max": None},
            )
            bucket["throughput_rps_sum"] = round(
                bucket["throughput_rps_sum"] + (entry.get("throughput_rps") or 0.0), 3
            )
            for field, source in (("avg_ms_max", "avg_ms"), ("p50_ms_max", "p50_ms"), ("p99_ms_max", "p99_ms")):
                value = entry.get(source)
                if value is not None and (bucket[field] is None or value > bucket[field]):
                    bucket[field] = value
    return totals


def scenario_rows(case_id, baseline, scenario):
    """Build one comparison row per command for the scenario matrix."""
    rows = []
    for title in sorted(set(baseline) | set(scenario)):
        base = baseline.get(title) or {}
        scen = scenario.get(title) or {}
        base_rps = base.get("throughput_rps")
        scen_rps = scen.get("throughput_rps")
        base_p99 = base.get("p99_ms")
        scen_p99 = scen.get("p99_ms")
        rows.append(
            {
                "case": case_id,
                "command": title,
                "baseline_rps": base_rps,
                "scenario_rps": scen_rps,
                "throughput_ratio": round(scen_rps / base_rps, 4) if base_rps and scen_rps else None,
                "baseline_p99_ms": base_p99,
                "scenario_p99_ms": scen_p99,
                "p99_ratio": round(scen_p99 / base_p99, 4) if base_p99 and scen_p99 else None,
            }
        )
    return rows


def benchmark_job(ctx, args, host, port, *, log_name, tests=None, duration=None, keyspace=None, custom=None, user=None, password=None):
    """Run one valkey-benchmark; returns the job dict without writing Evidence."""
    tests = args.tests if tests is None else tests
    log_path = ctx["workdir"] / "benchmark-{}.log".format(log_name)
    command = benchmark_command(
        ctx["bin_dir"],
        host,
        port,
        args.n,
        args.c,
        args.pipeline,
        tests,
        user=user,
        password=password,
        duration=duration,
        keyspace=keyspace,
        custom=custom,
        data_size=args.data_size,
    )
    timeout = max(int(args.timeout), int(duration or 0) + 120)
    result = vlib.run(command, cwd=ctx["repo"], timeout=timeout, check=False, log_path=log_path, truncate=False)
    return {
        "label": log_name,
        "command": command,
        "log": log_path,
        "result": result,
        "tests": tests,
        "timeout": timeout,
    }


def finish_job(job):
    """Validate a job and return ``(simplified_sections, summary)``."""
    sections = validate_sections(job["result"], job["timeout"], job["label"], job["tests"])
    simplified = simplify(sections, job["tests"])
    summary = {
        "command": " ".join(job["command"]),
        "log": str(job["log"]),
        "returncode": job["result"]["returncode"],
        "duration_sec": job["result"]["duration_sec"],
        "sections": simplified,
    }
    return simplified, summary


def run_case_benchmark(case, ctx, args, label, host, port, **kwargs):
    """Run one valkey-benchmark for an extended case and return its summary."""
    job = benchmark_job(ctx, args, host, port, **kwargs)
    step_data = {"c": args.c, "pipeline": args.pipeline, "tests": job["tests"] or "<custom command>"}
    if kwargs.get("duration"):
        step_data["duration_sec"] = int(kwargs["duration"])
    else:
        step_data["n"] = args.n
    case.step("running valkey-benchmark against {}".format(label), **step_data)
    simplified, summary = finish_job(job)
    for title, entry in simplified.items():
        case.step(
            "{} parsed".format(title),
            throughput_rps=entry.get("throughput_rps"),
            avg_ms=entry.get("avg_ms"),
            p99_ms=entry.get("p99_ms"),
        )
    return summary


def run_parallel_benchmarks(case, ctx, args, specs):
    """Run ``[(label, host, port, log_name)]`` concurrently; return per-log summaries."""
    summaries = {}
    errors = []

    def worker(label, host, port, log_name):
        try:
            job = benchmark_job(ctx, args, host, port, log_name=log_name)
            _simplified, summary = finish_job(job)
            summaries[log_name] = {"label": label, "target": addr_text(host, port), **summary}
        except Exception as err:  # noqa: BLE001 - collected and re-raised in the caller thread
            errors.append("{}: {}".format(log_name, err))

    threads = [
        threading.Thread(target=worker, args=spec, name=spec[3]) for spec in specs
    ]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    if errors:
        raise vlib.ValidationError("; ".join(errors))
    for _label, _host, _port, log_name in specs:
        summary = summaries[log_name]
        for title, entry in summary["sections"].items():
            case.step(
                "{} {} parsed".format(summary["label"], title),
                throughput_rps=entry.get("throughput_rps"),
                avg_ms=entry.get("avg_ms"),
                p99_ms=entry.get("p99_ms"),
            )
    return summaries


# -- pprof ------------------------------------------------------------------


def pprof_url(admin_addr, path):
    return "http://{}{}".format(vlib.connect_addr(admin_addr), path)


def pprof_fetch(admin_addr, path, timeout):
    """GET a proxy admin pprof endpoint; returns ``(status, body, headers)``."""
    return vlib.http_raw("GET", pprof_url(admin_addr, path), timeout=timeout)


def process_command(pid):
    """Return the ``ps`` command line of ``pid`` (None when it is gone)."""
    if not pid:
        return None
    result = vlib.run(["ps", "-o", "command=", "-p", str(int(pid))], timeout=10, check=False)
    return (result["stdout"].strip() or None)


def pprof_top(ctx, binary, profile, *, sample_index=None, nodecount=20, timeout=180):
    """Return a ``go tool pprof -top`` summary (best effort)."""
    go = shutil.which("go")
    if not go:
        return {"error": "go toolchain not found on PATH"}
    command = [go, "tool", "pprof", "-top", "-nodecount={}".format(int(nodecount))]
    if sample_index:
        command.append("-sample_index={}".format(sample_index))
    command.extend([str(binary), str(profile)])
    result = vlib.run(command, cwd=ctx["repo"], timeout=timeout, check=False, truncate=False)
    return {
        "command": " ".join(command),
        "returncode": result["returncode"],
        "lines": [line for line in result["stdout"].splitlines() if line.strip()][:40],
        "stderr": result["stderr"].strip()[:1000],
    }


# -- qps / acl topom helpers -------------------------------------------------


def get_qps_limit(cluster):
    status, data = vlib.topom_json(cluster, "GET", "/api/topom/proxy/qps-limit/{xauth}")
    if status != 200 or not isinstance(data, dict):
        raise vlib.ValidationError("GET qps-limit returned HTTP {}: {}".format(status, vlib.cause_text(data)))
    return data


def put_qps_limit(cluster, limit):
    status, data = vlib.topom_json(
        cluster, "PUT", "/api/topom/proxy/qps-limit/{xauth}", {"limit": int(limit)}
    )
    if status != 200 or not isinstance(data, dict):
        raise vlib.ValidationError(
            "PUT qps-limit {} returned HTTP {}: {}".format(limit, status, vlib.cause_text(data))
        )
    return data


def limiter_counters(admin_addr):
    """Return the qps_limit section of ``GET <admin>/proxy/stats``."""
    stats = vlib.proxy_stats(admin_addr)
    qps = stats.get("qps_limit")
    present = isinstance(qps, dict)
    qps = qps if present else {}
    return {
        "present": present,
        "revision": qps.get("revision"),
        "limit": qps.get("limit"),
        "enabled": bool(qps.get("enabled")),
        "accepted": int(qps.get("accepted") or 0),
        "rejected": int(qps.get("rejected") or 0),
    }


def wait_limiter(admin_addr, limit, timeout=30):
    """Wait until the proxy replayed ``limit`` and return its counters."""
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            counters = limiter_counters(admin_addr)
        except vlib.ValidationError as err:
            last = str(err)
        else:
            if counters["limit"] == limit and (limit == 0 or counters["enabled"]):
                return counters
            last = counters
        time.sleep(0.2)
    raise vlib.ValidationError(
        "proxy {} did not apply limit={} within {}s: {!r}".format(admin_addr, limit, timeout, last)
    )


def get_acl(cluster):
    status, data = vlib.topom_json(cluster, "GET", "/api/topom/acl/{xauth}")
    if status != 200 or not isinstance(data, dict):
        raise vlib.ValidationError("GET acl returned HTTP {}: {}".format(status, vlib.cause_text(data)))
    return data


def put_acl(cluster, body):
    status, data = vlib.topom_json(cluster, "PUT", "/api/topom/acl/{xauth}", body=body)
    if status != 200 or not isinstance(data, dict):
        raise vlib.ValidationError("PUT acl returned HTTP {}: {}".format(status, vlib.cause_text(data)))
    return data


def acl_bench_user():
    return {
        "name": ACL_BENCH_USER,
        "enabled": True,
        "new_password": ACL_BENCH_PASSWORD,
        "rules": ["+@all", "~*"],
    }


def probe_auth_required(host, port, timeout=PRECHECK_TIMEOUT):
    """PING without AUTH: an error means ACL is enforced on the proxy."""
    try:
        with vlib.Resp(host, port, timeout=timeout) as client:
            reply = client.cmd("PING")
    except vlib.RedisError as err:
        return {"required": True, "reply": None, "error": str(err)}
    return {"required": False, "reply": reply, "error": None}


# -- static proxy config helpers ---------------------------------------------


def proxy_admin_addr(cluster, index):
    proxies = cluster.get("proxies") or []
    if index < 0 or index >= len(proxies):
        return None
    return proxies[index].get("admin_addr")


def restore_proxy_config(ctx, index, original_text, note):
    """Write the original TOML back and restart the proxy."""
    conf = Path(ctx["cluster"]["proxies"][index]["conf"])
    conf.write_text(original_text, encoding="utf-8")
    return vlib.restart_proxy(ctx["cluster"], ctx["cluster_path"], index, ctx["repo"], note=note)


class MirrorTarget(object):
    """Disposable standalone Valkey (codis-enabled no) used as the mirror endpoint."""

    def __init__(self, bin_dir, workdir, name):
        self.bin_path = Path(bin_dir) / "codis-server"
        self.name = name
        self.port = vlib.free_port()
        self.root = Path(workdir) / name
        self.data_dir = self.root / "data"
        self.data_dir.mkdir(parents=True, exist_ok=True)
        self.conf_path = self.root / "{}.conf".format(name)
        self.log_path = self.root / "{}.log".format(name)
        self.proc = None
        lines = [
            "port {}".format(self.port),
            "bind 127.0.0.1",
            "protected-mode no",
            "daemonize no",
            "codis-enabled no",
            'save ""',
            "appendonly no",
            "dir {}".format(self.data_dir),
        ]
        self.conf_path.write_text("\n".join(lines) + "\n", encoding="utf-8")

    @property
    def addr(self):
        return "127.0.0.1:{}".format(self.port)

    def start(self, timeout=15):
        self.proc = vlib.ManagedProcess(
            self.name, [self.bin_path, self.conf_path], cwd=self.root, log_path=self.log_path
        ).start()
        deadline = time.time() + timeout
        last = None
        while time.time() < deadline:
            if not self.proc.is_running():
                code = self.proc.proc.returncode if self.proc.proc is not None else None
                raise vlib.ValidationError(
                    "mirror target exited (rc={}, log={}): {}".format(
                        code, self.log_path, vlib.read_text(self.log_path, limit=2000)
                    )
                )
            try:
                if ping("127.0.0.1", self.port, timeout=2) == "PONG":
                    return self
            except (OSError, vlib.RedisError) as err:
                last = err
            time.sleep(0.1)
        raise vlib.ValidationError(
            "mirror target {} did not answer PING within {}s: {}".format(self.addr, timeout, last)
        )

    def stop(self):
        if self.proc is not None:
            self.proc.stop()
            self.proc = None


def wait_mirror_drained(admin_addr, timeout=MIRROR_DRAIN_TIMEOUT):
    """Return the mirror stats once the queue is empty (or after the timeout)."""
    deadline = time.time() + timeout
    last = {}
    while time.time() < deadline:
        last = vlib.proxy_stats(admin_addr).get("mirror") or {}
        if int(last.get("queued") or 0) == 0 and int(last.get("inflight") or 0) == 0:
            return last
        time.sleep(0.1)
    return last


# -- 100-key MGET/MSET generator ---------------------------------------------


def percentile(sorted_values, percent):
    if not sorted_values:
        return None
    if len(sorted_values) == 1:
        return sorted_values[0]
    rank = (percent / 100.0) * (len(sorted_values) - 1)
    low = int(rank)
    high = min(low + 1, len(sorted_values) - 1)
    weight = rank - low
    return sorted_values[low] * (1 - weight) + sorted_values[high] * weight


def redis_client(host, port, db=0, timeout=30):
    kwargs = dict(
        host=host,
        port=int(port),
        db=int(db),
        decode_responses=True,
        socket_connect_timeout=timeout,
        socket_timeout=timeout,
        protocol=2,
    )
    try:
        return redis.Redis(**kwargs)
    except TypeError:
        # redis-py < 4.5 has no ``protocol`` keyword.
        kwargs.pop("protocol", None)
        return redis.Redis(**kwargs)


def mset_args(keys, value):
    args = []
    for key in keys:
        args.extend((key, value))
    return args


def multikey_prepopulate(host, port, keys, batch, value="perf-mk-value"):
    """MSET every key in ``batch`` chunks; returns the pre-population cost."""
    client = redis_client(host, port)
    started = time.perf_counter()
    try:
        for offset in range(0, len(keys), batch):
            client.execute_command("MSET", *mset_args(keys[offset : offset + batch], value))
    finally:
        try:
            client.close()
        except Exception:  # noqa: BLE001 - closing a failed connection must not hide the cause
            pass
    elapsed = time.perf_counter() - started
    return {
        "keys": len(keys),
        "batches": (len(keys) + batch - 1) // batch,
        "duration_sec": round(elapsed, 3),
        "keys_per_sec": round(len(keys) / elapsed, 1) if elapsed > 0 else None,
    }


def multikey_phase(host, port, kind, keys, ops, clients, batch, seed, value="perf-mk-value"):
    """Run ``ops`` batched MGET/MSET operations over ``clients`` connections."""
    per_client = [ops // clients + (1 if index < ops % clients else 0) for index in range(clients)]
    latencies = [[] for _ in range(clients)]
    errors = [0 for _ in range(clients)]

    def worker(index):
        client = redis_client(host, port)
        rnd = random.Random(seed + index)
        try:
            for _ in range(per_client[index]):
                offset = rnd.randrange(0, len(keys) - batch + 1)
                window = keys[offset : offset + batch]
                started = time.perf_counter()
                try:
                    if kind == "mget":
                        reply = client.mget(window)
                        ok = isinstance(reply, list) and len(reply) == batch and all(item is not None for item in reply)
                    else:
                        ok = client.execute_command("MSET", *mset_args(window, value)) is True
                    if not ok:
                        errors[index] += 1
                except Exception:  # noqa: BLE001 - counted, never raised out of the worker
                    errors[index] += 1
                latencies[index].append((time.perf_counter() - started) * 1000.0)
        finally:
            try:
                client.close()
            except Exception:  # noqa: BLE001
                pass

    threads = [threading.Thread(target=worker, args=(index,)) for index in range(clients)]
    started = time.perf_counter()
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    wall = time.perf_counter() - started
    merged = sorted(value for chunk in latencies for value in chunk)
    total = len(merged)
    return {
        "ops": total,
        "clients": clients,
        "batch": batch,
        "throughput_rps": round(total / wall, 3) if wall > 0 else None,
        "keys_per_sec": round(total * batch / wall, 3) if wall > 0 else None,
        "avg_ms": round(sum(merged) / total, 3) if total else None,
        "p50_ms": round(percentile(merged, 50), 3) if merged else None,
        "p99_ms": round(percentile(merged, 99), 3) if merged else None,
        "max_ms": round(merged[-1], 3) if merged else None,
        "errors": sum(errors),
        "wall_sec": round(wall, 3),
    }


# ---------------------------------------------------------------------------
# extended cases
# ---------------------------------------------------------------------------


def case_direct_shards(evidence, ctx, args):
    with evidence.case(
        "perf-direct-shards",
        "valkey-benchmark against every group master (-t {})".format(args.tests),
    ) as case:
        attach_context(case, ctx)
        shards = group_masters(ctx["cluster"])
        if not shards:
            case.blocked("cluster.json has no group with a server; multi-shard direct needs >= 1 master")
            return
        case.set(
            shard_count=len(shards),
            shards=[{"group": group, "target": addr_text(host, port)} for group, host, port in shards],
            aggregate_mode="sum of sequential per-shard runs; p50/p99 are the worst shard",
        )
        if len(shards) == 1:
            evidence.note(
                "perf-direct-shards: cluster.json has a single group, so per-shard and aggregate numbers are identical"
            )
        per_shard = {}
        for group, host, port in shards:
            label = "group-{} master".format(group)
            summary = run_case_benchmark(
                case, ctx, args, label, host, port, log_name="direct-shard-{}".format(group)
            )
            per_shard["group-{}".format(group)] = summary
            case.set(per_shard=dict(per_shard))
            for title, entry in summary["sections"].items():
                case.step(
                    "{} {} measured".format(label, title),
                    throughput_rps=entry.get("throughput_rps"),
                    p50_ms=entry.get("p50_ms"),
                    p99_ms=entry.get("p99_ms"),
                )
        case.set(aggregate=aggregate({key: value["sections"] for key, value in per_shard.items()}))
        case.step("aggregate computed", shards=len(shards))


def case_proxy_single(evidence, ctx, args):
    with evidence.case(
        "perf-proxy-single",
        "valkey-benchmark against proxy 0 alone (other proxies idle)",
    ) as case:
        attach_context(case, ctx)
        cluster = ctx["cluster"]
        proxies = cluster.get("proxies") or []
        try:
            host, port = proxy_endpoint_at(cluster, 0)
        except vlib.ValidationError as err:
            case.blocked(str(err))
            return
        idle = [proxy.get("addr") for proxy in proxies[1:]]
        case.set(
            capacity_mode="single-proxy",
            active_proxies=[addr_text(host, port)],
            idle_proxies=idle,
        )
        summary = run_case_benchmark(
            case, ctx, args, "{} (single proxy)".format(addr_text(host, port)), host, port, log_name="proxy-single"
        )
        case.set(sections=summary["sections"], command=summary["command"], log=summary["log"])


def case_proxy_multi(evidence, ctx, args):
    with evidence.case(
        "perf-proxy-multi",
        "valkey-benchmark against every proxy concurrently (cluster end-to-end capacity)",
    ) as case:
        attach_context(case, ctx)
        cluster = ctx["cluster"]
        proxies = cluster.get("proxies") or []
        if len(proxies) < 2:
            case.blocked(
                "cluster.json has {} proxy; the all-proxies capacity mode needs >= 2 proxies".format(len(proxies))
            )
            return
        specs = []
        for index, proxy in enumerate(proxies):
            host, port = endpoint(proxy)
            specs.append(("proxy-{}".format(index), host, port, "proxy-multi-{}".format(index)))
        case.set(
            capacity_mode="all-proxies-concurrent",
            proxies=[{"index": index, "target": spec[1] + ":" + str(spec[2])} for index, spec in enumerate(specs)],
            total_clients=args.c * len(specs),
            note="each proxy gets its own valkey-benchmark with -c {}; throughput is summed across proxies".format(
                args.c
            ),
        )
        summaries = run_parallel_benchmarks(case, ctx, args, specs)
        case.set(per_proxy=summaries)
        case.set(aggregate=aggregate({key: value["sections"] for key, value in summaries.items()}))
        case.step("all proxies measured concurrently", proxies=len(specs))


def case_pprof(evidence, ctx, args):
    window = max(1, int(args.pprof_seconds))
    with evidence.case(
        "perf-pprof",
        "proxy cpu.pprof ({}s window under load) and allocs.pprof from the admin addr".format(window),
    ) as case:
        attach_context(case, ctx)
        cluster = ctx["cluster"]
        proxies = cluster.get("proxies") or []
        try:
            host, port = proxy_endpoint_at(cluster, args.pprof_proxy)
        except vlib.ValidationError as err:
            case.blocked(str(err))
            return
        admin_addr = proxy_admin_addr(cluster, args.pprof_proxy)
        if not admin_addr:
            case.blocked(
                "cluster.json proxy {} has no admin_addr; pprof is served by the proxy admin HTTP server".format(
                    args.pprof_proxy
                )
            )
            return
        pid = proxies[args.pprof_proxy].get("pid")
        case.set(
            capacity_mode="single-proxy",
            proxy={
                "index": args.pprof_proxy,
                "addr": addr_text(host, port),
                "admin_addr": admin_addr,
                "pid": pid,
            },
            proxy_process=process_command(pid),
            profile_url=pprof_url(admin_addr, "/debug/pprof/profile"),
            allocs_url=pprof_url(admin_addr, "/debug/pprof/allocs"),
        )
        try:
            status, body, _headers = pprof_fetch(admin_addr, "/debug/pprof/", 10)
        except (vlib.ValidationError, OSError) as err:
            case.blocked(
                "{}; pprof is served by the proxy admin HTTP server on a reachable loopback "
                "address".format(err)
            )
            return
        case.set(pprof_index_status=status)
        if status != 200:
            case.blocked(
                "GET {} returned HTTP {}: {}; pprof is served by the proxy admin HTTP server "
                "but only for loopback clients".format(
                    pprof_url(admin_addr, "/debug/pprof/"),
                    status,
                    body[:300].decode("utf-8", "replace").strip() or "<empty body>",
                )
            )
            return
        case.step("pprof index served", url=pprof_url(admin_addr, "/debug/pprof/"), status=status)

        cpu_path = ctx["workdir"] / "proxy-{}-cpu.pprof".format(args.pprof_proxy)
        allocs_path = ctx["workdir"] / "proxy-{}-allocs.pprof".format(args.pprof_proxy)
        case.set(cpu_profile=str(cpu_path), allocs_profile=str(allocs_path))

        load = {}

        def load_worker():
            try:
                load["job"] = benchmark_job(
                    ctx, args, host, port, log_name="pprof-load", duration=window + 5
                )
            except Exception as err:  # noqa: BLE001 - reported on the case
                load["error"] = err

        thread = threading.Thread(target=load_worker, name="pprof-load")
        thread.start()
        time.sleep(1.5)
        started = time.monotonic()
        try:
            status, body, _headers = pprof_fetch(
                admin_addr, "/debug/pprof/profile?seconds={}".format(window), timeout=window + 60
            )
        except (vlib.ValidationError, OSError) as err:
            elapsed = round(time.monotonic() - started, 3)
            thread.join(timeout=window + 180)
            case.set(cpu_window_sec=elapsed)
            case.blocked(
                "GET {} failed after {}s: {}".format(
                    pprof_url(admin_addr, "/debug/pprof/profile?seconds={}".format(window)), elapsed, err
                )
            )
            return
        elapsed = round(time.monotonic() - started, 3)
        thread.join(timeout=window + 180)

        if load.get("job") is not None:
            job = load["job"]
            record(case, job["result"], job["log"])
            try:
                simplified, summary = finish_job(job)
            except vlib.ValidationError as err:
                case.step("benchmark during the profile window is invalid", error=str(err))
            else:
                case.set(load=summary)
                for title, entry in simplified.items():
                    case.step(
                        "{} parsed".format(title),
                        throughput_rps=entry.get("throughput_rps"),
                        p99_ms=entry.get("p99_ms"),
                    )
        elif load.get("error") is not None:
            case.step("benchmark during the profile window failed", error=str(load["error"]))

        case.set(cpu_window_sec=elapsed, cpu_status=status)
        if status != 200 or not body:
            case.blocked(
                "GET {} returned HTTP {} after {}s: {}".format(
                    pprof_url(admin_addr, "/debug/pprof/profile?seconds={}".format(window)),
                    status,
                    elapsed,
                    body[:300].decode("utf-8", "replace").strip() or "<empty body>",
                )
            )
            return
        cpu_path.write_bytes(body)
        case.set(cpu_profile_size=len(body))
        if len(body) < 100:
            case.fail(
                "cpu.pprof is only {} bytes; the admin server did not return a real profile".format(len(body))
            )
            return
        case.step("cpu.pprof captured", path=str(cpu_path), bytes=len(body), window_sec=elapsed)

        try:
            status, body, _headers = pprof_fetch(admin_addr, "/debug/pprof/allocs", timeout=60)
        except (vlib.ValidationError, OSError) as err:
            case.fail(
                "GET {} failed: {}".format(pprof_url(admin_addr, "/debug/pprof/allocs"), err)
            )
            return
        case.set(allocs_status=status)
        if status != 200 or not body:
            case.fail(
                "GET {} returned HTTP {}: {}".format(
                    pprof_url(admin_addr, "/debug/pprof/allocs"),
                    status,
                    body[:300].decode("utf-8", "replace").strip() or "<empty body>",
                )
            )
            return
        allocs_path.write_bytes(body)
        case.set(allocs_profile_size=len(body))
        case.step("allocs.pprof captured", path=str(allocs_path), bytes=len(body))

        binary = Path(ctx["bin_dir"]) / "codis-proxy"
        case.set(cpu_top=pprof_top(ctx, binary, cpu_path))
        case.set(allocs_top=pprof_top(ctx, binary, allocs_path, sample_index="alloc_space"))
        case.step("go tool pprof -top recorded", binary=str(binary))


def case_multikey(evidence, ctx, args):
    with evidence.case(
        "perf-multikey-100",
        "100-key MGET/MSET throughput and p50/p99 through the proxy (redis-py)",
    ) as case:
        attach_context(case, ctx)
        if redis is None:
            case.blocked(
                "redis-py is required for the 100-key MGET/MSET generator: {}".format(INSTALL_HINT)
            )
            return
        cluster = ctx["cluster"]
        batch = MULTIKEY_BATCH
        keyspace = int(args.multikey_keyspace)
        ops = int(args.multikey_ops)
        clients = int(args.multikey_clients)
        if keyspace < batch:
            raise vlib.ValidationError(
                "--multikey-keyspace {} must be >= the batch size {}".format(keyspace, batch)
            )
        if ops <= 0 or clients <= 0:
            raise vlib.ValidationError("--multikey-ops and --multikey-clients must be > 0")
        keys = ["{}{:06d}".format(MULTIKEY_KEY_PREFIX, index) for index in range(keyspace)]
        targets = {"proxy": proxy_endpoint(cluster), "direct": master_endpoint(cluster)}
        case.set(
            batch=batch,
            keyspace=keyspace,
            ops_per_phase=ops,
            clients=clients,
            key_prefix=MULTIKEY_KEY_PREFIX,
            targets={name: addr_text(host, port) for name, (host, port) in targets.items()},
            comparison=(
                "informational only: direct is one group-1 shard holding every key, while the proxy splits "
                "each 100-key command per slot; the design's >=10x claim compares head vs baseline through "
                "the same proxy"
            ),
        )
        results = {}
        for name, (host, port) in targets.items():
            try:
                prepopulate = multikey_prepopulate(host, port, keys, batch)
                mget = multikey_phase(host, port, "mget", keys, ops, clients, batch, seed=1)
                mset = multikey_phase(host, port, "mset", keys, ops, clients, batch, seed=2)
            except (OSError, vlib.RedisError, redis.RedisError) as err:
                raise vlib.ValidationError("{} {}: {}".format(name, addr_text(host, port), err))
            results[name] = {
                "target": addr_text(host, port),
                "prepopulate": prepopulate,
                "mget": mget,
                "mset": mset,
            }
            case.set(results=dict(results))
            case.step(
                "{} measured".format(name),
                target=addr_text(host, port),
                prepopulate_sec=prepopulate["duration_sec"],
                mget_rps=mget["throughput_rps"],
                mset_rps=mset["throughput_rps"],
                errors=mget["errors"] + mset["errors"],
            )
        ratios = {}
        for phase in ("mget", "mset"):
            proxy_rps = results["proxy"][phase]["throughput_rps"]
            direct_rps = results["direct"][phase]["throughput_rps"]
            ratios[phase] = round(proxy_rps / direct_rps, 4) if proxy_rps and direct_rps else None
        case.set(throughput_ratio_proxy_over_direct=ratios)
        problems = [
            "{} {}: {} errors".format(name, phase, entry[phase]["errors"])
            for name, entry in results.items()
            for phase in ("mget", "mset")
            if entry[phase]["errors"]
        ]
        if problems:
            case.fail("; ".join(problems))


def case_scenario_qps(evidence, ctx, args):
    limit = int(args.scenario_qps_limit)
    with evidence.case(
        "perf-scenario-qps",
        "throughput/p99 with the product QPS limiter enabled (limit={})".format(limit),
    ) as case:
        attach_context(case, ctx)
        cluster = ctx["cluster"]
        host, port = proxy_endpoint(cluster)
        admin_addr = proxy_admin_addr(cluster, 0)
        if not admin_addr:
            case.blocked("cluster.json proxy 0 has no admin_addr; the limiter counters are read from it")
            return
        case.set(capacity_mode="single-proxy", target=addr_text(host, port), qps_limit=limit)
        applied = False
        try:
            view = get_qps_limit(cluster)
            case.set(initial_view=view)
            if view.get("limit") or view.get("enabled"):
                evidence.note(
                    "perf-scenario-qps: resetting residual limit={!r} enabled={!r}".format(
                        view.get("limit"), view.get("enabled")
                    )
                )
                put_qps_limit(cluster, 0)
            baseline = run_case_benchmark(
                case, ctx, args, "{} (limiter off)".format(addr_text(host, port)), host, port,
                log_name="scenario-qps-off",
            )
            result = put_qps_limit(cluster, limit)
            applied = True
            case.set(applied=result)
            if result.get("limit") != limit or not result.get("enabled"):
                raise vlib.ValidationError(
                    "PUT limit={} returned limit={!r} enabled={!r}".format(
                        limit, result.get("limit"), result.get("enabled")
                    )
                )
            before = wait_limiter(admin_addr, limit)
            scenario = run_case_benchmark(
                case, ctx, args, "{} (limiter limit={})".format(addr_text(host, port), limit), host, port,
                log_name="scenario-qps-on",
            )
            after = limiter_counters(admin_addr)
            case.set(
                baseline=baseline,
                scenario=scenario,
                comparison=scenario_rows("perf-scenario-qps", baseline["sections"], scenario["sections"]),
                limiter_before=before,
                limiter_after=after,
                rejected_delta=after["rejected"] - before["rejected"],
            )
            delta = after["rejected"] - before["rejected"]
            if delta > 0:
                evidence.note(
                    "perf-scenario-qps: the limiter rejected {} requests; the scenario number is the capped "
                    "rate, not the limiter overhead, so raise --scenario-qps-limit".format(delta)
                )
            ctx["results"]["perf-scenario-qps"] = scenario_rows(
                "perf-scenario-qps", baseline["sections"], scenario["sections"]
            )
        finally:
            if applied:
                try:
                    final = put_qps_limit(cluster, 0)
                    case.step(
                        "qps limit reset to 0",
                        limit=final.get("limit"),
                        enabled=final.get("enabled"),
                        revision=final.get("revision"),
                    )
                except Exception as err:  # noqa: BLE001 - reset must not mask the measurement
                    evidence.note("perf-scenario-qps: resetting the limit to 0 failed: {}".format(err))
                    if case.status in ("running", "passed"):
                        case.fail("resetting the qps limit to 0 failed: {}".format(err))


def case_scenario_acl(evidence, ctx, args):
    with evidence.case(
        "perf-scenario-acl",
        "throughput/p99 with Codis ACL enabled and AUTH as {}".format(ACL_BENCH_USER),
    ) as case:
        attach_context(case, ctx)
        cluster = ctx["cluster"]
        host, port = proxy_endpoint(cluster)
        case.set(
            capacity_mode="single-proxy",
            target=addr_text(host, port),
            user=ACL_BENCH_USER,
            note="valkey-benchmark sends AUTH <user> <pass> on every connection",
        )
        applied = False
        try:
            view = get_acl(cluster)
            case.set(initial_view=view)
            if view.get("enabled") or view.get("users"):
                evidence.note("perf-scenario-acl: resetting residual ACL state")
                put_acl(cluster, {"enabled": False, "users": []})
            baseline = run_case_benchmark(
                case, ctx, args, "{} (ACL off)".format(addr_text(host, port)), host, port,
                log_name="scenario-acl-off",
            )
            result = put_acl(cluster, {"enabled": True, "users": [acl_bench_user()]})
            applied = True
            case.set(applied=result)
            probe = probe_auth_required(host, port)
            case.set(auth_required=probe)
            if not probe["required"]:
                raise vlib.ValidationError(
                    "PING without AUTH answered {!r} after enabling ACL".format(probe["reply"])
                )
            case.step("ACL enforced on the proxy", error=probe["error"])
            scenario = run_case_benchmark(
                case, ctx, args, "{} (ACL on, AUTH as {})".format(addr_text(host, port), ACL_BENCH_USER),
                host, port, log_name="scenario-acl-on", user=ACL_BENCH_USER, password=ACL_BENCH_PASSWORD,
            )
            case.set(
                baseline=baseline,
                scenario=scenario,
                comparison=scenario_rows("perf-scenario-acl", baseline["sections"], scenario["sections"]),
            )
            ctx["results"]["perf-scenario-acl"] = scenario_rows(
                "perf-scenario-acl", baseline["sections"], scenario["sections"]
            )
        finally:
            if applied:
                try:
                    final = put_acl(cluster, {"enabled": False, "users": []})
                    case.step(
                        "ACL disabled again",
                        enabled=final.get("enabled"),
                        users=len(final.get("users") or []),
                        revision=final.get("revision"),
                    )
                except Exception as err:  # noqa: BLE001 - reset must not mask the measurement
                    evidence.note("perf-scenario-acl: disabling ACL failed: {}".format(err))
                    if case.status in ("running", "passed"):
                        case.fail("disabling ACL failed: {}".format(err))


def case_scenario_hotkey(evidence, ctx, args):
    # __rand_int__ is a 12-digit zero-padded number, so the hot keys use the same form.
    keys = ["{}{:012d}".format(HOTKEY_KEY_PREFIX, index) for index in range(HOTKEY_KEY_COUNT)]
    # valkey-benchmark takes a custom command as separate argv items, not one string.
    custom = ["GET", "{}__rand_int__".format(HOTKEY_KEY_PREFIX)]
    with evidence.case(
        "perf-scenario-hotkey",
        "throughput/p99 with HotKeyCache on {} keys (static conf + proxy restart)".format(len(keys)),
    ) as case:
        attach_context(case, ctx)
        cluster = ctx["cluster"]
        proxies = cluster.get("proxies") or []
        if not proxies:
            case.blocked("cluster.json has no proxies")
            return
        index = 0
        conf_value = proxies[index].get("conf")
        if not conf_value or not Path(conf_value).is_file():
            case.blocked(
                "cluster.json proxy {} has no readable conf ({}); a static hot_key_cache change needs the "
                "conf path plus a restart command".format(index, conf_value)
            )
            return
        host, port = endpoint(proxies[index])
        admin_addr = proxies[index].get("admin_addr")
        if not admin_addr:
            case.blocked("cluster.json proxy 0 has no admin_addr; the hot key cache stats are read from it")
            return
        conf = Path(conf_value)
        original = conf.read_text(encoding="utf-8")
        case.set(
            capacity_mode="single-proxy",
            proxy_index=index,
            conf=str(conf),
            target=addr_text(host, port),
            hot_key_count=len(keys),
            hot_key_sample=keys[:5],
            hot_key_cache_ttl=HOTKEY_TTL,
            custom_command=" ".join(custom),
        )
        pairs = []
        for key in keys:
            pairs.extend((key, "hot-value"))
        vlib.redis_cli(ctx["bin_dir"], addr_text(host, port), "MSET", *pairs)
        case.step("hot keys populated", keys=len(keys))
        modified = False
        try:
            baseline = run_case_benchmark(
                case, ctx, args, "{} (hot key cache off)".format(addr_text(host, port)), host, port,
                log_name="scenario-hotkey-off", tests="", keyspace=len(keys), custom=custom,
            )
            modified = True
            restart = vlib.restart_proxy_with_config(
                cluster,
                ctx["cluster_path"],
                index,
                ctx["repo"],
                note=SCRIPT,
                set_values={
                    "hot_key_cache_enabled": True,
                    "hot_key_cache_ttl": HOTKEY_TTL,
                    "hot_key_cache_max_entries": 1024,
                    "hot_key_cache_keys": keys,
                },
            )
            case.step("proxy restarted with HotKeyCache", pid=restart.get("pid"))
            scenario = run_case_benchmark(
                case, ctx, args, "{} (hot key cache on)".format(addr_text(host, port)), host, port,
                log_name="scenario-hotkey-on", tests="", keyspace=len(keys), custom=custom,
            )
            stats = vlib.proxy_stats(admin_addr).get("hot_key_cache") or {}
            case.set(
                baseline=baseline,
                scenario=scenario,
                hot_key_cache=stats,
                comparison=scenario_rows("perf-scenario-hotkey", baseline["sections"], scenario["sections"]),
            )
            if int(stats.get("hits") or 0) <= 0:
                raise vlib.ValidationError(
                    "hot_key_cache.hits is {} after enabling the cache; the scenario did not exercise "
                    "the cache".format(stats.get("hits"))
                )
            ctx["results"]["perf-scenario-hotkey"] = scenario_rows(
                "perf-scenario-hotkey", baseline["sections"], scenario["sections"]
            )
        finally:
            if modified:
                try:
                    restore_proxy_config(ctx, index, original, note="{} (restore hot key cache)".format(SCRIPT))
                    case.step("original proxy conf restored and proxy restarted")
                except Exception as err:  # noqa: BLE001 - restore must not mask the measurement
                    evidence.note("perf-scenario-hotkey: restoring the proxy conf failed: {}".format(err))
                    if case.status in ("running", "passed"):
                        case.fail("restoring the proxy 0 config failed: {}".format(err))


def case_scenario_mirror(evidence, ctx, args):
    with evidence.case(
        "perf-scenario-mirror",
        "throughput/p99 with Mirror enabled (static conf + proxy restart + disposable target)",
    ) as case:
        attach_context(case, ctx)
        cluster = ctx["cluster"]
        proxies = cluster.get("proxies") or []
        if not proxies:
            case.blocked("cluster.json has no proxies")
            return
        index = 0
        conf_value = proxies[index].get("conf")
        if not conf_value or not Path(conf_value).is_file():
            case.blocked(
                "cluster.json proxy {} has no readable conf ({}); a static mirror change needs the conf "
                "path plus a restart command".format(index, conf_value)
            )
            return
        host, port = endpoint(proxies[index])
        admin_addr = proxies[index].get("admin_addr")
        if not admin_addr:
            case.blocked("cluster.json proxy 0 has no admin_addr; the mirror stats are read from it")
            return
        if not (Path(ctx["bin_dir"]) / "codis-server").is_file():
            case.blocked(
                "{} is missing; the mirror scenario needs a disposable codis-server as the mirror target".format(
                    Path(ctx["bin_dir"]) / "codis-server"
                )
            )
            return
        conf = Path(conf_value)
        original = conf.read_text(encoding="utf-8")
        target = MirrorTarget(ctx["bin_dir"], ctx["workdir"], "mirror-target")
        case.set(
            capacity_mode="single-proxy",
            proxy_index=index,
            conf=str(conf),
            target=addr_text(host, port),
            default_test_keyspace=10000,
            mirror_config={"mode": "write", "trigger": "success", "queue_size": 4096, "max_pipeline": 4096},
        )
        modified = False
        try:
            target.start()
            case.set(mirror_target=target.addr)
            case.step("disposable mirror target started", addr=target.addr)
            baseline = run_case_benchmark(
                case, ctx, args, "{} (mirror off)".format(addr_text(host, port)), host, port,
                log_name="scenario-mirror-off", tests="set", keyspace=10000,
            )
            modified = True
            restart = vlib.restart_proxy_with_config(
                cluster,
                ctx["cluster_path"],
                index,
                ctx["repo"],
                note=SCRIPT,
                set_values={
                    "mirror_enabled": True,
                    "mirror_addr": target.addr,
                    "mirror_mode": "write",
                    "mirror_trigger": "success",
                    "mirror_queue_size": 4096,
                    "mirror_max_pipeline": 4096,
                },
            )
            case.step("proxy restarted with Mirror", pid=restart.get("pid"))
            scenario = run_case_benchmark(
                case, ctx, args, "{} (mirror on)".format(addr_text(host, port)), host, port,
                log_name="scenario-mirror-on", tests="set", keyspace=10000,
            )
            stats = wait_mirror_drained(admin_addr)
            case.set(
                baseline=baseline,
                scenario=scenario,
                mirror=stats,
                comparison=scenario_rows("perf-scenario-mirror", baseline["sections"], scenario["sections"]),
            )
            if int(stats.get("commands") or 0) <= 0:
                raise vlib.ValidationError(
                    "mirror.commands is {}; the mirror path was not exercised".format(stats.get("commands"))
                )
            if int(stats.get("dropped") or 0) or int(stats.get("lost") or 0):
                evidence.note(
                    "perf-scenario-mirror: mirror dropped={} lost={} under load".format(
                        stats.get("dropped"), stats.get("lost")
                    )
                )
            ctx["results"]["perf-scenario-mirror"] = scenario_rows(
                "perf-scenario-mirror", baseline["sections"], scenario["sections"]
            )
        finally:
            if modified:
                try:
                    restore_proxy_config(ctx, index, original, note="{} (restore mirror)".format(SCRIPT))
                    case.step("original proxy conf restored and proxy restarted")
                except Exception as err:  # noqa: BLE001 - restore must not mask the measurement
                    evidence.note("perf-scenario-mirror: restoring the proxy conf failed: {}".format(err))
                    if case.status in ("running", "passed"):
                        case.fail("restoring the proxy 0 config failed: {}".format(err))
            target.stop()


def case_memtier(evidence, ctx, args):
    with evidence.case(
        "perf-memtier",
        "optional memtier_benchmark run against proxy 0",
    ) as case:
        attach_context(case, ctx)
        binary = os.environ.get("MEMTIER_BENCHMARK") or shutil.which("memtier_benchmark")
        case.set(binary=binary, test_time_sec=MEMTIER_TEST_SECONDS)
        if not binary:
            case.blocked(
                "memtier_benchmark not found in PATH (or MEMTIER_BENCHMARK); install memtier_benchmark "
                "or rely on the valkey-benchmark cases"
            )
            return
        cluster = ctx["cluster"]
        try:
            host, port = proxy_endpoint_at(cluster, 0)
        except vlib.ValidationError as err:
            case.blocked(str(err))
            return
        case.set(capacity_mode="single-proxy", target=addr_text(host, port))
        command = [
            str(binary),
            "-s",
            str(host),
            "-p",
            str(int(port)),
            "-c",
            str(int(args.c)),
            "-t",
            "4",
            "--pipeline",
            str(int(args.pipeline)),
            "--test-time",
            str(MEMTIER_TEST_SECONDS),
            "--hide-histogram",
            "--print-percentiles",
            "50,99",
        ]
        log_path = ctx["workdir"] / "memtier-benchmark.log"
        result = record(
            case,
            vlib.run(
                command,
                cwd=ctx["repo"],
                timeout=MEMTIER_TEST_SECONDS + int(args.timeout),
                check=False,
                log_path=log_path,
            ),
            log_path,
        )
        if result["returncode"] != 0:
            case.fail(
                "memtier_benchmark exited {}: {}".format(
                    result["returncode"], (result["stderr"] or result["stdout"]).strip()[-1000:]
                )
            )
            return
        totals_line = None
        ops_sec = None
        for line in result["stdout"].splitlines():
            if line.strip().startswith("Totals"):
                totals_line = line.strip()
                for token in totals_line.split()[1:]:
                    try:
                        ops_sec = float(token)
                    except ValueError:
                        continue
                    break
                break
        case.set(
            totals_line=totals_line,
            ops_sec=ops_sec,
            stdout_tail=result["stdout"].strip().splitlines()[-20:],
        )
        if ops_sec is None:
            case.fail("cannot parse the memtier Totals ops/sec line: {!r}".format(totals_line))
            return
        case.step("memtier measured", ops_sec=ops_sec, totals=totals_line)


def case_extended_summary(evidence, ctx, args):
    with evidence.case("perf-extended-summary", "extended scenario matrix (no thresholds)") as case:
        case.set(no_thresholds=True, scope=SCOPE_EXTENDED, results=ctx["results"])
        rows = [row for case_id in sorted(ctx["results"]) for row in ctx["results"][case_id]]
        if not rows:
            case.skip("no extended scenario produced a comparison; run the scenario cases first")
            return
        table = [
            "{:<24} {:<26} {:>12} {:>12} {:>9} {:>12} {:>12}".format(
                "case", "command", "baseline_rps", "scenario_rps", "ratio_tp", "baseline_p99", "scenario_p99"
            )
        ]
        for row in rows:
            table.append(
                "{:<24} {:<26} {:>12} {:>12} {:>9} {:>12} {:>12}".format(
                    row["case"],
                    row["command"],
                    "{:.2f}".format(row["baseline_rps"]) if row["baseline_rps"] else "-",
                    "{:.2f}".format(row["scenario_rps"]) if row["scenario_rps"] else "-",
                    row["throughput_ratio"] if row["throughput_ratio"] is not None else "-",
                    row["baseline_p99_ms"] if row["baseline_p99_ms"] is not None else "-",
                    row["scenario_p99_ms"] if row["scenario_p99_ms"] is not None else "-",
                )
            )
        table.append(
            "scenario/baseline ratios (>1.0 means the toggled scenario is faster); no threshold is applied"
        )
        case.set(table=table, rows=rows)
        for line in table:
            vlib.log(line)


def main(argv=None):
    parser = build_parser()
    args = parser.parse_args(argv)
    try:
        selected = resolve_selection(args.only, args.skip, args.extended)
    except ValueError as err:
        parser.error(str(err))
    if args.list:
        for case_id in selected:
            print(case_id)
        return 0
    if not args.cluster:
        parser.error("--cluster is required (cluster.json written by setup_cluster.py)")
    repo = vlib.find_repo(args.repo)
    cluster_path = Path(args.cluster).expanduser().resolve()
    cluster = vlib.load_cluster(cluster_path)
    run_id = vlib.new_run_id()
    output = (
        Path(args.output).expanduser().resolve()
        if args.output
        else repo / ".runtime" / "realmachine" / "run_benchmark-{}.json".format(run_id)
    )
    workdir = repo / ".runtime" / "realmachine" / "run_benchmark-{}".format(run_id)
    extended = any(case_id in selected for case_id in EXTENDED_CASES)

    evidence = vlib.Evidence(
        script="scripts/validation/perf/run_benchmark.py",
        feature=FEATURE,
        scope=SCOPE_EXTENDED if extended else SCOPE,
        cluster_path=cluster_path,
    )
    evidence.attach_repo(repo)
    evidence.note("bin/version: {}".format(vlib.read_text(repo / "bin" / "version").strip().replace("\n", "; ") or "<missing>"))
    evidence.note("log directory: {}".format(workdir))
    evidence.note("selected cases: {}".format(", ".join(selected)))
    evidence.note("product: {}".format(cluster.get("product")))
    evidence.note(
        "benchmark parameters: -n {n} -c {c} -P {pipeline} -t {tests}{data}".format(
            n=args.n,
            c=args.c,
            pipeline=args.pipeline,
            tests=args.tests,
            data=" -d {}".format(args.data_size) if args.data_size is not None else "",
        )
    )
    evidence.note(
        "macOS numbers only validate the harness flow; they must not be quoted as Linux performance conclusions"
    )

    bin_dir = Path(cluster.get("bin_dir") or (repo / "bin"))
    ctx = {
        "repo": repo,
        "cluster": cluster,
        "cluster_path": cluster_path,
        "workdir": workdir,
        "bin_dir": bin_dir,
        "binaries": fingerprint(bin_dir),
        "head": evidence.head,
        "results": {},
    }
    if extended:
        evidence.note("bin_dir (measured cluster): {}".format(bin_dir))
        for name in ("codis-proxy", "codis-server"):
            entry = ctx["binaries"].get(name) or {}
            evidence.note("{} sha256: {}".format(name, entry.get("sha256") or "<missing>"))
        evidence.note("extended cases: {}".format(", ".join(c for c in selected if c in EXTENDED_CASES)))

    measured = {}

    def run_all():
        workdir.mkdir(parents=True, exist_ok=True)
        if "perf-precheck" in selected:
            case_precheck(evidence, repo, cluster)
        targets = (
            ("direct", "group 1 master", master_endpoint),
            ("proxy", "proxy", proxy_endpoint),
        )
        for name, label, resolve in targets:
            case_id = "perf-{}".format(name)
            if case_id not in selected:
                continue
            title = "valkey-benchmark {} against the {} (-t {})".format(name, label, args.tests)
            with evidence.case(case_id, title) as case:
                host, port = resolve(cluster)
                case.set(target="{}:{}".format(host, port))
                run_benchmark(case, repo, workdir, name, host, port, args, measured)
        if "perf-summary" in selected:
            case_perf_summary(evidence, measured, args.tests)
        for case_id, runner in (
            ("perf-direct-shards", case_direct_shards),
            ("perf-proxy-single", case_proxy_single),
            ("perf-proxy-multi", case_proxy_multi),
            ("perf-pprof", case_pprof),
            ("perf-multikey-100", case_multikey),
            ("perf-scenario-qps", case_scenario_qps),
            ("perf-scenario-acl", case_scenario_acl),
            ("perf-scenario-hotkey", case_scenario_hotkey),
            ("perf-scenario-mirror", case_scenario_mirror),
            ("perf-memtier", case_memtier),
            ("perf-extended-summary", case_extended_summary),
        ):
            if case_id in selected:
                runner(evidence, ctx, args)
        return evidence.exit_code()

    return vlib.main_guard(evidence, run_all, output)


if __name__ == "__main__":
    sys.exit(main())
