#!/usr/bin/env python3
"""Shared helpers for the Codis real-machine validation scripts.

Pure standard library, Python 3.10 compatible, runs on Linux (Ubuntu 22.04)
targets and on macOS developer laptops.

This module is imported by the scripts under ``scripts/validation/``; it is not
meant to be executed directly.
"""

import contextlib
import datetime
import hashlib
import json
import os
import platform
import re
import shutil
import signal
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

TRUNCATE_LIMIT = 4000
VALKEY_VERSION = "9.2.1"
GATE_ARTIFACTS = ("bin/codis-server", "bin/valkey-cli", "bin/valkey-benchmark", "config/valkey.conf")


class ValidationError(Exception):
    """Raised when a validation step cannot continue."""


class RedisError(Exception):
    """Error reply ("-ERR ...") returned by a RESP server."""


# ---------------------------------------------------------------------------
# logging / time
# ---------------------------------------------------------------------------


def utc_now():
    """Return an ISO-8601 UTC timestamp such as ``2026-11-24T12:00:00Z``."""
    return (
        datetime.datetime.now(datetime.timezone.utc)
        .replace(microsecond=0)
        .isoformat()
        .replace("+00:00", "Z")
    )


def new_run_id():
    """Return a sortable run id such as ``20261124T120000Z``."""
    return datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%SZ")


def log(msg):
    """Write a timestamped line to stderr."""
    sys.stderr.write("[{}] {}\n".format(utc_now(), msg))
    sys.stderr.flush()


# ---------------------------------------------------------------------------
# repository / host metadata
# ---------------------------------------------------------------------------


def find_repo(explicit=None):
    """Locate the repository root.

    ``explicit`` wins; otherwise walk up from this file looking for a ``go.mod``
    declaring ``module github.com/CodisLabs/codis``.
    """
    if explicit:
        root = Path(explicit).expanduser().resolve()
        if not (root / "go.mod").is_file():
            raise ValidationError("no go.mod under --repo path: {}".format(root))
        return root

    here = Path(__file__).resolve()
    for candidate in [here] + list(here.parents):
        go_mod = candidate / "go.mod"
        if not go_mod.is_file():
            continue
        try:
            head = go_mod.read_text(encoding="utf-8", errors="replace")
        except OSError:
            continue
        if "module github.com/CodisLabs/codis" in head:
            return candidate
    raise ValidationError(
        "cannot locate the Codis repository root (no go.mod with "
        "'module github.com/CodisLabs/codis' above {})".format(here)
    )


def _git(repo, *args, timeout=30):
    proc = subprocess.run(
        ["git"] + [str(a) for a in args],
        cwd=str(repo),
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        timeout=timeout,
    )
    if proc.returncode != 0:
        raise ValidationError(
            "git {} failed: {}".format(
                " ".join(str(a) for a in args),
                proc.stderr.decode("utf-8", "replace").strip(),
            )
        )
    return proc.stdout.decode("utf-8", "replace")


def git_head(repo):
    """Return ``{"commit", "branch", "dirty", "dirty_files"}`` for ``repo``."""
    repo = Path(repo)
    try:
        commit = _git(repo, "rev-parse", "HEAD").strip()
        branch = _git(repo, "rev-parse", "--abbrev-ref", "HEAD").strip()
        porcelain = _git(repo, "status", "--porcelain")
    except (ValidationError, OSError, subprocess.SubprocessError) as err:
        return {
            "commit": None,
            "branch": None,
            "dirty": None,
            "dirty_files": [],
            "error": str(err),
        }
    dirty_files = [line for line in porcelain.splitlines() if line.strip()]
    return {
        "commit": commit,
        "branch": branch,
        "dirty": bool(dirty_files),
        "dirty_files": dirty_files[:20],
    }


def host_summary():
    """Return a small host descriptor used in every evidence file."""
    return {
        "platform": platform.platform(),
        "machine": platform.machine(),
        "python": sys.version.split()[0],
    }


# ---------------------------------------------------------------------------
# process execution
# ---------------------------------------------------------------------------


def _truncate(value):
    if value is None:
        return ""
    text = str(value)
    if len(text) <= TRUNCATE_LIMIT:
        return text
    return text[:TRUNCATE_LIMIT] + "\n...[truncated]"


def run(args, cwd=None, timeout=120, check=True, env=None, log_path=None, truncate=True):
    """Run a command and return a structured result dict.

    ``stdout``/``stderr`` are truncated to 4000 characters in the returned
    dict; ``log_path`` receives the full merged output when given. Pass
    ``truncate=False`` when the caller needs to parse the complete output
    (large JSON payloads such as ``--slots-status`` or ``npm audit --json``).
    """
    command = [str(a) for a in args]
    cwd_str = str(cwd) if cwd is not None else None
    child_env = None
    if env:
        child_env = dict(os.environ)
        child_env.update({str(k): str(v) for k, v in env.items()})

    started = time.monotonic()
    stdout = ""
    stderr = ""
    returncode = None
    timed_out = False
    try:
        proc = subprocess.run(
            command,
            cwd=cwd_str,
            env=child_env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=timeout,
        )
        returncode = proc.returncode
        stdout = proc.stdout.decode("utf-8", "replace")
        stderr = proc.stderr.decode("utf-8", "replace")
    except subprocess.TimeoutExpired as err:
        timed_out = True
        returncode = -1
        stdout = _decode(err.stdout)
        stderr = _decode(err.stderr) + "\n[timeout after {}s, command killed]".format(timeout)
    except FileNotFoundError as err:
        returncode = -1
        stderr = "command not found: {}".format(err)
    except OSError as err:
        returncode = -1
        stderr = "failed to start command: {}".format(err)

    duration = time.monotonic() - started
    result = {
        "command": command,
        "cwd": cwd_str,
        "returncode": returncode,
        "stdout": _truncate(stdout) if truncate else stdout,
        "stderr": _truncate(stderr) if truncate else stderr,
        "duration_sec": round(duration, 3),
        "timed_out": timed_out,
    }

    if log_path:
        target = Path(log_path)
        target.parent.mkdir(parents=True, exist_ok=True)
        with target.open("a", encoding="utf-8") as handle:
            handle.write("$ {}\n".format(" ".join(command)))
            if stdout:
                handle.write(stdout)
                if not stdout.endswith("\n"):
                    handle.write("\n")
            if stderr:
                handle.write(stderr)
                if not stderr.endswith("\n"):
                    handle.write("\n")
            handle.write("[exit {} in {:.1f}s]\n".format(returncode, duration))

    if check and returncode != 0:
        raise ValidationError(json.dumps(result, indent=2, sort_keys=True))
    return result


def _decode(value):
    if value is None:
        return ""
    if isinstance(value, bytes):
        return value.decode("utf-8", "replace")
    return str(value)


def read_text(path, limit=None):
    """Read a text file, returning "" when it is missing."""
    try:
        text = Path(path).read_text(encoding="utf-8", errors="replace")
    except OSError:
        return ""
    if limit is not None and len(text) > limit:
        return text[:limit] + "...[truncated]"
    return text


def sha256_file(path):
    """Return the sha256 hex digest of a file, or None when unreadable."""
    digest = hashlib.sha256()
    try:
        with Path(path).open("rb") as handle:
            for chunk in iter(lambda: handle.read(1024 * 1024), b""):
                digest.update(chunk)
    except OSError:
        return None
    return digest.hexdigest()


def require_valkey_server(binary):
    """启动前拒绝指向其他程序的软链接和旧工作区的同名服务端。"""
    binary = Path(binary).resolve()
    if binary.name not in ("codis-server", "valkey-server"):
        raise ValidationError("unexpected server executable: {}".format(binary))
    version = run([binary, "--version"], timeout=5)["stdout"].split()
    if version[:3] != ["Valkey", "server", "v=" + VALKEY_VERSION]:
        raise ValidationError("expected Valkey {}, run make codis-server".format(VALKEY_VERSION))
    return binary


def require_binaries(bin_dir, names):
    """Raise ValidationError listing every missing binary."""
    bin_dir = Path(bin_dir)
    missing = [name for name in names if not (bin_dir / name).is_file()]
    if missing:
        raise ValidationError(
            "missing binaries under {}: {}".format(bin_dir, ", ".join(missing))
        )
    if "codis-server" in names:
        require_valkey_server(bin_dir / "codis-server")
    return [bin_dir / name for name in names]


# ---------------------------------------------------------------------------
# networking helpers
# ---------------------------------------------------------------------------


def split_addr(addr):
    """Split ``host:port`` / ``[v6]:port`` / integer into ``(host, port)``."""
    if isinstance(addr, int):
        return "127.0.0.1", addr
    text = str(addr).strip()
    if text.isdigit():
        return "127.0.0.1", int(text)
    if text.startswith("["):
        host, _, port = text[1:].partition("]:")
        return host, int(port)
    host, _, port = text.rpartition(":")
    if not host:
        return "127.0.0.1", int(port)
    return host, int(port)


def connect_addr(addr):
    """Return a client address for ``addr``; wildcard binds become loopback.

    ``0.0.0.0:port`` / ``::`` are listener addresses, not usable as connect
    targets on every platform, so callers that talk to a dashboard or proxy
    admin listener pass the recorded address through this helper first.
    """
    host, port = split_addr(addr)
    if host in ("0.0.0.0", "::", "[::]"):
        host = "127.0.0.1"
    if ":" in host:
        return "[{}]:{}".format(host, port)
    return "{}:{}".format(host, port)


def free_port():
    """Reserve and release a loopback port, returning the number."""
    last_error = None
    for _ in range(20):
        sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        try:
            sock.bind(("127.0.0.1", 0))
            return sock.getsockname()[1]
        except OSError as err:
            last_error = err
        finally:
            sock.close()
    raise ValidationError("cannot allocate a free port: {}".format(last_error))


def port_is_open(port, host="127.0.0.1", timeout=0.5):
    try:
        with socket.create_connection((host, int(port)), timeout=timeout):
            return True
    except OSError:
        return False


def wait_tcp(addr, timeout=20):
    """Wait until a TCP connect to ``addr`` succeeds."""
    host, port = split_addr(addr)
    deadline = time.time() + timeout
    last_error = None
    while time.time() < deadline:
        try:
            with socket.create_connection((host, port), timeout=0.5):
                return True
        except OSError as err:
            last_error = err
            time.sleep(0.2)
    raise ValidationError(
        "tcp {}:{} did not open within {}s: {}".format(host, port, timeout, last_error)
    )


def wait_port_closed(port, host="127.0.0.1", timeout=10):
    """Wait until nothing listens on ``port``; True when released."""
    deadline = time.time() + timeout
    while time.time() < deadline:
        if not port_is_open(port, host=host):
            return True
        time.sleep(0.2)
    return not port_is_open(port, host=host)


def wait_http_ok(url, timeout=30):
    """Wait until a GET on ``url`` answers with a status below 400."""
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            status, _body, _headers = http_raw("GET", url, timeout=5)
            if status < 400:
                return status
            last = "http {}".format(status)
        except Exception as err:  # connection refused while starting up
            last = str(err)
        time.sleep(0.3)
    raise ValidationError("{} did not answer within {}s: {}".format(url, timeout, last))


# ---------------------------------------------------------------------------
# minimal RESP2 client
# ---------------------------------------------------------------------------


class Resp(object):
    """Tiny blocking RESP2 client.

    Supports ``+`` (simple string), ``-`` (error), ``:`` (integer), ``$`` (bulk
    string) and ``*`` (array). Used for QPS bursts and ACL probes so that the
    hot loop never forks ``valkey-cli``.
    """

    def __init__(self, host, port, timeout=5):
        self.host = host
        self.port = int(port)
        self.timeout = timeout
        self.sock = socket.create_connection((self.host, self.port), timeout=timeout)
        self.sock.settimeout(timeout)
        self._file = self.sock.makefile("rb")

    # -- context manager ----------------------------------------------------
    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc_value, traceback):
        self.close()
        return False

    def close(self):
        try:
            self._file.close()
        except OSError:
            pass
        try:
            self.sock.close()
        except OSError:
            pass

    # -- protocol -----------------------------------------------------------
    def cmd(self, *args):
        """Send one command and return the decoded reply."""
        payload = ["*{}".format(len(args)).encode("utf-8")]
        for arg in args:
            raw = arg if isinstance(arg, bytes) else str(arg).encode("utf-8")
            payload.append("${}".format(len(raw)).encode("utf-8"))
            payload.append(raw)
        self.sock.sendall(b"\r\n".join(payload) + b"\r\n")
        return self._read_reply()

    def _read_reply(self):
        line = self._readline()
        kind = line[0:1]
        body = line[1:]
        if kind == b"+":
            return body.decode("utf-8", "replace")
        if kind == b"-":
            raise RedisError(body.decode("utf-8", "replace"))
        if kind == b":":
            return int(body)
        if kind == b"$":
            length = int(body)
            if length < 0:
                return None
            data = self._read_exact(length + 2)
            return data[:-2].decode("utf-8", "replace")
        if kind == b"*":
            count = int(body)
            if count < 0:
                return None
            return [self._read_reply() for _ in range(count)]
        if kind == b"_":
            return None
        raise RedisError("unsupported RESP reply: {!r}".format(line[:32]))

    def _readline(self):
        line = self._file.readline()
        if not line:
            raise RedisError("connection closed by server")
        return line.rstrip(b"\r\n")

    def _read_exact(self, size):
        chunks = []
        remaining = size
        while remaining > 0:
            chunk = self._file.read(remaining)
            if not chunk:
                raise RedisError("connection closed by server")
            chunks.append(chunk)
            remaining -= len(chunk)
        return b"".join(chunks)


class CliOutput(str):
    """``valkey-cli`` stdout that still carries the process result.

    It is a ``str`` so callers can compare/``.strip()`` it directly, while
    ``.returncode``/``.stderr``/``.result`` expose the underlying ``run()``
    metadata for readiness polling with ``check=False``.
    """

    def __new__(cls, text, result=None):
        obj = str.__new__(cls, text)
        obj.result = result or {}
        obj.returncode = obj.result.get("returncode")
        obj.stderr = obj.result.get("stderr", "")
        return obj


def redis_cli(bin_dir, addr, *args, db=None, user=None, password=None, timeout=15, check=True):
    """Invoke ``<repo>/bin/valkey-cli`` and return its stdout as ``CliOutput``."""
    bin_dir = Path(bin_dir)
    host, port = split_addr(addr)
    command = [str(bin_dir / "valkey-cli"), "-h", host, "-p", str(port), "--raw"]
    if user is not None or password is not None:
        command.append("--no-auth-warning")
        if user is not None:
            command.extend(["--user", str(user)])
        if password is not None:
            command.extend(["--pass", str(password)])
    if db is not None:
        command.extend(["-n", str(db)])
    command.extend(str(a) for a in args)
    result = run(command, cwd=bin_dir.parent, timeout=timeout, check=check)
    return CliOutput(result["stdout"], result)


# ---------------------------------------------------------------------------
# HTTP helpers
# ---------------------------------------------------------------------------


def _http_open(method, url, body=None, headers=None, timeout=15):
    request = urllib.request.Request(url, data=body, method=method.upper())
    for key, value in (headers or {}).items():
        request.add_header(key, value)
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            return response.getcode(), response.read(), dict(response.headers)
    except urllib.error.HTTPError as err:
        payload = b""
        try:
            payload = err.read()
        except Exception:
            payload = b""
        return err.code, payload, dict(err.headers or {})
    except urllib.error.URLError as err:
        raise ValidationError("{} {} failed: {}".format(method, url, err))


def http_json(method, url, body=None, headers=None, timeout=15):
    """Perform an HTTP call and return ``(status, data)``.

    ``body`` given as dict/list is JSON encoded and gets a
    ``Content-Type: application/json`` header. Non-2xx statuses are returned,
    never raised, because this project reports errors as HTTP 800.
    """
    hdrs = dict(headers or {})
    payload = None
    if body is not None:
        if isinstance(body, (dict, list)):
            payload = json.dumps(body).encode("utf-8")
            hdrs.setdefault("Content-Type", "application/json")
        elif isinstance(body, bytes):
            payload = body
        else:
            payload = str(body).encode("utf-8")
    status, raw, _headers = _http_open(method, url, payload, hdrs, timeout)
    text = raw.decode("utf-8", "replace")
    if not text.strip():
        return status, None
    try:
        return status, json.loads(text)
    except ValueError:
        return status, text


def http_raw(method, url, headers=None, timeout=15):
    """Perform an HTTP call and return ``(status, body_bytes, headers_dict)``."""
    return _http_open(method, url, None, dict(headers or {}), timeout)


# ---------------------------------------------------------------------------
# cluster helpers
# ---------------------------------------------------------------------------


def xauth_for(product):
    """Return the dashboard xauth token for a product name."""
    return hashlib.sha256("Codis-XAuth-[{}]".format(product).encode("utf-8")).hexdigest()[:32]


def load_cluster(path):
    """Read a cluster.json file."""
    target = Path(path)
    if not target.is_file():
        raise ValidationError("cluster file not found: {}".format(target))
    try:
        data = json.loads(target.read_text(encoding="utf-8"))
    except ValueError as err:
        raise ValidationError("cluster file {} is not valid JSON: {}".format(target, err))
    if not isinstance(data, dict):
        raise ValidationError("cluster file {} must contain a JSON object".format(target))
    return data


def save_cluster(obj, path):
    """Write a JSON document (cluster.json / cleanup.json / env.json)."""
    target = Path(path)
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(json.dumps(obj, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    return target


# ---------------------------------------------------------------------------
# managed child processes
# ---------------------------------------------------------------------------


class ManagedProcess(object):
    """A long-running child (codis-server/dashboard/proxy/fe) with a log file.

    stdout/stderr are merged into ``log_path`` (never a pipe, so the child can
    never block on a full pipe buffer).
    """

    def __init__(self, name, args, cwd, log_path):
        self.name = name
        self.args = [str(a) for a in args]
        self.cwd = str(cwd)
        self.log_path = Path(log_path)
        self.proc = None
        self._log_file = None

    def start(self):
        if Path(self.args[0]).name == "codis-server":
            self.args[0] = str(require_valkey_server(Path(self.cwd) / self.args[0]))
        self.log_path.parent.mkdir(parents=True, exist_ok=True)
        self._log_file = self.log_path.open("ab")
        self._log_file.write(
            "# {} start {} (cwd={})\n".format(utc_now(), " ".join(self.args), self.cwd).encode(
                "utf-8"
            )
        )
        self._log_file.flush()
        self.proc = subprocess.Popen(
            self.args,
            cwd=self.cwd,
            stdin=subprocess.DEVNULL,
            stdout=self._log_file,
            stderr=subprocess.STDOUT,
        )
        return self

    @property
    def pid(self):
        return self.proc.pid if self.proc is not None else None

    def is_running(self):
        return self.proc is not None and self.proc.poll() is None

    def stop(self, timeout=5):
        """terminate -> wait ``timeout`` -> kill -> wait ``timeout``."""
        status = "not_running"
        error = None
        pid = self.pid
        if self.proc is not None and self.proc.poll() is None:
            try:
                self.proc.terminate()
            except OSError as err:
                error = str(err)
            try:
                self.proc.wait(timeout=timeout)
                status = "stopped"
            except subprocess.TimeoutExpired:
                try:
                    self.proc.kill()
                    self.proc.wait(timeout=timeout)
                    status = "stopped"
                except (OSError, subprocess.TimeoutExpired) as err:
                    status = "kill_failed"
                    error = str(err)
        if self._log_file is not None:
            try:
                self._log_file.flush()
                self._log_file.close()
            except OSError:
                pass
            self._log_file = None
        result = {"name": self.name, "pid": pid, "status": status, "log": str(self.log_path)}
        if error:
            result["error"] = error
        return result


def read_pidfile(path):
    """Return the pid stored in a pidfile, or None."""
    try:
        text = Path(path).read_text(encoding="utf-8", errors="replace").strip()
    except OSError:
        return None
    if not text:
        return None
    try:
        return int(text.split()[0])
    except (ValueError, IndexError):
        return None


def _ps_command(pid):
    try:
        proc = subprocess.run(
            ["ps", "-o", "command=", "-p", str(pid)],
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            timeout=10,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if proc.returncode != 0:
        return None
    text = proc.stdout.decode("utf-8", "replace").strip()
    return text or None


def _pid_alive(pid):
    """True while ``pid`` names a live process (a zombie counts as dead)."""
    try:
        os.kill(int(pid), 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    except OSError:
        return False
    try:
        proc = subprocess.run(
            ["ps", "-o", "stat=", "-p", str(pid)],
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            timeout=10,
        )
        state = proc.stdout.decode("utf-8", "replace").strip()
        if state.startswith("Z"):
            return False
    except (OSError, subprocess.SubprocessError):
        pass
    return True


def _wait_pid_gone(pid, timeout):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if not _pid_alive(pid):
            return True
        time.sleep(0.1)
    return not _pid_alive(pid)


def stop_pid(pid, name, expect_substring=None, timeout=5):
    """Stop a pid that this script did not start.

    ``expect_substring`` guards against pid reuse: the command line reported by
    ``ps -o command= -p <pid>`` must contain the substring. A list/tuple is
    accepted and matches when any element is contained.
    """
    result = {"name": name, "pid": pid, "status": "not_running"}
    if not pid:
        return result
    try:
        pid = int(pid)
    except (TypeError, ValueError):
        result["status"] = "not_running"
        result["error"] = "invalid pid {!r}".format(pid)
        return result
    command = _ps_command(pid)
    if command is None:
        return result
    if "<defunct>" in command:
        # A zombie has already exited; its parent simply has not waited for it.
        result["status"] = "not_running"
        result["command"] = command
        return result
    if expect_substring:
        wanted = (
            [expect_substring]
            if isinstance(expect_substring, str)
            else [str(item) for item in expect_substring]
        )
        wanted = [item for item in wanted if item]
        if wanted and not any(item in command for item in wanted):
            result["status"] = "skipped_unexpected_command"
            result["command"] = command
            return result
    result["command"] = command
    try:
        os.kill(pid, signal.SIGTERM)
    except ProcessLookupError:
        result["status"] = "not_running"
        return result
    except OSError as err:
        result["status"] = "kill_failed"
        result["error"] = str(err)
        return result
    if _wait_pid_gone(pid, timeout):
        result["status"] = "stopped"
        return result
    try:
        os.kill(pid, signal.SIGKILL)
    except ProcessLookupError:
        result["status"] = "stopped"
        return result
    except OSError as err:
        result["status"] = "kill_failed"
        result["error"] = str(err)
        return result
    if _wait_pid_gone(pid, timeout):
        result["status"] = "stopped"
    else:
        result["status"] = "kill_failed"
        result["error"] = "process survived SIGKILL"
    return result


# ---------------------------------------------------------------------------
# evidence collection
# ---------------------------------------------------------------------------


def _error_text(err):
    if isinstance(err, BaseException):
        return "{}: {}".format(type(err).__name__, err)
    return str(err)


class Case(object):
    """One gate case inside an :class:`Evidence` document."""

    def __init__(self, case_id, title):
        self.id = case_id
        self.title = title
        self.status = "running"
        self.started_at = utc_now()
        self._started = time.monotonic()
        self.steps = []
        self.error = None
        self.reason = None
        self.data = {}

    def step(self, message, **data):
        entry = {"at": utc_now(), "message": str(message)}
        if data:
            entry["data"] = data
        self.steps.append(entry)
        log("  . {}: {}".format(self.id, message))
        return self

    def set(self, **data):
        self.data.update(data)
        return self

    def fail(self, err):
        self.status = "failed"
        self.error = _error_text(err)
        log("  x {} FAILED: {}".format(self.id, self.error))
        return self

    def blocked(self, reason):
        self.status = "blocked"
        self.reason = str(reason)
        log("  ! {} BLOCKED: {}".format(self.id, self.reason))
        return self

    def skip(self, reason):
        self.status = "skipped"
        self.reason = str(reason)
        log("  - {} SKIPPED: {}".format(self.id, self.reason))
        return self

    def to_dict(self):
        return {
            "id": self.id,
            "title": self.title,
            "status": self.status,
            "started_at": self.started_at,
            "duration_sec": round(time.monotonic() - self._started, 3),
            "steps": self.steps,
            "data": self.data,
            "error": self.error,
            "reason": self.reason,
        }


class Evidence(object):
    """A feature evidence document made of independent cases."""

    def __init__(self, script, feature, scope, cluster_path=None):
        self.script = script
        self.feature = feature
        self.scope = scope
        self.cluster_path = str(cluster_path) if cluster_path else None
        self.generated_at = utc_now()
        self.host = host_summary()
        self.head = None
        self.cases = []
        self.error = None
        self.notes = []
        self._forced_status = None

    # -- status -------------------------------------------------------------
    @property
    def status(self):
        if self._forced_status:
            return self._forced_status
        states = [case.status for case in self.cases]
        if "failed" in states:
            return "failed"
        if "blocked" in states:
            return "blocked"
        if "skipped" in states:
            return "skipped"
        return "passed"

    @status.setter
    def status(self, value):
        self._forced_status = value

    def exit_code(self):
        status = self.status
        if status == "passed":
            return 0
        if status == "failed":
            return 1
        return 2

    # -- cases --------------------------------------------------------------
    @contextlib.contextmanager
    def case(self, case_id, title):
        entry = Case(case_id, title)
        self.cases.append(entry)
        log("== case {}: {}".format(case_id, title))
        try:
            yield entry
        except Exception as err:  # a failing case must not abort the gate
            if entry.status == "running":
                entry.fail(err)
            else:
                entry.step("exception after terminal status", error=_error_text(err))
        finally:
            if entry.status == "running":
                entry.status = "passed"
                log("  + {} passed".format(case_id))

    def note(self, message):
        self.notes.append(str(message))
        log("note: {}".format(message))
        return self

    def attach_repo(self, repo):
        self.head = git_head(repo)
        return self

    # -- serialisation ------------------------------------------------------
    def to_dict(self):
        return {
            "script": self.script,
            "feature": self.feature,
            "scope": self.scope,
            "cluster": self.cluster_path,
            "generated_at": self.generated_at,
            "host": self.host,
            "head": self.head,
            "status": self.status,
            "error": self.error,
            "notes": self.notes,
            "cases": [case.to_dict() for case in self.cases],
        }

    def write(self, path):
        return save_cluster(self.to_dict(), path)


def main_guard(evidence, fn, output_path=None):
    """Run ``fn`` and guarantee that evidence lands on disk.

    ``KeyboardInterrupt`` and any uncaught exception are recorded as
    ``status=failed`` with the error text; the returned exit code is then 1.
    """
    code = None
    try:
        code = fn()
    except KeyboardInterrupt:
        evidence.status = "failed"
        evidence.error = "interrupted (KeyboardInterrupt)"
        log(evidence.error)
        code = 1
    except BaseException as err:  # noqa: BLE001 - evidence must always be written
        evidence.status = "failed"
        evidence.error = "uncaught {}: {}".format(type(err).__name__, err)
        log(evidence.error)
        code = 1
    if code is None:
        code = evidence.exit_code()
    if output_path:
        try:
            evidence.write(output_path)
            log("evidence written to {}".format(output_path))
        except Exception as err:  # noqa: BLE001
            log("failed to write evidence to {}: {}".format(output_path, err))
            if code == 0:
                code = 1
    return code


# ---------------------------------------------------------------------------
# etcd 3.7 (the only coordinator of the current line)
# ---------------------------------------------------------------------------

ETCD_PRODUCT_PREFIX = "/codis3"


def _endpoints_text(value):
    """Normalise an endpoint list / comma separated string into one CSV string."""
    if isinstance(value, (list, tuple)):
        items = [str(item).strip() for item in value]
    else:
        items = [item.strip() for item in str(value).split(",")]
    return ",".join(item for item in items if item)


def find_etcd_binary(explicit=None, repo=None, name="etcd"):
    """Locate the ``etcd`` / ``etcdctl`` binary.

    Order: ``explicit`` (a file or a directory holding the binary), the
    ``ETCD_BIN`` environment variable, ``PATH``, then
    ``<repo>/.runtime/tools/etcd*/etcd`` (official release archives unpacked
    by the operator; ``.runtime`` is gitignored so nothing is committed).
    Returns ``None`` when nothing is found; callers decide whether that is a
    blocker or only disables an optional probe.
    """
    candidates = []
    for explicit in (explicit, os.environ.get("ETCD_BIN")):
        if not explicit:
            continue
        path = Path(explicit).expanduser()
        if path.is_dir():
            candidates.append(path / name)
        else:
            # A path to the etcd binary: etcdctl ships next to it.
            candidates.append(path.parent / name)
            if path.name == name:
                candidates.append(path)
    which = shutil.which(name)
    if which:
        candidates.append(Path(which))
    roots = []
    if repo is not None:
        roots.append(Path(repo) / ".runtime" / "tools")
    here = Path(__file__).resolve()
    for parent in [here] + list(here.parents):
        candidate_root = parent / ".runtime" / "tools"
        if candidate_root.is_dir():
            roots.append(candidate_root)
    for root in roots:
        if not root.is_dir():
            continue
        candidates.append(root / name)
        candidates.extend(sorted(root.glob("etcd*/{}".format(name))))
        candidates.extend(sorted(root.glob("etcd-*/{}".format(name))))
    for candidate in candidates:
        try:
            if candidate.is_file() and os.access(str(candidate), os.X_OK):
                return candidate
        except OSError:
            continue
    return None


def etcd_version(binary):
    """Return the first ``etcd Version:`` line of ``etcd --version``."""
    if not binary:
        return None
    result = run([binary, "--version"], timeout=15, check=False)
    for line in result["stdout"].splitlines():
        if line.lower().startswith("etcd version"):
            return line.strip()
    return result["stdout"].strip() or None


def local_etcd_command(binary, *, name, client_url, peer_url, data_dir, extra=None):
    """Return the argument vector of a single-member etcd process."""
    command = [
        str(binary),
        "--name",
        str(name),
        "--data-dir",
        str(data_dir),
        "--listen-client-urls",
        str(client_url),
        "--advertise-client-urls",
        str(client_url),
        "--listen-peer-urls",
        str(peer_url),
        "--initial-advertise-peer-urls",
        str(peer_url),
        "--initial-cluster",
        "{}={}".format(name, peer_url),
        "--initial-cluster-state",
        "new",
        "--log-level",
        "info",
    ]
    command.extend(str(item) for item in (extra or []))
    return command


def render_etcd_config(
    path,
    *,
    endpoints,
    username=None,
    password=None,
    dial_timeout=None,
    request_timeout=None,
    ca_file=None,
    cert_file=None,
    key_file=None,
):
    """Render the ``--etcd-config`` TOML connection file (doc/tutorial_zh.md §2.1)."""
    lines = ["endpoints = [{}]".format(", ".join(_toml_string(e) for e in endpoints))]
    if dial_timeout:
        lines.append("dial_timeout = {}".format(_toml_string(dial_timeout)))
    if request_timeout:
        lines.append("request_timeout = {}".format(_toml_string(request_timeout)))
    if username:
        lines.append("username = {}".format(_toml_string(username)))
    if password:
        lines.append("password = {}".format(_toml_string(password)))
    for key, value in (("ca_file", ca_file), ("cert_file", cert_file), ("key_file", key_file)):
        if value:
            lines.append("{} = {}".format(key, _toml_string(value)))
    return _write_conf(path, lines)


def etcdctl(etcd_binary, endpoints, *args, user=None, timeout=20, check=False):
    """Run ``etcdctl`` (looked up next to ``etcd``) with ``--endpoints``."""
    binary = find_etcd_binary(etcd_binary, name="etcdctl")
    if binary is None:
        return None
    command = [str(binary), "--endpoints=" + _endpoints_text(endpoints)]
    command.extend(str(item) for item in args)
    env = {"ETCDCTL_API": "3"}
    if user:
        name, _, password = str(user).partition(":")
        if not name or not password:
            raise ValidationError("etcdctl requires both username and password")
        env.update(ETCDCTL_USER=name, ETCDCTL_PASSWORD=password)
    return run(command, timeout=timeout, check=check, env=env, truncate=False)


def etcdctl_keys(etcd_binary, endpoints, prefix, user=None):
    """只有成功查询空前缀时才返回空列表。"""
    if not endpoints or not _endpoints_text(endpoints) or not prefix:
        raise ValidationError("etcdctl requires endpoints and a non-empty prefix")
    result = etcdctl(etcd_binary, endpoints, "get", "--prefix", "--keys-only", prefix, user=user)
    if result is None:
        raise ValidationError("etcdctl not found")
    if result.get("timed_out") or result.get("returncode") != 0:
        raise ValidationError("etcdctl prefix read failed; check connectivity, TLS and permissions")
    return [line.strip() for line in result["stdout"].splitlines() if line.strip()]


def etcd_preflight(admin, endpoints, config, product=None, user=None):
    """复用 Codis 的 TOML 和 TLS 实现，避免脚本另行解析证书或保存口令。"""
    command = [admin, "--etcd-preflight"]
    if endpoints is not None:
        command.append("--etcd=" + str(endpoints))
    if config:
        command.extend(["--etcd-config", str(config)])
    if product is not None:
        if not product:
            raise ValidationError("empty product")
        command.append("--product=" + product)
    env = {"CODIS_ETCDCTL_USER": user} if user else None
    result = run(command, env=env, check=False, timeout=30, truncate=False)
    if result.get("timed_out") or result.get("returncode") != 0:
        # 不记录原始命令或未经校验的连接参数。
        reason = result.get("stderr", "").split("[error]:", 1)
        detail = reason[1].splitlines()[0].strip() if len(reason) > 1 else "check codis-admin, endpoints, TLS and permissions"
        raise ValidationError("etcd preflight failed: " + detail)
    try:
        report = json.loads(result["stdout"])
        urls = report["endpoints"]
        versions = report["versions"]
        if (not isinstance(urls, list) or not urls or not report["cluster_id"]
                or len(versions) != len(urls) or not all(re.fullmatch(r"3\.7\.\d+", v) for v in versions)):
            raise ValidationError("expected a single etcd 3.7.x cluster with all endpoints available")
        if product is not None and (type(report["namespace_keys"]) is not int or report["namespace_keys"] < 0):
            raise ValidationError("invalid etcd namespace count")
        if type(report["file_endpoints"]) is not bool:
            raise ValidationError("invalid etcd file endpoints")
    except (KeyError, TypeError, ValueError) as err:
        raise ValidationError("invalid etcd preflight response") from err
    return report


def etcd_health(etcd_binary, endpoints, user=None):
    """Return ``{"ok", "detail"}`` from ``etcdctl endpoint health`` (None without etcdctl)."""
    result = etcdctl(etcd_binary, endpoints, "endpoint", "health", user=user)
    if result is None:
        return None
    return {"ok": result["returncode"] == 0, "detail": result["stdout"].strip()[:2000]}


def etcd_endpoint_status(etcd_binary, endpoints, user=None):
    """Return the parsed ``etcdctl endpoint status -w json`` payload, or None."""
    result = etcdctl(etcd_binary, endpoints, "endpoint", "status", "-w", "json", user=user)
    if result is None or result["returncode"] != 0:
        return None
    try:
        return json.loads(result["stdout"])
    except ValueError:
        return None


# ---------------------------------------------------------------------------
# dashboard / proxy helpers shared by the scenario scripts
# ---------------------------------------------------------------------------


def admin_cmd(repo, admin_port, *args, timeout=60, check=True, truncate=True, etcd_config=None):
    """Run ``codis-admin --dashboard=127.0.0.1:<port> ...``."""
    command = [str(Path(repo) / "bin" / "codis-admin"), "--dashboard=127.0.0.1:{}".format(int(admin_port))]
    command.extend(str(a) for a in args)
    if etcd_config:
        command.extend(["--etcd-config", str(etcd_config)])
    return run(command, cwd=repo, timeout=timeout, check=check, truncate=truncate)


def topom_url(cluster, path):
    """Build a dashboard topom URL; ``{xauth}`` placeholders are replaced.

    ``/api/topom/model`` is registered without an xauth segment
    (pkg/topom/topom_api.go); every other route carries ``/{xauth}``.
    """
    dashboard = cluster.get("dashboard") or {}
    addr = connect_addr(dashboard["addr"])
    url = "http://{}/{}".format(addr, path.lstrip("/")).format(xauth=cluster["xauth"])
    return url


def topom_json(cluster, method, path, body=None, timeout=15):
    """Call a topom API and return ``(status, data)`` (see :func:`http_json`)."""
    return http_json(method, topom_url(cluster, path), body=body, timeout=timeout)


def cause_text(data):
    """Extract the dashboard error text (``{"Cause": ...}`` or plain text)."""
    if isinstance(data, dict):
        return str(data.get("Cause") or data.get("error") or json.dumps(data, sort_keys=True))
    return str(data)


def slots_status(repo, admin_port, timeout=20):
    """Return the parsed ``codis-admin --slots-status`` list."""
    result = admin_cmd(repo, admin_port, "--slots-status", timeout=timeout, truncate=False)
    try:
        return json.loads(result["stdout"])
    except ValueError as err:
        raise ValidationError("cannot parse --slots-status output: {}".format(err))


def topom_stats(cluster, timeout=15):
    """Return ``GET /api/topom/stats/{xauth}`` — the whole cluster view.

    Keys used by the scripts: ``slots`` (``models.SlotMapping`` list),
    ``group.models`` / ``group.stats[addr]`` (``models.Group`` + Redis
    ``INFO`` excerpts such as ``role`` / ``master_link_status``) and
    ``proxy.models`` / ``proxy.stats[token]`` (``models.Proxy`` with ``state``
    and the proxy ``/proxy/stats`` payload). ``/api/topom/model`` only returns
    the dashboard descriptor, not the cluster.
    """
    status, data = topom_json(cluster, "GET", "/api/topom/stats/{xauth}", timeout=timeout)
    if status != 200 or not isinstance(data, dict):
        raise ValidationError("GET /api/topom/stats returned HTTP {}: {}".format(status, cause_text(data)))
    return data


def wait_slot_actions_drained(repo, admin_port, timeout=120, interval=0.5, expect=None, settle=1.5):
    """Wait until no slot is locked / migrating and ``expect(slots)`` holds.

    ``codis-admin --slot-action --create`` returns before the executor picks the
    action up, so a poll that only looks for "nothing in flight" can pass
    before the migration even started. The drained condition must therefore
    hold for ``settle`` seconds, and ``expect`` (e.g. "slot 360 is owned by
    group 2") must hold as well. Returns the final slot list.
    """
    deadline = time.time() + timeout
    last = None
    stable_since = None
    while time.time() < deadline:
        slots = slots_status(repo, admin_port)
        busy = [
            slot
            for slot in slots
            if slot.get("locked") or slot.get("migrate_from") or (slot.get("action") or {}).get("state")
        ]
        satisfied = not busy and (expect is None or expect(slots))
        if satisfied:
            if stable_since is None:
                stable_since = time.time()
            elif time.time() - stable_since >= settle:
                return slots
        else:
            stable_since = None
            last = "{} busy".format(len(busy)) if busy else "expectation not met"
        time.sleep(interval)
    raise ValidationError(
        "slots did not settle within {}s (last: {})".format(timeout, last or "no poll")
    )


def group_problems(stats):
    """Return a list of textual problems in ``topom_stats()["group"]``.

    Empty when every group is in sync, no server action is pending (``synced``
    is the settled state a sync action keeps), every server reports a role and
    every replica reports ``master_link_status=up``.
    """
    problems = []
    server_stats = stats.get("group", {}).get("stats", {})
    for group in stats.get("group", {}).get("models", []):
        if group.get("out_of_sync"):
            problems.append("group-{} out_of_sync".format(group.get("id")))
        for server in group.get("servers", []):
            state = (server.get("action") or {}).get("state")
            if state and state != "synced":
                problems.append("{} action={}".format(server.get("server"), state))
            info = (server_stats.get(server.get("server")) or {})
            fields = info.get("stats") or {}
            if info.get("error") or not fields:
                problems.append("{} stats error: {}".format(server.get("server"), info.get("error")))
                continue
            if fields.get("role") == "slave" and fields.get("master_link_status") != "up":
                problems.append("{} master_link_status={}".format(server.get("server"), fields.get("master_link_status")))
    return problems


def wait_groups_synced(cluster, timeout=90, interval=0.5):
    """Wait until :func:`group_problems` is empty; return the final stats."""
    deadline = time.time() + timeout
    last = []
    while time.time() < deadline:
        stats = topom_stats(cluster)
        last = group_problems(stats)
        if not last:
            return stats
        time.sleep(interval)
    raise ValidationError("groups not synced after {}s: {}".format(timeout, "; ".join(last[:5])))


def proxy_stats(admin_addr, timeout=5):
    """Return ``GET http://<admin>/proxy/stats`` (xauth-free route)."""
    admin_addr = connect_addr(admin_addr)
    status, data = http_json("GET", "http://{}/proxy/stats".format(admin_addr), timeout=timeout)
    if status != 200 or not isinstance(data, dict):
        raise ValidationError("GET /proxy/stats on {} returned HTTP {}: {}".format(admin_addr, status, cause_text(data)))
    return data


def wait_proxy_online(admin_addr, timeout=120):
    """Wait until the proxy reports ``online=true`` and return its stats."""
    admin_addr = connect_addr(admin_addr)
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            stats = proxy_stats(admin_addr, timeout=5)
            if stats.get("online"):
                return stats
            last = "online={!r}".format(stats.get("online"))
        except ValidationError as err:
            last = str(err)
        time.sleep(0.3)
    raise ValidationError("proxy admin {} did not come online within {}s: {}".format(admin_addr, timeout, last))


def proxy_start_command(cluster, index, repo=None):
    """Return the argv that starts proxy ``index`` as setup_cluster.py did."""
    proxy = cluster["proxies"][index]
    bin_dir = Path(cluster.get("bin_dir") or (Path(repo) / "bin"))
    dashboard = connect_addr(cluster["dashboard"]["addr"])
    command = [str(bin_dir / "codis-proxy"), "-c", proxy["conf"], "--dashboard={}".format(dashboard)]
    # The proxy takes --dashboard (auto online) together with --etcd-config
    # (connection file); a bare --etcd is a mutually exclusive discovery source.
    etcd_config = (cluster.get("coordinator") or {}).get("config_file")
    if etcd_config:
        command.extend(["--etcd-config", str(etcd_config)])
    return command

_STARTED_PROXIES = {}


def _reap_started_proxy(pid):
    """Wait on a proxy this process started earlier so it cannot turn into a zombie."""
    proc = _STARTED_PROXIES.pop(pid, None)
    if proc is None:
        return None
    try:
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=10)
        else:
            proc.wait(timeout=5)
    except (OSError, ValueError, subprocess.SubprocessError):
        pass
    return {"pid": pid, "reaped": True}


def restart_proxy(cluster, cluster_path, index, repo, note=None, timeout=60):
    """Stop proxy ``index``, start it again, record the new pid in cluster.json."""
    proxy = cluster["proxies"][index]
    old_pid = proxy.get("pid")
    _reap_started_proxy(old_pid)
    stopped = stop_pid(old_pid, "codis-proxy-{}".format(index), expect_substring=[proxy["conf"], str(repo)])
    if stopped.get("status") not in ("stopped", "not_running"):
        raise ValidationError("cannot stop codis-proxy-{}: {}".format(index, json.dumps(stopped, sort_keys=True)))
    if not wait_port_closed(proxy["port"], host=proxy.get("host", "127.0.0.1"), timeout=15):
        raise ValidationError("proxy port {} stayed open".format(proxy["port"]))
    log_path = Path(proxy["log"])
    log_path.parent.mkdir(parents=True, exist_ok=True)
    command = proxy_start_command(cluster, index, repo)
    with log_path.open("ab") as handle:
        handle.write("# {} restart by {}\n".format(utc_now(), note or "vlib.restart_proxy").encode("utf-8"))
        handle.flush()
        proc = subprocess.Popen(
            command,
            cwd=str(repo),
            stdin=subprocess.DEVNULL,
            stdout=handle,
            stderr=subprocess.STDOUT,
            start_new_session=True,
        )
    proxy["pid"] = proc.pid
    _STARTED_PROXIES[proc.pid] = proc
    save_cluster(cluster, cluster_path)
    wait_tcp(connect_addr(proxy["admin_addr"]), timeout=timeout)
    wait_tcp(connect_addr(proxy["addr"]), timeout=timeout)
    wait_proxy_online(proxy["admin_addr"], timeout=timeout)
    return {"pid": proc.pid, "command": " ".join(command), "log": str(log_path)}


def rewrite_toml(path, set_values=None, append_lines=None):
    """Rewrite ``key = value`` lines of a TOML file in place.

    ``set_values`` keys replace the first matching top-level key (appended when
    absent); ``append_lines`` are raw lines appended at the end (later duplicate
    keys are rejected by the TOML decoder, so prefer ``set_values``).
    """
    target = Path(path)
    lines = target.read_text(encoding="utf-8").splitlines()
    for key, value in (set_values or {}).items():
        pattern = re.compile(r"^{}\s*=\s*".format(re.escape(key)))
        for position, line in enumerate(lines):
            if pattern.match(line):
                lines[position] = "{} = {}".format(key, _toml_scalar(value))
                break
        else:
            lines.append("{} = {}".format(key, _toml_scalar(value)))
    lines.extend(str(item) for item in (append_lines or []))
    target.write_text("\n".join(lines) + "\n", encoding="utf-8")
    return target


def restart_proxy_with_config(cluster, cluster_path, index, repo, *, note, set_values=None, append_lines=None):
    """Rewrite proxy ``index``'s config (see :func:`rewrite_toml`) and restart it."""
    rewrite_toml(cluster["proxies"][index]["conf"], set_values=set_values, append_lines=append_lines)
    return restart_proxy(cluster, cluster_path, index, repo, note=note)


# ---------------------------------------------------------------------------
# config generators
# ---------------------------------------------------------------------------


def _toml_string(value):
    text = str(value)
    text = text.replace("\\", "\\\\")
    text = text.replace('"', '\\"')
    text = text.replace("\r", "\\r")
    text = text.replace("\n", "\\n")
    text = text.replace("\t", "\\t")
    return '"{}"'.format(text)


def _toml_bool(value):
    return "true" if value else "false"


def _toml_scalar(value):
    if isinstance(value, bool):
        return _toml_bool(value)
    if isinstance(value, (int, float)):
        return str(value)
    if isinstance(value, (list, tuple)):
        return "[{}]".format(", ".join(_toml_scalar(item) for item in value))
    return _toml_string(value)


def _extra_lines(extra):
    if not extra:
        return []
    if isinstance(extra, dict):
        return ["{} = {}".format(key, _toml_scalar(value)) for key, value in extra.items()]
    return [str(item) for item in extra]


def _write_conf(path, lines):
    target = Path(path)
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text("\n".join(lines) + "\n", encoding="utf-8")
    return target


def render_redis_conf(
    path,
    port,
    data_dir,
    *,
    bind="127.0.0.1",
    pidfile=None,
    aof=False,
    rdb_export_auth=None,
    replicaof=None,
    extra=None,
):
    """Render a codis-server (Valkey) config for a validation instance."""
    port = int(port)
    lines = [
        "port {}".format(port),
        "bind {}".format(bind),
        "protected-mode no",
        "codis-enabled yes",
        "daemonize no",
        'save ""',
        "dir {}".format(data_dir),
        "dbfilename dump-{}.rdb".format(port),
    ]
    if pidfile:
        lines.append("pidfile {}".format(pidfile))
    if aof:
        lines.extend(["appendonly yes", "appendfsync everysec", "aof-timestamp-enabled yes"])
    else:
        lines.append("appendonly no")
    if rdb_export_auth:
        lines.extend(
            [
                "codis-rdb-export-enabled yes",
                "codis-rdb-export-auth {}".format(_toml_string(rdb_export_auth)),
            ]
        )
    else:
        lines.append("codis-rdb-export-enabled no")
    if replicaof:
        if isinstance(replicaof, (tuple, list)):
            master_host, master_port = replicaof[0], replicaof[1]
        else:
            parts = str(replicaof).replace(":", " ").split()
            if len(parts) == 1:
                master_host, master_port = split_addr(parts[0])
            else:
                master_host, master_port = parts[0], parts[1]
        lines.append("replicaof {} {}".format(master_host, int(master_port)))
    lines.extend(_extra_lines(extra))
    return _write_conf(path, lines)


def render_dashboard_conf(
    path,
    *,
    admin_port,
    coordinator_addr,
    product,
    workdir,
    listen="127.0.0.1",
    pitr_enabled=True,
    pitr_restart_command=None,
    rdb_workspace=None,
    rdb_remote_fetch_auth=None,
    data_migration_enabled=True,
    data_migration_shake_bin="bin/codis-shake",
    extra=None,
):
    """Render a codis-dashboard TOML config for the etcd 3.7 line.

    ``coordinator_addr`` is the comma separated etcd client URL list; it is only
    the address fallback because credentials and TLS material belong to the
    ``--etcd-config`` connection file (see doc/tutorial_zh.md §2.1).
    ``listen`` sets the dashboard ``admin_addr`` bind address (``0.0.0.0``
    exposes it beyond loopback for real-client validation).
    """
    workdir = Path(workdir)
    workspace = Path(rdb_workspace) if rdb_workspace else workdir / "rdb-analysis"
    remote_fetch = bool(rdb_remote_fetch_auth)
    lines = [
        'coordinator_name = "etcd"',
        "coordinator_addr = {}".format(_toml_string(_endpoints_text(coordinator_addr))),
        "product_name = {}".format(_toml_string(product)),
        'product_auth = ""',
        "admin_addr = {}".format(
            _toml_string("{}:{}".format(listen, int(admin_port)))
        ),
        'migration_method = "semi-async"',
        "migration_parallel_slots = 1",
        "migration_async_maxbulks = 200",
        'migration_async_maxbytes = "32mb"',
        "migration_async_numkeys = 100",
        'migration_timeout = "30s"',
        'sentinel_client_timeout = "5s"',
        "sentinel_quorum = 1",
        "sentinel_parallel_syncs = 1",
        'sentinel_down_after = "5s"',
        'sentinel_failover_timeout = "1m"',
        'sentinel_notification_script = ""',
        'sentinel_client_reconfig_script = ""',
        "rdb_analysis_workspace = {}".format(_toml_string(workspace)),
        "rdb_analysis_max_upload_size = \"1gb\"",
        "rdb_analysis_max_concurrent_jobs = 1",
        "rdb_analysis_max_jobs_retained = 16",
        "rdb_analysis_max_top_n = 100",
        "rdb_analysis_remote_fetch_enabled = {}".format(_toml_bool(remote_fetch)),
        "rdb_analysis_remote_fetch_auth = {}".format(
            _toml_string(rdb_remote_fetch_auth or "")
        ),
        'rdb_analysis_remote_fetch_timeout = "30m"',
        "rdb_analysis_remote_fetch_max_concurrent = 1",
        "pitr_enabled = {}".format(_toml_bool(pitr_enabled)),
        'pitr_redis_check_aof_bin = "bin/valkey-check-aof"',
        "pitr_max_concurrent_jobs = 1",
        'pitr_job_timeout = "30m"',
        "pitr_restart_command = {}".format(_toml_string(pitr_restart_command or "")),
        "data_migration_enabled = {}".format(_toml_bool(data_migration_enabled)),
        "data_migration_workspace = {}".format(_toml_string(workdir / "data-migration")),
        "data_migration_shake_bin = {}".format(_toml_string(data_migration_shake_bin)),
        "data_migration_max_concurrent_jobs = 2",
        "data_migration_max_jobs_retained = 50",
    ]
    lines.extend(_extra_lines(extra))
    return _write_conf(path, lines)


def render_proxy_conf(
    path,
    *,
    admin_port,
    proxy_port,
    product,
    listen="127.0.0.1",
    acl_enabled=True,
    session_auth=None,
    etcd_register_online=None,
    cluster_nodes_compat=None,
    hot_key_cache=None,
    bruteforce=None,
    extra=None,
):
    """Render a codis-proxy TOML config.

    ``etcd_register_online`` / ``cluster_nodes_compat`` are only written when
    given (``all`` requires registration, see pkg/proxy/config.go). The
    ``hot_key_cache`` and ``bruteforce`` mappings accept the ``hot_key_cache_*``
    / ``session_auth_bruteforce_*`` TOML keys without their prefix, e.g.
    ``{"enabled": True, "keys": ["hk:v1"]}``. ``listen`` sets both the admin
    and the data-plane bind addresses.
    """
    lines = [
        "product_name = {}".format(_toml_string(product)),
        'product_auth = ""',
        "session_auth = {}".format(_toml_string(session_auth or "")),
    ]
    if bruteforce:
        for key, value in bruteforce.items():
            lines.append("session_auth_bruteforce_{} = {}".format(key, _toml_scalar(value)))
    lines.extend(
        [
            "admin_addr = {}".format(
                _toml_string("{}:{}".format(listen, int(admin_port)))
            ),
            'proto_type = "tcp4"',
            "proxy_addr = {}".format(
                _toml_string("{}:{}".format(listen, int(proxy_port)))
            ),
            'proxy_datacenter = "validation"',
            "codis_acl_enabled = {}".format(_toml_bool(acl_enabled)),
        ]
    )
    if cluster_nodes_compat is not None:
        lines.append("cluster_nodes_compat = {}".format(_toml_string(cluster_nodes_compat)))
        lines.append('cluster_nodes_refresh_period = "1s"')
    if etcd_register_online is not None:
        lines.append("etcd_register_online = {}".format(_toml_bool(etcd_register_online)))
    lines.extend(
        [
            "proxy_max_clients = 1000",
            'proxy_max_offheap_size = "0"',
            'proxy_heap_placeholder = "0"',
            'backend_ping_period = "1s"',
            'backend_recv_bufsize = "128kb"',
            'backend_recv_timeout = "30s"',
            'backend_send_bufsize = "128kb"',
            'backend_send_timeout = "30s"',
            "backend_max_pipeline = 1024",
            "backend_primary_only = false",
            "backend_primary_parallel = 1",
            "backend_replica_parallel = 1",
            'backend_keepalive_period = "75s"',
            "backend_number_databases = 16",
            'session_recv_bufsize = "128kb"',
            'session_recv_timeout = "30m"',
            'session_send_bufsize = "64kb"',
            'session_send_timeout = "30s"',
            "session_max_pipeline = 1024",
            'session_keepalive_period = "75s"',
            "session_break_on_failure = false",
        ]
    )
    if hot_key_cache:
        for key, value in hot_key_cache.items():
            lines.append("hot_key_cache_{} = {}".format(key, _toml_scalar(value)))
    lines.extend(_extra_lines(extra))
    return _write_conf(path, lines)
