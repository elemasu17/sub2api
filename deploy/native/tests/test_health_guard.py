import importlib.util
import json
from pathlib import Path
import tempfile
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from threading import Thread
from unittest.mock import patch


MODULE = Path(__file__).resolve().parents[1] / "health_guard.py"
SPEC = importlib.util.spec_from_file_location("health_guard", MODULE)
guard = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(guard)


class GuardTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.root = Path(self.directory.name)
        self.release = self.root / "releases" / "1.0.0"
        self.release.mkdir(parents=True)
        (self.release / "sub2api").write_bytes(b"binary")
        (self.release / "manifest.json").write_text(json.dumps({"version": "1.0.0"}))
        (self.root / "current").symlink_to(self.release)
        (self.root / "last-deployment.json").write_text(json.dumps({
            "phase": "completed", "target_release": str(self.release), "version": "1.0.0",
            "migration_signature_after": "sig",
        }))
        self.config = guard.GuardConfig(
            root=self.root, state_dir=self.root / "state", maintenance_path=self.root / "maintenance.json",
            min_available_memory_bytes=0, min_free_disk_bytes=0, expected_policy={}, redis_cli="redis-cli",
            sample_interval_seconds=0, recovery_grace_seconds=10,
        )
        self.identity = {"pid": 123, "starttime": "9", "exe": str(self.release / "sub2api"), "cwd": str(self.release)}
        self.systemd = {"ActiveState": "active", "SubState": "running", "MainPID": "123", "DropInPaths": ""}
        self.snapshot_base = {
            "at": "2026-12-19T00:00:00+00:00", "service": {"active": True, "identity": self.identity, "identity_ok": True},
            "gates": {"policy": True, "deployment": True, "postgres": True, "redis": True, "resources": True, "probe_version": True},
            "deployment": {"version": "1.0.0"},
            "resources": {"ok": True}, "probes": [], "probe_class": "transport_failure",
            "probe_versions": ["1.0.0"], "all_gates": True, "identity": self.identity,
        }

    def tearDown(self):
        self.directory.cleanup()

    def test_default_is_observation(self):
        health = guard.HealthGuard(self.config)
        with patch.object(health, "snapshot", return_value=dict(self.snapshot_base)):
            result = health.run_once()
        self.assertEqual(result["decision"], "observe")
        self.assertFalse(guard.load_state(self.config.state_dir / "state.json")["armed"])

    def test_three_rounds_require_explicit_arm(self):
        state = guard.default_state()
        state["armed"] = True
        health = guard.HealthGuard(self.config, state=state)
        with patch.object(health, "snapshot", return_value=dict(self.snapshot_base)), \
             patch.object(guard, "run_command", return_value=(0, b"")) as command:
            self.assertEqual(health.run_once()["decision"], "observe")
            self.assertEqual(health.run_once()["decision"], "observe")
            self.assertEqual(health.run_once()["decision"], "restart_issued")
        command.assert_called_once_with(["systemctl", "restart", guard.SERVICE_NAME], timeout=15)

    def test_partial_failure_never_counts(self):
        state = guard.default_state()
        state["armed"] = True
        health = guard.HealthGuard(self.config, state=state)
        partial = dict(self.snapshot_base)
        partial["probe_class"] = "partial_or_unknown"
        with patch.object(health, "snapshot", return_value=partial):
            for _ in range(5):
                self.assertEqual(health.run_once()["decision"], "observe")
        self.assertEqual(health.state["failure_streak"], 0)

    def test_post_restart_needs_two_successful_rounds(self):
        state = guard.default_state()
        state["post_restart"] = {"action_id": "a", "success_streak": 0}
        health = guard.HealthGuard(self.config, state=state)
        good = dict(self.snapshot_base)
        good["probe_class"] = "success"
        with patch.object(health, "snapshot", return_value=good):
            self.assertEqual(health.run_once()["decision"], "await_recovery")
            self.assertEqual(health.run_once()["decision"], "recovered")

    def test_post_restart_failure_has_a_startup_grace_window(self):
        state = guard.default_state()
        state["post_restart"] = {"action_id": "a", "success_streak": 0, "grace_deadline_epoch": 20}
        now = [10]
        health = guard.HealthGuard(self.config, state=state, clock=lambda: now[0])
        broken = dict(self.snapshot_base)
        broken["all_gates"] = False
        with patch.object(health, "snapshot", return_value=broken):
            self.assertEqual(health.run_once()["decision"], "await_recovery_grace")
            now[0] = 21
            self.assertEqual(health.run_once()["decision"], "handover_recovery_failed")

    def test_maintenance_skips_before_sampling(self):
        self.config.maintenance_path.write_text(json.dumps({"active": True, "reason": "release"}))
        health = guard.HealthGuard(self.config)
        with patch.object(health, "snapshot") as sample:
            self.assertEqual(health.run_once()["decision"], "skip_maintenance")
        sample.assert_not_called()

    def test_process_identity_change_resets_streak(self):
        state = guard.default_state()
        state["armed"] = True
        state["failure_streak"] = 2
        state["failure_identity"] = dict(self.identity)
        health = guard.HealthGuard(self.config, state=state)
        changed = dict(self.snapshot_base)
        changed["identity"] = dict(self.identity, pid=456)
        changed["service"] = dict(changed["service"], identity=changed["identity"])
        with patch.object(health, "snapshot", return_value=changed):
            self.assertEqual(health.run_once()["decision"], "observe")
        self.assertEqual(health.state["failure_streak"], 1)

    def test_manual_pause_disarms_and_is_audited(self):
        result = guard.control(self.config, "pause", "operator", "maintenance")
        self.assertFalse(result["armed"])
        state = guard.load_state(self.config.state_dir / "state.json")
        self.assertTrue(state["manual_pause"])
        entries = guard.read_audit(self.config.state_dir / "audit.jsonl", 10)
        self.assertEqual(entries[-1]["event"], "manual_pause")

    def test_server_error_never_counts_as_transport_failure(self):
        state = guard.default_state()
        state["armed"] = True
        health = guard.HealthGuard(self.config, state=state)
        broken = dict(self.snapshot_base)
        broken["probe_class"] = "server_error"
        broken["gates"] = dict(broken["gates"], probe_version=False)
        broken["all_gates"] = False
        with patch.object(health, "snapshot", return_value=broken):
            for _ in range(4):
                self.assertEqual(health.run_once()["decision"], "observe")
        self.assertEqual(health.state["failure_streak"], 0)

    def test_public_settings_uses_nested_data_version_and_does_not_follow_redirects(self):
        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                if self.path == "/redirect":
                    self.send_response(302)
                    self.send_header("Location", "http://127.0.0.1:1/private")
                    self.end_headers()
                    return
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(b'{"code":0,"data":{"version":"1.0.0"}}')

            def log_message(self, *args):
                return

        server = HTTPServer(("127.0.0.1", 0), Handler)
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            base = f"http://127.0.0.1:{server.server_port}"
            good = guard.probe_once({"name": "version", "kind": "version", "url": base + "/api/v1/settings/public", "version_path": "data.version"}, 1)
            redirected = guard.probe_once({"name": "version", "kind": "version", "url": base + "/redirect", "version_path": "data.version"}, 1)
            self.assertEqual(good["category"], "success")
            self.assertEqual(good["version"], "1.0.0")
            self.assertEqual(redirected["category"], "contract_drift")
            self.assertEqual(redirected["status"], 302)
        finally:
            server.shutdown()
            server.server_close()
            thread.join(timeout=1)

    def test_three_fixed_probe_models_validate_business_payloads(self):
        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                payloads = {
                    "/health": {"status": "ok"},
                    "/setup/status": {"code": 0, "data": {"needs_setup": False}},
                    "/api/v1/settings/public": {"code": 0, "data": {"version": "1.0.0"}},
                }
                payload = payloads.get(self.path)
                if payload is None:
                    self.send_response(404)
                    self.end_headers()
                    return
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(json.dumps(payload).encode())

            def log_message(self, *args):
                return

        server = HTTPServer(("127.0.0.1", 0), Handler)
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            base = f"http://127.0.0.1:{server.server_port}"
            results = [
                guard.probe_once({"name": "liveness", "kind": "liveness", "url": base + "/health"}, 1),
                guard.probe_once({"name": "readiness", "kind": "readiness", "url": base + "/setup/status"}, 1),
                guard.probe_once({"name": "version", "kind": "version", "url": base + "/api/v1/settings/public", "version_path": "data.version"}, 1),
            ]
            self.assertEqual([item["category"] for item in results], ["success", "success", "success"])
            self.assertEqual(results[2]["version"], "1.0.0")
        finally:
            server.shutdown()
            server.server_close()
            thread.join(timeout=1)

    def test_probe_models_reject_wrong_fixed_paths_and_missing_kind(self):
        valid = [
            {"name": "liveness", "kind": "liveness", "url": "http://127.0.0.1:8080/health"},
            {"name": "readiness", "kind": "readiness", "url": "http://127.0.0.1:8080/setup/status"},
            {"name": "version", "kind": "version", "url": "http://127.0.0.1:8080/api/v1/settings/public"},
        ]
        config = guard.GuardConfig(probes=valid)
        config.validate()
        for bad in (
            [dict(valid[0]), dict(valid[1]), {**valid[2], "url": "http://127.0.0.1:8080/other"}],
            [dict(valid[0]), dict(valid[1]), {**valid[2], "kind": "unknown"}],
            [dict(valid[0]), dict(valid[0]), dict(valid[2])],
        ):
            with self.assertRaises(guard.GuardError):
                guard.GuardConfig(probes=bad).validate()

    def test_deployment_gate_accepts_successful_automatic_rollback_record(self):
        rollback_release = self.root / "releases" / "0.9.0"
        rollback_release.mkdir(parents=True)
        binary = b"rollback-binary"
        (rollback_release / "sub2api").write_bytes(binary)
        (rollback_release / "manifest.json").write_text(json.dumps({
            "version": "0.9.0", "migration_fingerprint": "a" * 64,
            "files": {"sub2api": __import__("hashlib").sha256(binary).hexdigest()},
        }))
        current = self.root / "current"
        current.unlink()
        current.symlink_to(rollback_release)
        (self.root / "last-deployment.json").write_text(json.dumps({
            "phase": "rolled_back", "target_release": str(self.release),
            "previous_release": str(rollback_release), "version": "1.0.1",
            "rollback_health_version": "0.9.0", "previous_migration_fingerprint": "a" * 64,
            "migration_signature_after": "sig",
        }))
        health = guard.HealthGuard(self.config)
        with patch.object(health, "migration_signature", return_value="sig"):
            deployment = health._deployment()
        self.assertEqual(deployment["version"], "0.9.0")

    def test_deployment_gate_rejects_missing_migration_fingerprint(self):
        binary = b"binary"
        (self.release / "sub2api").write_bytes(binary)
        (self.release / "manifest.json").write_text(json.dumps({
            "version": "1.0.0",
            "files": {"sub2api": __import__("hashlib").sha256(binary).hexdigest()},
        }))
        health = guard.HealthGuard(self.config)
        with self.assertRaisesRegex(guard.GuardError, "fingerprint"):
            health._deployment()

    def test_deployment_gate_rejects_current_release_digest_drift(self):
        binary = b"binary"
        digest = __import__("hashlib").sha256(binary).hexdigest()
        (self.release / "sub2api").write_bytes(binary)
        (self.release / "manifest.json").write_text(json.dumps({
            "version": "1.0.0", "migration_fingerprint": "a" * 64,
            "files": {"sub2api": digest},
        }))
        (self.release / "sub2api").write_bytes(b"tampered")
        health = guard.HealthGuard(self.config)
        with self.assertRaisesRegex(guard.GuardError, "digest"):
            health._deployment()

    def test_missing_service_unit_digest_blocks_policy(self):
        health = guard.HealthGuard(self.config)
        ok, reason = health._policy_ok({})
        self.assertFalse(ok)
        self.assertIn("digest", reason)

    def test_root_guard_unit_allows_fixed_postgres_reader(self):
        unit = (MODULE.parent / "sub2api-health-guard.service").read_text()
        self.assertNotIn("NoNewPrivileges=true", unit)
        self.assertIn("ExecStart=/usr/local/sbin/sub2api-health-guard run", unit)
        self.assertIn("ReadWritePaths=/var/lib/sub2api/health-guard /run/lock", unit)

    def test_probe_config_rejects_credentials_query_and_fragment(self):
        for url in (
            "http://user:pass@127.0.0.1:8080/health",
            "http://127.0.0.1:8080/health?token=x",
            "http://127.0.0.1:8080/health#fragment",
            "http://127.0.0.1:8080/a/../health",
        ):
            with self.assertRaises(guard.GuardError):
                guard.GuardConfig(probes=[{"name": "x", "url": url}]).validate()

    def test_audit_redacts_secret_like_control_note(self):
        guard.control(self.config, "handover", "operator", "token=private-value")
        entries = guard.read_audit(self.config.state_dir / "audit.jsonl", 10)
        self.assertNotIn("private-value", json.dumps(entries))


if __name__ == "__main__":
    unittest.main()
