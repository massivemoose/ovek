# Backup and recovery

Full clean-host recovery acceptance is still pending. The recovery hold below is
the first prerequisite; it does not stop existing application containers or make
a running database copy consistent. Do not use a production restore as a test.

## Recovery hold

`OVEK_RECOVERY_MODE=true` starts Brain without constructing a runtime client,
reconciling deployments, restoring apps, or starting workers and cron. It stores
a hold in Brain's database. Removing the environment option alone does not
release that hold. Database admission triggers also reject new deployment and
workflow-run records while held.

This is a cold recovery mechanism, not an online maintenance/drain API. Stop all
writers before copying data. Existing containers and their restart policies are
outside this hold: restore on an isolated runtime with no existing writers,
and prevent host services from starting workloads automatically.

Recovery serves owner-authenticated metadata reads, reauthentication and these
operations. Project and workflow trigger tokens cannot operate recovery controls.

| Endpoint | Behavior |
| --- | --- |
| `GET /healthz` | Liveness, 200 |
| `GET /readyz` | Execution unavailable, 503 |
| `GET /v1/recovery` | Durable hold and execution-disabled status |
| `POST /v1/recovery/verify` | SQLite integrity/foreign keys and decryption of all stored project, registry and PocketBase secrets; returns no secret values |
| `POST /v1/recovery/disable-schedules` | Disable all undeleted workflow definitions; requires critical reauthentication |
| `POST /v1/recovery/release` | Requires critical reauthentication, successful verification, no enabled workflows and no unfinished jobs/runs; execution remains stopped until restart |

Other authenticated routes return 503. No new owner is bootstrapped during
recovery: restore the existing owner credentials. A missing local secrets key is
never regenerated. A local key must be a private regular file; an installation
using `OVEK_SECRETS_KEY` needs its original protected environment restored instead.
With no encrypted records, decryption cannot establish that a syntactically valid
key is the original one; independent key custody remains necessary.

## Isolated verification commands

Run on the isolated Linux restore host. Substitute an approved immutable
`<BRAIN_IMAGE_DIGEST>` and an already restored `<RESTORED_BRAIN_DATA>` directory.
Use the matching image/schema; this procedure does not certify downgrades.
The directory must include the original local key for these commands. For an
environment-key installation, use a protected environment file containing that
key; never put its value on the command line or in a shared transcript.

1. Start a recovery-only container, with no runtime socket and loopback access:

   ```sh
   podman run -d --name ovek-recovery --pull=never --restart=no -p 127.0.0.1:18081:8081 -e OVEK_AUTH_MODE=prod -e OVEK_RECOVERY_MODE=true -v <RESTORED_BRAIN_DATA>:/var/lib/ovek:rw <BRAIN_IMAGE_DIGEST>
   ```

2. Check liveness. Rerun until this returns 200:

   ```sh
   curl --fail http://127.0.0.1:18081/healthz
   ```

3. Confirm execution is held. `<OWNER_HEADER_FILE>` is a private file containing
   the restored `X-API-Key` header; do not print or commit it:

   ```sh
   curl --fail --header @<OWNER_HEADER_FILE> http://127.0.0.1:18081/v1/recovery
   ```

4. Verify database and secrets. Expect three true results; any failure blocks release:

   ```sh
   curl --fail --request POST --header @<OWNER_HEADER_FILE> http://127.0.0.1:18081/v1/recovery/verify
   ```

5. Check restored workflow definitions for each project:

   ```sh
   curl --fail --header @<OWNER_HEADER_FILE> http://127.0.0.1:18081/v1/projects/<PROJECT>/workflows
   ```

Keep the drill held. Before any eventual release, verify restored app state,
audit, kill switch, files, ownership and compatible PocketBase data separately.
Use a fresh critical reauthentication token for each disable/release operation;
the normal `POST /v1/auth/reauth` is available. Do not include returned tokens in
evidence. Disable all workflows, resolve unfinished work without inventing
successful outcomes, verify the shared kill switch, then request release. Set
the persistent recovery option to false before the next startup, otherwise Brain
will reenter the hold. The same running recovery process never starts execution.

## Complete backup contract still to qualify

Inventory the installed Brain data root, project data roots, secrets-key source,
protected installation environment, compose/unit configuration, image identities,
registry storage if used, and ACME state. Stop admission and all dynamic writers;
prove that both queues are empty before a clean snapshot. Stop Brain and managed
apps/PocketBase, check the writer inventory, then copy the complete stopped data
including any SQLite journal files while preserving ownership and modes.

Keep the previous good backup until the replacement has verified checksums and
an approved protected off-host copy. Restore to an empty isolated host, verify
archive integrity before extraction, start held, and check authentication,
decryption, project/workflow history, shared app state and PocketBase contents.
Runtime identities must be rebuilt through supported lifecycle operations.
The VPS installer exports the resolved `OVEK_DATA_DIR` to compose so project
data mounts and workflow payload paths use the actual host directory, even when
the installation's `brain_data` link points there. Preserve that setting for
custom data roots; mount safety checks require matching host/container paths.
Direct VPS compose invocations must also set `OVEK_DATA_DIR` to that resolved
directory. Compose fails before startup when it is omitted.
Existing managed containers retain their old bind definitions. If they still
refer to the `brain_data` alias, verify ownership and the physical data directory,
stop the writer and snapshot its data before recreating that container with the
canonical bind. Preserve the data directory and use supported app redeployment;
do not edit deployment records to invent new runtime identities.
An existing host/container restart is not a clean-host reboot acceptance test.
Recurring backup storage, key recovery, retention, RPO/RTO and operator ownership
still require a completed drill and signoff.
