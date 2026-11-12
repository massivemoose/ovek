import importlib.util
import json
from pathlib import Path
import tempfile
import subprocess
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("hosting", Path(__file__).with_name("podman-hosting-acceptance.py"))
hosting = importlib.util.module_from_spec(spec)
spec.loader.exec_module(hosting)


class HostingAcceptanceGuards(unittest.TestCase):
    def setUp(self):
        hosting.STATE.clear()

    def test_existing_fixture_is_not_adopted_or_deleted(self):
        with tempfile.TemporaryDirectory() as directory:
            hosting.ROOT = Path(directory)
            with patch.object(hosting, "podman", return_value="hosting-brain") as runtime:
                with self.assertRaisesRegex(RuntimeError, "already exists"):
                    hosting.prepare()
                self.assertNotIn("ownsFixture", hosting.STATE)
                self.assertEqual(runtime.call_count, 1)

    def test_restart_does_not_count_as_reboot(self):
        def read(path, *args, **kwargs):
            if path.name == "fixture-state.private.json":
                return json.dumps({"bootID": "same-boot"})
            return "same-boot\n"

        hosting.ROOT = Path("/unused")
        with patch.object(Path, "read_text", read), patch.object(hosting, "start_services") as start:
            with self.assertRaisesRegex(RuntimeError, "actual host reboot"):
                hosting.resume(True)
            start.assert_not_called()

    def test_vm_sync_excludes_private_state_and_backlot_symlink(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            context = root / "context"
            context.mkdir()
            private = root / "private"
            private.mkdir()
            (private / "sentinel").write_text("disposable sentinel")
            (context / ".backlot").symlink_to(private, target_is_directory=True)
            for name in (".env.fixture", "state.db", "state.db-wal", "master.key", "backup.tar.gz"):
                (context / name).write_text("disposable sentinel")
            (context / "source.go").write_text("allowed source")
            archive = root / "context.tar"
            subprocess.run(["tar", "-cf", str(archive), "--exclude-from=" + str(hosting.REPO / ".podman-machine-syncignore"), "-C", str(context), "."], check=True)
            entries = subprocess.check_output(["tar", "-tf", str(archive)], text=True).splitlines()
            self.assertEqual(set(entries), {"./", "./source.go"})

    def test_failed_required_pull_is_fatal_and_keeps_output_private(self):
        with tempfile.TemporaryDirectory() as directory:
            hosting.ROOT = Path(directory)
            result = subprocess.CompletedProcess([], 1, "fixture-secret-sentinel", "fixture pull unavailable")
            with patch.object(hosting.subprocess, "run", return_value=result):
                with self.assertRaises(RuntimeError) as failure:
                    hosting.command("podman", "pull", "fixture:required")
            self.assertNotIn("sentinel", str(failure.exception))
            self.assertTrue((hosting.ROOT / "command-failure.private.log").is_file())

    def test_cleanup_requires_recorded_fixture_ownership(self):
        with patch.object(hosting, "podman") as runtime:
            with self.assertRaisesRegex(RuntimeError, "does not own"):
                hosting.cleanup()
            runtime.assert_not_called()

    def test_interrupted_prepare_preserves_cleanup_ownership(self):
        with tempfile.TemporaryDirectory() as directory:
            hosting.ROOT = Path(directory)
            bins = hosting.ROOT / "bins"
            bins.mkdir()
            for name in ("brain", "fixture", "ovek"):
                (bins / name).touch()
            def runtime(*args, **kwargs):
                if args[0] == "pull":
                    raise RuntimeError("required pull interrupted")
                return ""
            with patch.dict(hosting.os.environ, {"OVEK_HOSTING_BIN_DIR": str(bins)}), patch.object(hosting,"podman",side_effect=runtime), patch.object(hosting.socket,"socket"):
                with self.assertRaisesRegex(RuntimeError,"interrupted"):
                    hosting.prepare()
            saved=json.loads((hosting.ROOT / "fixture-state.private.json").read_text())
            self.assertTrue(saved["ownsFixture"])

    def test_wrong_terminal_outcome_fails(self):
        with patch.object(hosting, "api", return_value={"status": "timed_out"}):
            with self.assertRaisesRegex(RuntimeError, "expected succeeded"):
                hosting.wait("/a-harmless-fixture")


if __name__ == "__main__":
    unittest.main()
