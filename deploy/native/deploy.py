#!/usr/bin/env python3
"""Install verified native releases and provide controlled code rollback."""
import argparse
from contextlib import contextmanager
import datetime as dt
import fcntl
import hashlib
import http.client
import ipaddress
import json
import os
from pathlib import Path
import re
import shutil
import socket
import ssl
import subprocess
import tarfile
import tempfile
import time
import urllib.request
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit, urlunsplit


VERSION_RE = re.compile(r'[0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9.-]+)?')
RUNTIME_VERSION_RE = re.compile(
    r'Sub2API\s+(?P<version>[^\s]+)\s+\(commit:\s*(?P<commit>[^,\s]+),'
)
SHA256_RE = re.compile(r'[a-f0-9]{64}')
HASH_BLOCK_SIZE = 1024 * 1024
DEPLOY_LOCK_PATH = '/run/lock/sub2api-deploy.lock'


def run(args):
    result = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if result.returncode:
        raise RuntimeError(Path(args[0]).name + ' failed; inspect its service log locally')
    return result.stdout


def file_sha256(path):
    """Hash a file without loading the whole file into memory."""
    digest = hashlib.sha256()
    with Path(path).open('rb') as stream:
        for block in iter(lambda: stream.read(HASH_BLOCK_SIZE), b''):
            digest.update(block)
    return digest.hexdigest()


def _validate_manifest(destination):
    entries = list(destination.rglob('*'))
    if any(path.is_symlink() for path in entries):
        raise ValueError('release contains a symlink')
    manifest = json.loads((destination / 'manifest.json').read_text())
    if manifest.get('dirty_source') or manifest.get('os') != 'linux' or manifest.get('build_type') != 'source':
        raise ValueError('only clean, native source releases may be deployed')
    files = manifest.get('files')
    if not isinstance(files, dict):
        raise ValueError('release manifest has no file list')
    actual = {str(p.relative_to(destination)) for p in entries if p.is_file()}
    if actual != set(files) | {'manifest.json'}:
        raise ValueError('unexpected release files')
    for name, digest in files.items():
        path = destination / name
        if Path(name).is_absolute() or '..' in Path(name).parts:
            raise ValueError('unsafe release file')
        if not SHA256_RE.fullmatch(digest) or file_sha256(path) != digest:
            raise ValueError('invalid release file: ' + name)
    if not isinstance(manifest.get('version'), str) or not VERSION_RE.fullmatch(manifest['version']):
        raise ValueError('invalid version')
    host_arch = {'x86_64': 'amd64', 'aarch64': 'arm64', 'arm64': 'arm64'}.get(os.uname().machine)
    if manifest.get('arch') != host_arch:
        raise ValueError('release does not match host architecture')
    return manifest


def verify_release(archive, expected_sha256, destination):
    if not SHA256_RE.fullmatch(expected_sha256):
        raise ValueError('SHA256 must be supplied from the trusted release manifest')
    if file_sha256(archive) != expected_sha256:
        raise ValueError('release checksum mismatch')
    with tarfile.open(archive, 'r:gz') as tar:
        names = set()
        for member in tar.getmembers():
            path = Path(member.name)
            if path.is_absolute() or '..' in path.parts or member.name in names or not (member.isfile() or member.isdir()):
                raise ValueError('unsafe release member')
            names.add(member.name)
        # Members were validated as regular files/directories above. Keep this
        # compatible with the system Python versions used on production hosts.
        tar.extractall(destination)
    return _validate_manifest(destination)


def verify_installed_release(release, releases):
    """Validate a release directory and reject paths outside the release root."""
    release = Path(release)
    releases = Path(releases).resolve()
    if not release.is_dir() or release.is_symlink():
        raise ValueError('release directory is missing or is a symlink')
    resolved = release.resolve()
    if resolved.parent != releases:
        raise ValueError('release is outside the release directory')
    return _validate_manifest(resolved)


def runtime_identity(release):
    """Read the version embedded in a release binary without starting the server."""
    binary = Path(release) / 'sub2api'
    if not binary.is_file() or binary.is_symlink():
        raise ValueError('release binary is missing')
    try:
        result = subprocess.run(
            [str(binary), '--version'],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=5,
            check=False,
        )
    except (OSError, subprocess.SubprocessError):
        raise ValueError('release binary version probe failed') from None
    if result.returncode != 0:
        raise ValueError('release binary version probe failed')
    output = (result.stdout or b'') + (result.stderr or b'')
    match = RUNTIME_VERSION_RE.search(output[:16 * 1024].decode('utf-8', errors='replace'))
    if not match:
        raise ValueError('release binary did not report a recognized version')
    return {'version': match.group('version'), 'commit': match.group('commit')}


def verify_runtime_identity(release, manifest):
    identity = runtime_identity(release)
    if identity['version'] != manifest.get('version') or identity['commit'] != manifest.get('commit'):
        raise ValueError(
            'release binary identity does not match manifest '
            f"(binary {identity['version']} {identity['commit']}, "
            f"manifest {manifest.get('version')} {manifest.get('commit')})"
        )
    return identity


def migration_signature(database):
    data = run(['runuser', '-u', 'postgres', '--', 'psql', '-X', '-At', '-d', database,
                '-c', 'SELECT filename, checksum FROM schema_migrations ORDER BY filename'])
    return hashlib.sha256(data).hexdigest()


def activate(target, current):
    pending = current.with_name('current.new')
    pending.unlink(missing_ok=True)
    try:
        pending.symlink_to(target)
        os.replace(pending, current)
        _fsync_directory(current.parent)
    finally:
        pending.unlink(missing_ok=True)


def _fsync_directory(directory):
    descriptor = os.open(directory, os.O_RDONLY)
    try:
        os.fsync(descriptor)
    finally:
        os.close(descriptor)


def record_deployment(root, record):
    """Persist recovery information atomically before switching current."""
    descriptor, name = tempfile.mkstemp(prefix='.deployment-', dir=root)
    pending = Path(name)
    try:
        with os.fdopen(descriptor, 'w') as stream:
            json.dump(record, stream, indent=2)
            stream.write('\n')
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(pending, root / 'last-deployment.json')
        _fsync_directory(root)
    finally:
        pending.unlink(missing_ok=True)


@contextmanager
def deployment_lock(path):
    """Serialize deploy and rollback commands using one non-blocking lock."""
    path = Path(path)
    try:
        lock = open(path, 'a+', encoding='ascii')
    except OSError as error:
        raise RuntimeError('cannot open deployment lock: ' + str(error)) from None
    try:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            raise RuntimeError('another deployment or rollback is already running') from None
        yield
    finally:
        try:
            fcntl.flock(lock, fcntl.LOCK_UN)
        finally:
            lock.close()


def _health_urls(url, *, allow_public=False):
    parsed = urlsplit(str(url))
    if parsed.scheme not in {'http', 'https'} or parsed.username or parsed.password or parsed.query or parsed.fragment:
        raise ValueError('health URL must be a direct HTTP(S) URL without credentials or query parameters')
    suffix = '/api/v1/settings/public'
    loopback = parsed.hostname in {'127.0.0.1', 'localhost', '::1'}
    if not loopback and not allow_public:
        raise ValueError('health URL must use a loopback host')
    if allow_public and not loopback and parsed.scheme != 'https':
        raise ValueError('public health URL must use HTTPS')
    if parsed.path.rstrip('/') not in {'', suffix}:
        raise ValueError('health URL must use the root or fixed settings path')
    base = urlunsplit((parsed.scheme, parsed.netloc, '', '', '')).rstrip('/')
    return [base + '/health', base + '/setup/status', base + suffix]


def _public_origin(value):
    """Return a validated IP literal for --public-health-origin, or None."""
    if value is None:
        return None
    try:
        return str(ipaddress.ip_address(str(value)))
    except ValueError:
        raise ValueError('public health origin must be an IP address') from None


class _PinnedHTTPSConnection(http.client.HTTPSConnection):
    """Connect to a fixed origin IP but keep the URL host for SNI and certificate checks."""

    def __init__(self, host, *, origin, **kwargs):
        kwargs['context'] = ssl.create_default_context()
        super().__init__(host, **kwargs)
        self._pinned_origin = origin
        self._pinned_context = kwargs['context']

    def connect(self):
        sock = socket.create_connection((self._pinned_origin, self.port or 443), self.timeout)
        try:
            self.sock = self._pinned_context.wrap_socket(sock, server_hostname=self.host)
        except BaseException:
            sock.close()
            raise


class _PinnedHTTPSHandler(urllib.request.HTTPSHandler):
    def __init__(self, origin):
        super().__init__()
        self._origin = origin

    def https_open(self, request):
        return self.do_open(lambda host, **kwargs: _PinnedHTTPSConnection(host, origin=self._origin, **kwargs), request)


def _health_json(url, timeout=3, origin=None):
    request = urllib.request.Request(
        url,
        headers={
            'Accept': 'application/json',
            # Some production edge protections reject urllib's default empty
            # user agent even for an otherwise public health endpoint.
            'User-Agent': 'sub2api-deploy-health/1',
        },
        method='GET',
    )
    opener = urllib.request.build_opener(urllib.request.HTTPRedirectHandler())
    # A redirect handler that returns None is still followed by urllib's default
    # handler in some Python versions. Use a private opener with an explicit
    # refusal so a health check cannot leave the loopback origin.
    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, request, fp, code, msg, headers, newurl):
            return None
    handlers = [NoRedirect]
    if origin is not None:
        # During a rolling release the edge may route to the other, older node.
        # Pinning the origin checks this node through its public HTTPS entry.
        handlers.append(_PinnedHTTPSHandler(origin))
    opener = urllib.request.build_opener(*handlers)
    with opener.open(request, timeout=timeout) as response:
        body = response.read(64 * 1024 + 1)
        if len(body) > 64 * 1024:
            raise RuntimeError('health response too large')
        import json as _json
        return int(response.status), _json.loads(body.decode('utf-8'))


def health(url, version, *, allow_public=False, origin=None):
    urls = _health_urls(url, allow_public=allow_public)
    if origin is not None and (not allow_public or not urls[0].startswith('https://')):
        raise ValueError('public health origin requires a public HTTPS health URL')
    for _ in range(45):
        try:
            status, liveness = _health_json(urls[0], origin=origin)
            marker = liveness.get('status') if isinstance(liveness, dict) else None
            if status < 200 or status >= 300 or not isinstance(marker, str) or marker.strip().lower() not in {'ok', 'healthy', 'ready', 'running', 'operational', 'complete', 'completed'}:
                raise RuntimeError('liveness check failed')
            status, readiness = _health_json(urls[1], origin=origin)
            readiness_data = readiness.get('data', readiness) if isinstance(readiness, dict) else None
            if status < 200 or status >= 300 or readiness_data.get('needs_setup') is not False:
                raise RuntimeError('readiness check failed')
            status, settings = _health_json(urls[2], origin=origin)
            settings_data = settings.get('data', settings) if isinstance(settings, dict) else None
            if status >= 200 and status < 300 and settings_data.get('version') == version:
                return True
        except (HTTPError, URLError, OSError, RuntimeError, ValueError, TypeError, AttributeError):
            pass
        time.sleep(1)
    return False


def release_health(args, version):
    if not health(args.health_url, version):
        return False
    public_url = getattr(args, 'public_health_url', None)
    origin = _public_origin(getattr(args, 'public_health_origin', None))
    return not public_url or health(public_url, version, allow_public=True, origin=origin)


def _next_attempt(root):
    try:
        value = json.loads((root / 'last-deployment.json').read_text()).get('attempt', 0)
        return int(value) + 1
    except (OSError, ValueError, TypeError, json.JSONDecodeError):
        return 1


def _backup_reference(output):
    """Return a backup path after verifying its sidecar and file digest."""
    if not isinstance(output, (bytes, bytearray)) or len(output) > 64 * 1024:
        raise RuntimeError('backup tool output is invalid or too large')
    lines = [line.strip() for line in output.decode(errors='replace').splitlines() if line.strip()]
    if not lines:
        raise RuntimeError('backup tool returned no backup path')
    reference = lines[-1]
    if '\x00' in reference or '\n' in reference or not reference.startswith('/'):
        raise RuntimeError('backup tool returned an invalid backup path')
    backup = Path(reference)
    if not backup.is_file() or backup.is_symlink():
        raise RuntimeError('backup archive is missing or is a symlink')
    checksum = backup.with_name(backup.name + '.sha256')
    if not checksum.is_file() or checksum.is_symlink():
        raise RuntimeError('backup archive checksum sidecar is missing')
    if checksum.stat().st_size > 4096:
        raise RuntimeError('backup archive checksum sidecar is too large')
    checksum_text = checksum.read_text(encoding='ascii').strip()
    match = re.fullmatch(r'([a-f0-9]{64})[ \t]+(.+)', checksum_text)
    if not match or match.group(2) != backup.name:
        raise RuntimeError('backup archive checksum sidecar is invalid')
    actual = file_sha256(backup)
    if actual != match.group(1):
        raise RuntimeError('backup archive checksum mismatch')
    return reference, actual


def _release_manifest_equal(left, right):
    return (
        left.get('version') == right.get('version')
        and left.get('commit') == right.get('commit')
        and left.get('files') == right.get('files')
        and left.get('migration_fingerprint') == right.get('migration_fingerprint')
    )


def _migration_fingerprint(manifest):
    value = manifest.get('migration_fingerprint')
    return value if isinstance(value, str) and SHA256_RE.fullmatch(value) else None


def _restore_service(service, was_active):
    if not was_active:
        return {'state': 'was_inactive'}
    try:
        run(['systemctl', 'start', service])
        return {'state': 'started'}
    except BaseException as error:
        return {'state': 'start_failed', 'error': str(error) or 'unknown error'}


def _persist_failure(root, record):
    """Best effort only. The original exception must remain the failure signal."""
    try:
        record_deployment(root, record)
    except BaseException as error:
        record['record_write_error'] = str(error) or 'unknown error'


def prepare_release(archive, expected_sha256, releases):
    """Return a validated persistent stage, reusing one for the same archive digest."""
    if not SHA256_RE.fullmatch(expected_sha256):
        raise ValueError('SHA256 must be supplied from the trusted release manifest')
    releases = Path(releases)
    archive = Path(archive)
    if file_sha256(archive) != expected_sha256:
        raise ValueError('release checksum mismatch')
    staged = releases / ('.staged-' + expected_sha256)
    binding = staged.with_name(staged.name + '.binding.json')
    if staged.exists():
        if not staged.is_dir() or staged.is_symlink():
            raise ValueError('staged release path is not a directory')
        try:
            saved_binding = json.loads(binding.read_text())
        except (OSError, ValueError, TypeError, json.JSONDecodeError):
            raise ValueError('staged release has no valid archive binding') from None
        if saved_binding.get('archive_sha256') != expected_sha256:
            raise ValueError('staged release archive binding mismatch')
        manifest = _validate_manifest(staged)
        if saved_binding.get('version') != manifest.get('version') or saved_binding.get('commit') != manifest.get('commit'):
            raise ValueError('staged release binding does not match its manifest')
        return staged, manifest, True
    stage = Path(tempfile.mkdtemp(prefix='.release-', dir=releases))
    try:
        manifest = verify_release(archive, expected_sha256, stage)
        os.replace(stage, staged)
        binding_record = {
            'archive_sha256': expected_sha256,
            'version': manifest['version'],
            'commit': manifest.get('commit'),
        }
        descriptor, name = tempfile.mkstemp(prefix='.binding-', dir=releases)
        pending = Path(name)
        try:
            with os.fdopen(descriptor, 'w') as stream:
                json.dump(binding_record, stream, sort_keys=True)
                stream.write('\n')
                stream.flush()
                os.fsync(stream.fileno())
            os.replace(pending, binding)
            directory = os.open(releases, os.O_RDONLY)
            try:
                os.fsync(directory)
            finally:
                os.close(directory)
        finally:
            pending.unlink(missing_ok=True)
        return staged, manifest, False
    except BaseException:
        if stage.exists():
            shutil.rmtree(stage)
        if staged.exists() and not binding.exists():
            shutil.rmtree(staged)
        raise


def _same_release_path(path, expected, releases):
    return Path(path).resolve() == Path(expected).resolve() and Path(path).resolve().parent == Path(releases).resolve()


def _record_is_current(root, record):
    """Return whether the durable record still belongs to this operation."""
    try:
        saved = json.loads((Path(root) / 'last-deployment.json').read_text())
    except (OSError, ValueError, TypeError, json.JSONDecodeError):
        return False
    return (
        saved.get('attempt') == record.get('attempt')
        and saved.get('target_release') == record.get('target_release')
        and saved.get('version') == record.get('version')
    )


def _current_is_target(root, target, releases):
    current = Path(root) / 'current'
    return current.is_symlink() and _same_release_path(current.resolve(), target, releases)


def _service_active(service):
    return subprocess.run(['systemctl', 'is-active', '--quiet', service]).returncode == 0


# Reviewed additive change: only 253_group_image_price_8k.sql (nullable, no default).
# The second origin must see the already migrated signature on its local replica.
# Keep this exception directional and pinned to the exact source and DB states.
IMAGE_8K_PREVIOUS = 'c44740a83252a93e4e5f378a3c4dbf9c5ec10589f28e11bab152bcb33824c84c'
IMAGE_8K_TARGET = '13fdfb920d6e56df933dfcecb4a3687ef69a0ba00baf1ac7f6e54859d6074ad1'
IMAGE_8K_BEFORE = '7aa99920a24b4d776a8e4c8f3371ef35ebf3a56911d426fee61443d73459fe7e'
IMAGE_8K_AFTER = 'fadb3a7979c578abfc0f3e43823d6250155a7ffa660dc3ad984b8daaaf04ed56'

# Reviewed additive change: only 259_kiro_usage_meters.sql (a new standalone
# table and its two indexes; no existing table is touched). 0.2.32-aibj.36 ->
# the Kiro self-use release. The signature depends on the database collation:
# production (Ubuntu glibc en_US.UTF-8) ignores '_' when ordering filenames, so
# BEFORE is the state image_price_8k left behind (IMAGE_8K_AFTER, read back on
# both nodes on 2026-12-26) and AFTER appends the 259 row to that order. A
# byte-order (C/musl) database gives different values and is refused.
KIRO_METERS_PREVIOUS = IMAGE_8K_TARGET
KIRO_METERS_TARGET = '8d0248d7fb40e9c00d02943d04f78f376a512e84a0e38c4f03579efebe21b84c'
KIRO_METERS_BEFORE = IMAGE_8K_AFTER
KIRO_METERS_AFTER = 'a4f29588b663222c8eed0e4d894c80e3f0cf0f593e0f221047215a6f65f3e9a3'

# Reviewed change: only 260_codex_device_claude_group.sql, which widens the
# group_id CHECK on the two short-lived pairing tables from (9, 11, 12) to
# (9, 11, 12, 18). Rows the previous release writes still pass, and it rejects
# group 18 in code, so it keeps working on the migrated database. BEFORE is the
# kiro_usage_meters result read back on both nodes on 2026-12-26; AFTER appends
# the 260 row in the production (glibc en_US.UTF-8) filename order.
CLAUDE_GROUP_PREVIOUS = KIRO_METERS_TARGET
CLAUDE_GROUP_TARGET = '5e43af53ee14ebddcda4bedee912258619a942b73d4d3326771df9a97f8e1c25'
CLAUDE_GROUP_BEFORE = KIRO_METERS_AFTER
CLAUDE_GROUP_AFTER = '089ae119c556e165bcda2a54e945cadf8c927bb50d85bf61cc7c28c07353c03a'

# Reviewed change: only 254_allow_8k_image_usage.sql, which replaces the
# existing image billing CHECK with the 8K value while preserving the prior
# exemptions. It is NOT VALID, so existing rows are not rechecked and the
# 0.2.32 release can read the migrated database. The migration runner hashes
# trimmed SQL content. BEFORE and AFTER were read back from both production
# nodes using their database collation on 2026-12-28.
IMAGE_USAGE_254_PREVIOUS = CLAUDE_GROUP_TARGET
IMAGE_USAGE_254_TARGET = '5ac9d118b0d8e905f1a8be82f1ae6439a6e8cbcf06d0de65b99bdef6b5e15263'
IMAGE_USAGE_254_BEFORE = CLAUDE_GROUP_AFTER
IMAGE_USAGE_254_AFTER = '37b3343fd8b0654014483efd1b1a6cca16388701e7b294955015863994943cb1'

# Reviewed additive change: only 255_recreate_ops_alert_silences.sql, which
# recreates the standalone ops alert silences table and lookup index when the
# historical 037 migration's Down section left them absent. Existing tables
# and columns are untouched, and IF NOT EXISTS makes the repair idempotent.
ALERT_SILENCES_PREVIOUS = '5ac9d118b0d8e905f1a8be82f1ae6439a6e8cbcf06d0de65b99bdef6b5e15263'
ALERT_SILENCES_TARGET = '94fbcbee8bb1874a7ca72e8947e865a358be723484fb4353b0f5d88448e63f87'
ALERT_SILENCES_BEFORE = '37b3343fd8b0654014483efd1b1a6cca16388701e7b294955015863994943cb1'
ALERT_SILENCES_AFTER = '754fd31ed490948123a3129a669f86b832523e2f7be1bced0c610f01634bf017'

# Each entry permits exactly one directional transition and requires its own
# root-only approval file under /opt/sub2api/ops.
# 261 adds an independent outbox and a partial index. The old binary does
# not use them. Require a matching rehearsal approval on each origin.
PROMOTION_PREVIOUS = ALERT_SILENCES_TARGET
PROMOTION_TARGET = '754cfbc72f76335ab42826a103c49b139c56cbd4e0476e2f6ad135b283560692'
PROMOTION_BEFORE = ALERT_SILENCES_AFTER
PROMOTION_AFTER = 'ce948548bb2f4c18dc07f7128c11242a04fd8569fa6c09e404e257bdc3e5851b'

ADDITIVE_TRANSITIONS = (
    {'name': 'image_price_8k', 'previous': IMAGE_8K_PREVIOUS, 'target': IMAGE_8K_TARGET,
     'before': IMAGE_8K_BEFORE, 'after': IMAGE_8K_AFTER, 'approval': 'image-8k-approval.json'},
    {'name': 'kiro_usage_meters', 'previous': KIRO_METERS_PREVIOUS, 'target': KIRO_METERS_TARGET,
     'before': KIRO_METERS_BEFORE, 'after': KIRO_METERS_AFTER, 'approval': 'kiro-meters-approval.json'},
    {'name': 'codex_claude_group', 'previous': CLAUDE_GROUP_PREVIOUS, 'target': CLAUDE_GROUP_TARGET,
     'before': CLAUDE_GROUP_BEFORE, 'after': CLAUDE_GROUP_AFTER, 'approval': 'claude-group-approval.json'},
    {'name': 'image_usage_254', 'previous': IMAGE_USAGE_254_PREVIOUS, 'target': IMAGE_USAGE_254_TARGET,
     'before': IMAGE_USAGE_254_BEFORE, 'after': IMAGE_USAGE_254_AFTER,
     'approval': 'image-usage-254-approval.json'},
    {'name': 'ops_alert_silences', 'previous': ALERT_SILENCES_PREVIOUS, 'target': ALERT_SILENCES_TARGET,
     'before': ALERT_SILENCES_BEFORE, 'after': ALERT_SILENCES_AFTER, 'approval': 'ops-alert-silences-approval.json'},
    {'name': 'promotion_registrations', 'previous': PROMOTION_PREVIOUS, 'target': PROMOTION_TARGET,
     'before': PROMOTION_BEFORE, 'after': PROMOTION_AFTER, 'approval': 'promotion-registrations-approval.json'},
)


def _additive_transition(previous, target, before):
    for entry in ADDITIVE_TRANSITIONS:
        if (previous == entry['previous'] and target == entry['target']
                and before in (entry['before'], entry['after'])):
            return entry
    return None


def _require_rehearsal_approval(root, transition, archive_sha256, before, previous_commit):
    """Require the operator's rehearsal approval for this exact archive, origin and DB state."""
    approval = Path(root) / 'ops' / transition['approval']
    try:
        valid = (not approval.is_symlink() and approval.is_file() and approval.stat().st_uid == 0
                 and not approval.stat().st_mode & 0o077
                 and json.loads(approval.read_text()) == {'sha256': archive_sha256, 'before': before,
                                                          'previous_commit': previous_commit})
    except (OSError, ValueError):
        valid = False
    if not valid:
        raise RuntimeError('missing matching ' + transition['name'] + ' rehearsal approval; refusing to stop')


def _image_8k_transition(previous, target, before):
    entry = _additive_transition(previous, target, before)
    return entry is not None and entry['name'] == 'image_price_8k'


def _additive_rollback(previous, target, before, observed):
    entry = _additive_transition(previous, target, before)
    return entry is not None and observed in (before, entry['after'])


def _image_8k_rollback(previous, target, before, observed):
    return _image_8k_transition(previous, target, before) and _additive_rollback(previous, target, before, observed)


def _validate_recovery_preconditions(previous, previous_manifest, manifest, active, before):
    """Refuse to stop an active service unless this release can roll back."""
    if not active:
        return
    if previous is None or previous_manifest is None:
        raise RuntimeError('active service has no verified previous release; refusing to stop')
    target_fingerprint = _migration_fingerprint(manifest)
    previous_fingerprint = _migration_fingerprint(previous_manifest)
    if not target_fingerprint or not previous_fingerprint:
        raise RuntimeError('release migration fingerprint is missing or invalid; refusing to stop')
    transition = _additive_transition(previous_fingerprint, target_fingerprint, before)
    if transition is not None:
        return transition['after']
    if target_fingerprint != previous_fingerprint:
        raise RuntimeError('release migration fingerprint changed; refusing to stop without a migration-aware rollout')
    if not before:
        raise RuntimeError('database migration signature is unavailable; refusing to stop')


def _automatic_rollback(root, record, previous, target, releases, args, migration_after):
    # A rollback is allowed to mutate current only while this operation still
    # owns both the durable record and the current link. This protects a later
    # release from a delayed failure path in an earlier release.
    if not _current_is_target(root, target, releases):
        return False
    if not _record_is_current(root, record):
        # A record write may fail after current was atomically switched. The
        # deployment lock and current target still identify this operation when
        # no newer durable record exists. A different recorded target means a
        # later deployment owns the link, so the stale rollback must stop.
        try:
            saved = json.loads((Path(root) / 'last-deployment.json').read_text())
        except (OSError, ValueError, TypeError, json.JSONDecodeError):
            saved = None
        if saved is not None:
            return False
    before = record.get('migration_signature_before')
    target_fingerprint = record.get('migration_fingerprint')
    previous_fingerprint = record.get('previous_migration_fingerprint')
    compatible = _additive_rollback(previous_fingerprint, target_fingerprint, before, migration_after)
    if not compatible and (not target_fingerprint or not previous_fingerprint or target_fingerprint != previous_fingerprint):
        record['rollback_reason'] = 'release migration fingerprint changed or is unavailable; automatic code rollback is forbidden'
        if _record_is_current(root, record):
            _persist_failure(root, record)
        return False
    if previous is None or before is None:
        record['rollback_reason'] = 'previous release or pre-deploy migration signature is unavailable'
        if _record_is_current(root, record):
            _persist_failure(root, record)
        return False
    try:
        previous_manifest = verify_installed_release(previous, releases)
    except Exception as error:
        record['rollback_reason'] = 'previous release is not verifiable: ' + str(error)
        if _record_is_current(root, record):
            _persist_failure(root, record)
        return False
    try:
        if not _record_is_current(root, record) or not _current_is_target(root, target, releases):
            return False
        activate(previous, Path(args.root) / 'current')
        record['auto_rollback'] = True
        if compatible:
            name = _additive_transition(previous_fingerprint, target_fingerprint, before)['name']
            record['rollback_reason'] = 'verified additive ' + name + ' migration is compatible with previous release'
        elif migration_after is None:
            record['rollback_reason'] = 'migration signature after failure was unavailable; release migration fingerprint was unchanged'
        elif migration_after != before:
            record['rollback_reason'] = 'database migration signature changed; release migration fingerprint was unchanged'
        else:
            record['rollback_reason'] = 'migration signature unchanged after failed activation'
        record['phase'] = 'rollback_activated'
        record['rollback_health_version'] = previous_manifest['version']
        _persist_failure(root, record)
        run(['systemctl', 'start', args.service])
        if not release_health(args, previous_manifest['version']):
            raise RuntimeError('previous release health check failed')
        record['phase'] = 'rolled_back'
        _persist_failure(root, record)
        return True
    except BaseException as error:
        record['auto_rollback'] = True
        record['rollback_reason'] = 'previous release rollback failed: ' + (str(error) or 'unknown error')
        record['phase'] = 'rollback_failed'
        # Never stop the service again on the recovery path. If the old
        # release failed to start, preserve that fact for the operator instead
        # of turning a recovery failure into an intentional outage.
        try:
            record['service_stop_state'] = 'active' if _service_active(args.service) else 'stopped'
        except Exception:
            record['service_stop_state'] = 'unknown'
        if _record_is_current(root, record):
            _persist_failure(root, record)
        return False


def deploy(args):
    root = Path(args.root)
    releases = root / 'releases'
    releases.mkdir(parents=True, exist_ok=True)
    current = root / 'current'
    previous = current.resolve() if current.is_symlink() else None
    previous_manifest = None
    if previous is not None:
        previous_manifest = verify_installed_release(previous, releases)
    record = None
    target = None
    active = False
    stage = None
    try:
        stage, manifest, reused_stage = prepare_release(args.archive, args.sha256, releases)
        target = releases / manifest['version']
        if target.exists():
            if current.is_symlink() and current.resolve() == target.resolve():
                raise ValueError('release version is already active')
            target_manifest = verify_installed_release(target, releases)
            if not _release_manifest_equal(target_manifest, manifest):
                raise ValueError('release version already installed with different contents')
        for path in stage.rglob('*'):
            path.chmod(0o755 if path.is_dir() or path.name == 'sub2api' else 0o644)
        stage.chmod(0o755)
        if getattr(args, 'public_health_url', None):
            _health_urls(args.public_health_url, allow_public=True)
        if getattr(args, 'public_health_origin', None) is not None:
            if not getattr(args, 'public_health_url', None):
                raise ValueError('--public-health-origin requires --public-health-url')
            _public_origin(args.public_health_origin)
        active = _service_active(args.service)
        verify_runtime_identity(stage, manifest)
        if active and previous is not None and previous_manifest is not None:
            verify_runtime_identity(previous, previous_manifest)
        before = migration_signature(args.database)
        expected_after = _validate_recovery_preconditions(previous, previous_manifest, manifest, active, before)
        transition = None
        if expected_after:
            transition = _additive_transition(_migration_fingerprint(previous_manifest),
                                              _migration_fingerprint(manifest), before)
            _require_rehearsal_approval(root, transition, args.sha256, before, previous_manifest['commit'])
        try:
            # Take the backup while the known-good release is still serving.
            # The short stop/start window is reserved for the release switch.
            backup, backup_sha256 = _backup_reference(run(['/usr/local/sbin/sub2api-backup', '--label', 'before-release']))
        except BaseException as error:
            reason = 'backup failed: ' + str(error)
            record = {
                'attempt': _next_attempt(root), 'version': manifest['version'], 'commit': manifest.get('commit'),
                'started_at': dt.datetime.now(dt.timezone.utc).isoformat(),
                'previous_release': str(previous) if previous else None,
                'target_release': str(target), 'backup': None, 'backup_info': None,
                'migration_signature_before': before, 'health_version': None,
                'failed_phase': 'backup', 'auto_rollback': False, 'rollback_reason': reason,
                'phase': 'backup_failed', 'staged_release_reused': reused_stage,
            }
            record['service_restore'] = {'state': 'still_active' if active else 'was_inactive'}
            _persist_failure(root, record)
            raise RuntimeError(reason) from None

        if expected_after and migration_signature(args.database) != before:
            raise RuntimeError('migration signature changed during backup; refusing to stop')
        try:
            run(['systemctl', 'stop', args.service])
        except BaseException as error:
            record = {
                'attempt': _next_attempt(root), 'version': manifest['version'], 'commit': manifest.get('commit'),
                'started_at': dt.datetime.now(dt.timezone.utc).isoformat(),
                'previous_release': str(previous) if previous else None,
                'target_release': str(target), 'backup': backup,
                'backup_info': {'path': backup, 'sha256': backup_sha256},
                'migration_signature_before': before,
                'migration_fingerprint': _migration_fingerprint(manifest),
                'previous_migration_fingerprint': _migration_fingerprint(previous_manifest) if previous_manifest else None,
                'failed_phase': 'stop', 'auto_rollback': False,
                'rollback_reason': 'service stop failed: ' + (str(error) or 'unknown error'),
                'phase': 'stop_failed', 'staged_release_reused': reused_stage,
            }
            record['service_restore'] = _restore_service(args.service, active)
            _persist_failure(root, record)
            raise RuntimeError('service stop failed; previous service restore was attempted') from None

        try:
            if not target.exists():
                os.replace(stage, target)
                stage = None
            else:
                shutil.rmtree(stage)
                stage = None
        except BaseException as error:
            record = {
                'attempt': _next_attempt(root), 'version': manifest['version'], 'commit': manifest.get('commit'),
                'started_at': dt.datetime.now(dt.timezone.utc).isoformat(),
                'previous_release': str(previous) if previous else None,
                'target_release': str(target), 'backup': backup,
                'backup_info': {'path': backup, 'sha256': backup_sha256},
                'migration_signature_before': before,
                'migration_fingerprint': _migration_fingerprint(manifest),
                'previous_migration_fingerprint': _migration_fingerprint(previous_manifest) if previous_manifest else None,
                'failed_phase': 'install_release', 'auto_rollback': False,
                'rollback_reason': str(error) or 'failed to install release directory',
                'phase': 'install_failed', 'staged_release_reused': reused_stage,
            }
            record['service_restore'] = _restore_service(args.service, active)
            _persist_failure(root, record)
            raise RuntimeError('release install failed; previous service restore was attempted') from None
        record = {
            'attempt': _next_attempt(root), 'version': manifest['version'], 'commit': manifest.get('commit'),
            'started_at': dt.datetime.now(dt.timezone.utc).isoformat(),
            'previous_release': str(previous) if previous else None, 'target_release': str(target),
            'backup': backup, 'backup_info': {'path': backup, 'sha256': backup_sha256},
            'migration_signature_before': before, 'health_version': None,
            'migration_fingerprint': _migration_fingerprint(manifest),
            'previous_migration_fingerprint': _migration_fingerprint(previous_manifest) if previous_manifest else None,
            'failed_phase': None, 'auto_rollback': False, 'rollback_reason': None,
            'phase': 'prepared', 'staged_release_reused': reused_stage,
        }
        try:
            record_deployment(root, record)
            activate(target, current)
            record['phase'] = 'activated'
            record_deployment(root, record)
            record['health_version'] = manifest['version']
            record_deployment(root, record)
            run(['systemctl', 'start', args.service])
            if not release_health(args, manifest['version']):
                raise RuntimeError('release health check failed')
            record['migration_signature_after'] = migration_signature(args.database)
            if expected_after and record['migration_signature_after'] != expected_after:
                raise RuntimeError('unexpected signature after ' + transition['name'] + ' migration')
            record['phase'] = 'completed'
            record_deployment(root, record)
        except BaseException as error:
            failed_phase = record.get('phase', 'unknown')
            activated = current.is_symlink() and current.resolve() == target.resolve()
            if not activated:
                record['service_restore'] = _restore_service(args.service, active)
            else:
                try:
                    run(['systemctl', 'stop', args.service])
                except Exception as stop_error:
                    record['service_stop_error'] = str(stop_error) or 'unknown error'
            try:
                migration_after = migration_signature(args.database)
            except Exception:
                migration_after = None
            record['failed_phase'] = failed_phase
            record['phase'] = 'failed_stopped' if activated else 'failed_restored'
            record['migration_signature_after'] = migration_after
            record['rollback_reason'] = str(error) or 'release activation failed'
            _persist_failure(root, record)
            if _automatic_rollback(root, record, previous, target, releases, args, migration_after):
                raise RuntimeError('new release failed and was automatically rolled back') from None
            if not activated and record.get('service_restore', {}).get('state') == 'started':
                raise RuntimeError('new release failed; previous service was restored; inspect last-deployment.json and backup ' + backup) from None
            raise RuntimeError('new release failed; previous-release recovery did not complete; inspect last-deployment.json and backup ' + backup) from None
        print(json.dumps(record))
    finally:
        # A correctly unpacked stage is intentionally retained for a retry.
        pass


def rollback(args):
    root = Path(args.root)
    releases = root / 'releases'
    record_path = root / 'last-deployment.json'
    record = json.loads(record_path.read_text())
    current = root / 'current'
    target = Path(record.get('target_release', ''))
    previous = Path(record.get('previous_release', '')) if record.get('previous_release') else None
    if previous is None:
        raise RuntimeError('last deployment has no previous release')
    if not current.is_symlink() or not _same_release_path(current.resolve(), target, releases):
        raise RuntimeError('current does not point to the recorded target release')
    target_manifest = verify_installed_release(target, releases)
    previous_manifest = verify_installed_release(previous, releases)
    target = target.resolve()
    previous = previous.resolve()
    if target_manifest.get('version') != record.get('version') or previous.resolve() == target.resolve():
        raise RuntimeError('deployment record target or previous release is invalid')
    before = record.get('migration_signature_before')
    after = record.get('migration_signature_after')
    transition = _additive_transition(_migration_fingerprint(previous_manifest),
                                      _migration_fingerprint(target_manifest), before)
    compatible = (transition is not None
                  and after == transition['after']
                  and record.get('migration_fingerprint') == transition['target']
                  and record.get('previous_migration_fingerprint') == transition['previous'])
    if not compatible and (not before or not after or before != after):
        raise RuntimeError('migration signature does not permit code rollback')
    if not compatible and (not record.get('migration_fingerprint')
                           or record.get('migration_fingerprint') != record.get('previous_migration_fingerprint')):
        raise RuntimeError('release migration fingerprint does not permit code rollback')
    current_signature = migration_signature(args.database)
    if current_signature != after:
        raise RuntimeError('current migration signature differs from the recorded release')
    if not _service_active(args.service):
        raise RuntimeError('service is not active; preserve the scene for manual recovery')
    record['failed_phase'] = None
    record['auto_rollback'] = False
    record['rollback_reason'] = 'explicit rollback to recorded previous_release'
    record['rollback_health_version'] = previous_manifest['version']
    record['phase'] = 'rollback_prepared'
    record_deployment(root, record)
    try:
        run(['systemctl', 'stop', args.service])
        activate(previous, current)
        record['phase'] = 'rollback_activated'
        record_deployment(root, record)
        run(['systemctl', 'start', args.service])
        record['health_version'] = previous_manifest['version']
        if not release_health(args, previous_manifest['version']):
            raise RuntimeError('previous release health check failed')
        record['phase'] = 'rollback_completed'
        record_deployment(root, record)
    except BaseException as error:
        record['failed_phase'] = record.get('phase', 'rollback')
        record['phase'] = 'rollback_failed'
        record['rollback_reason'] = 'explicit rollback failed: ' + (str(error) or 'unknown error')
        try:
            record['service_stop_state'] = 'active' if _service_active(args.service) else 'stopped'
        except Exception:
            record['service_stop_state'] = 'unknown'
        record['current_release_after_failure'] = str(current.resolve()) if current.is_symlink() else None
        record_deployment(root, record)
        raise RuntimeError('explicit rollback failed; service was not intentionally stopped') from None
    print(json.dumps(record))


def build_parser():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('archive_or_command', type=Path, nargs='?')
    parser.add_argument('--sha256')
    parser.add_argument('--database', required=True)
    parser.add_argument('--root', default='/opt/sub2api')
    parser.add_argument('--service', default='sub2api.service')
    parser.add_argument('--health-url', default='http://127.0.0.1:8080/api/v1/settings/public')
    parser.add_argument('--public-health-url', help='optional public HTTPS settings endpoint checked after local health')
    parser.add_argument('--public-health-origin', help='IP of this node; the public check connects there with the URL host as SNI')
    return parser


if __name__ == '__main__':
    parser = build_parser()
    args = parser.parse_args()
    os.umask(0o077)
    with deployment_lock(DEPLOY_LOCK_PATH):
        if args.archive_or_command and str(args.archive_or_command) == 'rollback':
            rollback(args)
        else:
            if args.archive_or_command is None or not args.sha256:
                parser.error('deploy requires ARCHIVE and --sha256')
            args.archive = args.archive_or_command
            deploy(args)
