# Podman Testing

Ovek's MVP runtime path is Podman-first. The default `podman-compose.yml` stack is runtime-only: Brain plus Traefik. It is used for local macOS testing through `podman machine`, Linux acceptance, and the Ubuntu VPS trial.

For command-by-command public product validation, use [manual-test-plan.md](manual-test-plan.md). For the real Ubuntu VPS flow, use [vps-trial.md](vps-trial.md).

## Public Acceptance Paths

Use one of these paths before asking public MVP users for feedback:

1. `make podman-vm-capsule-smoke`
2. `make podman-linux-capsule-smoke`
3. `docs/vps-trial.md` on a fresh Ubuntu VPS

Expected: the public signup capsule runs through `ovek run`, status/logs/database inspection works through the CLI, the app is reachable through Traefik, and cleanup uses `ovek rm`.

## Mac Linux-Sandbox Workflow

Prerequisites:

- Podman Desktop or Podman CLI is installed and on your `PATH`
- a Podman machine exists locally
- the machine can run in `rootful` mode

Recommended command flow:

1. `make podman-machine-init`
2. `make podman-machine-rootful`
3. `make podman-vm-bootstrap-compose`
4. `make podman-vm-up`
5. `make podman-vm-capsule-smoke`
6. `make podman-vm-down`

What these targets do:

- `podman-machine-rootful` ensures the machine is in `rootful=true` mode before starting it.
- `podman-machine-sync` copies the repo into the VM with explicit excludes from `.podman-machine-syncignore`.
- `podman-vm-bootstrap-compose` installs `podman-compose` inside the Podman machine if no compose provider is present yet.
- `podman-vm-up` runs the runtime-only `podman-compose.yml` inside the VM.
- `podman-vm-capsule-smoke` runs the image-first capsule smoke suite from the host against the VM-exposed Traefik port.
- The VM startup helper precreates `brain_data/projects`, `brain_data/traefik/dynamic`, and `brain_data/job-logs` so Brain and Traefik have stable bind-mount sources.

The VM copy is disposable test state. It is intentionally not treated as a bidirectional workspace.

## Manual VM Wrapper

Use `./pm` for manual inspection against the Podman machine lane. It prints the underlying command before running it so the VM indirection stays visible.

Common commands:

1. `./pm up`
2. `./pm capsule-smoke`
3. `./pm compose ps`
4. `./pm compose logs brain`
5. `./pm podman ps -a`
6. `./pm logs <CONTAINER_NAME>`
7. `./pm app signup-demo /`
8. `./pm down`

For product behavior validation, prefer the public CLI flow in [manual-test-plan.md](manual-test-plan.md). Use `./pm` for host/container inspection when setup or routing needs troubleshooting.

## Hostname Ergonomics

The capsule smoke path uses the real `ovek` CLI, so `brain.localhost` must resolve on the host running the script. If your resolver does not already map `.localhost` names to loopback, add entries like the following:

1. `echo '127.0.0.1 brain.localhost signup-demo.localhost' | sudo tee -a /etc/hosts`

The capsule smoke still checks routed app reachability with an explicit `Host:` header; the hostname requirement is for CLI access to Brain.

## Real Linux Workflow

Use the runtime-only compose file and capsule smoke runner on a Linux host:

1. `sudo systemctl start podman.socket`
2. `make podman-linux-up`
3. `make podman-linux-capsule-smoke`
4. `make podman-linux-down`

This is the same path used by CI and is the baseline proof that the Linux Podman contract works.

## What Capsule Smoke Verifies

`scripts/podman-capsule-smoke.sh` covers the image-first user flow:

- builds or reuses `./bin/ovek`
- logs into Brain with an isolated temporary CLI config
- ensures PocketBase app secrets exist for the signup example
- runs `ghcr.io/massivemoose/ovek-signup-example:latest` with `ovek run`
- verifies image-run job logs, runtime logs, routed app reachability, database status, and cleanup

Current limits:

- capsule smoke checks PocketBase provisioning and status, but it does not yet assert application-level data persistence through PocketBase record writes
- SELinux labeling and hardened-host bind-mount checks still need a true Linux follow-up outside the macOS VM lane

## Workflow restart acceptance

Use a disposable Brain installation and the `recovery-check` test project.
Replace `<SLEEPING_WORKFLOW_IMAGE>` with a registry-accessible image that waits
several minutes, performs no external actions, and requires no credentials.
Replace `<BRAIN_CONTAINER>` with this test installation's Brain container name.
Do not use a trading image. Run against the same rootful Podman runtime that
Brain manages, with the CLI authenticated to this test installation.
Run step 3 in one terminal; it streams logs until the workflow ends or Brain
disconnects. Continue with step 4 onward in a second terminal.

1. `ovek workflow set recovery-check sleeping --image <SLEEPING_WORKFLOW_IMAGE>`
2. `podman run -d --name recovery-unrelated --network none --entrypoint sleep docker.io/library/alpine:3.22 1800`
3. `ovek workflow run recovery-check sleeping`
4. `podman ps --filter label=ovek.project=recovery-check --filter label=ovek.role=workflow`
5. `podman kill --signal KILL <BRAIN_CONTAINER>`
6. `podman ps --filter label=ovek.project=recovery-check --filter label=ovek.role=workflow`
7. `podman start <BRAIN_CONTAINER>`
8. `podman logs --tail 50 <BRAIN_CONTAINER>`
9. `ovek workflow status recovery-check`
10. `podman ps -a --filter label=ovek.project=recovery-check --filter label=ovek.role=workflow`
11. `podman inspect recovery-unrelated --format '{{.State.Running}}'`
12. `podman restart <BRAIN_CONTAINER>`
13. `ovek workflow status recovery-check`
14. `podman ps -a --filter label=ovek.project=recovery-check --filter label=ovek.role=workflow`
15. `podman inspect recovery-unrelated --format '{{.State.Running}}'`
16. `podman rm -f recovery-unrelated`

Wait at step 4 until the workflow is running before killing Brain. It should
remain running at step 6. After restart, status must show the run as failed with
an interruption reason, step 10 must list no workflow containers, and step 11
must print `true`. The interrupted run must not execute again. Historical runs
and log links must remain readable. Steps 12–15 must give the same results to
verify recovery is idempotent.

If startup reports a cleanup timeout, inspect the remaining containers and rerun
step 7; dispatch must remain blocked until cleanup succeeds. Ownership errors
require investigating the labels and matching run before changing anything.
Do not remove an unverified container just to make startup pass.

## Internal Regression Only

The legacy server-side source-build stack is not a public MVP path. It remains available only for internal regression of older builder plumbing.

On macOS with Podman Machine:

1. `make podman-vm-builder-up`
2. `make podman-vm-builder-smoke`
3. `make podman-vm-builder-down`

On Linux:

1. `make podman-linux-builder-up`
2. `make podman-linux-builder-smoke`
3. `make podman-linux-builder-down`

Brain requests use loopback port 8081; app probes use port 80. Override them
separately with `OVEK_BASE_URL` and `OVEK_APP_BASE_URL`. The capsule smoke CLI
endpoint can also be overridden with `OVEK_BRAIN_URL`.

## Optional managed database acceptance

`TestProjectDatabasePodmanAcceptance` exercises both database modes against a real rootful Linux Podman socket. It creates only `h02-no-db` and `h02-signup`, uses a fresh private state directory, and removes their runtime resources afterward. Run it inside a disposable Brain-like container attached to `ovek-net`, with the Podman socket and acceptance directory mounted at the same absolute host/container paths. PocketBase readiness needs the caller's container identity; running the executable directly on the host does not reproduce this network contract.

Build `cmd/brain/testdata/database-mode-probe.go` as a static Linux executable named `database-mode-probe`. The adjacent `Containerfile.database-mode-app` and `Containerfile.database-mode-workflow` build the expected `localhost/ovek-h02-app:test` and `localhost/ovek-h02-workflow:test` images. Pre-pull the canonical `ghcr.io/massivemoose/ovek-signup-example:latest` and configured PocketBase image. The test verifies cached image availability rather than publishing these local fixture capsules; registry/release acceptance remains separate.

Build the Brain test executable for Linux, then run only `TestProjectDatabasePodmanAcceptance` with `OVEK_DATABASE_PODMAN_ACCEPTANCE=1` and `OVEK_DATABASE_ACCEPTANCE_DIR` set to that fresh private directory. The normal Go suite skips this opt-in test. No public route, certificate order, live trading workload, or production Brain state is involved.

## Shared-data and reboot acceptance

`TestProjectDataPodmanAcceptance` uses the static `testdata/project-data-probe.go` capsule and adjacent project-data Containerfiles. Build it as `project-data-probe`, then build `localhost/ovek-h03-app:initial`, `localhost/ovek-h03-app:replacement` (build argument `PROBE_VERSION=replacement`) and `localhost/ovek-h03-workflow:test`. All capsules run as UID/GID 65532 and use real files and SQLite; no broker calls are involved.

Run the Linux Brain test executable inside an isolated container with the rootful Podman socket and `ovek-net`. Set `OVEK_DATA_ACCEPTANCE_HOST_DIR` to a fresh private host artifact directory. Bind its `state` child at `/control`, and bind its `non-default-projects` child at the same absolute host/container path. This intentionally tests different Brain-visible and host-visible paths. Set `OVEK_DATA_ACCEPTANCE_PHASE=prepare` and run only `TestProjectDataPodmanAcceptance`. It leaves one harmless managed app running for reboot acceptance; it does not create public ingress or modify the main Brain database.

After an authorized test-host reboot, rerun the same executable and mounts with phase `resume`. The test requires a changed boot ID, calls the production project-resume path against its isolated DB, verifies unchanged files/SQLite state, and removes its app/network while retaining data. This checks storage recovery, not deployment of a new candidate into the main systemd service. Root ownership/symlink/payload checks in `project_data_test.go` should also run inside this Linux test container; the ownership-creation case explicitly skips under an unprivileged local test user.

## Workflow command acceptance

`TestWorkflowExecutionPodmanAcceptance` verifies OCI defaults, command-only and args-only overrides, explicit empty arrays, literal executable paths/arguments, immutable queued edits and a version-only Algo Moose invocation. Build `testdata/workflow-command-probe.go` as `workflow-command-probe`; the adjacent Containerfile builds `localhost/ovek-h04-commands:test` with `/probe`, `/alternate`, `/program with spaces` and an externally built `algo-moose` binary. The probe only prints argv and runs as UID65532. No credentials are supplied to the fixture.

Run the Linux Brain test executable inside an isolated container with rootful Podman socket access and `ovek-net`. Set `OVEK_EXECUTION_PODMAN_ACCEPTANCE=1` and `OVEK_EXECUTION_ACCEPTANCE_DIR` to a fresh private host directory bind-mounted at the same absolute path. Only the `h04-commands` project and its isolated database are used. The test checks the effective native container config before permitting `/algo-moose` to start, allowing only the exact `--version` invocation. It removes fixture runtime resources and retains private logs/state for inspection. This is command-routing acceptance, not a trading rehearsal or published app/release-artifact qualification.

## Combined hosting acceptance

Run this only on a disposable rootful Linux/amd64 host with Python 3, Podman, a running rootful Podman socket and the repository's Go toolchain. The runner uses reserved fixture names `hosting-brain`, `hosting-registry`, `hosting-registry-proxy`, projects `hosting-check`/`hosting-signup`, and loopback ports 18081/19100. It rebuilds reserved local image tags `localhost/hosting:v1`, `:v2`, `:broken`, `localhost/hosting-brain:acceptance` and `localhost/hosting-context-guard:acceptance`. It rejects existing fixture resources or any other workflow container; use an idle disposable engine. It preserves the normal installation. Keep its artifact directory private: it contains generated test owner/registry/project credentials, config and DBs.

The runner builds a harmless non-root capsule and Brain from this checkout using explicit binary-only contexts. A separate disposable sentinel context proves that Backlot symlinks, legacy memory, VCS metadata, env files, database state, keys and backups are excluded. It pulls every required public image even when cached; missing packages fail. A synthetic authenticated OCI registry proves native private capsule/workflow pulls and missing-credential failure without production credentials. The dashboard triggers a scoped workflow over private networking; actual SQLite/files, UID/GID, literal argv, read-only payloads, timezone/next fire, idempotency, timeout cleanup, deployment failure/replacement, token revocation, retained data, public PocketBase signup writes and built CLI reads are checked.

For the restart-only CI lane:

1. `sudo systemctl start podman.socket`
2. `make podman-linux-hosting-acceptance`

Success prints `host reboot NOT RUN`; this is deliberately insufficient for reboot signoff. CI no longer treats a failed required public fixture pull as a green skipped smoke.

For a real reboot drill, choose a fresh directory and keep the same path for both phases. Confirm the box has no consequential workloads before rebooting.

1. `sudo env OVEK_HOSTING_ACCEPTANCE_DIR=/var/lib/ovek-hosting-acceptance python3 scripts/podman-hosting-acceptance.py prepare`
2. `sudo reboot`
3. `sudo systemctl start podman.socket`
4. `sudo env OVEK_HOSTING_ACCEPTANCE_DIR=/var/lib/ovek-hosting-acceptance python3 scripts/podman-hosting-acceptance.py resume`
5. `sudo cat /var/lib/ovek-hosting-acceptance/signoff.json`

Reconnect by SSH between steps 2 and 3. Prepare leaves only the harmless fixture app and supporting registry containers, with fixture Brain stopped. Resume requires a changed kernel boot ID, rebuilds runtime availability through normal Brain startup and verifies unchanged workflow history/data. Successful resume removes fixture containers/networks and retains private artifacts/data. A failed run records private diagnostics and a failing signoff, and attempts fixture cleanup; it cannot certify acceptance. To retry, use a fresh artifact directory. For explicit cleanup of an interrupted run:

1. `sudo env OVEK_HOSTING_ACCEPTANCE_DIR=/var/lib/ovek-hosting-acceptance python3 scripts/podman-hosting-acceptance.py cleanup`

A host without Go can use prebuilt Linux/amd64 `brain`, `fixture` and `ovek` binaries by setting `OVEK_HOSTING_BIN_DIR` for prepare. Record their source and checksums. Signoff records the exact tested Brain binary/image, reboot proof and history result. It does not certify published release artifacts, real private-package permissions, public HTTPS/renewal, resource limits, backup restore or application trading safety. Those require separate evidence.
