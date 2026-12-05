#!/usr/bin/env python3
"""One-command Codis regression suite for the etcd 3.7 line.

This script is an orchestrator, not a test itself: it starts one disposable
validation cluster, runs the existing feature scripts in a fixed order, tears
the cluster down again and writes one combined report (JSON for tooling plus a
Markdown table that can be pasted into a validation document).

Design notes:

* Every child script keeps its own Evidence JSON; the suite only reads the
  top-level ``status`` and counts the ``cases`` states. Child evidence lands in
  ``.runtime/realmachine/<step>-<suite-run-id>.json`` so a suite run is a single
  self-contained bundle.
* Exit codes follow the children: 0 passed, 1 failed, 2 blocked/skipped.
  A step skipped by the operator (``--skip`` / ``--only`` / an opt-in switch)
  is recorded as ``skipped`` and never degrades the suite.
* ``ha`` always runs last (it kills a Group Master and restores the topology)
  and ``browser`` runs before it because the Playwright specs seed and delete
  real data in a one-shot cluster.
* ``KeyboardInterrupt`` and unexpected exceptions still write the report and
  still tear down a cluster this script started.
"""

import argparse
import json
import re
import shutil
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import vlib

SCRIPT = "scripts/validation/suite/run_suite.py"
SUITE_NAME = "codis-regression-suite"
FEATURE = "regression-suite"
SCOPE = (
    "orchestration only: one etcd-backed cluster, the feature scripts in a fixed "
    "order, one JSON + Markdown report; module-level fault injection and the "
    "formal cutover verdict stay with the feature scripts"
)

# Functional gates. ``valkey`` is the default: the suite runs against
# bin/codis-server (Valkey 9.2.1) with bin/valkey-cli / bin/valkey-benchmark and
# config/valkey.conf. ``redis8`` is the explicit legacy baseline whose artifacts
# come from ``make codis-server-redis8`` (bin/codis-server-redis8,
# bin/redis-cli-redis8, bin/redis-benchmark-redis8, config/redis8.conf) and the
# Redis 8.6.3 Codis Tcl suites under extern/redis-8.6.3.
GATES = {
    "valkey": {
        "label": "Valkey 9.2.1（默认 gate）",
        "server": "bin/codis-server",
        "cli": "bin/valkey-cli",
        "benchmark": "bin/valkey-benchmark",
        "server_conf": "config/valkey.conf",
        "tcl_root": None,
        "prepare": None,
    },
    "redis8": {
        "label": "Redis 8.6.3 基线（仅显式 --gate redis8 / --baseline redis8）",
        "server": "bin/codis-server-redis8",
        "cli": "bin/redis-cli-redis8",
        "benchmark": "bin/redis-benchmark-redis8",
        "server_conf": "config/redis8.conf",
        "tcl_root": "extern/redis-8.6.3",
        "prepare": "make codis-server-redis8",
    },
}
GATE_CHOICES = tuple(sorted(GATES))
DEFAULT_GATE = "valkey"
CLUSTER_PLACEHOLDER = "<cluster.json>"

STEPS = (
    {
        "id": "env-host",
        "title": "主机环境采集",
        "script": "env/collect_env.py",
    },
    {
        "id": "build",
        "title": "构建产物与 CLI 契约",
        "script": "build/run_build_contract.py",
    },
    {
        "id": "gate",
        "title": "功能 gate（gotest / Tcl / e2e；默认 Valkey，--gate redis8 走基线）",
        "script": "redis8/run_functional_gate.py",
    },
    {
        "id": "security",
        "title": "依赖与供应链安全扫描",
        "script": "security/run_dependency_audit.py",
    },
    {
        "id": "setup",
        "title": "拉起一次性验证集群",
        "script": "env/setup_cluster.py",
        "infra": True,
    },
    {
        "id": "env-cluster",
        "title": "集群环境采集",
        "script": "env/collect_env.py",
        "needs_cluster": True,
    },
    {
        "id": "valkey",
        "title": "Valkey 9.2 引擎专项验收（A0-A8）",
        "script": "valkey/run_valkey_engine.py",
        "needs_cluster": True,
    },
    {
        "id": "cluster",
        "title": "集群管理功能（slot / group / 迁移）",
        "script": "cluster/run_cluster_functions.py",
        "needs_cluster": True,
    },
    {
        "id": "proxy",
        "title": "Proxy 功能与协议",
        "script": "proxy/run_proxy_functions.py",
        "needs_cluster": True,
    },
    {
        "id": "acl",
        "title": "ACL 用户与鉴权",
        "script": "acl/run_acl.py",
        "needs_cluster": True,
    },
    {
        "id": "qps",
        "title": "Proxy QPS 限流",
        "script": "qps/run_qps_limit.py",
        "needs_cluster": True,
    },
    {
        "id": "mirror",
        "title": "Proxy 命令镜像（Mirror 一期）",
        "script": "mirror/run_mirror.py",
        "needs_cluster": True,
    },
    {
        "id": "pitr",
        "title": "PITR 数据闪回",
        "script": "pitr/run_pitr.py",
        "needs_cluster": True,
    },
    {
        "id": "rdb",
        "title": "RDB Analysis",
        "script": "rdb/run_rdb_analysis.py",
        "needs_cluster": True,
    },
    {
        "id": "migration",
        "title": "数据迁移控制台",
        "script": "migration/run_migration.py",
        "needs_cluster": True,
    },
    {
        "id": "browser",
        "title": "FE 浏览器用例（Playwright）",
        "script": "browser/playwright",
        "needs_cluster": True,
    },
    {
        "id": "benchmark",
        "title": "valkey-benchmark 性能基线",
        "script": "perf/run_benchmark.py",
        "needs_cluster": True,
    },
    {
        "id": "ha",
        "title": "codis-ha 故障切换",
        "script": "ha/run_ha.py",
        "needs_cluster": True,
    },
    {
        "id": "teardown",
        "title": "拆除验证集群",
        "script": "env/teardown_cluster.py",
        "infra": True,
    },
)

# Steps the operator may select with --skip / --only; setup and teardown are
# implicit infrastructure and always follow the run.
SELECTABLE_IDS = tuple(spec["id"] for spec in STEPS if not spec.get("infra"))

TIMEOUTS = {
    "env-host": 15 * 60,
    "build": 90 * 60,
    "gate": 120 * 60,
    "security": 90 * 60,
    "setup": 30 * 60,
    "env-cluster": 15 * 60,
    "valkey": 60 * 60,
    "cluster": 60 * 60,
    "proxy": 60 * 60,
    "acl": 60 * 60,
    "qps": 60 * 60,
    "mirror": 60 * 60,
    "pitr": 60 * 60,
    "rdb": 60 * 60,
    "migration": 90 * 60,
    "browser": 30 * 60,
    "benchmark": 60 * 60,
    "ha": 30 * 60,
    "teardown": 10 * 60,
}

READY_LINE = re.compile(r"cluster ready:\s*(\S.*?)\s*$", re.MULTILINE)
PLAYWRIGHT_COUNTS = (
    ("passed", re.compile(r"(\d+) passed")),
    ("failed", re.compile(r"(\d+) failed")),
    ("skipped", re.compile(r"(\d+) skipped")),
    ("flaky", re.compile(r"(\d+) flaky")),
)


def gate_artifacts(gate):
    """Return the artifact list the selected gate drives."""
    spec = GATES[gate]
    artifacts = [spec["server"], spec["cli"], spec["benchmark"], spec["server_conf"]]
    if spec["tcl_root"]:
        artifacts.append(spec["tcl_root"])
    return artifacts


def build_parser():
    parser = argparse.ArgumentParser(
        description=(
            "Run the Codis regression suite end to end: start one etcd-backed "
            "validation cluster, run every feature script in a fixed order, tear "
            "the cluster down and write one JSON + Markdown report."
        ),
        epilog=(
            "steps: {steps} (setup/teardown follow the run).\n"
            "gates:\n"
            "  --gate valkey (default): bin/codis-server (Valkey 9.2.1), "
            "bin/valkey-cli, bin/valkey-benchmark, config/valkey.conf.\n"
            "  --gate redis8 (baseline, alias --baseline redis8): the legacy "
            "artifacts of `make codis-server-redis8` — bin/codis-server-redis8, "
            "bin/redis-cli-redis8, bin/redis-benchmark-redis8, config/redis8.conf, "
            "plus the Redis 8.6.3 Codis Tcl suites under extern/redis-8.6.3.\n"
            "--list prints the plan (steps, commands, artifacts) without executing."
        ).format(steps=", ".join(SELECTABLE_IDS)),
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument("--repo", help="repository root (default: auto-detected)")
    parser.add_argument(
        "--gate",
        choices=GATE_CHOICES,
        default=DEFAULT_GATE,
        help="functional gate to run (default: valkey; redis8 is the legacy baseline)",
    )
    parser.add_argument(
        "--baseline",
        dest="gate",
        choices=("redis8",),
        default=argparse.SUPPRESS,
        help="alias of --gate redis8 (legacy Redis 8.6.3 baseline)",
    )
    parser.add_argument(
        "--list",
        action="store_true",
        help="print the plan (steps, commands, gate artifacts) and exit without running",
    )
    parser.add_argument(
        "--output",
        help="suite JSON path (default: <repo>/.runtime/realmachine/suite-<run-id>.json)",
    )
    parser.add_argument(
        "--markdown",
        help="suite Markdown path (default: <repo>/.runtime/realmachine/suite-<run-id>.md)",
    )
    parser.add_argument(
        "--cluster",
        help="use an existing cluster.json (skips setup and teardown)",
    )
    parser.add_argument(
        "--keep-cluster",
        action="store_true",
        help="start a cluster but do not tear it down at the end",
    )
    parser.add_argument(
        "--product", default="codis-validation-suite", help="Codis product of the started cluster"
    )
    parser.add_argument("--groups", type=int, default=2, help="number of server groups (default 2)")
    parser.add_argument(
        "--replicas", type=int, default=1, help="replicas per group (default 1)"
    )
    parser.add_argument("--proxies", type=int, default=2, help="number of codis-proxy (default 2)")
    parser.add_argument("--no-fe", dest="fe", action="store_false", help="do not start codis-fe")
    parser.add_argument("--etcd-bin", help="etcd binary handed to setup and the functional gate")
    parser.add_argument(
        "--etcd-endpoints",
        help="use an existing etcd (comma separated client URLs) instead of a local one",
    )
    parser.add_argument("--etcd-config", help="etcd connection file handed to every component")
    build_mode = parser.add_mutually_exclusive_group()
    build_mode.add_argument(
        "--fast",
        action="store_true",
        help="reuse bin/: build step adds --skip-build --skip-platform, gate runs --only e2e",
    )
    build_mode.add_argument(
        "--with-build",
        action="store_true",
        help="build step keeps make build-all (default; the flag makes the intent explicit)",
    )
    parser.add_argument(
        "--with-gotest", action="store_true", help="build step also runs make gotest"
    )
    parser.add_argument("--with-browser", action="store_true", help="run the Playwright specs")
    parser.add_argument("--with-benchmark", action="store_true", help="run run_benchmark.py")
    parser.add_argument(
        "--benchmark-n", type=int, default=100000, help="valkey-benchmark requests (default 100000)"
    )
    parser.add_argument(
        "--benchmark-c", type=int, default=50, help="valkey-benchmark clients (default 50)"
    )
    parser.add_argument(
        "--benchmark-pipeline", type=int, default=16, help="valkey-benchmark pipeline (default 16)"
    )
    parser.add_argument(
        "--skip",
        action="append",
        choices=SELECTABLE_IDS,
        default=[],
        metavar="STEP",
        help="skip a step (repeatable), e.g. --skip pitr",
    )
    parser.add_argument(
        "--only",
        action="append",
        choices=SELECTABLE_IDS,
        default=[],
        metavar="STEP",
        help="run only these steps (repeatable); setup/teardown still run",
    )
    parser.add_argument(
        "--stop-on-failure",
        action="store_true",
        help="mark every remaining step skipped after the first failed step",
    )
    parser.set_defaults(fe=True)
    return parser


def spec_for(step_id):
    for spec in STEPS:
        if spec["id"] == step_id:
            return spec
    raise vlib.ValidationError("unknown suite step: {}".format(step_id))


BENIGN_LINES = re.compile(r"(evidence written to|suite report|note: |\(\d+\)\s*$)")


def tail_line(text, limit=300):
    """Return the last non-empty line of ``text`` (a short error summary)."""
    lines = [line.strip() for line in str(text or "").splitlines() if line.strip()]
    if not lines:
        return None
    return lines[-1][:limit]


def error_summary(result):
    """Return the most informative line of a failed child's output."""
    lines = [line.strip() for line in str(result.get("stderr") or "").splitlines() if line.strip()]
    for line in reversed(lines):
        if BENIGN_LINES.search(line):
            continue
        return line[:300]
    return tail_line(result.get("stdout"))


def child_error(child):
    """Return ``"<case>: <error>"`` for the first failed/blocked child case."""
    for case in (child or {}).get("cases") or []:
        if case.get("status") == "failed":
            return "{}: {}".format(case.get("id"), case.get("error") or "failed")
        if case.get("status") == "blocked":
            return "{} blocked: {}".format(case.get("id"), case.get("reason") or "blocked")
    return None


def child_skip_reason(child):
    """Describe a ``skipped`` child status by the cases it skipped itself."""
    skipped = [
        case.get("id")
        for case in (child or {}).get("cases") or []
        if case.get("status") == "skipped"
    ]
    if skipped:
        return "child case skipped: {}".format(", ".join(skipped))
    return "child exited 2 (skipped or blocked inside the script)"


def read_json(path):
    """Return the parsed JSON document, or None when unreadable."""
    try:
        data = json.loads(Path(path).read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None
    return data if isinstance(data, dict) else None


def case_counts(child):
    counts = {"passed": 0, "failed": 0, "blocked": 0, "skipped": 0}
    for case in (child or {}).get("cases") or []:
        state = case.get("status")
        if state in counts:
            counts[state] += 1
    return counts


def status_from_exit(exit_code, child=None):
    """Map a child exit code (and its Evidence status) onto a step status."""
    if exit_code == 0:
        return "passed"
    if exit_code == 1:
        return "failed"
    if exit_code == 2:
        state = (child or {}).get("status")
        if state in ("blocked", "skipped"):
            return state
        return "blocked"
    return "failed"


class Suite(object):
    def __init__(self, args, repo):
        self.args = args
        self.repo = repo
        self.run_id = vlib.new_run_id()
        self.evidence_dir = repo / ".runtime" / "realmachine"
        self.output = self._resolve(
            args.output or self.evidence_dir / "suite-{}.json".format(self.run_id)
        )
        self.markdown = self._resolve(
            args.markdown or self.evidence_dir / "suite-{}.md".format(self.run_id)
        )
        self.steps = []
        self.pre_steps = []
        self.planning = False
        self.cluster_path = None
        self.cluster_doc = None
        self.owned_cluster = False
        self.teardown_done = False
        self.stop_triggered = False
        self.browser_stats = None
        self.error = None
        self.prepare_error = None
        self.status = None
        self.duration_sec = 0.0
        self.started = time.monotonic()
        self.head = vlib.git_head(repo)

    @staticmethod
    def _resolve(path):
        return Path(path).expanduser().resolve()

    # ------------------------------------------------------------------
    # paths / bookkeeping
    # ------------------------------------------------------------------
    def evidence_path(self, step_id):
        return self.evidence_dir / "{}-{}.json".format(step_id, self.run_id)

    def log_path(self, step_id):
        return self.evidence_dir / "{}-{}.log".format(step_id, self.run_id)

    def display_path(self, path):
        if not path:
            return "—"
        try:
            return str(Path(path).resolve().relative_to(self.repo))
        except (ValueError, OSError):
            return str(path)

    def new_step(self, spec):
        step = {
            "id": spec["id"],
            "title": spec["title"],
            "script": spec["script"],
            "command": [],
            "exit_code": None,
            "duration_sec": 0.0,
            "status": "running",
            "cases": {"passed": 0, "failed": 0, "blocked": 0, "skipped": 0},
            "evidence": None,
            "log": None,
            "error": None,
            "reason": None,
        }
        self.steps.append(step)
        return step

    def mark(self, step, status, reason=None, error=None):
        step["status"] = status
        step["reason"] = reason
        if error:
            step["error"] = str(error)[:400]
        vlib.log("   {} {}: {}{}".format(
            "->",
            step["id"],
            status,
            " ({})".format(reason) if reason else "",
        ))
        return step

    def _note_skip(self, spec, reason):
        step = self.new_step(spec)
        return self.mark(step, "skipped", reason)

    # ------------------------------------------------------------------
    # execution
    # ------------------------------------------------------------------
    def plan_status(self, spec):
        """Return the ``--list`` verdict for one step."""
        step_id = spec["id"]
        if step_id in set(self.args.skip or ()):
            return "skip (--skip)"
        if self.args.only and step_id not in self.args.only and not spec.get("infra"):
            return "skip (--only)"
        if step_id == "valkey" and self.args.gate != "valkey":
            return "skip (--gate {})".format(self.args.gate)
        if step_id == "browser" and not self.args.with_browser:
            return "skip (--with-browser not set)"
        if step_id == "benchmark" and not self.args.with_benchmark:
            return "skip (--with-benchmark not set)"
        if step_id in ("setup", "teardown") and self.args.cluster:
            return "skip (external cluster)"
        if step_id == "teardown" and self.args.keep_cluster:
            return "skip (--keep-cluster)"
        return "run"

    def plan_command(self, spec):
        step_id = spec["id"]
        if step_id == "setup":
            return None if self.args.cluster else self.setup_command()
        if step_id == "teardown":
            if self.args.cluster or self.args.keep_cluster:
                return None
            return self.teardown_command()
        if step_id == "browser":
            return ["npx", "playwright", "test"]
        return self.command_for(step_id)

    def print_plan(self):
        """Print every step with its command and status, then return 0."""
        self.planning = True
        try:
            gate = GATES[self.args.gate]
            out = sys.stdout
            out.write("suite plan (--list: nothing is executed)\n")
            out.write("  gate: {} — {}\n".format(self.args.gate, gate["label"]))
            out.write("  artifacts: {}\n".format(", ".join(gate_artifacts(self.args.gate))))
            if gate["prepare"]:
                out.write("  prepare: {} (the build step only builds the Valkey artifacts)\n".format(gate["prepare"]))
            out.write(
                "  mode: {}\n".format(
                    "--fast reuses bin/ and the gate runs --only e2e"
                    if self.args.fast
                    else "build step runs make build-all"
                )
            )
            out.write(
                "  cluster: {}\n".format(
                    str(self.args.cluster) if self.args.cluster else "one disposable cluster (setup/teardown)"
                )
            )
            for spec in STEPS:
                out.write("\n[{}] {} — {}\n".format(self.plan_status(spec), spec["id"], spec["title"]))
                out.write("    script: {}\n".format(spec["script"]))
                argv = self.plan_command(spec)
                if argv:
                    out.write("    command: {}\n".format(" ".join(str(part) for part in argv)))
        finally:
            self.planning = False
        return 0

    def prepare(self):
        if not self.args.cluster:
            return
        try:
            self.cluster_path = Path(self.args.cluster).expanduser().resolve()
            self.cluster_doc = vlib.load_cluster(self.cluster_path)
        except vlib.ValidationError as err:
            self.prepare_error = str(err)

    def run(self):
        code = None
        try:
            self.prepare()
            if self.prepare_error:
                self.error = self.prepare_error
                vlib.log(self.error)
                self.status = "failed"
            else:
                self.execute()
        except KeyboardInterrupt:
            self.error = "interrupted (KeyboardInterrupt)"
            vlib.log(self.error)
            self.status = "failed"
            code = 1
        except BaseException as err:  # noqa: BLE001 - the report must always be written
            self.error = "uncaught {}: {}".format(type(err).__name__, err)
            vlib.log(self.error)
            self.status = "failed"
            code = 1
        finally:
            self.finish()
        if code is None:
            code = self.exit_code()
        return code

    def finish(self):
        try:
            self.run_teardown()
        except BaseException as err:  # noqa: BLE001 - teardown must never mask the result
            vlib.log("teardown failed: {}: {}".format(type(err).__name__, err))
            if not self.error:
                self.error = "teardown failed: {}: {}".format(type(err).__name__, err)
        self.duration_sec = round(time.monotonic() - self.started, 3)
        if self.status is None:
            self.status = self.compute_status()
        try:
            self.write()
        except Exception as err:  # noqa: BLE001
            vlib.log("failed to write the suite report: {}: {}".format(type(err).__name__, err))

    def execute(self):
        only = set(self.args.only or ())
        skipped_ids = set(self.args.skip or ())
        for spec in STEPS:
            step_id = spec["id"]
            if step_id == "teardown":
                self.run_teardown()
                continue
            if step_id in skipped_ids:
                self._note_skip(spec, "operator")
                continue
            if only and step_id not in only and not spec.get("infra"):
                self._note_skip(spec, "not selected by --only")
                continue
            if step_id == "valkey" and self.args.gate != "valkey":
                self._note_skip(spec, "not applicable under --gate {}".format(self.args.gate))
                continue
            if step_id == "browser" and not self.args.with_browser:
                self._note_skip(spec, "not requested")
                continue
            if step_id == "benchmark" and not self.args.with_benchmark:
                self._note_skip(spec, "not requested")
                continue
            if self.stop_triggered:
                self._note_skip(spec, "stop-on-failure")
                continue
            if spec.get("needs_cluster") and not self.cluster_path:
                step = self.new_step(spec)
                self.mark(
                    step,
                    "blocked",
                    "cluster unavailable",
                    "setup did not produce a cluster.json",
                )
                continue
            if step_id == "setup":
                self.run_setup(spec)
                continue
            if step_id == "browser":
                self.run_browser(spec)
                continue
            if step_id == "ha":
                self.settle_before_ha()
            self.run_script(spec)
            if self.args.stop_on_failure:
                last = self.steps[-1]
                if last["id"] == step_id and last["status"] == "failed":
                    self.stop_triggered = True

    # -- individual runners --------------------------------------------
    def run_script(self, spec):
        step_id = spec["id"]
        argv = self.command_for(step_id)
        evidence = self.evidence_path(step_id)
        step = self.new_step(spec)
        step["command"] = argv
        step["evidence"] = str(evidence)
        step["log"] = str(self.log_path(step_id))
        vlib.log("== step {}: {}".format(step_id, spec["title"]))
        started = time.monotonic()
        result = vlib.run(
            argv,
            cwd=self.repo,
            timeout=TIMEOUTS.get(step_id, 60 * 60),
            check=False,
            log_path=step["log"],
            truncate=False,
        )
        step["duration_sec"] = round(time.monotonic() - started, 3)
        step["exit_code"] = result["returncode"]
        child = read_json(evidence) if evidence else None
        step["cases"] = case_counts(child)
        status = status_from_exit(result["returncode"], child)
        reason = child_skip_reason(child) if status == "skipped" else None
        error = None
        if status in ("failed", "blocked"):
            error = child_error(child) or error_summary(result)
            if result.get("timed_out"):
                error = "timeout after {}s{}".format(
                    TIMEOUTS.get(step_id), " ({})".format(error) if error else ""
                )
        self.mark(step, status, reason=reason, error=error)
        return step

    def command_for(self, step_id):
        python = sys.executable
        repo = str(self.repo)
        evidence = str(self.evidence_path(step_id))
        scripts = self.repo / "scripts" / "validation"
        if self.cluster_path:
            cluster = str(self.cluster_path)
        else:
            cluster = CLUSTER_PLACEHOLDER if self.planning else ""

        if step_id in ("env-host",):
            return [
                python,
                str(scripts / "env" / "collect_env.py"),
                "--repo",
                repo,
                "--output",
                evidence,
            ]
        if step_id == "env-cluster":
            return [
                python,
                str(scripts / "env" / "collect_env.py"),
                "--repo",
                repo,
                "--cluster",
                cluster,
                "--output",
                evidence,
            ]
        if step_id == "build":
            argv = [
                python,
                str(scripts / "build" / "run_build_contract.py"),
                "--repo",
                repo,
                "--output",
                evidence,
            ]
            if self.args.fast:
                argv.extend(["--skip-build", "--skip-platform"])
            if self.args.with_gotest:
                argv.append("--with-gotest")
            return argv
        if step_id == "gate":
            argv = [
                python,
                str(scripts / "redis8" / "run_functional_gate.py"),
                "--repo",
                repo,
                "--output",
                evidence,
                "--gate",
                self.args.gate,
                # The build step already ran make build-all (or --fast reused bin/).
                "--skip-build",
            ]
            if self.args.fast:
                argv.extend(["--only", "e2e"])
            if self.args.etcd_bin:
                argv.extend(["--etcd-bin", str(self.args.etcd_bin)])
            return argv
        if step_id == "security":
            return [
                python,
                str(scripts / "security" / "run_dependency_audit.py"),
                "--repo",
                repo,
                "--output",
                evidence,
            ]
        scenario_scripts = {
            "valkey": "valkey/run_valkey_engine.py",
            "cluster": "cluster/run_cluster_functions.py",
            "proxy": "proxy/run_proxy_functions.py",
            "acl": "acl/run_acl.py",
            "qps": "qps/run_qps_limit.py",
            "mirror": "mirror/run_mirror.py",
            "pitr": "pitr/run_pitr.py",
            "rdb": "rdb/run_rdb_analysis.py",
            "migration": "migration/run_migration.py",
            "ha": "ha/run_ha.py",
        }
        if step_id in scenario_scripts:
            return [
                python,
                str(scripts / scenario_scripts[step_id]),
                "--repo",
                repo,
                "--cluster",
                cluster,
                "--output",
                evidence,
            ]
        if step_id == "benchmark":
            return [
                python,
                str(scripts / "perf" / "run_benchmark.py"),
                "--repo",
                repo,
                "--cluster",
                cluster,
                "--output",
                evidence,
                "--n",
                str(self.args.benchmark_n),
                "--c",
                str(self.args.benchmark_c),
                "--pipeline",
                str(self.args.benchmark_pipeline),
            ]
        raise vlib.ValidationError("no command defined for step {}".format(step_id))

    def setup_command(self):
        evidence = self.evidence_path("setup")
        workdir = self.evidence_dir / "suite-cluster-{}".format(self.run_id)
        argv = [
            sys.executable,
            str(self.repo / "scripts" / "validation" / "env" / "setup_cluster.py"),
            "--repo",
            str(self.repo),
            "--product",
            self.args.product,
            "--groups",
            str(self.args.groups),
            "--replicas",
            str(self.args.replicas),
            "--proxies",
            str(self.args.proxies),
            "--workdir",
            str(workdir),
            "--output",
            str(evidence),
        ]
        argv.append("--fe" if self.args.fe else "--no-fe")
        if self.args.etcd_bin:
            argv.extend(["--etcd-bin", str(self.args.etcd_bin)])
        if self.args.etcd_endpoints:
            argv.extend(["--etcd-endpoints", str(self.args.etcd_endpoints)])
        if self.args.etcd_config:
            argv.extend(["--etcd-config", str(self.args.etcd_config)])
        return argv

    def teardown_command(self):
        cluster = str(self.cluster_path) if self.cluster_path else CLUSTER_PLACEHOLDER
        return [
            sys.executable,
            str(self.repo / "scripts" / "validation" / "env" / "teardown_cluster.py"),
            "--cluster",
            cluster,
            "--output",
            str(self.evidence_path("teardown")),
        ]

    def run_setup(self, spec):
        if self.args.cluster:
            step = self.new_step(spec)
            self.mark(step, "skipped", "external cluster")
            return
        evidence = self.evidence_path("setup")
        argv = self.setup_command()

        step = self.new_step(spec)
        step["command"] = argv
        step["evidence"] = str(evidence)
        step["log"] = str(self.log_path("setup"))
        vlib.log("== step setup: {}".format(spec["title"]))
        started = time.monotonic()
        result = vlib.run(
            argv,
            cwd=self.repo,
            timeout=TIMEOUTS["setup"],
            check=False,
            log_path=step["log"],
            truncate=False,
        )
        step["duration_sec"] = round(time.monotonic() - started, 3)
        step["exit_code"] = result["returncode"]

        if result["returncode"] != 0:
            error = error_summary(result)
            if result.get("timed_out"):
                error = "timeout after {}s".format(TIMEOUTS["setup"])
            self.mark(step, "failed", error=error)
            return

        ready = READY_LINE.findall(result["stderr"] or "")
        if not ready:
            ready = READY_LINE.findall(result["stdout"] or "")
        if not ready:
            self.mark(
                step,
                "failed",
                error="setup printed no 'cluster ready: <cluster.json>' line",
            )
            return
        cluster_file = Path(ready[-1]).expanduser()
        if not cluster_file.is_file():
            self.mark(step, "failed", error="cluster.json not found: {}".format(cluster_file))
            return
        self.cluster_path = cluster_file.resolve()
        try:
            self.cluster_doc = vlib.load_cluster(self.cluster_path)
        except vlib.ValidationError as err:
            self.mark(step, "failed", error=str(err))
            self.cluster_path = None
            return
        self.owned_cluster = True
        step["evidence"] = str(self.cluster_path)
        self.mark(step, "passed")

    def settle_before_ha(self):
        """Hand slot mappings back to the dashboard before ``ha`` runs.

        ``cluster`` uses ``--slot-action``/``--slots-assign``/``--rebalance``,
        which marks the receiving groups ``out_of_sync``; only an explicit
        resync clears that flag (``setup_cluster.py`` and ``run_ha.py`` do the
        same after their own slot work). ``run_ha.py``'s precheck requires every
        group synced, so the suite restores the state ``setup_cluster.py``
        establishes -- and only when the flag is actually set.
        """
        dashboard = (self.cluster_doc or {}).get("dashboard") or {}
        if not dashboard.get("port"):
            return
        cluster = self.cluster_doc
        try:
            problems = vlib.group_problems(vlib.topom_stats(cluster))
        except vlib.ValidationError as err:
            vlib.log("pre-ha settle skipped: {}".format(err))
            return
        if not any("out_of_sync" in problem for problem in problems):
            return
        vlib.log("pre-ha settle: groups {}, resync-group --all".format(problems))
        result = vlib.admin_cmd(
            self.repo, dashboard["port"], "--resync-group", "--all", timeout=60, check=False
        )
        after = []
        try:
            vlib.wait_groups_synced(cluster, timeout=90)
        except vlib.ValidationError as err:
            after = [str(err)]
        self.pre_steps.append(
            {
                "at": vlib.utc_now(),
                "action": "resync-group --all before ha",
                "reason": "slots were reassigned by earlier steps, which marks groups out_of_sync",
                "command": result["command"],
                "exit_code": result["returncode"],
                "problems_before": problems,
                "problems_after": after,
            }
        )

    def run_browser(self, spec):
        step = self.new_step(spec)
        cluster = self.cluster_doc or {}
        fe = cluster.get("fe") or {}
        if not fe.get("url"):
            self.mark(step, "skipped", "FE not available")
            return
        browser_dir = self.repo / "scripts" / "validation" / "browser"
        if not (browser_dir / "node_modules").is_dir():
            self.mark(step, "skipped", "node_modules missing (npm install)")
            return

        evidence = self.evidence_path("browser")
        command = ["npx", "playwright", "test"]
        step["command"] = command
        step["evidence"] = str(evidence)
        step["log"] = str(self.log_path("browser"))
        vlib.log("== step browser: {}".format(spec["title"]))
        started = time.monotonic()
        result = vlib.run(
            command,
            cwd=browser_dir,
            timeout=TIMEOUTS["browser"],
            check=False,
            log_path=step["log"],
            truncate=False,
            env={"CODIS_CLUSTER": str(self.cluster_path)},
        )
        step["duration_sec"] = round(time.monotonic() - started, 3)
        step["exit_code"] = result["returncode"]

        results = browser_dir / "test-results" / "results.json"
        stats = self.playwright_stats(results, result["stdout"])
        if results.is_file():
            try:
                evidence.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(str(results), str(evidence))
            except OSError as err:
                vlib.log("cannot copy the Playwright report: {}".format(err))
        else:
            step["evidence"] = None

        if stats:
            step["cases"] = {
                "passed": stats["passed"],
                "failed": stats["failed"],
                "blocked": 0,
                "skipped": stats["skipped"],
            }
            self.browser_stats = {
                "passed": stats["passed"],
                "failed": stats["failed"],
                "skipped": stats["skipped"],
                "flaky": stats["flaky"],
                "source": stats["source"],
                "evidence": step["evidence"],
            }
            status = "failed" if stats["failed"] else "passed"
            if status == "passed" and result["returncode"] != 0:
                status = "failed"
        else:
            status = status_from_exit(result["returncode"])
        error = None
        if status != "passed":
            error = error_summary(result)
            if result.get("timed_out"):
                error = "timeout after {}s".format(TIMEOUTS["browser"])
        self.mark(step, status, error=error)

    @staticmethod
    def playwright_stats(results, output):
        """Return the Playwright ``stats`` block, or counts parsed from stdout."""
        if results.is_file():
            data = read_json(results)
            stats = (data or {}).get("stats") or {}
            if stats:
                return {
                    "passed": int(stats.get("expected") or 0) + int(stats.get("flaky") or 0),
                    "failed": int(stats.get("unexpected") or 0),
                    "skipped": int(stats.get("skipped") or 0),
                    "flaky": int(stats.get("flaky") or 0),
                    "source": "test-results/results.json stats",
                }
        tail = "\n".join(str(output or "").splitlines()[-40:])
        found = {}
        for key, pattern in PLAYWRIGHT_COUNTS:
            match = pattern.search(tail)
            if match:
                found[key] = int(match.group(1))
        if "passed" not in found and "failed" not in found:
            return None
        return {
            "passed": found.get("passed", 0),
            "failed": found.get("failed", 0),
            "skipped": found.get("skipped", 0),
            "flaky": found.get("flaky", 0),
            "source": "playwright stdout",
        }

    def run_teardown(self):
        if self.teardown_done:
            return
        self.teardown_done = True
        spec = spec_for("teardown")
        if not self.owned_cluster:
            step = self.new_step(spec)
            self.mark(step, "skipped", "external cluster" if self.args.cluster else "no cluster")
            return
        if self.args.keep_cluster:
            step = self.new_step(spec)
            self.mark(step, "skipped", "--keep-cluster")
            return

        evidence = self.evidence_path("teardown")
        argv = self.teardown_command()
        step = self.new_step(spec)
        step["command"] = argv
        step["evidence"] = str(evidence)
        step["log"] = str(self.log_path("teardown"))
        vlib.log("== step teardown: {}".format(spec["title"]))
        started = time.monotonic()
        result = vlib.run(
            argv,
            cwd=self.repo,
            timeout=TIMEOUTS["teardown"],
            check=False,
            log_path=step["log"],
            truncate=False,
        )
        step["duration_sec"] = round(time.monotonic() - started, 3)
        step["exit_code"] = result["returncode"]
        report = read_json(evidence)
        errors = (report or {}).get("errors") or []
        error = None
        if result["returncode"] != 0:
            if errors:
                error = "; ".join(
                    "{}: {}".format(item.get("kind") or item.get("name"), item.get("error") or item.get("status"))
                    for item in errors[:3]
                )
            else:
                error = error_summary(result) or "teardown exited {}".format(result["returncode"])
        self.mark(step, status_from_exit(result["returncode"]), error=error)

    # ------------------------------------------------------------------
    # summary
    # ------------------------------------------------------------------
    def compute_status(self):
        states = [step["status"] for step in self.steps]
        if "failed" in states:
            return "failed"
        if "blocked" in states:
            return "blocked"
        return "passed"

    def exit_code(self):
        status = self.status or self.compute_status()
        if status == "failed":
            return 1
        if status == "blocked":
            return 2
        return 0

    def totals(self):
        totals = {"passed": 0, "failed": 0, "blocked": 0, "skipped": 0}
        for step in self.steps:
            for key in totals:
                totals[key] += int(step["cases"].get(key) or 0)
        return totals

    def etcd_info(self):
        coordinator = (self.cluster_doc or {}).get("coordinator") or {}
        if not coordinator:
            return None
        return {
            "mode": coordinator.get("mode"),
            "type": coordinator.get("type"),
            "endpoints": coordinator.get("endpoints"),
            "version": coordinator.get("version"),
        }

    def product(self):
        if self.args.cluster and self.cluster_doc:
            return self.cluster_doc.get("product") or self.args.product
        return (self.cluster_doc or {}).get("product") or self.args.product

    def notes(self):
        notes = []
        for step in self.steps:
            if step["status"] == "skipped":
                notes.append("skipped: {} ({})".format(step["id"], step["reason"] or "operator"))
            elif step["status"] == "blocked":
                notes.append(
                    "blocked: {} ({})".format(step["id"], step["error"] or step["reason"] or "cluster unavailable")
                )
            elif step["status"] == "failed":
                notes.append("failed: {} ({})".format(step["id"], step["error"] or "see evidence"))
        for pre in self.pre_steps:
            notes.append(
                "pre-ha settle: {} (before: {}; after: {})".format(
                    pre["action"],
                    "; ".join(pre["problems_before"]) or "clean",
                    "; ".join(pre["problems_after"]) or "groups synced",
                )
            )
        if self.browser_stats:
            notes.append(
                "browser stats: passed={} failed={} skipped={} (source: {})".format(
                    self.browser_stats["passed"],
                    self.browser_stats["failed"],
                    self.browser_stats["skipped"],
                    self.browser_stats["source"],
                )
            )
        if self.args.fast:
            notes.append("fast mode: build step skipped build-all/platform, gate ran --only e2e")
        notes.append("gate: {} — {}".format(self.args.gate, GATES[self.args.gate]["label"]))
        if GATES[self.args.gate]["prepare"]:
            notes.append(
                "gate artifacts must be prepared with `{}` before the gate step".format(
                    GATES[self.args.gate]["prepare"]
                )
            )
        if self.args.cluster:
            notes.append("external cluster used; setup and teardown skipped")
        if self.args.keep_cluster:
            notes.append("cluster kept on disk (--keep-cluster)")
        if self.error:
            notes.append("suite error: {}".format(self.error))
        return notes

    def to_dict(self):
        head = self.head or {}
        payload = {
            "suite": SUITE_NAME,
            "script": SCRIPT,
            "run_id": self.run_id,
            "feature": FEATURE,
            "scope": SCOPE,
            "generated_at": vlib.utc_now(),
            "host": vlib.host_summary(),
            "head": head,
            "product": self.product(),
            "cluster": str(self.cluster_path) if self.cluster_path else None,
            "etcd": self.etcd_info(),
            "gate": self.args.gate,
            "gate_artifacts": gate_artifacts(self.args.gate),
            "fast": bool(self.args.fast),
            "with_build": not self.args.fast,
            "with_gotest": bool(self.args.with_gotest),
            "with_browser": bool(self.args.with_browser),
            "with_benchmark": bool(self.args.with_benchmark),
            "benchmark": {
                "n": self.args.benchmark_n,
                "c": self.args.benchmark_c,
                "pipeline": self.args.benchmark_pipeline,
            },
            "keep_cluster": bool(self.args.keep_cluster),
            "stop_on_failure": bool(self.args.stop_on_failure),
            "selection": {"skip": list(self.args.skip or ()), "only": list(self.args.only or ())},
            "pre_steps": self.pre_steps,
            "steps": self.steps,
            "status": self.status or self.compute_status(),
            "totals": self.totals(),
            "duration_sec": self.duration_sec,
            "notes": self.notes(),
            "error": self.error,
        }
        if self.browser_stats:
            payload["browser"] = self.browser_stats
        return payload

    def render_markdown(self):
        head = self.head or {}
        commit = head.get("commit") or "<unknown>"
        short = commit[:12] if commit and commit != "<unknown>" else commit
        etcd = self.etcd_info() or {}
        endpoints = etcd.get("endpoints") or []
        totals = self.totals()
        status = self.status or self.compute_status()
        lines = [
            "# Codis 回归套件：{}".format(self.run_id),
            "",
            "- HEAD: `{}`{}{}".format(
                short,
                " ({})".format(head.get("branch")) if head.get("branch") else "",
                " · dirty" if head.get("dirty") else "",
            ),
            "- 主机: {} ({}, python {})".format(
                (vlib.host_summary() or {}).get("platform"),
                (vlib.host_summary() or {}).get("machine"),
                (vlib.host_summary() or {}).get("python"),
            ),
            "- product: `{}`".format(self.product()),
            "- gate: `{}` — {}".format(self.args.gate, GATES[self.args.gate]["label"]),
            "- cluster.json: `{}`".format(self.display_path(self.cluster_path) if self.cluster_path else "—"),
            "- etcd: {}{}".format(
                etcd.get("mode") or "—",
                " · {}".format(", ".join(str(item) for item in endpoints)) if endpoints else "",
            ),
            "- 耗时: {:.1f}s".format(self.duration_sec),
            "- 状态: {}".format(status),
            "- 用例合计: passed={passed} failed={failed} blocked={blocked} skipped={skipped}".format(**totals),
            "",
            "| 步骤 | 脚本 | 结果 | passed/failed/blocked/skipped | 耗时(s) | 证据 |",
            "| --- | --- | --- | --- | --- | --- |",
        ]
        for step in self.steps:
            cases = step["cases"]
            lines.append(
                "| {} | `{}` | {} | {}/{}/{}/{} | {:.1f} | `{}` |".format(
                    step["id"],
                    step["script"],
                    step["status"],
                    cases["passed"],
                    cases["failed"],
                    cases["blocked"],
                    cases["skipped"],
                    float(step["duration_sec"] or 0.0),
                    self.display_path(step["evidence"]),
                )
            )
        notes = self.notes()
        lines.extend(["", "## notes", ""])
        if notes:
            lines.extend("- {}".format(note) for note in notes)
        else:
            lines.append("- 无")
        lines.append("")
        return "\n".join(lines)

    def write(self):
        payload = self.to_dict()
        vlib.save_cluster(payload, self.output)
        text = self.render_markdown()
        self.markdown.parent.mkdir(parents=True, exist_ok=True)
        self.markdown.write_text(text, encoding="utf-8")
        vlib.log("suite JSON written to {}".format(self.output))
        vlib.log("suite Markdown written to {}".format(self.markdown))
        sys.stdout.write(text)


def main(argv=None):
    args = build_parser().parse_args(argv)
    repo = vlib.find_repo(args.repo)
    suite = Suite(args, repo)
    if args.list:
        return suite.print_plan()
    vlib.log(
        "suite {}: repo={} product={} gate={} fast={} browser={} benchmark={}".format(
            suite.run_id,
            repo,
            suite.product(),
            args.gate,
            args.fast,
            args.with_browser,
            args.with_benchmark,
        )
    )
    return suite.run()


if __name__ == "__main__":
    sys.exit(main())
