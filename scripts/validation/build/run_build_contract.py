#!/usr/bin/env python3
"""Build and CLI contract validation for the Codis tree.

Cases: build-all, binaries-version, default-config-dashboard,
default-config-proxy, help-no-legacy-coordinator, legacy-option-rejected,
platform-no-redis-host and gotest. Every case is recorded in one Evidence JSON
document; the exit code follows the evidence status (0 passed, 1 failed,
2 blocked), except that cases skipped through an explicit flag (--skip-build,
--skip-platform, --skip or the opt-in --with-gotest) do not downgrade a run
without failures or blockers.

The script only checks the build products and the documented CLI contract; it
never touches cluster state. ``make build-all`` and
``make build-no-redis-platform`` rewrite the Go binaries under ``bin/`` (and the
platform target regenerates ``config/dashboard.toml`` / ``config/proxy.toml``,
which must stay byte-identical to the tracked files - that is what
default-config-dashboard / default-config-proxy assert).

On macOS the same commands run against darwin binaries: the result is a local
regression record and not a Linux real-machine release verdict.
"""

import argparse
import shutil
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import vlib

FEATURE = "build-and-cli-contract"
SCOPE = (
    "build products and CLI contract only; runtime behaviour, performance and "
    "cross-platform C toolchain builds are out of scope"
)

BUILD_TIMEOUT = 45 * 60
PLATFORM_TIMEOUT = 20 * 60
GOTEST_TIMEOUT = 30 * 60
CLI_TIMEOUT = 60

VERSION_BINARIES = (
    "codis-admin",
    "codis-dashboard",
    "codis-proxy",
    "codis-fe",
    "codis-ha",
    "codis-shake",
    "codis-server",
    "valkey-cli",
    "valkey-check-aof",
)

HELP_BINARIES = (
    "codis-admin",
    "codis-dashboard",
    "codis-proxy",
    "codis-fe",
    "codis-ha",
)

# ``--default-config`` must print the tracked config verbatim.
DEFAULT_CONFIG_CASES = (
    ("default-config-dashboard", "codis-dashboard", "config/dashboard.toml"),
    ("default-config-proxy", "codis-proxy", "config/proxy.toml"),
)

# Only the bare option forms are forbidden; the help texts still mention
# zookeeper / filesystem / consul as words inside their conclusion sentences.
LEGACY_COORDINATOR_TOKENS = ("--zookeeper", "--filesystem", "--consul", "--jodis")

LEGACY_OPTION_ENTRIES = (
    ("codis-admin", ["--filesystem=/tmp/x", "--dashboard-list"]),
    ("codis-dashboard", ["--filesystem=/tmp/x"]),
    ("codis-proxy", ["--zookeeper=127.0.0.1:2181", "-c", "/dev/null"]),
)

LEGACY_OPTION_TEXT = "no longer supported"

PLATFORM_BINARIES = (
    "codis-dashboard",
    "codis-proxy",
    "codis-admin",
    "codis-ha",
    "codis-fe",
    "codis-shake",
)
PLATFORM_FILES = ("dashboard.toml", "proxy.toml", "valkey.conf", "sentinel.conf")
PLATFORM_DIRS = ("assets",)

VALKEY_VERSION = vlib.VALKEY_VERSION

# Every server-side artifact must report the Valkey engine version; the tool
# names are asserted too so a leftover redis-* copy cannot pass silently.
VERSION_MARKERS = (
    ("codis-server", ("Valkey", "v={}".format(VALKEY_VERSION))),
    ("valkey-check-aof", ("valkey-check-aof", "v={}".format(VALKEY_VERSION))),
    ("valkey-cli", ("valkey-cli", VALKEY_VERSION)),
)

CASES = (
    "build-all",
    "binaries-version",
    "default-config-dashboard",
    "default-config-proxy",
    "help-no-legacy-coordinator",
    "legacy-option-rejected",
    "platform-no-redis-host",
    "gotest",
)


def build_parser():
    parser = argparse.ArgumentParser(
        description="Check the Codis build products and CLI contract; write Evidence JSON."
    )
    parser.add_argument("--repo", help="repository root (default: auto-detected)")
    parser.add_argument(
        "--output",
        help="evidence path (default: <repo>/.runtime/realmachine/build-contract-<run-id>.json)",
    )
    parser.add_argument(
        "--skip-build", action="store_true", help="do not run make build-all (reuse bin/)"
    )
    parser.add_argument(
        "--with-gotest", action="store_true", help="also run make gotest (slow, optional)"
    )
    parser.add_argument(
        "--skip-platform",
        action="store_true",
        help="skip the host build-no-redis-platform target",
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


def record(case, result, log_path):
    case.set(
        command=" ".join(result["command"]),
        cwd=result["cwd"],
        returncode=result["returncode"],
        duration_sec=result["duration_sec"],
        log=str(log_path),
    )
    return result


def first_line(text):
    for line in str(text or "").splitlines():
        if line.strip():
            return line.strip()
    return ""


def line_mismatches(actual_text, expected_text):
    """Compare two texts line by line with trailing whitespace stripped."""
    actual_lines = [line.rstrip() for line in str(actual_text).splitlines()]
    expected_lines = [line.rstrip() for line in str(expected_text).splitlines()]
    mismatches = []
    for index in range(max(len(actual_lines), len(expected_lines))):
        actual = actual_lines[index] if index < len(actual_lines) else None
        expected = expected_lines[index] if index < len(expected_lines) else None
        if actual != expected:
            mismatches.append({"line": index + 1, "actual": actual, "expected": expected})
    return mismatches, actual_lines, expected_lines


def mismatch_summary(mismatches, limit=5):
    shown = []
    for item in mismatches[:limit]:
        shown.append(
            "L{} expected={!r} actual={!r}".format(item["line"], item["expected"], item["actual"])
        )
    if len(mismatches) > limit:
        shown.append("... ({} differing line(s) in total)".format(len(mismatches)))
    return "; ".join(shown)


# ---------------------------------------------------------------------------
# cases
# ---------------------------------------------------------------------------


def case_build_all(evidence, repo, workdir, skip):
    with evidence.case("build-all", "make build-all") as case:
        log_path = workdir / "make-build-all.log"
        case.set(command="make build-all", log=str(log_path))
        if skip:
            case.skip("--skip-build")
        else:
            result = record(
                case,
                vlib.run(["make", "build-all"], cwd=repo, timeout=BUILD_TIMEOUT, check=False, log_path=log_path),
                log_path,
            )
            if result["returncode"] != 0:
                case.fail(
                    "make build-all exited {}: {}".format(
                        result["returncode"], (result["stderr"] or result["stdout"]).strip()[:1000]
                    )
                )
        version = vlib.read_text(repo / "bin" / "version").strip()
        case.set(version=version)
        case.step("bin/version", content=version.replace("\n", "; ") or "<missing>")


def case_binaries_version(evidence, repo, workdir):
    with evidence.case("binaries-version", "--version of every build product") as case:
        log_path = workdir / "binaries-version.log"
        case.set(command="bin/<binary> --version", log=str(log_path))
        missing = [name for name in VERSION_BINARIES if not (repo / "bin" / name).is_file()]
        case.set(missing=missing)
        if missing:
            case.fail(
                "missing binaries under {}: {} (run make build-all first)".format(
                    repo / "bin", ", ".join(missing)
                )
            )
            return
        first_lines = {}
        unsupported = []
        for name in VERSION_BINARIES:
            result = vlib.run(
                [repo / "bin" / name, "--version"],
                cwd=repo,
                timeout=CLI_TIMEOUT,
                check=False,
                log_path=log_path,
            )
            stdout = result["stdout"].strip()
            if result["returncode"] == 0 and stdout:
                first_lines[name] = stdout.splitlines()[0].strip()
                case.step("{} --version".format(name), first_line=first_lines[name])
                continue
            detail = first_line(result["stderr"]) or first_line(stdout) or "no output"
            unsupported.append(
                {
                    "binary": name,
                    "returncode": result["returncode"],
                    "detail": detail[:300],
                }
            )
            case.step(
                "{} has no usable --version".format(name),
                returncode=result["returncode"],
                detail=detail[:300],
            )
        case.set(first_lines=first_lines)
        case.set(unsupported_version_flag=unsupported)
        if not first_lines:
            case.fail("no binary supports --version")
            return
        problems = []
        for name, markers in VERSION_MARKERS:
            line = first_lines.get(name)
            if line is None:
                problems.append("{} --version did not work".format(name))
                continue
            missing = [marker for marker in markers if marker not in line]
            if missing:
                problems.append(
                    "{} is not Valkey {}: {!r} (missing {})".format(
                        name, VALKEY_VERSION, line, ", ".join(missing)
                    )
                )
            else:
                case.step("{} reports Valkey {}".format(name, VALKEY_VERSION), first_line=line)
        if problems:
            case.fail("; ".join(problems))


def case_default_config(evidence, repo, workdir, case_id, binary, config_relpath):
    with evidence.case(case_id, "{} --default-config matches {}".format(binary, config_relpath)) as case:
        log_path = workdir / "{}.log".format(case_id)
        config_path = repo / config_relpath
        case.set(
            command="bin/{} --default-config".format(binary),
            config=str(config_path),
            log=str(log_path),
        )
        result = record(
            case,
            vlib.run(
                [repo / "bin" / binary, "--default-config"],
                cwd=repo,
                timeout=CLI_TIMEOUT,
                check=False,
                log_path=log_path,
                truncate=False,
            ),
            log_path,
        )
        if result["returncode"] != 0:
            case.fail(
                "{} --default-config exited {}: {}".format(
                    binary, result["returncode"], (result["stderr"] or "").strip()[:1000]
                )
            )
            return
        if not config_path.is_file():
            case.blocked("{} is missing".format(config_path))
            return
        mismatches, actual_lines, expected_lines = line_mismatches(
            result["stdout"], vlib.read_text(config_path)
        )
        case.set(
            default_config_lines=len(actual_lines),
            tracked_lines=len(expected_lines),
            mismatch_count=len(mismatches),
        )
        if mismatches:
            case.set(first_mismatches=mismatches[:5])
            case.fail(
                "{} --default-config differs from {} on {} line(s): {}".format(
                    binary, config_relpath, len(mismatches), mismatch_summary(mismatches)
                )
            )
        else:
            case.step("line by line comparison is identical", lines=len(actual_lines))


def case_help_no_legacy(evidence, repo, workdir):
    with evidence.case(
        "help-no-legacy-coordinator",
        "--help of every component names no removed coordinator option",
    ) as case:
        log_path = workdir / "help.log"
        case.set(
            command="bin/<binary> --help",
            log=str(log_path),
            forbidden_tokens=list(LEGACY_COORDINATOR_TOKENS),
        )
        forms = {}
        hits = {}
        for name in HELP_BINARIES:
            binary = repo / "bin" / name
            if not binary.is_file():
                case.fail("missing binary: {}".format(binary))
                return
            result = vlib.run(
                [binary, "--help"], cwd=repo, timeout=CLI_TIMEOUT, check=False, log_path=log_path, truncate=False
            )
            combined = result["stdout"] + result["stderr"]
            forms[name] = {
                "returncode": result["returncode"],
                "stdout_bytes": len(result["stdout"]),
                "stderr_bytes": len(result["stderr"]),
            }
            if not combined.strip():
                case.fail("{} --help produced no output".format(name))
                return
            found = [token for token in LEGACY_COORDINATOR_TOKENS if token in combined]
            if found:
                hits[name] = found
                sample = [
                    line.strip()
                    for line in combined.splitlines()
                    if any(token in line for token in found)
                ][:3]
                case.step("{} --help still names removed options".format(name), tokens=found, sample=sample)
            else:
                case.step(
                    "{} --help is clean".format(name),
                    returncode=result["returncode"],
                    stream="stdout" if result["stdout"] else "stderr",
                )
        case.set(help_forms=forms)
        case.set(legacy_token_hits=hits)
        if hits:
            case.fail(
                "removed coordinator options are still documented: {}".format(
                    "; ".join("{}: {}".format(name, ", ".join(tokens)) for name, tokens in sorted(hits.items()))
                )
            )


def case_legacy_option_rejected(evidence, repo, workdir):
    with evidence.case(
        "legacy-option-rejected", "removed coordinator options are rejected at parse time"
    ) as case:
        log_path = workdir / "legacy-option-rejected.log"
        case.set(log=str(log_path), expected_text=LEGACY_OPTION_TEXT)
        results = {}
        for name, flags in LEGACY_OPTION_ENTRIES:
            binary = repo / "bin" / name
            command = "bin/{} {}".format(name, " ".join(flags))
            if not binary.is_file():
                case.fail("missing binary: {}".format(binary))
                return
            result = vlib.run(
                [binary] + flags, cwd=repo, timeout=CLI_TIMEOUT, check=False, log_path=log_path
            )
            combined = result["stdout"] + result["stderr"]
            text_line = ""
            for line in combined.splitlines():
                if LEGACY_OPTION_TEXT in line:
                    text_line = line.strip()
                    break
            results[command] = {
                "returncode": result["returncode"],
                "text": text_line[:300],
                "stream": "stdout" if result["stdout"] else "stderr",
            }
            case.step(
                command,
                returncode=result["returncode"],
                matched=bool(text_line),
                text=text_line[:200],
            )
        case.set(entries=results)
        problems = []
        for command, entry in sorted(results.items()):
            if entry["returncode"] == 0:
                problems.append("{} exited 0".format(command))
            elif not entry["text"]:
                problems.append("{} does not mention {!r}".format(command, LEGACY_OPTION_TEXT))
        if problems:
            case.fail("; ".join(problems))


def case_platform_no_redis(evidence, repo, workdir, skip):
    with evidence.case(
        "platform-no-redis-host", "make build-no-redis-platform for the host GOOS/GOARCH"
    ) as case:
        log_path = workdir / "make-build-no-redis-platform.log"
        case.set(log=str(log_path))
        if skip:
            case.skip("--skip-platform")
            return
        go = shutil.which("go")
        case.set(go=go)
        if not go:
            case.blocked("go toolchain not found on PATH")
            return
        probe = vlib.run([go, "env", "GOOS", "GOARCH"], cwd=repo, timeout=CLI_TIMEOUT, check=False)
        parts = probe["stdout"].split()
        if probe["returncode"] != 0 or len(parts) < 2:
            case.fail(
                "go env GOOS GOARCH failed: {} {}".format(
                    probe["returncode"], (probe["stderr"] or probe["stdout"]).strip()[:500]
                )
            )
            return
        target_os, target_arch = parts[0], parts[1]
        target_dir = repo / "bin" / "{}-{}-no-redis".format(target_os, target_arch)
        case.set(target_os=target_os, target_arch=target_arch, target_dir=str(target_dir))
        result = record(
            case,
            vlib.run(
                [
                    "make",
                    "build-no-redis-platform",
                    "TARGET_OS={}".format(target_os),
                    "TARGET_ARCH={}".format(target_arch),
                ],
                cwd=repo,
                timeout=PLATFORM_TIMEOUT,
                check=False,
                log_path=log_path,
            ),
            log_path,
        )
        if result["returncode"] != 0:
            case.fail(
                "make build-no-redis-platform exited {}: {}".format(
                    result["returncode"], (result["stderr"] or result["stdout"]).strip()[:1000]
                )
            )
            return
        if not target_dir.is_dir():
            case.fail("{} was not created".format(target_dir))
            return
        listing = sorted(
            "{}/".format(entry.name) if entry.is_dir() else entry.name
            for entry in target_dir.iterdir()
        )
        case.set(target_listing=listing)
        missing = [
            name
            for name in PLATFORM_BINARIES
            if not (target_dir / name).is_file()
        ] + [name for name in PLATFORM_DIRS if not (target_dir / name).is_dir()] + [
            name for name in PLATFORM_FILES if not (target_dir / name).is_file()
        ]
        if missing:
            case.set(missing=missing)
            case.fail(
                "{} is incomplete, missing: {}; present: {}".format(
                    target_dir, ", ".join(missing), ", ".join(listing)
                )
            )
            return
        case.step("no-redis platform bundle is complete", files=len(listing))
        file_result = vlib.run(
            ["file", target_dir / "codis-dashboard"],
            cwd=repo,
            timeout=CLI_TIMEOUT,
            check=False,
            log_path=log_path,
        )
        case.set(
            file_command="file {}".format(target_dir / "codis-dashboard"),
            file_returncode=file_result["returncode"],
            file_type=file_result["stdout"].strip()[:500],
        )
        case.step("codis-dashboard artifact type", type=first_line(file_result["stdout"]))


def case_gotest(evidence, repo, workdir, with_gotest):
    with evidence.case("gotest", "make gotest (optional)") as case:
        log_path = workdir / "make-gotest.log"
        case.set(command="make gotest", log=str(log_path))
        if not with_gotest:
            case.skip("--with-gotest not given")
            return
        if not shutil.which("go"):
            case.blocked("go toolchain not found on PATH")
            return
        result = record(
            case,
            vlib.run(["make", "gotest"], cwd=repo, timeout=GOTEST_TIMEOUT, check=False, log_path=log_path),
            log_path,
        )
        if result["returncode"] != 0:
            case.fail(
                "make gotest exited {}: {}".format(
                    result["returncode"], (result["stderr"] or result["stdout"]).strip()[:1000]
                )
            )


def final_exit_code(evidence):
    """Exit code of the run, ignoring skips caused by a selection flag.

    Every skip in this script comes from an explicit operator flag
    (``--skip-build``, ``--skip-platform``, ``--skip`` or the opt-in
    ``--with-gotest``), so a green smoke run must not report exit 2 the way
    vlib's default "any skipped case -> 2" rule would. Failed or blocked cases
    keep their usual (non-zero) exit code.
    """
    states = [case.status for case in evidence.cases]
    if any(state == "failed" for state in states) or any(state == "blocked" for state in states):
        return evidence.exit_code()
    skipped = [case.id for case in evidence.cases if case.status == "skipped"]
    if skipped:
        evidence.status = "passed"
        evidence.note(
            "case(s) skipped by a selection flag, not a failure: {}".format(", ".join(skipped))
        )
    return 0


def main(argv=None):
    parser = build_parser()
    args = parser.parse_args(argv)
    try:
        selected = resolve_selection(args.only, args.skip)
    except ValueError as err:
        parser.error(str(err))
    repo = vlib.find_repo(args.repo)
    run_id = vlib.new_run_id()
    output = (
        Path(args.output).expanduser().resolve()
        if args.output
        else repo / ".runtime" / "realmachine" / "build-contract-{}.json".format(run_id)
    )
    workdir = repo / ".runtime" / "realmachine" / "build-contract-{}".format(run_id)

    evidence = vlib.Evidence(
        script="scripts/validation/build/run_build_contract.py",
        feature=FEATURE,
        scope=SCOPE,
    )
    evidence.attach_repo(repo)
    evidence.note("bin/version: {}".format(vlib.read_text(repo / "bin" / "version").strip().replace("\n", "; ") or "<missing>"))
    evidence.note("log directory: {}".format(workdir))
    evidence.note("selected cases: {}".format(", ".join(selected)))
    evidence.note(
        "make targets executed by this script rewrite bin/ (gitignored); make build-no-redis-platform "
        "also regenerates config/dashboard.toml and config/proxy.toml from --default-config, which the "
        "default-config cases require to stay identical to the tracked files"
    )

    def run_all():
        workdir.mkdir(parents=True, exist_ok=True)
        if "build-all" in selected:
            case_build_all(evidence, repo, workdir, args.skip_build)
        if "binaries-version" in selected:
            case_binaries_version(evidence, repo, workdir)
        for case_id, binary, config_relpath in DEFAULT_CONFIG_CASES:
            if case_id in selected:
                case_default_config(evidence, repo, workdir, case_id, binary, config_relpath)
        if "help-no-legacy-coordinator" in selected:
            case_help_no_legacy(evidence, repo, workdir)
        if "legacy-option-rejected" in selected:
            case_legacy_option_rejected(evidence, repo, workdir)
        if "platform-no-redis-host" in selected:
            case_platform_no_redis(evidence, repo, workdir, args.skip_platform)
        if "gotest" in selected:
            case_gotest(evidence, repo, workdir, args.with_gotest)
        return final_exit_code(evidence)

    return vlib.main_guard(evidence, run_all, output)


if __name__ == "__main__":
    sys.exit(main())
