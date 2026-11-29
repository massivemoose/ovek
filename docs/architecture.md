# Ovek Architecture

Ovek is a lightweight VPS capsule runtime. The public path is image-first: users build an OCI image outside the VPS, publish it to a registry the VPS can reach, then activate it with:

```text
ovek run <project> <capsule-ref>
```

## Runtime Model

Brain is the control plane that runs on the VPS. It receives CLI/API requests, stores project state, pulls capsule images through Podman, creates app containers, optionally creates managed per-project PocketBase sidecars, writes Traefik routing config, injects env/secrets, waits for readiness, streams logs, and cleans up managed resources.

The production Brain image contains the static Go executable, CA certificates and a writable temporary directory. Timezone data is embedded in the executable. Run diagnostics from the host; this image has no shell or package manager. Legacy source builds use the separate `Dockerfile.brain.builder` image with their required tools.

The VPS runtime is Podman-first. Ovek uses Podman as the supported runtime path for the public MVP. Docker can still be used by users or CI systems to build OCI images before publishing them, but Docker is not a supported Ovek runtime.

App containers are expected to:

- listen on `PORT=8080`
- accept configuration from environment variables
- use `POCKETBASE_URL=http://db:8090` when they need the managed PocketBase sidecar
- become ready by accepting TCP connections on port `8080`

## Control Plane Shape

Brain owns a small set of durable resources:

- projects: app identity and current control-plane status
- deployments: promoted runtime versions for a project
- jobs: async run/build work and associated logs
- runtime: currently managed app, database sidecar, and network state
- project config: environment variables and encrypted secrets captured by config revision
- registry credentials: encrypted host-level credentials used to pull private capsule images
- owner auth: single-admin password auth, API key metadata, reauth tokens, and audit logs

Public CLI commands should favor the capsule-first surface: `auth`, `db`, `env`, `secret`, `registry`, `run`, `status`, `logs`, lifecycle commands, and `rm`.

## Auth Model

The launch auth model is single-owner. Production installs bootstrap one admin user, then use local CLI profiles that hold Brain API keys. API keys can be listed, created with labels, and revoked. New API keys are shown once; list responses never return key secrets.

Critical mutations require reauth with the owner password. That includes capsule runs, managed database initialization, registry credential mutations, API key lifecycle mutations, and password changes. HTTP auth failures stay generic to clients, while server logs and audit events retain operational reasons such as missing, malformed, revoked, or reauth-rejected credentials.

## Public and private app routing

Public app domains are validated ASCII DNS names (IDNs use their punycode form),
canonicalized to lowercase, and bounded to leave room for a project label.
Schemes, ports, wildcards, whitespace, IP literals and local/reserved suffixes are
rejected, even while public hosting is disabled. Public projects reserve the
names `brain` and `traefik`.

When public apps are enabled, project routers use HTTPS on `websecure` with the
selected ACME resolver, and HTTP on `web` redirects per app to HTTPS. HTTP-01
challenge handling remains on port 80. Staging and production certificate stores
are separate; startup loads only the selected store under the stable `ovek`
resolver name. Loading both stores would let staging certificates mask production. Public app URLs are computed from the same hosting configuration
for project/job responses and CLI output.

When disabled, app routes use only `localweb`, published on server loopback port
8082 for VPS installs. Local development maps loopback port 80 to that listener.
Reconciliation replaces old routes when the mode changes. Brain remains private
on its independent loopback port 8081 in either mode.

## HTTP Bounds

Brain administration uses host loopback port 8081, reached remotely through SSH.
Traefik's public app listeners have no Brain router. Startup and installer
upgrades remove the old `brain.yaml` route; failure to remove it blocks Brain
startup. All compose variants publish Brain only on `127.0.0.1:8081`.

Brain allows five seconds for request headers, limits headers to 32 KiB, and
expires idle keep-alive connections after 60 seconds. It has no global write
timeout, so log streams can remain open under their request contexts.

Job, workflow and runtime SSE logs allow 15 seconds for each write or flush.
Healthy streams can stay open and idle longer; the deadline refreshes when
writing resumes. A failed write or flush ends the stream without retrying an
error event on the failed connection. Request cancellation interrupts blocked
writes and closes the runtime log reader. Successful streams clear the deadline
before reusing the connection.

JSON requests are limited to 1 MiB and 15 seconds of body reading. They must
contain exactly one JSON value, followed only by whitespace. Workflow payloads
retain their stricter 64 KiB limit and wrapper allowance. Existing optional empty
bodies remain supported for workflow triggers and database initialization.
Invalid or incompletely read JSON connections are closed. Body deadlines are
cleared after decoding, before long image/lifecycle work and connection reuse.

The same body-read deadline covers authentication rejection, including the
bootstrap and workflow-trigger routes. PocketBase proxy uploads are exempt from
the JSON size limit; only authenticated, validated proxy requests clear the body
deadline for context-controlled streaming. See [Auth](auth.md) for CLI request,
operation, redirect, and response-size bounds.

Internal runtime control requests have a 30-second budget and a 4 MiB response
limit (64 KiB for errors). Container waits and log streams retain their caller's
context; native Podman image pulls have a separate ten-minute budget and bounded
responses. Registry cleanup has a 30-second budget and closes unused bodies
without draining them. PocketBase credential commands have a 30-second budget
and 64 KiB output limit, including validation of exec frame sizes.

PocketBase proxy connections allow five seconds to connect, ten seconds for TLS,
and 30 seconds for response headers, capped at 32 KiB. Transfers have no total
timeout. Both proxy layers forward redirects to the browser without following
them; the native Podman pull client also refuses redirects.

New API-key and workflow-token labels and owner usernames are capped at 256
bytes. Workflow idempotency keys are capped at 256 bytes before trimming;
oversized keys return 400 without creating a run. Each credential header is
capped at 512 bytes across its values and rejected with a generic 401 before
authentication. Opaque credential parsing also enforces 512 bytes.

Public error messages, stored deployment/workflow failure messages, and new
audit details are capped at 4 KiB. Oversized values are replaced entirely with
an omission marker (valid JSON for audit details), preserving no partial input.
Authentication diagnostic paths are capped at 512 bytes and quoted in logs.
Existing stored records are unchanged.

## Shutdown and Supervision

SIGTERM/SIGINT stops new HTTP admission, scheduled callbacks and worker claims.
`/readyz` reports readiness while serving. Active HTTP and job/workflow execution
have up to 30 seconds to drain. After that, Brain cancels execution and HTTP,
closes connections and allows ten more seconds for independent cleanup.
Queued work remains queued; interrupted workflow execution is never replayed.
If container removal cannot be confirmed, its row stays recoverable and further
workflow claims stop. Startup reconciliation must confirm cleanup before dispatch.

Workers, scheduler callbacks and HTTP handlers finish before SQLite/runtime clients
close. If forced cleanup cannot finish within the budget, Brain exits with an
error and leaves state for restart recovery. Compose gives Brain 60 seconds to stop;
the VPS systemd unit allows 90 seconds and stops services without deleting the
networks still used by app containers. Brain and Traefik use `unless-stopped`
restart policies; workflow containers retain their no-restart policy. On startup,
Brain restores the current app and PocketBase for projects whose persisted state
permits running, including the previous working app during an interrupted
deployment. Projects explicitly stopped through Ovek stay stopped. Startup
restoration never creates workflow runs. A project restoration failure is logged
without removing access to the administration API. This also supports older Podman boot
services that restart only containers with the `always` policy.

## Managed Data

PocketBase is managed per project by default; projects may explicitly select database mode `none` before deployment. None-mode apps/workflows receive no PocketBase sidecar, credentials or `POCKETBASE_URL`. `ovek db init <project> --app-secrets` creates or verifies the sidecar, initializes app-facing credentials, and stores those credentials as normal project env/secrets for the next capsule run.

Shared or external databases remain future capabilities. PostgreSQL can be added later as a separate managed database mode.

## Internal Builder Path

The legacy source-build path remains an internal regression surface for local dogfood and larger-host experiments, but it is not public MVP guidance and should not shape the tiny-VPS install path.

Build helpers should eventually live in local CLI workflows, CI actions, or a hosted builder that produces OCI capsule refs for `ovek run`. Heavy builds should not run on the tiny VPS by default.

## Shared state and dashboard workflows

Apps and workflows bind the same project data directory at `OVEK_PROJECT_DATA_DIR`, with non-root UID/GID 65532 ownership and shared Podman labeling. Payloads use a separate private read-only mount; app containers never receive the payload directory. See [shared data](project-data.md) for host/container path mapping, permissions and retained-data behavior. Sharing storage does not provide application locking or external-operation reconciliation.

Workflow definitions store command/argv, an IANA timezone (default UTC) and an optional timeout. Admissions snapshot command/argv and the resolved positive execution budget. Queue time and provisioning precede the execution timer; cleanup has its own bound. Cron skips missing civil times, may fire twice in repeated times and does not backfill downtime. Existing durable queues survive schedule changes. See [async workflows](async-workflows.md).

Hashed project application tokens grant project-wide workflow reads and/or explicitly named API triggers. Creation/revocation use owner authentication and critical reauth. Reads reuse project/run ownership checks; triggers reuse transactional queue/idempotency/snapshots and recheck revocation inside admission. Header ambiguity is rejected and auth failures share the existing limiter. Tokens stay in dashboard backend secrets; application user/origin authorization remains the dashboard's responsibility. See [project tokens](project-app-tokens.md).

Initial runtime qualification targets Linux/amd64 with rootful Podman. ARM64 and other runtime engines require independent acceptance. [Combined hosting acceptance](podman-testing.md#combined-hosting-acceptance) distinguishes restart-only CI proof from actual host reboot, public TLS and release-artifact qualification.

Deployment preparation keeps the prior app alive. The worker commits the ready candidate as current before removing the superseded app; preparation or promotion failure cleans up only the candidate with a separate bounded context. Routing failures retain the superseded app. Post-commit cleanup failures are recorded in job logs and leave the promoted app current; operators must reconcile the leftover container. Superseded-container cleanup can complete just after the job reports successful promotion.
