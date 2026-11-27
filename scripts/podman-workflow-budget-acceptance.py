#!/usr/bin/env python3
"""Cross-repo fake-only SIGTERM/cleanup/reporting acceptance on an isolated rootful Podman host."""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import time


def run(*args):
    result = subprocess.run(args, capture_output=True, text=True)
    if result.returncode:
        raise RuntimeError(f"{args[0]} failed; inspect private fixture artifacts")
    return result.stdout


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary-dir", required=True)
    parser.add_argument("--artifacts-dir", required=True)
    parser.add_argument("--brain-revision", required=True)
    parser.add_argument("--app-revision", required=True)
    args = parser.parse_args()
    root = Path(args.artifacts_dir).resolve()
    if os.geteuid() != 0 or not str(root).startswith("/root/ovek-budget-acceptance-"):
        parser.error("requires a fresh root-private /root/ovek-budget-acceptance-* directory")
    root.mkdir(mode=0o700)
    inputs = Path(args.binary_dir).resolve()
    shutil.copyfile(inputs / "trading.test", root / "trading.test")
    (root / "trading.test").chmod(0o755)
    (root / "Dockerfile").write_text("FROM scratch\nCOPY trading.test /trading.test\nUSER 65532:65532\n")
    image = "localhost/ovek-budget-signal:acceptance"
    run("podman", "build", "--pull=never", "-q", "-t", image, str(root))
    name = "am-a03-budget-signal"
    if run("podman", "ps", "-aq", "--filter", "name=^" + name + "$").strip():
        raise RuntimeError("fixture already exists")
    socket = root / "podman.sock"
    service_log = (root / "podman-service.log").open("w")
    service = subprocess.Popen(["podman", "system", "service", "--time=0", "unix://" + str(socket)], stdout=service_log, stderr=subprocess.STDOUT)
    owned = False
    try:
        for _ in range(100):
            if socket.exists():
                break
            if service.poll() is not None:
                raise RuntimeError("fixture Podman service exited")
            time.sleep(0.1)
        else:
            raise RuntimeError("fixture socket unavailable")
        owned = True
        run("podman", "run", "-d", "--name", name, "--label", "ovek.acceptance=budget", "--network", "none", "--read-only", "--tmpfs", "/tmp:rw,size=32m", "-e", "ALGO_MOOSE_TEST_BUDGET_SIGNAL=1", image, "/trading.test", "-test.run=^TestBudgetSignalContainerHelper$", "-test.v", "-test.timeout=75s")
        for _ in range(100):
            if "CLEANUP_READY" in run("podman", "logs", name):
                break
            time.sleep(0.1)
        else:
            raise RuntimeError("fake signal fixture not ready")
        result = subprocess.run([str(inputs / "brain.test"), "-test.run=^TestWorkflowBudgetNativeStopHelper$", "-test.v", "-test.timeout=65s"], capture_output=True, text=True, env={"OVEK_TEST_BUDGET_SOCKET": str(socket)})
        (root / "stop-test.log").write_text(result.stdout + result.stderr)
        logs = run("podman", "logs", name)
        (root / "signal-fixture.log").write_text(logs)
        if result.returncode or "--- PASS: TestWorkflowBudgetNativeStopHelper" not in result.stdout:
            raise RuntimeError("native workflow stop proof failed")
        assert "CLEANUP_CONFIRMED" in logs and "REPORTS_FINISHED" in logs and "--- PASS: TestBudgetSignalContainerHelper" in logs
        (root / "signoff.json").write_text(json.dumps({"brainRevision": args.brain_revision, "appRevision": args.app_revision, "releaseArtifactQualified": False, "checks": ["production-runtime-stop-API", "non-root-network-none-readonly", "SIGTERM-cancels-inflight-fake-read", "28s-protective-cleanup", "2s-audit-and-5s-notification-reserves", "clean-exit-before-45s-stop-grace", "no-real-broker-requests"]}, indent=2) + "\n")
    finally:
        if owned:
            inspect = subprocess.run(["podman", "inspect", name], capture_output=True, text=True)
            if inspect.returncode == 0 and json.loads(inspect.stdout)[0]["Config"]["Labels"].get("ovek.acceptance") == "budget":
                run("podman", "rm", "-f", name)
        service.terminate()
        try:
            service.wait(timeout=5)
        except subprocess.TimeoutExpired:
            service.kill()
            service.wait()
        service_log.close()
    print("PASS: native SIGTERM cleanup and reporting fit production stop grace; no broker requests")


if __name__ == "__main__":
    main()
