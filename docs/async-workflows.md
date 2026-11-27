# Async Workflows

Async workflows are project-scoped one-shot OCI jobs managed by Brain. A workflow is registered like a small deploy: Brain pulls the image once, stores the source ref plus resolved image metadata, and future runs start from the cached runtime image ID.

## Commands

Register or update a workflow:

```text
ovek workflow set <project> <name> --image <capsule-ref> [--schedule '<cron>']
```

Run it manually:

```text
ovek workflow run <project> <name>
```

Inspect workflows and runs:

```text
ovek workflow list <project>
ovek workflow status <project> [<name>]
ovek workflow logs <project> <run-id> [--follow|--no-follow]
ovek workflow rm <project> <name>
```

Create a scoped trigger token for app/API-triggered runs:

```text
ovek workflow token create <project> <workflow> --label app
ovek workflow token list <project> <workflow>
ovek workflow token rm <project> <workflow> <token-id>
```

## Removing a workflow

`ovek workflow rm <project> <name>` hides the definition, disables its schedule,
and revokes its trigger tokens. Historical runs and log links remain readable.
Removal does not cancel work: queued, preparing, or running work returns HTTP
409 (`workflow_active`) without changing the definition or tokens. Disable the
schedule by setting the same image again without `--schedule`, and wait for
existing work to finish before removing it. Disabling a schedule does not discard queued work.

Repeating removal succeeds; a name that never existed returns 404. Explicitly
setting the same name again reactivates it with the new definition and its
original creation time. Old tokens remain revoked and historical run snapshots
remain unchanged. An existing idempotency key still identifies its original run
after recreation; use a new key for a new action. Removed definitions reject new
runs and token creation with 404; an old revoked trigger token returns 401.

## Runtime Model

- `workflow set` pulls the image immediately using Ovek registry credentials.
- Mutable tag updates are explicit: run `workflow set` again to refresh image metadata.
- Runs use the stored runtime image ID when available.
- Scheduled runs use the definition's IANA timezone, defaulting to `UTC`.
- Scheduled overlap is skipped; manual/API overlap queues until the workflow queue cap.
- Default queue cap is `64` per workflow.
- SQLite holds the durable queue; notification capacity does not limit the backlog.
- One workflow worker claims queued runs oldest first, with run ID as the tiebreaker.
  Requests and scheduled ticks return after durable admission without waiting for
  earlier executions. A one-second sweep discovers committed runs even if their
  wake-up notification was missed and retries transient claim errors.
- Default execution timeout is 10 minutes. Brain admins can override the install-wide default with `OVEK_WORKFLOW_RUN_TIMEOUT`, using Go duration syntax such as `5m`, `30m`, or `1h`. A definition can override it with `--timeout`; new runs save the resolved budget when admitted.
- App capsules receive `OVEK_BRAIN_URL`, and trigger tokens can enqueue one scoped workflow without exposing a full Brain API key.
- Project removal deletes workflow definitions, workflow run rows, managed workflow logs, and outstanding workflow containers. It does not delete workflow images.

Workflow containers receive:

```text
PORT=8080
POCKETBASE_URL=http://db:8090
OVEK_PROJECT=<project>
OVEK_WORKFLOW=<workflow>
OVEK_WORKFLOW_RUN_ID=<run-id>
OVEK_WORKFLOW_RUN_CREATED_AT=<persisted-UTC-RFC3339-timestamp>
OVEK_WORKFLOW_PAYLOAD_FILE=/var/run/ovek/workflow-payload.json
```

Project env and secrets from the captured project config revision are injected after those built-ins. Workflow readiness is exit-code based: exit `0` succeeds, non-zero fails. See [Workflow triggers](workflow-triggers.md) for app-triggered runs, payloads, idempotency, and language examples.

## Timezones and execution budgets

```sh
ovek workflow set reports daily --image <workflow-image> --schedule '0 9 * * 1-5' --timezone America/New_York --timeout 20m
```

`--timezone` sets `scheduleTimezone` in the API. Brain embeds timezone data, so named locations work without an operating-system timezone database. `Local`, invalid locations and embedded `TZ=` or `CRON_TZ=` schedule prefixes are rejected. Existing valid prefixed schedules are separated into schedule and timezone during upgrade. Definition list/status includes the timezone and next fire time in UTC; disabled or unscheduled definitions have no next fire time.

Cron follows civil time: a time skipped by a daylight-saving transition does not run; a repeated time can fire twice. Brain does not backfill ticks missed while it was stopped. Existing durable queued runs remain queued, including after a schedule is disabled. Applications that require freshness must reject stale work themselves.

`--timeout` accepts a positive Go duration. Zero, negative and invalid values are rejected. Definition updates replace all settings: omitting `--timezone` resets it to UTC and omitting `--timeout` restores the installed default for subsequent admissions. Already admitted runs keep their saved budget through definition changes, idempotent retries and restarts. Historical runs admitted before timeout snapshots were added use the installed default if executed later. Run status shows the saved budget and start time separately from queue admission time.

The execution timer covers container start, log collection and waiting for exit. Queue time and provisioning before container start are outside that budget. Allow for runtime overhead even for very short commands. On failure or timeout, cleanup has a separate bounded ten-second window, including a five-second graceful-stop allowance. Unconfirmed cleanup blocks further workflow dispatch. A stopped container does not prove that an external order or other remote side effect was cancelled; reconcile those effects before retrying.

## Restart recovery

Before starting either worker or the scheduler, Brain inspects all Ovek-labeled
workflow containers, including stopped containers and orphans. It stops and
removes verified containers before marking interrupted runs failed. Historical
logs, exit codes already recorded, and terminal run results are preserved.
Interrupted work is not retried automatically; reconcile any external effects
before manually creating another run.

Queued runs without containers remain queued. A queued run that already has a
container is quarantined as interrupted, because it may already have executed.
Workflow containers have no automatic restart policy.

Cleanup has a 30-second startup budget. Ownership mismatches, runtime errors, or
an exceeded budget prevent startup and dispatch. Inspect Brain's startup error
and the affected containers before retrying. A retry continues cleanup; it does
not replay interrupted work. Several slow-stopping leftovers may require another
startup attempt. Containers without Ovek workflow ownership labels are left alone.

## Manual Validation

1. `./bin/ovek db init workflow-demo --app-secrets`
2. `./bin/ovek workflow set workflow-demo digest --image <workflow-image> --schedule '@hourly'`
3. `./bin/ovek workflow list workflow-demo`
4. `./bin/ovek workflow run workflow-demo digest`
5. `./bin/ovek workflow status workflow-demo digest`
6. `./bin/ovek workflow logs workflow-demo <RUN_ID> --no-follow`
7. `./bin/ovek rm workflow-demo --remove-database --delete-database-data`

Success looks like a queued workflow run that streams logs, reaches `succeeded`, and remains visible in `workflow status` after the container is removed.

## Commands and argument snapshots

A workflow can select one executable with `--command` and supply separate arguments with `--args-json`. Ovek uses OCI Entrypoint/Cmd directly. It does not split the executable string, join arguments into a command line, or add a shell. Spaces, quotes, Unicode and empty-string arguments retain their literal values.

1. `ovek workflow set <PROJECT> heartbeat --image <WORKFLOW_IMAGE> --command /worker --args-json '["heartbeat"]'`
2. `ovek workflow set <PROJECT> preview --image <WORKFLOW_IMAGE> --command /worker --args-json '["preview","--format","json"]'`
3. `ovek workflow set <PROJECT> no-args --image <WORKFLOW_IMAGE> --command /worker --args-json '[]'`

Replace the project, image and executable with values supported by your capsule. Setting a definition does not execute it.

| Supplied settings | Execution |
| --- | --- |
| No command or args | Preserve image Entrypoint and Cmd. |
| Command only | Replace Entrypoint with that one executable; preserve image Cmd. |
| Args only | Preserve image Entrypoint; replace Cmd with the supplied array. |
| Explicit empty args `[]` | Clear image Cmd. An entrypoint or explicit command must still supply an executable. |

The authenticated definition API accepts `command` (one nonempty executable string) and `args` (an array of strings). Omitted or JSON-null values preserve the corresponding image default; API responses use `args:null` for default arguments and `args:[]` for explicitly cleared arguments. The CLI requires an actual JSON array when `--args-json` is supplied. NUL characters, more than128 arguments, and more than65536 total executable/argument bytes including string terminators are rejected before saving a definition. Commands/arguments are readable workflow metadata; use project secrets for credentials.

Definition updates are complete replacements: omitting command/argument flags on a later `workflow set` resets those fields to image defaults. Every newly accepted manual, API-triggered or scheduled run stores its own command/argument snapshot in the same transaction as queue admission. Editing a definition changes subsequent runs; already queued runs retain their accepted values, including an explicit empty array. Skipped schedule records also preserve the definition they observed. Idempotent retries return the original run and its original snapshot.

Runs from older databases retain image defaults; an upgrade does not populate their fields from the latest definition. CLI definition/run status displays the stored executable and JSON argument array, or “image default.” Application execution authorization, duplicate prevention and scheduling windows remain application responsibilities.

For combined app-to-Brain networking, shared SQLite/file, scoped-token, private-pull and real-reboot acceptance, see [Podman hosting acceptance](podman-testing.md#combined-hosting-acceptance). The fixture performs no external operations.

### Bounded workflow history for dashboards

`GET /v1/projects/{project}/workflow-runs?workflow={name}&limit=1` returns the newest run for one workflow. Add `terminalOnly=true` to select only succeeded, failed, skipped, canceled or timed-out runs. Filters apply in SQL before the limit, preserving project authorization; unknown names return empty history. Results retain creation-time descending order, with run ID as a deterministic tie breaker. Omitting the new filters preserves project-wide listing. Use separate latest-run and latest-terminal queries when an active run must not hide the previous result. Read-only project tokens with `workflow:read` can use these queries.

`OVEK_WORKFLOW_RUN_CREATED_AT` is the immutable run creation timestamp from the durable queue, including fractional seconds when present. It stays unchanged through queue waiting and container provisioning. It is not the container start time or a guarantee that the job is fresh; applications must apply their own admission policy. Project environment configuration cannot override reserved `OVEK_` names.

Workflows receive reserved `OVEK_WORKFLOW_RUN_DEADLINE`, a UTC RFC3339 timestamp calculated from the resolved run timeout immediately before container creation. Creation/start delays therefore consume the application's budget conservatively. It is not derived from queue age; queue and earlier provisioning remain outside the execution timeout. Applications should reserve time for cleanup/final reporting and refuse work that cannot fit. The platform still enforces its own timeout. Project configuration cannot replace this value.

Workflow termination now allows 45 seconds after SIGTERM, with a 55-second stop/removal budget. Brain allows 30 seconds to drain and 60 seconds for forced cleanup; compose allows 120 seconds and the installer systemd unit 150 seconds. These finite nested limits leave room for applications with up to 30 seconds of protective cleanup. Forced termination still does not confirm external side effects. Apply updated compose/unit definitions when rolling out; existing hosts retain their deployed settings.

Stop API calls with a nonnegative grace at or below the workflow maximum receive up to the requested grace plus five seconds for the runtime response (50 seconds for a 45-second stop). The caller's shorter cleanup deadline still wins, response bodies remain bounded, and ordinary runtime control requests retain their 30-second limit. Unsupported/unbounded stop grace values do not extend that control limit.
