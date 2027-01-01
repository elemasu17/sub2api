import hashlib
import importlib.util
import io
import json
from pathlib import Path
import tarfile
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('native_deploy', Path(__file__).resolve().parents[1] / 'deploy.py')
deploy = importlib.util.module_from_spec(spec)
spec.loader.exec_module(deploy)


class ReleaseTests(unittest.TestCase):
    def test_wrong_checksum_never_extracts(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            archive = root / 'release.tar.gz'
            archive.write_bytes(b'changed archive')
            target = root / 'target'
            target.mkdir()
            with self.assertRaisesRegex(ValueError, 'checksum mismatch'):
                deploy.verify_release(archive, '0' * 64, target)
            self.assertEqual(list(target.iterdir()), [])

    def test_dirty_build_cannot_be_published(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            archive = root / 'release.tar.gz'
            payload = json.dumps({'dirty_source': True, 'os': 'linux', 'build_type': 'source'}).encode()
            with tarfile.open(archive, 'w:gz') as stream:
                info = tarfile.TarInfo('manifest.json')
                info.size = len(payload)
                stream.addfile(info, io.BytesIO(payload))
            target = root / 'target'
            target.mkdir()
            with self.assertRaisesRegex(ValueError, 'clean'):
                deploy.verify_release(archive, hashlib.sha256(archive.read_bytes()).hexdigest(), target)

    def test_activation_replaces_only_current_link(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            old, new = root / 'old', root / 'new'
            old.mkdir(); new.mkdir()
            current = root / 'current'
            current.symlink_to(old)
            deploy.activate(new, current)
            self.assertEqual(current.resolve(), new.resolve())
            self.assertTrue(old.is_dir())

    def test_health_urls_are_fixed_loopback_routes(self):
        self.assertEqual(deploy._health_urls('http://127.0.0.1:8080'), [
            'http://127.0.0.1:8080/health',
            'http://127.0.0.1:8080/setup/status',
            'http://127.0.0.1:8080/api/v1/settings/public',
        ])
        self.assertEqual(deploy._health_urls('http://localhost:8080/api/v1/settings/public'), [
            'http://localhost:8080/health',
            'http://localhost:8080/setup/status',
            'http://localhost:8080/api/v1/settings/public',
        ])
        for url in (
            'https://sub2api.example',
            'http://example.com',
            'http://127.0.0.1:8080/prefix',
            'http://127.0.0.1:8080/api/v1/settings/public?x=1',
        ):
            with self.assertRaises(ValueError):
                deploy._health_urls(url)

    def test_public_health_urls_require_https_when_enabled(self):
        self.assertEqual(deploy._health_urls(
            'https://z.aibj.cc/api/v1/settings/public', allow_public=True
        ), [
            'https://z.aibj.cc/health',
            'https://z.aibj.cc/setup/status',
            'https://z.aibj.cc/api/v1/settings/public',
        ])
        with self.assertRaisesRegex(ValueError, 'HTTPS'):
            deploy._health_urls('http://z.aibj.cc/api/v1/settings/public', allow_public=True)

    def test_health_request_has_explicit_user_agent_for_public_edges(self):
        captured = {}

        class Response:
            status = 200

            def __enter__(self):
                return self

            def __exit__(self, *_):
                return False

            def read(self, _limit):
                return b'{"status":"ok"}'

        class Opener:
            def open(self, request, timeout):
                captured['request'] = request
                captured['timeout'] = timeout
                return Response()

        with patch.object(deploy.urllib.request, 'build_opener', return_value=Opener()):
            status, payload = deploy._health_json('https://z.aibj.cc/health', timeout=7)

        self.assertEqual(status, 200)
        self.assertEqual(payload, {'status': 'ok'})
        self.assertEqual(captured['request'].get_header('User-agent'), 'sub2api-deploy-health/1')
        self.assertEqual(captured['timeout'], 7)

    def test_public_health_origin_pins_connection_and_keeps_host(self):
        self.assertEqual(deploy._public_origin('43.130.141.122'), '43.130.141.122')
        self.assertIsNone(deploy._public_origin(None))
        for bad in ('z.aibj.cc', '43.130.141.122:443', ''):
            with self.assertRaisesRegex(ValueError, 'IP address'):
                deploy._public_origin(bad)
        with self.assertRaisesRegex(ValueError, 'public HTTPS'):
            deploy.health('http://127.0.0.1:8080/api/v1/settings/public', '1.0.0', origin='127.0.0.1')
        connected = {}

        class Socket:
            def close(self):
                connected['closed'] = True

        class Context:
            def wrap_socket(self, sock, server_hostname):
                connected['sni'] = server_hostname
                return sock

        with patch.object(deploy.socket, 'create_connection', side_effect=lambda address, timeout: connected.setdefault('address', address) and Socket()), \
             patch.object(deploy.ssl, 'create_default_context', return_value=Context()):
            connection = deploy._PinnedHTTPSConnection('z.aibj.cc', origin='43.130.141.122', timeout=3)
            connection.connect()
        self.assertEqual(connected['address'], ('43.130.141.122', 443))
        self.assertEqual(connected['sni'], 'z.aibj.cc')
        self.assertEqual(connection.host, 'z.aibj.cc')

    def test_public_health_origin_is_passed_to_every_public_request(self):
        seen = []
        replies = [(200, {'status': 'ok'}), (200, {'data': {'needs_setup': False}}), (200, {'data': {'version': '1.0.1'}})]

        def fake(url, timeout=3, origin=None):
            seen.append((url, origin))
            return replies[len(seen) - 1]

        with patch.object(deploy, '_health_json', side_effect=fake):
            self.assertTrue(deploy.health('https://z.aibj.cc/api/v1/settings/public', '1.0.1',
                                          allow_public=True, origin='43.130.141.122'))
        self.assertEqual({origin for _, origin in seen}, {'43.130.141.122'})
        self.assertEqual([url for url, _ in seen][0], 'https://z.aibj.cc/health')

    def test_runtime_identity_reads_embedded_version_and_commit(self):
        with tempfile.TemporaryDirectory() as directory:
            binary = Path(directory) / 'sub2api'
            binary.write_bytes(b'fake')
            result = SimpleNamespace(
                returncode=0,
                stdout=b'2026-12-19T00:00:00Z INFO Sub2API 1.0.1 (commit: commit-1.0.1, built: now)\n',
                stderr=b'',
            )
            with patch.object(deploy.subprocess, 'run', return_value=result) as process:
                identity = deploy.runtime_identity(directory)
            self.assertEqual(identity, {'version': '1.0.1', 'commit': 'commit-1.0.1'})
            process.assert_called_once()
            self.assertEqual(process.call_args.args[0][-1], '--version')

    def test_runtime_identity_rejects_binary_manifest_mismatch(self):
        with tempfile.TemporaryDirectory() as directory:
            binary = Path(directory) / 'sub2api'
            binary.write_bytes(b'fake')
            result = SimpleNamespace(
                returncode=0,
                stdout=b'Sub2API 1.0.0 (commit: commit-1.0.0, built: now)\n',
                stderr=b'',
            )
            manifest = {'version': '1.0.1', 'commit': 'commit-1.0.1'}
            with patch.object(deploy.subprocess, 'run', return_value=result):
                with self.assertRaisesRegex(ValueError, 'does not match manifest'):
                    deploy.verify_runtime_identity(directory, manifest)

    def test_reuses_valid_staged_release(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            releases = root / 'releases'
            releases.mkdir()
            archive = root / 'release.tar.gz'
            archive.write_bytes(b'archive')
            digest = hashlib.sha256(archive.read_bytes()).hexdigest()
            calls = []
            manifest = self._manifest('1.0.1', {'sub2api': b'binary'})

            def unpack(_archive, _digest, destination):
                calls.append(destination)
                self._write_release(destination, manifest)
                return manifest

            with patch.object(deploy, 'verify_release', side_effect=unpack):
                first, first_manifest, reused = deploy.prepare_release(archive, digest, releases)
                second, second_manifest, reused_again = deploy.prepare_release(archive, digest, releases)
            self.assertEqual(first, second)
            self.assertEqual(first_manifest['version'], second_manifest['version'])
            self.assertFalse(reused)
            self.assertTrue(reused_again)
            self.assertEqual(len(calls), 1)

    @staticmethod
    def _manifest(version, files):
        return {
            'version': version, 'commit': 'commit-' + version, 'os': 'linux',
            'arch': {'x86_64': 'amd64', 'aarch64': 'arm64', 'arm64': 'arm64'}.get(__import__('os').uname().machine),
            'build_type': 'source', 'dirty_source': False,
            'migration_fingerprint': '1' * 64,
            'files': {name: hashlib.sha256(data).hexdigest() for name, data in files.items()},
            '_payload': files,
        }

    @classmethod
    def _write_release(cls, directory, manifest):
        directory.mkdir(parents=True, exist_ok=True)
        payload_manifest = {k: v for k, v in manifest.items() if k != '_payload'}
        (directory / 'manifest.json').write_text(json.dumps(payload_manifest))
        for name, data in manifest['_payload'].items():
            path = directory / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(data)


class DeploymentTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.runtime_identity_patch = patch.object(deploy, 'verify_runtime_identity', return_value=None)
        self.runtime_identity_patch.start()
        self.root = Path(self.directory.name)
        self.releases = self.root / 'releases'
        self.releases.mkdir()
        self.old = self.releases / '1.0.0'
        self.new = self.releases / '1.0.1'
        self._write_release(self.old, '1.0.0')
        self._write_release(self.new, '1.0.1')
        (self.root / 'current').symlink_to(self.old)
        self.args = SimpleNamespace(root=str(self.root), archive=self.root / 'release.tar.gz', sha256='a' * 64,
                                    database='example', service='example.service', health_url='http://localhost')

    def tearDown(self):
        self.runtime_identity_patch.stop()
        self.directory.cleanup()

    def _write_release(self, path, version):
        data = b'binary-' + version.encode()
        manifest = {
            'version': version, 'commit': 'commit-' + version, 'os': 'linux', 'arch': {'x86_64': 'amd64', 'aarch64': 'arm64', 'arm64': 'arm64'}.get(__import__('os').uname().machine),
            'build_type': 'source', 'dirty_source': False, 'migration_fingerprint': '1' * 64,
            'files': {'sub2api': hashlib.sha256(data).hexdigest()},
        }
        path.mkdir(parents=True, exist_ok=True)
        (path / 'sub2api').write_bytes(data)
        (path / 'manifest.json').write_text(json.dumps(manifest))

    def _run_deployment(self, health_results, migration_results=('same', 'same'), backup_fails=False):
        stage = self.releases / '.staged-input'
        self._write_release(stage, '1.0.1')
        calls = []

        def command(command):
            calls.append(command)
            if command[0] == '/usr/local/sbin/sub2api-backup':
                if backup_fails:
                    raise RuntimeError('injected backup failure')
                return b'/protected/before-release.tar.gz.gpg\n'
            return b''

        with patch.object(deploy, 'prepare_release', return_value=(stage, deploy.verify_installed_release(stage, self.releases), False)), \
             patch.object(deploy, 'run', side_effect=command), \
             patch.object(deploy.subprocess, 'run', return_value=SimpleNamespace(returncode=0)), \
             patch.object(deploy, 'migration_signature', side_effect=list(migration_results)), \
             patch.object(deploy, 'health', side_effect=list(health_results)):
            return calls, deploy.deploy(self.args)

    def _backup_output(self):
        protected = self.root / 'protected'
        protected.mkdir(exist_ok=True)
        archive = protected / 'before-release.tar.gz.gpg'
        archive.write_bytes(b'verified backup')
        archive.with_name(archive.name + '.sha256').write_text(
            hashlib.sha256(archive.read_bytes()).hexdigest() + '  ' + archive.name + '\n'
        )
        return str(archive).encode() + b'\n'

    def test_health_failure_automatically_rolls_back_when_migration_is_unchanged(self):
        stage = self.releases / '.staged-input'
        self._write_release(stage, '1.0.1')
        calls = []

        def command(command):
            calls.append(command)
            if command[0] == '/usr/local/sbin/sub2api-backup':
                return self._backup_output()
            return b''

        with patch.object(deploy, 'prepare_release', return_value=(stage, deploy.verify_installed_release(stage, self.releases), False)), \
             patch.object(deploy, 'run', side_effect=command), \
             patch.object(deploy.subprocess, 'run', return_value=SimpleNamespace(returncode=0)), \
             patch.object(deploy, 'migration_signature', side_effect=['same', 'same']), \
             patch.object(deploy, 'health', side_effect=[False, True]):
            with self.assertRaisesRegex(RuntimeError, 'automatically rolled back'):
                deploy.deploy(self.args)
        record = json.loads((self.root / 'last-deployment.json').read_text())
        self.assertEqual((self.root / 'current').resolve(), self.old.resolve())
        self.assertEqual(record['phase'], 'rolled_back')
        self.assertTrue(record['auto_rollback'])
        self.assertEqual(record['failed_phase'], 'activated')
        self.assertEqual(record['rollback_health_version'], '1.0.0')
        self.assertEqual(calls.count(['systemctl', 'start', 'example.service']), 2)
        self.assertLess(
            calls.index(['/usr/local/sbin/sub2api-backup', '--label', 'before-release']),
            calls.index(['systemctl', 'stop', 'example.service']),
        )

    def test_database_signature_change_still_rolls_back_when_release_fingerprint_is_unchanged(self):
        stage = self.releases / '.staged-input'
        self._write_release(stage, '1.0.1')
        backup_output = self._backup_output()
        with patch.object(deploy, 'prepare_release', return_value=(stage, deploy.verify_installed_release(stage, self.releases), False)), \
             patch.object(deploy, 'run', return_value=backup_output), \
             patch.object(deploy.subprocess, 'run', return_value=SimpleNamespace(returncode=0)), \
             patch.object(deploy, 'migration_signature', side_effect=['before', 'after']), \
             patch.object(deploy, 'health', side_effect=[False, True]):
            with self.assertRaisesRegex(RuntimeError, 'automatically rolled back'):
                deploy.deploy(self.args)
        record = json.loads((self.root / 'last-deployment.json').read_text())
        self.assertEqual((self.root / 'current').resolve(), self.old.resolve())
        self.assertEqual(record['phase'], 'rolled_back')
        self.assertTrue(record['auto_rollback'])
        self.assertIn('signature changed', record['rollback_reason'])

    def test_known_additive_image_8k_transition_is_directional(self):
        previous = {'migration_fingerprint': deploy.IMAGE_8K_PREVIOUS}
        target = {'migration_fingerprint': deploy.IMAGE_8K_TARGET}
        self.assertEqual(
            deploy._validate_recovery_preconditions(
                self.old, previous, target, True, deploy.IMAGE_8K_BEFORE
            ),
            deploy.IMAGE_8K_AFTER,
        )
        with self.assertRaisesRegex(RuntimeError, 'migration fingerprint changed'):
            deploy._validate_recovery_preconditions(
                self.old, {'migration_fingerprint': '1' * 64}, target, True, deploy.IMAGE_8K_BEFORE
            )

    def test_kiro_meters_transition_chains_from_image_8k(self):
        # The Kiro release starts exactly where the 8K release left code and database.
        self.assertEqual(deploy.KIRO_METERS_PREVIOUS, deploy.IMAGE_8K_TARGET)
        self.assertEqual(deploy.KIRO_METERS_BEFORE, deploy.IMAGE_8K_AFTER)
        self.assertNotIn(deploy.KIRO_METERS_AFTER, (deploy.IMAGE_8K_BEFORE, deploy.IMAGE_8K_AFTER))

    def test_known_additive_kiro_meters_transition_is_directional(self):
        previous = {'migration_fingerprint': deploy.KIRO_METERS_PREVIOUS}
        target = {'migration_fingerprint': deploy.KIRO_METERS_TARGET}
        for before in (deploy.KIRO_METERS_BEFORE, deploy.KIRO_METERS_AFTER):
            self.assertEqual(
                deploy._validate_recovery_preconditions(self.old, previous, target, True, before),
                deploy.KIRO_METERS_AFTER,
            )
        # Reverse direction, unknown DB state and the older image_8k state are all refused.
        with self.assertRaisesRegex(RuntimeError, 'migration fingerprint changed'):
            deploy._validate_recovery_preconditions(self.old, target, previous, True, deploy.KIRO_METERS_AFTER)
        with self.assertRaisesRegex(RuntimeError, 'migration fingerprint changed'):
            deploy._validate_recovery_preconditions(self.old, previous, target, True, 'unexpected-state')
        with self.assertRaisesRegex(RuntimeError, 'migration fingerprint changed'):
            deploy._validate_recovery_preconditions(self.old, previous, target, True, deploy.IMAGE_8K_BEFORE)
        self.assertFalse(deploy._image_8k_transition(deploy.KIRO_METERS_PREVIOUS, deploy.KIRO_METERS_TARGET,
                                                     deploy.KIRO_METERS_BEFORE))

    def test_claude_group_transition_chains_from_kiro_meters(self):
        self.assertEqual(deploy.CLAUDE_GROUP_PREVIOUS, deploy.KIRO_METERS_TARGET)
        self.assertEqual(deploy.CLAUDE_GROUP_BEFORE, deploy.KIRO_METERS_AFTER)
        self.assertNotIn(deploy.CLAUDE_GROUP_AFTER, (deploy.KIRO_METERS_BEFORE, deploy.KIRO_METERS_AFTER))
        previous = {'migration_fingerprint': deploy.CLAUDE_GROUP_PREVIOUS}
        target = {'migration_fingerprint': deploy.CLAUDE_GROUP_TARGET}
        for before in (deploy.CLAUDE_GROUP_BEFORE, deploy.CLAUDE_GROUP_AFTER):
            self.assertEqual(
                deploy._validate_recovery_preconditions(self.old, previous, target, True, before),
                deploy.CLAUDE_GROUP_AFTER,
            )
        for args in ((target, previous, deploy.CLAUDE_GROUP_AFTER), (previous, target, deploy.KIRO_METERS_BEFORE),
                     (previous, target, 'unexpected-state')):
            with self.assertRaisesRegex(RuntimeError, 'migration fingerprint changed'):
                deploy._validate_recovery_preconditions(self.old, args[0], args[1], True, args[2])
        entry = deploy._additive_transition(deploy.CLAUDE_GROUP_PREVIOUS, deploy.CLAUDE_GROUP_TARGET,
                                            deploy.CLAUDE_GROUP_BEFORE)
        self.assertEqual(entry['approval'], 'claude-group-approval.json')
        self.assertTrue(deploy._additive_rollback(deploy.CLAUDE_GROUP_PREVIOUS, deploy.CLAUDE_GROUP_TARGET,
                                                  deploy.CLAUDE_GROUP_BEFORE, deploy.CLAUDE_GROUP_AFTER))

    def test_promotion_only_accepts_the_rehearsed_additive_transition(self):
        previous = {'migration_fingerprint': deploy.PROMOTION_PREVIOUS}
        target = {'migration_fingerprint': deploy.PROMOTION_TARGET}
        before, after = deploy.PROMOTION_BEFORE, deploy.PROMOTION_AFTER
        self.assertNotEqual(before, after)
        for state in (before, after):
            self.assertEqual(deploy._validate_recovery_preconditions(self.old, previous, target, True, state), after)
            entry = deploy._additive_transition(deploy.PROMOTION_PREVIOUS, deploy.PROMOTION_TARGET, state)
            self.assertEqual(entry['approval'], 'promotion-registrations-approval.json')
            with self.assertRaisesRegex(RuntimeError, 'promotion_registrations rehearsal approval'):
                deploy._require_rehearsal_approval(self.root, entry, 'a' * 64, state, 'commit')
            self.assertTrue(deploy._additive_rollback(deploy.PROMOTION_PREVIOUS, deploy.PROMOTION_TARGET, state, after))
            self.assertFalse(deploy._additive_rollback(deploy.PROMOTION_PREVIOUS, deploy.PROMOTION_TARGET, state, 'unknown'))
        for source, dest, sig in ((target, previous, after), (previous, target, 'unknown')):
            with self.assertRaisesRegex(RuntimeError, 'migration fingerprint changed'):
                deploy._validate_recovery_preconditions(self.old, source, dest, True, sig)

    def _kiro_stage(self):
        stage = self.releases / '.staged-input'
        self._write_release(stage, '1.0.2')
        manifest = json.loads((stage / 'manifest.json').read_text())
        manifest['migration_fingerprint'] = deploy.KIRO_METERS_TARGET
        (stage / 'manifest.json').write_text(json.dumps(manifest))
        old_manifest = json.loads((self.old / 'manifest.json').read_text())
        old_manifest['migration_fingerprint'] = deploy.KIRO_METERS_PREVIOUS
        (self.old / 'manifest.json').write_text(json.dumps(old_manifest))
        return stage

    def _run_kiro_deployment(self, signatures, health_results, approval_ok=True):
        stage = self._kiro_stage()
        backup_output = self._backup_output()
        calls = []

        def command(command):
            calls.append(command)
            if command[0] == '/usr/local/sbin/sub2api-backup':
                return backup_output
            return b''

        def approval(root, transition, sha256, before, previous_commit):
            self.assertEqual(transition['approval'], 'kiro-meters-approval.json')
            self.assertEqual((sha256, before, previous_commit), (self.args.sha256, deploy.KIRO_METERS_BEFORE, 'commit-1.0.0'))
            if not approval_ok:
                raise RuntimeError('missing matching kiro_usage_meters rehearsal approval; refusing to stop')

        with patch.object(deploy, 'prepare_release', return_value=(stage, deploy.verify_installed_release(stage, self.releases), False)), \
             patch.object(deploy, 'run', side_effect=command), \
             patch.object(deploy.subprocess, 'run', return_value=SimpleNamespace(returncode=0)), \
             patch.object(deploy, '_require_rehearsal_approval', side_effect=approval), \
             patch.object(deploy, 'migration_signature', side_effect=list(signatures)), \
             patch.object(deploy, 'health', side_effect=list(health_results)):
            deploy.deploy(self.args)
        return calls

    def test_kiro_meters_release_completes_with_expected_signature(self):
        B, A = deploy.KIRO_METERS_BEFORE, deploy.KIRO_METERS_AFTER
        self._run_kiro_deployment([B, B, A], [True, True, True])
        record = json.loads((self.root / 'last-deployment.json').read_text())
        self.assertEqual(record['phase'], 'completed')
        self.assertEqual(record['migration_signature_after'], A)
        self.assertEqual((self.root / 'current').resolve(), (self.releases / '1.0.2').resolve())

    def test_kiro_meters_release_requires_approval_before_stop(self):
        B = deploy.KIRO_METERS_BEFORE
        with self.assertRaisesRegex(RuntimeError, 'kiro_usage_meters rehearsal approval'):
            self._run_kiro_deployment([B], [], approval_ok=False)
        self.assertEqual((self.root / 'current').resolve(), self.old.resolve())
        self.assertFalse((self.root / 'last-deployment.json').exists())

    def test_kiro_meters_unknown_signature_refuses_automatic_rollback(self):
        # The DB ended in a state that is neither before nor the reviewed after:
        # stop the new release and leave the scene for manual recovery.
        B = deploy.KIRO_METERS_BEFORE
        with self.assertRaisesRegex(RuntimeError, 'recovery did not complete'):
            self._run_kiro_deployment([B, B, 'other', 'other'], [True, True, True])
        record = json.loads((self.root / 'last-deployment.json').read_text())
        self.assertEqual(record['phase'], 'failed_stopped')
        self.assertFalse(record['auto_rollback'])
        self.assertIn('automatic code rollback is forbidden', record['rollback_reason'])

    def test_kiro_meters_health_failure_rolls_back_after_migration(self):
        B, A = deploy.KIRO_METERS_BEFORE, deploy.KIRO_METERS_AFTER
        with self.assertRaisesRegex(RuntimeError, 'automatically rolled back'):
            self._run_kiro_deployment([B, B, A], [False, True, True, True])
        record = json.loads((self.root / 'last-deployment.json').read_text())
        self.assertEqual(record['phase'], 'rolled_back')
        self.assertEqual(record['rollback_reason'],
                         'verified additive kiro_usage_meters migration is compatible with previous release')
        self.assertEqual((self.root / 'current').resolve(), self.old.resolve())

    def test_kiro_meters_explicit_rollback(self):
        self._kiro_stage()
        self._write_release(self.new, '1.0.1')
        manifest = json.loads((self.new / 'manifest.json').read_text())
        manifest['migration_fingerprint'] = deploy.KIRO_METERS_TARGET
        (self.new / 'manifest.json').write_text(json.dumps(manifest))
        record = {
            'attempt': 1, 'version': '1.0.1', 'target_release': str(self.new), 'previous_release': str(self.old),
            'migration_signature_before': deploy.KIRO_METERS_BEFORE,
            'migration_signature_after': deploy.KIRO_METERS_AFTER,
            'migration_fingerprint': deploy.KIRO_METERS_TARGET,
            'previous_migration_fingerprint': deploy.KIRO_METERS_PREVIOUS,
            'phase': 'completed', 'backup': '/protected/b.gpg', 'backup_info': {'path': '/protected/b.gpg'},
        }
        (self.root / 'last-deployment.json').write_text(json.dumps(record))
        (self.root / 'current').unlink()
        (self.root / 'current').symlink_to(self.new)
        args = SimpleNamespace(root=str(self.root), database='example', service='example.service', health_url='http://localhost')
        with patch.object(deploy, 'migration_signature', return_value=deploy.KIRO_METERS_AFTER), \
             patch.object(deploy.subprocess, 'run', return_value=SimpleNamespace(returncode=0)), \
             patch.object(deploy, 'run', return_value=b''), \
             patch.object(deploy, 'health', return_value=True):
            deploy.rollback(args)
        saved = json.loads((self.root / 'last-deployment.json').read_text())
        self.assertEqual(saved['phase'], 'rollback_completed')
        self.assertEqual((self.root / 'current').resolve(), self.old.resolve())

    def test_rehearsal_approval_file_must_match_exactly(self):
        transition = deploy.ADDITIVE_TRANSITIONS[1]
        ops = self.root / 'ops'
        ops.mkdir()
        approval = ops / transition['approval']
        with self.assertRaisesRegex(RuntimeError, 'kiro_usage_meters rehearsal approval'):
            deploy._require_rehearsal_approval(self.root, transition, 'a' * 64, 'b', 'c')
        approval.write_text('not json')
        approval.chmod(0o600)
        with self.assertRaisesRegex(RuntimeError, 'rehearsal approval'):
            deploy._require_rehearsal_approval(self.root, transition, 'a' * 64, 'b', 'c')
        approval.write_text(json.dumps({'sha256': 'a' * 64, 'before': 'b', 'previous_commit': 'c'}))
        approval.chmod(0o600)
        # Test files are not owned by root, so even a matching file is refused here.
        if __import__('os').getuid() != 0:
            with self.assertRaisesRegex(RuntimeError, 'rehearsal approval'):
                deploy._require_rehearsal_approval(self.root, transition, 'a' * 64, 'b', 'c')
            with patch.object(Path, 'stat', return_value=SimpleNamespace(st_uid=0, st_mode=0o100600)):
                deploy._require_rehearsal_approval(self.root, transition, 'a' * 64, 'b', 'c')
                with self.assertRaisesRegex(RuntimeError, 'rehearsal approval'):
                    deploy._require_rehearsal_approval(self.root, transition, 'a' * 64, 'other', 'c')

    def test_migration_fingerprint_change_is_rejected_before_stop(self):
        stage = self.releases / '.staged-input'
        self._write_release(stage, '1.0.2')
        changed = json.loads((stage / 'manifest.json').read_text())
        changed['migration_fingerprint'] = '2' * 64
        (stage / 'manifest.json').write_text(json.dumps(changed))
        backup_output = self._backup_output()

        def command(command):
            if command[0] == '/usr/local/sbin/sub2api-backup':
                return backup_output
            return b''

        with patch.object(deploy, 'prepare_release', return_value=(stage, deploy.verify_installed_release(stage, self.releases), False)), \
             patch.object(deploy, 'run', side_effect=command), \
             patch.object(deploy.subprocess, 'run', return_value=SimpleNamespace(returncode=0)), \
             patch.object(deploy, 'migration_signature', side_effect=['same', 'same']), \
             patch.object(deploy, 'health', return_value=False):
            with self.assertRaisesRegex(RuntimeError, 'refusing to stop'):
                deploy.deploy(self.args)
        self.assertFalse((self.root / 'last-deployment.json').exists())

    def test_backup_failure_keeps_old_service_running(self):
        stage = self.releases / '.staged-input'
        self._write_release(stage, '1.0.1')
        calls = []

        def command(command):
            calls.append(command)
            if command[0] == '/usr/local/sbin/sub2api-backup':
                raise RuntimeError('injected backup failure')
            return b''

        with patch.object(deploy, 'prepare_release', return_value=(stage, deploy.verify_installed_release(stage, self.releases), False)), \
             patch.object(deploy, 'run', side_effect=command), \
             patch.object(deploy.subprocess, 'run', return_value=SimpleNamespace(returncode=0)), \
             patch.object(deploy, 'migration_signature', return_value='same'):
            with self.assertRaisesRegex(RuntimeError, 'backup failed'):
                deploy.deploy(self.args)
        self.assertEqual((self.root / 'current').resolve(), self.old.resolve())
        self.assertNotIn(['systemctl', 'stop', 'example.service'], calls)
        self.assertNotIn(['systemctl', 'start', 'example.service'], calls)
        record = json.loads((self.root / 'last-deployment.json').read_text())
        self.assertEqual(record['phase'], 'backup_failed')
        self.assertIsNone(record['backup'])
        self.assertEqual(record['service_restore']['state'], 'still_active')

    def test_explicit_rollback_success(self):
        record = {
            'attempt': 1, 'version': '1.0.1', 'target_release': str(self.new), 'previous_release': str(self.old),
            'migration_signature_before': 'same', 'migration_signature_after': 'same',
            'migration_fingerprint': '1' * 64, 'previous_migration_fingerprint': '1' * 64,
            'phase': 'completed',
            'backup': '/protected/before-release.tar.gz.gpg', 'backup_info': {'path': '/protected/before-release.tar.gz.gpg'},
        }
        (self.root / 'last-deployment.json').write_text(json.dumps(record))
        (self.root / 'current').unlink()
        (self.root / 'current').symlink_to(self.new)
        args = SimpleNamespace(root=str(self.root), database='example', service='example.service', health_url='http://localhost')
        with patch.object(deploy, 'migration_signature', return_value='same'), \
             patch.object(deploy.subprocess, 'run', return_value=SimpleNamespace(returncode=0)), \
             patch.object(deploy, 'run', return_value=b''), \
             patch.object(deploy, 'health', return_value=True):
            deploy.rollback(args)
        saved = json.loads((self.root / 'last-deployment.json').read_text())
        self.assertEqual((self.root / 'current').resolve(), self.old.resolve())
        self.assertEqual(saved['phase'], 'rollback_completed')
        self.assertEqual(saved['health_version'], '1.0.0')

    def test_explicit_rollback_failure_keeps_failure_record(self):
        record = {
            'attempt': 1, 'version': '1.0.1', 'target_release': str(self.new), 'previous_release': str(self.old),
            'migration_signature_before': 'same', 'migration_signature_after': 'same',
            'migration_fingerprint': '1' * 64, 'previous_migration_fingerprint': '1' * 64,
            'phase': 'completed',
        }
        (self.root / 'last-deployment.json').write_text(json.dumps(record))
        (self.root / 'current').unlink()
        (self.root / 'current').symlink_to(self.new)
        args = SimpleNamespace(root=str(self.root), database='example', service='example.service', health_url='http://localhost')
        calls = []

        def command(command):
            calls.append(command)
            return b''

        with patch.object(deploy, 'migration_signature', return_value='same'), \
             patch.object(deploy.subprocess, 'run', return_value=SimpleNamespace(returncode=0)), \
             patch.object(deploy, 'run', side_effect=command), \
             patch.object(deploy, 'health', return_value=False):
            with self.assertRaisesRegex(RuntimeError, 'not intentionally stopped'):
                deploy.rollback(args)
        saved = json.loads((self.root / 'last-deployment.json').read_text())
        self.assertEqual(saved['phase'], 'rollback_failed')
        self.assertEqual(saved['service_stop_state'], 'active')
        self.assertEqual(calls.count(['systemctl', 'stop', 'example.service']), 1)
        self.assertEqual((self.root / 'current').resolve(), self.old.resolve())

    def test_automatic_rollback_cannot_overwrite_a_later_release(self):
        later = self.releases / '1.0.2'
        self._write_release(later, '1.0.2')
        stale_record = {
            'attempt': 1, 'version': '1.0.1', 'target_release': str(self.new),
            'previous_release': str(self.old), 'migration_signature_before': 'same',
            'phase': 'failed_stopped',
        }
        later_record = {
            'attempt': 2, 'version': '1.0.2', 'target_release': str(later),
            'previous_release': str(self.new), 'phase': 'completed',
        }
        (self.root / 'last-deployment.json').write_text(json.dumps(later_record))
        (self.root / 'current').unlink()
        (self.root / 'current').symlink_to(later)
        args = SimpleNamespace(root=str(self.root), service='example.service', health_url='http://localhost')

        with patch.object(deploy, 'run', side_effect=AssertionError('stale rollback must not run commands')):
            rolled_back = deploy._automatic_rollback(
                self.root, stale_record, self.old, self.new, self.releases, args, 'same'
            )

        self.assertFalse(rolled_back)
        self.assertEqual((self.root / 'current').resolve(), later.resolve())
        self.assertEqual(json.loads((self.root / 'last-deployment.json').read_text()), later_record)

    def test_deployment_lock_is_exclusive(self):
        lock_path = self.root / 'deploy.lock'
        with deploy.deployment_lock(lock_path):
            with self.assertRaisesRegex(RuntimeError, 'already running'):
                with deploy.deployment_lock(lock_path):
                    pass

    def test_recovery_record_is_atomic_and_private(self):
        record = {'phase': 'prepared', 'backup': '/protected/recovery.tar.gz.gpg', 'secret': None}
        deploy.record_deployment(self.root, record)
        self.assertEqual(json.loads((self.root / 'last-deployment.json').read_text()), record)
        self.assertEqual(list(self.root.glob('.deployment-*')), [])
        self.assertEqual((self.root / 'last-deployment.json').stat().st_mode & 0o777, 0o600)

    def test_backup_reference_requires_matching_sidecar_checksum(self):
        archive = self.root / 'backup.tar.gz.gpg'
        archive.write_bytes(b'backup')
        archive.with_name(archive.name + '.sha256').write_text('0' * 64 + '  ' + archive.name + '\n')
        with self.assertRaisesRegex(RuntimeError, 'checksum mismatch'):
            deploy._backup_reference(str(archive).encode() + b'\n')

    def test_staged_release_binding_is_checked_against_archive(self):
        archive = self.root / 'release.tar.gz'
        archive.write_bytes(b'archive')
        archive_digest = hashlib.sha256(archive.read_bytes()).hexdigest()
        stage = self.releases / ('.staged-' + archive_digest)
        stage.mkdir()
        manifest = {
            'archive_sha256': 'b' * 64, 'version': '1.0.1', 'commit': 'commit-1.0.1'
        }
        (stage.with_name(stage.name + '.binding.json')).write_text(json.dumps(manifest))
        self._write_release(stage, '1.0.1')
        with self.assertRaisesRegex(ValueError, 'binding mismatch'):
            deploy.prepare_release(archive, archive_digest, self.releases)

    def test_install_failure_restores_active_previous_service(self):
        stage = self.releases / '.staged-input'
        self._write_release(stage, '1.0.2')
        target = self.releases / '1.0.2'
        backup_output = self._backup_output()
        calls = []
        real_replace = deploy.os.replace

        def command(command):
            calls.append(command)
            if command[0] == '/usr/local/sbin/sub2api-backup':
                return backup_output
            return b''

        def replace(source, destination):
            if Path(destination) == target:
                raise OSError('injected release install failure')
            return real_replace(source, destination)

        with patch.object(deploy, 'prepare_release', return_value=(stage, deploy.verify_installed_release(stage, self.releases), False)), \
             patch.object(deploy, 'run', side_effect=command), \
             patch.object(deploy.subprocess, 'run', return_value=SimpleNamespace(returncode=0)), \
             patch.object(deploy, 'migration_signature', return_value='same'), \
             patch.object(deploy.os, 'replace', side_effect=replace):
            with self.assertRaisesRegex(RuntimeError, 'previous service restore was attempted'):
                deploy.deploy(self.args)
        self.assertEqual((self.root / 'current').resolve(), self.old.resolve())
        self.assertIn(['systemctl', 'start', 'example.service'], calls)
        saved = json.loads((self.root / 'last-deployment.json').read_text())
        self.assertEqual(saved['phase'], 'install_failed')
        self.assertEqual(saved['service_restore']['state'], 'started')

    def test_activation_replace_failure_restores_active_previous_service(self):
        stage = self.releases / '.staged-input'
        self._write_release(stage, '1.0.2')
        target = self.releases / '1.0.2'
        current = self.root / 'current'
        backup_output = self._backup_output()
        calls = []
        real_replace = deploy.os.replace

        def command(command):
            calls.append(command)
            if command[0] == '/usr/local/sbin/sub2api-backup':
                return backup_output
            return b''

        def replace(source, destination):
            if Path(destination) == current:
                raise OSError('injected current activation failure')
            return real_replace(source, destination)

        with patch.object(deploy, 'prepare_release', return_value=(stage, deploy.verify_installed_release(stage, self.releases), False)), \
             patch.object(deploy, 'run', side_effect=command), \
             patch.object(deploy.subprocess, 'run', return_value=SimpleNamespace(returncode=0)), \
             patch.object(deploy, 'migration_signature', return_value='same'), \
             patch.object(deploy.os, 'replace', side_effect=replace):
            with self.assertRaisesRegex(RuntimeError, 'previous service was restored'):
                deploy.deploy(self.args)
        self.assertEqual(current.resolve(), self.old.resolve())
        self.assertIn(['systemctl', 'start', 'example.service'], calls)
        saved = json.loads((self.root / 'last-deployment.json').read_text())
        self.assertEqual(saved['phase'], 'failed_restored')

    def test_record_write_failure_before_activation_restores_active_previous_service(self):
        stage = self.releases / '.staged-input'
        self._write_release(stage, '1.0.2')
        backup_output = self._backup_output()
        calls = []

        def command(command):
            calls.append(command)
            if command[0] == '/usr/local/sbin/sub2api-backup':
                return backup_output
            return b''

        with patch.object(deploy, 'prepare_release', return_value=(stage, deploy.verify_installed_release(stage, self.releases), False)), \
             patch.object(deploy, 'run', side_effect=command), \
             patch.object(deploy.subprocess, 'run', return_value=SimpleNamespace(returncode=0)), \
             patch.object(deploy, 'migration_signature', return_value='same'), \
             patch.object(deploy, 'record_deployment', side_effect=OSError('injected durable record failure')):
            with self.assertRaisesRegex(RuntimeError, 'previous service was restored'):
                deploy.deploy(self.args)
        self.assertEqual((self.root / 'current').resolve(), self.old.resolve())
        self.assertIn(['systemctl', 'start', 'example.service'], calls)


if __name__ == '__main__':
    unittest.main()
