#!/usr/bin/env python3
"""Performance baseline for one Codis validation cluster (valkey-benchmark).

Cases: perf-precheck, perf-direct, perf-proxy and perf-summary. Every case is
recorded in one Evidence JSON document; the exit code follows the evidence
status (0 passed, 1 failed, 2 blocked/skipped).

The script only measures and records: proxy vs direct throughput and p99
latency ratios are reported without any pass/fail threshold (see ``SCOPE``),
because a meaningful performance verdict needs a dedicated Linux real machine
and a fixed baseline. **On macOS the numbers only prove that the harness works;
they are not Linux performance conclusions.**

It needs a cluster from ``scripts/validation/env/setup_cluster.py``; the script
never starts or stops cluster processes.
"""

import argparse
import re
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import vlib

FEATURE = "performance-baseline"
SCOPE = (
    "throughput/latency baseline recorded without pass-fail thresholds; "
    "macOS numbers only validate the harness and are not Linux performance conclusions"
)

PRECHECK_TIMEOUT = 10
DEFAULT_TESTS = "get,set"

SECTION_RE = re.compile(r"^======\s*(.+?)\s*======$")
THROUGHPUT_RE = re.compile(r"throughput summary:\s*([0-9.]+)\s*requests per second")
LATENCY_RE = re.compile(r"latency summary \(msec\):")

CASES = ("perf-precheck", "perf-direct", "perf-proxy", "perf-summary")


def build_parser():
    parser = argparse.ArgumentParser(
        description="Run valkey-benchmark against one Codis cluster and write Evidence JSON."
    )
    parser.add_argument("--repo", help="repository root (default: auto-detected)")
    parser.add_argument("--cluster", required=True, help="cluster.json written by setup_cluster.py")
    parser.add_argument(
        "--output",
        help="evidence path (default: <repo>/.runtime/realmachine/run_benchmark-<run-id>.json)",
    )
    parser.add_argument("--n", type=int, default=100000, help="total requests per test (default 100000)")
    parser.add_argument("--c", type=int, default=50, help="parallel clients (default 50)")
    parser.add_argument("--pipeline", type=int, default=16, help="pipeline depth (-P, default 16)")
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
        + ", ".join(CASES),
    )
    parser.add_argument(
        "--skip",
        nargs="+",
        action="append",
        metavar="CASE",
        help="skip these cases (space or comma separated, repeatable)",
    )
    return parser


def resolve_selection(only, skip):
    """Return the ordered list of case ids to run."""
    selected = set(CASES)
    wanted = _flatten(only)
    if wanted:
        unknown = sorted(set(wanted) - set(CASES))
        if unknown:
            raise ValueError("unknown --only case(s): {}; known: {}".format(", ".join(unknown), ", ".join(CASES)))
        selected = set(wanted)
    dropped = _flatten(skip)
    if dropped:
        unknown = sorted(set(dropped) - set(CASES))
        if unknown:
            raise ValueError("unknown --skip case(s): {}; known: {}".format(", ".join(unknown), ", ".join(CASES)))
        selected -= set(dropped)
    if not selected:
        raise ValueError("no case left to run after --only/--skip")
    return [case_id for case_id in CASES if case_id in selected]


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


def benchmark_command(bin_dir, host, port, n, c, pipeline, tests):
    return [
        str(bin_dir / "valkey-benchmark"),
        "-h",
        host,
        "-p",
        str(int(port)),
        "-t",
        str(tests),
        "-n",
        str(int(n)),
        "-c",
        str(int(c)),
        "-P",
        str(int(pipeline)),
    ]


def run_benchmark(case, repo, workdir, name, host, port, args, measured):
    """Run one valkey-benchmark and parse its sections into ``measured``."""
    log_path = workdir / "benchmark-{}.log".format(name)
    case.set(log=str(log_path))
    command = benchmark_command(repo / "bin", host, port, args.n, args.c, args.pipeline, args.tests)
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
    if result["timed_out"]:
        case.fail("valkey-benchmark {} timed out after {}s".format(name, args.timeout))
        return
    if result["returncode"] != 0:
        case.fail(
            "valkey-benchmark {} exited {}: {}".format(
                name, result["returncode"], (result["stderr"] or result["stdout"]).strip()[-1000:]
            )
        )
        return
    sections = parse_benchmark(result["stdout"])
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
    missing = []
    for title in requested_tests(args.tests):
        entry = sections.get(title)
        if entry is None:
            missing.append(title)
        elif not entry["throughput_rps"]:
            missing.append("{} (no throughput summary)".format(title))
    if missing:
        case.fail(
            "valkey-benchmark {} output has no usable result for: {}".format(name, ", ".join(missing))
        )
        return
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


def main(argv=None):
    parser = build_parser()
    args = parser.parse_args(argv)
    try:
        selected = resolve_selection(args.only, args.skip)
    except ValueError as err:
        parser.error(str(err))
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

    evidence = vlib.Evidence(
        script="scripts/validation/perf/run_benchmark.py",
        feature=FEATURE,
        scope=SCOPE,
        cluster_path=cluster_path,
    )
    evidence.attach_repo(repo)
    evidence.note("bin/version: {}".format(vlib.read_text(repo / "bin" / "version").strip().replace("\n", "; ") or "<missing>"))
    evidence.note("log directory: {}".format(workdir))
    evidence.note("selected cases: {}".format(", ".join(selected)))
    evidence.note("product: {}".format(cluster.get("product")))
    evidence.note(
        "benchmark parameters: -n {n} -c {c} -P {pipeline} -t {tests}".format(
            n=args.n, c=args.c, pipeline=args.pipeline, tests=args.tests
        )
    )
    evidence.note(
        "macOS numbers only validate the harness flow; they must not be quoted as Linux performance conclusions"
    )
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
        return evidence.exit_code()

    return vlib.main_guard(evidence, run_all, output)


if __name__ == "__main__":
    sys.exit(main())
