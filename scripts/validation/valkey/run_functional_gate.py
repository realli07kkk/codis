#!/usr/bin/env python3
"""Orchestrate the Codis functional gates on a real machine.

Cases: build-all, gotest, gate-artifacts and e2e-local. Every case is
recorded in one Evidence JSON file; the exit code follows the evidence status
(0 passed, 1 failed, 2 blocked), except that a case skipped through
``--skip-build`` or a group left out by ``--only`` does not downgrade a run
without failures or blockers.
"""

import argparse
import json
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import vlib

REPO_FEATURE = "valkey-functional-gate"
SCOPE = "functional gates only; performance and formal cutover verdict are out of scope"

GROUPS = ("build", "gotest", "e2e")
BUILD_COMMAND = ["make", "build-all"]

BUILD_TIMEOUT = 45 * 60
GOTEST_TIMEOUT = 45 * 60
E2E_TIMEOUT = 30 * 60


def build_parser():
    parser = argparse.ArgumentParser(
        description="Run the Valkey Codis functional gate and write Evidence JSON."
    )
    parser.add_argument("--repo", help="repository root (default: auto-detected)")
    parser.add_argument(
        "--output",
        help="evidence path (default: <repo>/.runtime/realmachine/valkey-gate-<run-id>.json)",
    )
    parser.add_argument(
        "--only",
        action="append",
        choices=("all",) + GROUPS,
        help="run only these groups (repeatable); default: all",
    )
    parser.add_argument("--skip-build", action="store_true", help="do not run the gate's build target")
    parser.add_argument(
        "--etcd-bin",
        help="etcd 3.7.x binary for the e2e cluster (default: $ETCD_BIN, PATH, .runtime/tools)",
    )
    parser.add_argument(
        "--keep-temp", action="store_true", help="pass --keep-temp through to the e2e script"
    )
    parser.add_argument(
        "--workdir",
        help="log directory (default: <repo>/.runtime/realmachine/valkey-gate-<run-id>/)",
    )
    return parser


def resolve_groups(values):
    return set(GROUPS) if not values or "all" in values else set(values)


def record(case, result, log_path):
    case.set(
        command=" ".join(result["command"]),
        cwd=result["cwd"],
        returncode=result["returncode"],
        duration_sec=result["duration_sec"],
        log=str(log_path),
    )
    return result


def check_artifacts(evidence, repo):
    with evidence.case("gate-artifacts", "Valkey gate artifacts exist") as case:
        case.set(gate="valkey", artifacts=vlib.GATE_ARTIFACTS)
        missing = [name for name in vlib.GATE_ARTIFACTS if not (repo / name).is_file()]
        if missing:
            case.fail("missing Valkey artifacts: {} (run make build-all)".format(", ".join(missing)))


def run_e2e(evidence, repo, workdir, keep_temp, etcd_bin=None):
    with evidence.case("e2e-local", "Valkey Codis cluster e2e on a single-member etcd") as case:
        script = repo / "scripts" / "valkey9_local_validation.py"
        if not script.is_file():
            case.blocked("{} is missing".format(script))
            return
        evidence_path = workdir / "e2e-local-evidence.json"
        log_path = workdir / "e2e-local.log"
        command = [
            "python3",
            str(script),
            "--only",
            "e2e",
            "--output",
            str(evidence_path),
        ]
        if keep_temp:
            command.append("--keep-temp")
        if etcd_bin:
            command.extend(["--etcd-bin", str(etcd_bin)])
        case.set(evidence=str(evidence_path))
        result = record(
            case,
            vlib.run(command, cwd=repo, timeout=E2E_TIMEOUT, check=False, log_path=log_path),
            log_path,
        )
        if result["returncode"] != 0:
            case.fail("e2e script exited {}".format(result["returncode"]))
            return
        if evidence_path.is_file():
            try:
                inner = json.loads(evidence_path.read_text(encoding="utf-8"))
                case.set(e2e_status=inner.get("status"), e2e_scenarios=len(inner.get("e2e") or []))
            except ValueError as err:
                case.step("e2e evidence is not valid JSON", error=str(err))


def final_exit_code(evidence):
    """Exit code of the gate, ignoring skips caused by an operator flag.

    ``--skip-build`` and the groups left out by ``--only`` are explicit
    operator choices (the suite always passes ``--skip-build`` because the
    build step already ran the gate's build target), so a green run must not
    report exit 2 the way vlib's default "any skipped case -> 2" rule would.
    Failed or blocked cases keep their usual non-zero exit code.
    """
    states = [case.status for case in evidence.cases]
    if any(state == "failed" for state in states) or any(state == "blocked" for state in states):
        return evidence.exit_code()
    skipped = [case.id for case in evidence.cases if case.status == "skipped"]
    if skipped:
        evidence.status = "passed"
        evidence.note("skipped by operator: {}".format(", ".join(skipped)))
    return 0


def main(argv=None):
    args = build_parser().parse_args(argv)
    repo = vlib.find_repo(args.repo)
    bin_dir = repo / "bin"
    run_id = vlib.new_run_id()
    workdir = (
        Path(args.workdir).expanduser().resolve()
        if args.workdir
        else repo / ".runtime" / "realmachine" / "valkey-gate-{}".format(run_id)
    )
    output = (
        Path(args.output).expanduser().resolve()
        if args.output
        else repo / ".runtime" / "realmachine" / "valkey-gate-{}.json".format(run_id)
    )

    evidence = vlib.Evidence(
        script="scripts/validation/valkey/run_functional_gate.py",
        feature=REPO_FEATURE,
        scope=SCOPE,
    )
    evidence.attach_repo(repo)
    bin_version = vlib.read_text(bin_dir / "version").strip().replace("\n", "; ")
    evidence.note("bin/version: {}".format(bin_version or "<missing>"))
    evidence.note("log directory: {}".format(workdir))
    evidence.note("gate: valkey — Valkey {}".format(vlib.VALKEY_VERSION))
    evidence.note("gate artifacts: {}".format(", ".join(vlib.GATE_ARTIFACTS)))

    def run_all():
        workdir.mkdir(parents=True, exist_ok=True)
        selected = resolve_groups(args.only)
        evidence.note("selected groups: {}".format(", ".join(sorted(selected))))
        vlib.log("selected groups: {}".format(", ".join(sorted(selected))))

        if "build" in selected:
            with evidence.case("build-all", " ".join(BUILD_COMMAND)) as case:
                log_path = workdir / "build-all.log"
                if args.skip_build:
                    case.set(command=" ".join(BUILD_COMMAND), log=str(log_path))
                    case.skip("--skip-build")
                else:
                    result = record(
                        case,
                        vlib.run(
                            BUILD_COMMAND,
                            cwd=repo,
                            timeout=BUILD_TIMEOUT,
                            check=False,
                            log_path=log_path,
                        ),
                        log_path,
                    )
                    if result["returncode"] != 0:
                        case.fail(
                            "{} exited {}: {}".format(
                                " ".join(BUILD_COMMAND),
                                result["returncode"],
                                result["stderr"].strip()[:1000],
                            )
                        )

        if "gotest" in selected:
            with evidence.case("gotest", "make gotest") as case:
                log_path = workdir / "gotest.log"
                result = record(
                    case,
                    vlib.run(
                        ["make", "gotest"],
                        cwd=repo,
                        timeout=GOTEST_TIMEOUT,
                        check=False,
                        log_path=log_path,
                    ),
                    log_path,
                )
                if result["returncode"] != 0:
                    case.fail(
                        "make gotest exited {}: {}".format(
                            result["returncode"], result["stderr"].strip()[:1000]
                        )
                    )

        check_artifacts(evidence, repo)

        if "e2e" in selected:
            run_e2e(evidence, repo, workdir, args.keep_temp, args.etcd_bin)

        return final_exit_code(evidence)

    return vlib.main_guard(evidence, run_all, output)


if __name__ == "__main__":
    sys.exit(main())
