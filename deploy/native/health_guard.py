#!/usr/bin/env python3
"""Bounded, local-only Sub2API health observation and recovery guard.

The guard is deliberately independent of application code and external probes.
It only performs one fixed action, ``systemctl restart sub2api.service``, after
an operator has armed it and all local safety gates have passed.
"""
import argparse
import datetime as dt
import errno
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import selectors
import shutil
import stat
import subprocess
import tempfile
import time
from dataclasses import dataclass, field
from typing import Any, Dict, Iterable, List, Optional, Sequence, Tuple
from urllib.parse import urlparse
from urllib.error import HTTPError, URLError
from urllib.request import HTTPRedirectHandler, Request, build_opener


SERVICE_NAME = "sub2api.service"
DEFAULT_ROOT = "/opt/sub2api"
DEFAULT_CONFIG = "/etc/sub2api/health-guard.json"
DEFAULT_STATE_DIR = "/var/lib/sub2api/health-guard"
DEFAULT_LOCK = "/run/lock/sub2api-deploy.lock"
DEFAULT_DATABASE = "sub2api"
DEFAULT_BASE_URL = "http://127.0.0.1:8080"
DEFAULT_PROBE_URL = DEFAULT_BASE_URL + "/api/v1/settings/public"
DEFAULT_PROBES = [
    {"name": "liveness", "kind": "liveness", "url": DEFAULT_BASE_URL + "/health"},
    {"name": "readiness", "kind": "readiness", "url": DEFAULT_BASE_URL + "/setup/status"},
    {"name": "version", "kind": "version", "url": DEFAULT_PROBE_URL, "version_path": "data.version"},
]
PROBE_KINDS = {"liveness", "readiness", "version"}
PROBE_PATHS = {
    "liveness": "/health",
    "readiness": "/setup/status",
    "version": "/api/v1/settings/public",
}
HEALTHY_STATUS_MARKERS = {"ok", "healthy", "ready", "running", "operational", "complete", "completed"}
MAX_FILE_BYTES = 256 * 1024
MAX_AUDIT_BYTES = 1024 * 1024
MAX_COMMAND_OUTPUT = 64 * 1024
MAX_PROBE_BODY = 64 * 1024
MAX_RELEASE_FILE_BYTES = 256 * 1024 * 1024
DB_NAME_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")
VERSION_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$")
SHA256_RE = re.compile(r"^[a-f0-9]{64}$")
MANDATORY_POLICY = {
    "User": "sub2api", "Group": "sub2api", "Restart": "always", "RestartUSec": "5s",
    "NoNewPrivileges": "yes", "ProtectSystem": "strict", "ProtectHome": "yes",
    "PrivateTmp": "yes", "LimitNOFILE": "100000", "UMask": "0077",
    "ExecStart": "/opt/sub2api/current/sub2api",
}


class GuardError(RuntimeError):
    """An expected local guard failure."""


def utc_now() -> str:
    return dt.datetime.now(dt.timezone.utc).isoformat()


def read_limited(path: Path, limit: int = MAX_FILE_BYTES) -> bytes:
    with path.open("rb") as stream:
        value = stream.read(limit + 1)
    if len(value) > limit:
        raise GuardError("bounded file exceeded its limit")
    return value


def require_private_file(path: Path, limit: int) -> None:
    try:
        info = path.lstat()
    except OSError as error:
        raise GuardError("private file unavailable") from error
    if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077 or info.st_uid != 0:
        raise GuardError("private file permissions are unsafe")
    if info.st_size > limit:
        raise GuardError("private file is too large")


def read_json(path: Path, limit: int = MAX_FILE_BYTES) -> Dict[str, Any]:
    try:
        value = json.loads(read_limited(path, limit).decode("utf-8"))
    except (OSError, UnicodeError, ValueError) as error:
        raise GuardError("invalid local JSON state") from error
    if not isinstance(value, dict):
        raise GuardError("local JSON state is not an object")
    return value


def atomic_json(path: Path, value: Dict[str, Any]) -> None:
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    payload = (json.dumps(value, ensure_ascii=True, sort_keys=True) + "\n").encode("utf-8")
    if len(payload) > MAX_FILE_BYTES:
        raise GuardError("state is too large")
    temporary = None
    try:
        with tempfile.NamedTemporaryFile(
            mode="wb", dir=str(path.parent), prefix=".health-guard-", delete=False
        ) as stream:
            temporary = Path(stream.name)
            os.chmod(stream.fileno(), 0o600)
            stream.write(payload)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(str(temporary), str(path))
    finally:
        if temporary is not None:
            try:
                temporary.unlink()
            except FileNotFoundError:
                pass


def safe_reason(value: str, maximum: int = 160) -> str:
    """Keep reasons free of command output, URLs and credentials."""
    value = re.sub(r"\s+", " ", str(value))
    value = re.sub(
        r"(?i)(password|passwd|token|secret|authorization|bearer)\s*[=:]\s*[^\s,;]+",
        r"\1=<redacted>", value,
    )
    return value[:maximum]


def append_audit(path: Path, event: str, **fields: Any) -> None:
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    try:
        size = path.stat().st_size
    except FileNotFoundError:
        size = 0
    if size > MAX_AUDIT_BYTES:
        raise GuardError("audit log exceeded its limit")
    record: Dict[str, Any] = {"at": utc_now(), "event": event}
    for key, value in fields.items():
        if key in {"url", "body", "stderr", "stdout", "command", "password", "token"}:
            continue
        if isinstance(value, str):
            record[key] = safe_reason(value)
        elif isinstance(value, (bool, int, float)) or value is None:
            record[key] = value
        elif isinstance(value, list):
            record[key] = [safe_reason(item) if isinstance(item, str) else item for item in value[:16]]
    line = (json.dumps(record, ensure_ascii=True, sort_keys=True) + "\n").encode("utf-8")
    with path.open("ab") as stream:
        if stream.tell() + len(line) > MAX_AUDIT_BYTES:
            raise GuardError("audit log exceeded its limit")
        os.chmod(path, 0o600)
        stream.write(line)
        stream.flush()
        os.fsync(stream.fileno())


def run_command(args: Sequence[str], timeout: float = 5.0, env: Optional[Dict[str, str]] = None) -> Tuple[int, bytes]:
    """Run a fixed local command while bounding captured output."""
    try:
        process = subprocess.Popen(
            list(args), stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, env=env
        )
    except OSError as error:
        return 127, b""
    assert process.stdout is not None
    selector = selectors.DefaultSelector()
    selector.register(process.stdout, selectors.EVENT_READ)
    output = bytearray()
    deadline = time.monotonic() + timeout
    try:
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                process.kill()
                process.wait()
                return 124, bytes(output)
            events = selector.select(remaining)
            if events:
                chunk = process.stdout.read(4096)
                if chunk:
                    output.extend(chunk)
                    if len(output) > MAX_COMMAND_OUTPUT:
                        process.kill()
                        process.wait()
                        return 125, b""
                else:
                    selector.unregister(process.stdout)
                    process.wait(timeout=max(0.1, remaining))
                    return process.returncode or 0, bytes(output)
            elif process.poll() is not None:
                process.wait()
                return process.returncode or 0, bytes(output)
    except (OSError, subprocess.TimeoutExpired):
        try:
            process.kill()
            process.wait()
        except OSError:
            pass
        return 126, b""
    finally:
        selector.close()
        try:
            process.stdout.close()
        except OSError:
            pass


def _json_path(value: Any, path: str) -> Optional[str]:
    current = value
    for part in path.split("."):
        if not isinstance(current, dict) or part not in current:
            return None
        current = current[part]
    return current if isinstance(current, str) and VERSION_RE.fullmatch(current) else None


def _payload_data(value: Any) -> Optional[Dict[str, Any]]:
    if not isinstance(value, dict):
        return None
    nested = value.get("data")
    return nested if isinstance(nested, dict) else value


def _probe_status_category(status: int) -> str:
    if status == 429:
        return "rate_limited"
    if 500 <= status <= 599:
        return "server_error"
    if 300 <= status <= 399:
        return "contract_drift"
    if status in {401, 403, 404}:
        return "manual_hold"
    if 400 <= status <= 499:
        return "unexpected_status"
    return "success" if 200 <= status <= 299 else "unknown"


def _validate_probe_payload(kind: str, payload: Any, version_path: str = "data.version") -> Tuple[bool, Optional[str]]:
    data = _payload_data(payload)
    if kind == "liveness":
        if data is None:
            return False, None
        marker = data.get("status")
        return isinstance(marker, str) and marker.strip().lower() in HEALTHY_STATUS_MARKERS, None
    if kind == "readiness":
        return data is not None and data.get("needs_setup") is False, None
    if kind == "version":
        return True, _json_path(payload, version_path)
    return False, None


@dataclass
class GuardConfig:
    root: Path = Path(DEFAULT_ROOT)
    database: str = DEFAULT_DATABASE
    redis_host: str = "127.0.0.1"
    redis_port: int = 6379
    redis_cli: str = "/usr/bin/redis-cli"
    redis_password_file: Optional[Path] = None
    probes: List[Dict[str, Any]] = field(default_factory=lambda: [dict(item) for item in DEFAULT_PROBES])
    maintenance_path: Path = Path("/run/sub2api/maintenance.json")
    state_dir: Path = Path(DEFAULT_STATE_DIR)
    lock_path: Path = Path(DEFAULT_LOCK)
    cooldown_seconds: int = 1800
    sample_interval_seconds: int = 60
    recovery_grace_seconds: int = 180
    probe_timeout_seconds: float = 2.0
    min_available_memory_bytes: int = 256 * 1024 * 1024
    min_free_disk_bytes: int = 2 * 1024 * 1024 * 1024
    max_load_per_cpu: float = 2.0
    service_unit_path: Path = Path("/etc/systemd/system/sub2api.service")
    service_unit_sha256: Optional[str] = None
    expected_policy: Dict[str, str] = field(default_factory=lambda: {
        "User": "sub2api", "Group": "sub2api", "Restart": "always",
        "RestartUSec": "5s", "NoNewPrivileges": "yes", "ProtectSystem": "strict",
        "ProtectHome": "yes", "PrivateTmp": "yes", "LimitNOFILE": "100000",
        "UMask": "0077", "ExecStart": "/opt/sub2api/current/sub2api",
    })

    @classmethod
    def load(cls, path: Path) -> "GuardConfig":
        if not path.exists():
            return cls()
        require_private_file(path, 64 * 1024)
        raw = read_json(path, 64 * 1024)
        config = cls()
        for name in ("root", "maintenance_path", "state_dir", "lock_path", "service_unit_path", "redis_password_file"):
            if name in raw and raw[name] is not None:
                setattr(config, name, Path(str(raw[name])))
        for name in ("database", "redis_host", "redis_cli", "service_unit_sha256"):
            if name in raw and raw[name] is not None:
                setattr(config, name, str(raw[name]))
        try:
            for name in ("redis_port", "cooldown_seconds", "sample_interval_seconds", "recovery_grace_seconds", "min_available_memory_bytes", "min_free_disk_bytes"):
                if name in raw:
                    setattr(config, name, int(raw[name]))
            for name in ("probe_timeout_seconds", "max_load_per_cpu"):
                if name in raw:
                    setattr(config, name, float(raw[name]))
        except (TypeError, ValueError):
            raise GuardError("invalid numeric configuration") from None
        if "probes" in raw:
            if not isinstance(raw["probes"], list) or not raw["probes"]:
                raise GuardError("probes must be a non-empty list")
            config.probes = []
            for item in raw["probes"]:
                if not isinstance(item, dict) or not isinstance(item.get("url"), str):
                    raise GuardError("invalid probe definition")
                kind = str(item.get("kind", item.get("name", "")))
                config.probes.append({
                    "name": str(item.get("name", kind))[:64],
                    "kind": kind,
                    "url": item["url"],
                    "version_path": str(item.get("version_path", "data.version")),
                })
        if "expected_policy" in raw:
            if not isinstance(raw["expected_policy"], dict):
                raise GuardError("expected_policy must be an object")
            config.expected_policy.update({str(k): str(v) for k, v in raw["expected_policy"].items()})
        config.validate()
        return config

    def validate(self) -> None:
        if not DB_NAME_RE.fullmatch(self.database):
            raise GuardError("invalid database name")
        if self.redis_host not in {"127.0.0.1", "localhost", "::1"}:
            raise GuardError("Redis must use a loopback address")
        if not Path(self.redis_cli).is_absolute() or Path(self.redis_cli).name != "redis-cli":
            raise GuardError("Redis CLI path is invalid")
        if not (1 <= self.redis_port <= 65535 and self.cooldown_seconds >= 0 and self.sample_interval_seconds >= 0 and self.recovery_grace_seconds >= 0):
            raise GuardError("invalid numeric configuration")
        if self.lock_path != Path(DEFAULT_LOCK):
            raise GuardError("deployment lock path is fixed")
        if self.probe_timeout_seconds <= 0 or self.min_available_memory_bytes < 0 or self.min_free_disk_bytes < 0:
            raise GuardError("invalid safety thresholds")
        if self.service_unit_sha256 is not None and not re.fullmatch(r"[a-f0-9]{64}", self.service_unit_sha256):
            raise GuardError("invalid service policy digest")
        for key, expected in MANDATORY_POLICY.items():
            if self.expected_policy.get(key) != expected:
                raise GuardError("mandatory service policy cannot be weakened")
        seen_kinds = set()
        for probe in self.probes:
            kind = str(probe.get("kind", probe.get("name", "")))
            if kind not in PROBE_KINDS or kind in seen_kinds:
                raise GuardError("probes must contain one liveness, readiness and version probe")
            seen_kinds.add(kind)
            parsed = urlparse(str(probe["url"]))
            if (
                parsed.scheme not in {"http", "https"}
                or parsed.hostname not in {"127.0.0.1", "localhost", "::1"}
                or parsed.username is not None
                or parsed.password is not None
                or parsed.query
                or parsed.fragment
                or ".." in parsed.path.split("/")
            ):
                raise GuardError("probes must use loopback HTTP or HTTPS")
            if parsed.path.rstrip("/") != PROBE_PATHS[kind]:
                raise GuardError("probe path does not match its fixed probe kind")
        if seen_kinds != PROBE_KINDS:
            raise GuardError("probes must contain one liveness, readiness and version probe")


def default_state() -> Dict[str, Any]:
    return {
        "schema": 1, "armed": False, "manual_pause": False, "handover_pending": False,
        "failure_streak": 0, "failure_identity": None, "last_action_at": None,
        "action_in_progress": None, "post_restart": None, "last_decision": "observe",
        "last_observation_at": None, "last_sample_epoch": None,
    }


def load_state(path: Path) -> Dict[str, Any]:
    if not path.exists():
        return default_state()
    value = read_json(path)
    state = default_state()
    state.update(value)
    return state


def parse_systemd_show(raw: bytes) -> Dict[str, str]:
    result: Dict[str, str] = {}
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError:
        return result
    for line in text.splitlines():
        if "=" in line:
            key, value = line.split("=", 1)
            result[key] = value
    return result


def read_proc_identity(pid: int) -> Dict[str, Any]:
    if pid <= 0:
        raise GuardError("invalid service PID")
    proc = Path("/proc") / str(pid)
    try:
        executable = os.readlink(proc / "exe")
        working_directory = str((proc / "cwd").resolve())
        stat_value = read_limited(proc / "stat", 8192).decode("utf-8")
    except (OSError, UnicodeError, GuardError) as error:
        raise GuardError("service process identity unavailable") from error
    closing = stat_value.rfind(")")
    fields = stat_value[closing + 2:].split() if closing >= 0 else []
    if len(fields) < 20:
        raise GuardError("service process identity unavailable")
    return {
        "pid": pid,
        "starttime": fields[19],
        "exe": str(Path(executable).resolve()),
        "cwd": working_directory,
    }


class ProbeResult(Dict[str, Any]):
    pass


def probe_once(probe: Dict[str, Any], timeout: float) -> ProbeResult:
    kind = str(probe.get("kind", probe.get("name", "")))
    name = str(probe.get("name", kind))[:64]
    parsed = urlparse(str(probe.get("url", "")))
    if parsed.hostname not in {"127.0.0.1", "localhost", "::1"}:
        return ProbeResult(name=name, kind=kind, category="unknown")
    try:
        request = Request(str(probe["url"]), headers={"Accept": "application/json"}, method="GET")

        class NoRedirect(HTTPRedirectHandler):
            def redirect_request(self, request, fp, code, msg, headers, newurl):
                return None

        with build_opener(NoRedirect).open(request, timeout=timeout) as response:
            status = int(response.status)
            body = response.read(MAX_PROBE_BODY + 1)
            if len(body) > MAX_PROBE_BODY:
                return ProbeResult(name=name, kind=kind, status=status, category="bad_payload")
            payload = None
            try:
                payload = json.loads(body.decode("utf-8"))
            except (UnicodeError, ValueError, TypeError):
                if 200 <= status <= 299:
                    return ProbeResult(name=name, kind=kind, status=status, category="bad_payload")
            category = _probe_status_category(status)
            if category != "success":
                return ProbeResult(name=name, kind=kind, status=status, category=category)
            valid, version = _validate_probe_payload(kind, payload, str(probe.get("version_path", "data.version")))
            if not valid:
                return ProbeResult(name=name, kind=kind, status=status, category="bad_payload")
            result = ProbeResult(name=name, kind=kind, status=status, category="success")
            if version:
                result["version"] = version
            return result
    except HTTPError as error:
        status = int(error.code)
        error.close()
        return ProbeResult(name=name, kind=kind, status=status, category=_probe_status_category(status))
    except TimeoutError:
        return ProbeResult(name=name, kind=kind, category="timeout")
    except URLError as error:
        reason = error.reason
        if isinstance(reason, TimeoutError) or "timed out" in str(reason).lower():
            return ProbeResult(name=name, kind=kind, category="timeout")
        if isinstance(reason, OSError) and getattr(reason, "errno", None) in {errno.ECONNREFUSED, errno.ECONNRESET, errno.EHOSTUNREACH, errno.ENETUNREACH}:
            return ProbeResult(name=name, kind=kind, category="connection")
        return ProbeResult(name=name, kind=kind, category="connection")
    except OSError as error:
        if getattr(error, "errno", None) in {errno.ECONNREFUSED, errno.ECONNRESET, errno.EHOSTUNREACH, errno.ENETUNREACH}:
            return ProbeResult(name=name, kind=kind, category="connection")
        return ProbeResult(name=name, kind=kind, category="unknown")
    except Exception:
        return ProbeResult(name=name, kind=kind, category="unknown")


def read_resources(config: GuardConfig) -> Dict[str, Any]:
    try:
        meminfo = read_limited(Path("/proc/meminfo"), 32 * 1024).decode("ascii", "replace")
        available_kib = None
        for line in meminfo.splitlines():
            if line.startswith("MemAvailable:"):
                available_kib = int(line.split()[1])
                break
        load = float(read_limited(Path("/proc/loadavg"), 1024).decode().split()[0])
        cpu_count = os.cpu_count() or 0
        disk_free = shutil.disk_usage(config.root).free
        if available_kib is None or cpu_count <= 0:
            raise GuardError("resource sample incomplete")
        available = available_kib * 1024
        return {
            "available_memory_bytes": available, "free_disk_bytes": disk_free,
            "load_per_cpu": load / cpu_count,
            "ok": available >= config.min_available_memory_bytes
            and disk_free >= config.min_free_disk_bytes
            and load / cpu_count <= config.max_load_per_cpu,
        }
    except (OSError, ValueError, IndexError, GuardError):
        return {"ok": False, "unknown": True}


def check_maintenance(path: Path) -> Tuple[bool, str]:
    if not path.exists():
        return False, ""
    try:
        value = read_json(path, 16 * 1024)
    except GuardError:
        return True, "maintenance marker is unreadable"
    if value.get("active") is False:
        return False, ""
    return True, "maintenance marker active"


class HealthGuard:
    def __init__(self, config: GuardConfig, state: Optional[Dict[str, Any]] = None, clock: Optional[Any] = None):
        self.config = config
        self.state_path = config.state_dir / "state.json"
        self.audit_path = config.state_dir / "audit.jsonl"
        self.state = state if state is not None else load_state(self.state_path)
        self.clock = clock or time.time

    def save(self) -> None:
        atomic_json(self.state_path, self.state)

    def audit(self, event: str, **fields: Any) -> None:
        append_audit(self.audit_path, event, **fields)

    def _systemd(self) -> Dict[str, str]:
        properties = [
            "ActiveState", "SubState", "MainPID", "UnitFileState", "User", "Group",
            "ExecStart", "Restart", "RestartUSec", "NoNewPrivileges", "ProtectSystem",
            "ProtectHome", "PrivateTmp", "LimitNOFILE", "UMask", "DropInPaths",
        ]
        code, output = run_command(["systemctl", "show", SERVICE_NAME, "--no-page"] + ["-p" + item for item in properties])
        if code != 0:
            raise GuardError("system service state unavailable")
        result = parse_systemd_show(output)
        if not result:
            raise GuardError("system service state unavailable")
        return result

    def _policy_ok(self, systemd: Dict[str, str]) -> Tuple[bool, str]:
        if not self.config.service_unit_sha256:
            return False, "service policy digest is not configured"
        try:
            digest = hashlib.sha256(read_limited(self.config.service_unit_path)).hexdigest()
        except (OSError, GuardError):
            return False, "service policy file unavailable"
        if digest != self.config.service_unit_sha256:
            return False, "service policy digest drift"
        for key, expected in self.config.expected_policy.items():
            actual = systemd.get(key)
            if key == "ExecStart":
                if actual is None or expected not in actual:
                    return False, "service policy drift"
            elif actual != expected:
                return False, "service policy drift"
        if systemd.get("DropInPaths", ""):
            return False, "service drop-in drift"
        return True, ""

    def _deployment(self) -> Dict[str, Any]:
        current_link = self.config.root / "current"
        record_path = self.config.root / "last-deployment.json"
        if not current_link.is_symlink() or not record_path.is_file():
            raise GuardError("deployment state unavailable")
        current = current_link.resolve()
        releases = (self.config.root / "releases").resolve()
        if current.parent != releases or not current.is_dir():
            raise GuardError("current release path is invalid")
        manifest = self._verify_release(current)
        record = read_json(record_path)
        phase = record.get("phase")
        if phase == "completed":
            expected_release = record.get("target_release")
            expected_version = record.get("health_version") or record.get("version")
            expected_fingerprint = record.get("migration_fingerprint")
        elif phase in {"rollback_completed", "rolled_back"}:
            expected_release = record.get("previous_release")
            expected_version = record.get("health_version") or record.get("rollback_health_version")
            expected_fingerprint = record.get("previous_migration_fingerprint")
        else:
            raise GuardError("last deployment is not successful")
        if not isinstance(expected_release, str) or Path(expected_release).resolve() != current:
            raise GuardError("current release differs from successful deployment")
        if not isinstance(expected_version, str) or manifest.get("version") != expected_version:
            raise GuardError("release version is unproven")
        if not isinstance(expected_fingerprint, str) or not SHA256_RE.fullmatch(expected_fingerprint) or manifest.get("migration_fingerprint") != expected_fingerprint:
            raise GuardError("release migration fingerprint is unproven")
        recorded_signature = record.get("migration_signature_after")
        if not recorded_signature:
            raise GuardError("migration signature is unproven")
        current_signature = self.migration_signature()
        if current_signature != recorded_signature:
            raise GuardError("migration signature drift")
        return {"version": expected_version, "release": str(current), "migration_signature": current_signature}

    def _verify_release(self, release: Path) -> Dict[str, Any]:
        manifest = read_json(release / "manifest.json")
        files = manifest.get("files")
        if not isinstance(files, dict) or not isinstance(manifest.get("version"), str):
            raise GuardError("release manifest is incomplete")
        fingerprint = manifest.get("migration_fingerprint")
        if not isinstance(fingerprint, str) or not re.fullmatch(r"[a-f0-9]{64}", fingerprint):
            raise GuardError("release migration fingerprint is missing")
        actual_files = set()
        try:
            for path in release.rglob("*"):
                if path.is_symlink():
                    raise GuardError("release contains a symlink")
                if path.is_file():
                    actual_files.add(str(path.relative_to(release)))
        except OSError as error:
            raise GuardError("release file list is unavailable") from error
        if actual_files != set(files) | {"manifest.json"}:
            raise GuardError("release file list drift")
        for name, expected in files.items():
            relative = Path(str(name))
            if relative.is_absolute() or ".." in relative.parts or not isinstance(expected, str) or not re.fullmatch(r"[a-f0-9]{64}", expected):
                raise GuardError("release manifest contains an unsafe file")
            path = release / relative
            try:
                if path.stat().st_size > MAX_RELEASE_FILE_BYTES:
                    raise GuardError("release file is too large")
                digest = hashlib.sha256()
                with path.open("rb") as stream:
                    for block in iter(lambda: stream.read(1024 * 1024), b""):
                        digest.update(block)
            except (OSError, GuardError) as error:
                raise GuardError("release file is unavailable") from error
            if digest.hexdigest() != expected:
                raise GuardError("release file digest drift")
        return manifest

    def migration_signature(self) -> str:
        query = "SELECT filename, checksum FROM schema_migrations ORDER BY filename"
        code, output = run_command([
            "runuser", "-u", "postgres", "--", "psql", "-X", "-At", "-v", "ON_ERROR_STOP=1",
            "-d", self.config.database, "-c", query,
        ])
        if code != 0 or not output or len(output) > MAX_COMMAND_OUTPUT:
            raise GuardError("migration signature unavailable")
        return hashlib.sha256(output).hexdigest()

    def _redis_ok(self) -> bool:
        environment = {"PATH": os.environ.get("PATH", "/usr/bin:/bin")}
        if self.config.redis_password_file:
            try:
                password = read_limited(self.config.redis_password_file, 4096).decode("utf-8").strip()
            except (OSError, UnicodeError, GuardError):
                return False
            environment["REDISCLI_AUTH"] = password
        code, output = run_command([
            self.config.redis_cli, "-h", self.config.redis_host, "-p", str(self.config.redis_port), "PING",
        ], timeout=3, env=environment)
        return code == 0 and output.strip() == b"PONG"

    def _postgres_ok(self) -> bool:
        code, output = run_command([
            "runuser", "-u", "postgres", "--", "psql", "-X", "-At", "-v", "ON_ERROR_STOP=1",
            "-d", self.config.database, "-c", "SELECT 1",
        ], timeout=3)
        return code == 0 and output.strip() == b"1"

    def snapshot(self) -> Dict[str, Any]:
        systemd: Dict[str, str] = {}
        snapshot: Dict[str, Any] = {"at": utc_now(), "service": {}, "probes": [], "gates": {}}
        try:
            systemd = self._systemd()
            pid = int(systemd.get("MainPID", "0"))
            identity = read_proc_identity(pid)
            current = (self.config.root / "current").resolve()
            expected_exe = str((current / "sub2api").resolve())
            active = systemd.get("ActiveState") == "active" and systemd.get("SubState") == "running"
            identity_ok = identity.get("exe") == expected_exe and identity.get("cwd") == str(current)
            snapshot["service"] = {"active": active, "pid": pid, "identity": identity, "identity_ok": identity_ok}
        except (GuardError, ValueError, OSError):
            snapshot["service"] = {"active": False, "identity_ok": False}
            identity = None
        policy_ok, policy_reason = self._policy_ok(systemd) if systemd else (False, "service state unavailable")
        snapshot["gates"]["policy"] = policy_ok
        if not policy_ok:
            snapshot["policy_reason"] = policy_reason
        try:
            deployment = self._deployment()
            snapshot["deployment"] = deployment
            snapshot["gates"]["deployment"] = True
        except GuardError as error:
            snapshot["gates"]["deployment"] = False
            snapshot["deployment_reason"] = safe_reason(str(error))
        snapshot["gates"]["postgres"] = self._postgres_ok()
        snapshot["gates"]["redis"] = self._redis_ok()
        resources = read_resources(self.config)
        snapshot["resources"] = resources
        snapshot["gates"]["resources"] = resources.get("ok") is True
        for probe in self.config.probes:
            snapshot["probes"].append(probe_once(probe, self.config.probe_timeout_seconds))
        categories = [item.get("category") for item in snapshot["probes"]]
        versions = [item.get("version") for item in snapshot["probes"] if item.get("kind") == "version"]
        snapshot["probe_class"] = (
            "success" if categories and all(item == "success" for item in categories)
            else "transport_failure" if categories and all(item in {"timeout", "connection"} for item in categories)
            else "server_error" if any(item == "server_error" for item in categories)
            else "manual_hold" if any(item in {"manual_hold", "contract_drift", "bad_payload"} for item in categories)
            else "partial_or_unknown"
        )
        snapshot["probe_versions"] = versions
        deployment_version = snapshot.get("deployment", {}).get("version")
        if snapshot["probe_class"] == "success":
            version_ok = bool(deployment_version) and len(versions) == 1 and versions[0] == deployment_version
        elif snapshot["probe_class"] == "transport_failure":
            version_ok = bool(deployment_version) and self.state.get("last_probe_version") == deployment_version
        else:
            version_ok = False
        snapshot["gates"]["probe_version"] = version_ok
        snapshot["all_gates"] = bool(snapshot["gates"]) and all(snapshot["gates"].values())
        snapshot["identity"] = identity
        return snapshot

    def _cooldown_active(self) -> bool:
        value = self.state.get("last_action_at")
        if not value:
            return False
        try:
            previous = dt.datetime.fromisoformat(str(value))
            elapsed = self.clock() - previous.timestamp()
        except (TypeError, ValueError, OverflowError):
            return True
        return elapsed < self.config.cooldown_seconds or elapsed < 0

    @staticmethod
    def _same_identity(left: Any, right: Any) -> bool:
        return isinstance(left, dict) and isinstance(right, dict) and left.get("pid") == right.get("pid") and left.get("starttime") == right.get("starttime") and left.get("exe") == right.get("exe")

    def run_once(self) -> Dict[str, Any]:
        maintenance, maintenance_reason = check_maintenance(self.config.maintenance_path)
        if maintenance:
            self.state["last_decision"] = "skip_maintenance"
            self.state["last_observation_at"] = utc_now()
            self.save()
            self.audit("skip", reason=maintenance_reason)
            return {"decision": "skip_maintenance"}
        if self.state.get("action_in_progress"):
            self.state["handover_pending"] = True
            self.state["last_decision"] = "handover_action_uncertain"
            self.save()
            self.audit("handover_required", reason="previous action has no durable result")
            return {"decision": "handover_action_uncertain"}
        now_epoch = self.clock()
        previous_sample = self.state.get("last_sample_epoch")
        if self.config.sample_interval_seconds > 0 and isinstance(previous_sample, (int, float)):
            if now_epoch - previous_sample < self.config.sample_interval_seconds:
                self.state["last_decision"] = "skip_sample_interval"
                self.save()
                return {"decision": "skip_sample_interval"}
        snapshot = self.snapshot()
        self.state["last_sample_epoch"] = now_epoch
        self.state["last_observation_at"] = snapshot["at"]
        if snapshot.get("probe_class") == "success" and snapshot.get("gates", {}).get("probe_version"):
            versions = snapshot.get("probe_versions", [])
            if versions:
                self.state["last_probe_version"] = versions[0]
        self.state["last_snapshot"] = {
            "at": snapshot["at"], "service": snapshot.get("service", {}),
            "gates": snapshot.get("gates", {}), "probe_class": snapshot.get("probe_class"),
            "probe_versions": snapshot.get("probe_versions", []), "resources": snapshot.get("resources", {}),
        }
        post_restart = self.state.get("post_restart")
        if post_restart:
            healthy = snapshot.get("all_gates") is True and snapshot.get("probe_class") == "success"
            if healthy:
                post_restart["success_streak"] = int(post_restart.get("success_streak", 0)) + 1
                if post_restart["success_streak"] >= 2:
                    self.state["post_restart"] = None
                    self.state["failure_streak"] = 0
                    self.state["last_decision"] = "recovered"
                    self.save()
                    self.audit("recovered", action_id=post_restart.get("action_id"))
                    return {"decision": "recovered"}
            else:
                deadline = post_restart.get("grace_deadline_epoch")
                if isinstance(deadline, (int, float)) and now_epoch < deadline:
                    post_restart["last_failed_at"] = utc_now()
                    self.state["last_decision"] = "await_recovery_grace"
                    self.save()
                    self.audit("await_recovery", action_id=post_restart.get("action_id"), reason="startup grace")
                    return {"decision": "await_recovery_grace"}
                post_restart["failed"] = True
                self.state["handover_pending"] = True
                self.state["last_decision"] = "handover_recovery_failed"
                self.save()
                self.audit("handover_required", reason="post-restart health did not pass")
                return {"decision": "handover_recovery_failed"}
            self.state["last_decision"] = "await_recovery"
            self.save()
            return {"decision": "await_recovery", "success_streak": post_restart["success_streak"]}
        transport_failure = snapshot.get("probe_class") == "transport_failure"
        same_process = self._same_identity(self.state.get("failure_identity"), snapshot.get("identity"))
        if transport_failure and snapshot.get("all_gates") is True and snapshot.get("service", {}).get("identity_ok") is True:
            self.state["failure_streak"] = int(self.state.get("failure_streak", 0)) + 1 if same_process else 1
            self.state["failure_identity"] = snapshot.get("identity")
        else:
            self.state["failure_streak"] = 0
            self.state["failure_identity"] = None
        eligible = (
            transport_failure and snapshot.get("all_gates") is True
            and snapshot.get("service", {}).get("active") is True
            and snapshot.get("service", {}).get("identity_ok") is True
            and self.state["failure_streak"] >= 3
            and self.state.get("armed") is True
            and self.state.get("manual_pause") is not True
            and self.state.get("handover_pending") is not True
            and not self._cooldown_active()
        )
        if eligible:
            action_id = hashlib.sha256((utc_now() + str(snapshot["identity"])).encode()).hexdigest()[:20]
            self.state["action_in_progress"] = {"action_id": action_id, "started_at": utc_now(), "pid": snapshot["identity"]["pid"]}
            self.state["last_decision"] = "restart_intent_persisted"
            self.save()
            self.audit("restart_intent", action_id=action_id, pid=snapshot["identity"]["pid"])
            code, _ = run_command(["systemctl", "restart", SERVICE_NAME], timeout=15)
            self.state["action_in_progress"] = None
            self.state["last_action_at"] = utc_now()
            if code != 0:
                self.state["handover_pending"] = True
                self.state["last_decision"] = "restart_failed_handover"
                self.save()
                self.audit("restart_failed", action_id=action_id)
                return {"decision": "restart_failed_handover"}
            self.state["post_restart"] = {
                "action_id": action_id,
                "success_streak": 0,
                "grace_deadline_epoch": self.clock() + self.config.recovery_grace_seconds,
            }
            self.state["failure_streak"] = 0
            self.state["failure_identity"] = None
            self.state["last_decision"] = "restart_issued"
            self.save()
            self.audit("restart_issued", action_id=action_id)
            return {"decision": "restart_issued", "action_id": action_id}
        if self.state.get("armed") and transport_failure and self.state["failure_streak"] >= 3:
            self.state["last_decision"] = "blocked"
            self.save()
            self.audit("blocked", reason="safety gate, pause, cooldown or handover")
            return {"decision": "blocked"}
        self.state["last_decision"] = "observe"
        self.save()
        return {"decision": "observe", "failure_streak": self.state["failure_streak"]}


def with_lock(path: Path):
    path.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
    stream = path.open("a+")
    try:
        fcntl.flock(stream, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError as error:
        stream.close()
        if error.errno in {errno.EACCES, errno.EAGAIN}:
            raise GuardError("deployment lock is busy") from None
        raise
    return stream


def control(config: GuardConfig, command: str, owner: str = "", note: str = "") -> Dict[str, Any]:
    state_path = config.state_dir / "state.json"
    audit_path = config.state_dir / "audit.jsonl"
    state = load_state(state_path)
    if command == "arm":
        state["armed"] = True
        event = "armed"
    elif command == "disarm":
        state["armed"] = False
        event = "disarmed"
    elif command == "pause":
        state["manual_pause"] = True
        state["armed"] = False
        event = "manual_pause"
    elif command == "resume":
        state["manual_pause"] = False
        state["armed"] = False
        event = "manual_resume_requires_rearm"
    elif command == "handover":
        state["handover_pending"] = True
        state["armed"] = False
        state["handover"] = {"owner": safe_reason(owner, 80), "note": safe_reason(note, 240), "at": utc_now()}
        event = "handover_recorded"
    elif command == "recover":
        state["handover_pending"] = False
        state["action_in_progress"] = None
        state["post_restart"] = None
        state["failure_streak"] = 0
        state["failure_identity"] = None
        state["armed"] = False
        state["handover_ack"] = {"owner": safe_reason(owner, 80), "note": safe_reason(note, 240), "at": utc_now()}
        event = "recovery_acknowledged_requires_rearm"
    else:
        raise GuardError("unknown control command")
    atomic_json(state_path, state)
    append_audit(audit_path, event, owner=owner, note=note)
    return {"command": command, "armed": state["armed"], "manual_pause": state["manual_pause"], "handover_pending": state["handover_pending"]}


def read_audit(path: Path, count: int) -> List[Dict[str, Any]]:
    if not path.exists():
        return []
    data = read_limited(path, MAX_AUDIT_BYTES)
    lines = data.splitlines()[-max(1, min(count, 100)):]
    result = []
    for line in lines:
        try:
            item = json.loads(line.decode("utf-8"))
            if isinstance(item, dict):
                result.append(item)
        except (UnicodeError, ValueError):
            continue
    return result


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["run", "status", "audit", "arm", "disarm", "pause", "resume", "handover", "recover"])
    parser.add_argument("--config", type=Path, default=Path(DEFAULT_CONFIG))
    parser.add_argument("--owner", default="")
    parser.add_argument("--note", default="")
    parser.add_argument("--count", type=int, default=20)
    parser.add_argument("--json", action="store_true")
    return parser


def main(argv: Optional[Sequence[str]] = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        config = GuardConfig.load(args.config)
        if args.command == "status":
            value = load_state(config.state_dir / "state.json")
        elif args.command == "audit":
            value = {"entries": read_audit(config.state_dir / "audit.jsonl", args.count)}
        else:
            lock = with_lock(config.lock_path)
            try:
                if args.command == "run":
                    value = HealthGuard(config).run_once()
                else:
                    value = control(config, args.command, args.owner, args.note)
            finally:
                fcntl.flock(lock, fcntl.LOCK_UN)
                lock.close()
        print(json.dumps(value, ensure_ascii=True, sort_keys=True))
        return 0
    except GuardError as error:
        print(json.dumps({"error": safe_reason(str(error))}, ensure_ascii=True))
        return 0 if str(error) == "deployment lock is busy" else 2


if __name__ == "__main__":
    raise SystemExit(main())
