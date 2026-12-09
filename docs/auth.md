# Auth

Ovek's launch auth model is single-owner Brain auth. One admin user owns the Brain install, and the CLI authenticates with Brain API keys stored in local profiles.

## Bootstrap Vs Login

Bootstrap is only for the first admin on a production Brain install:

1. `./bin/ovek auth bootstrap --profile vps-trial --host http://brain.localhost:8088`

The command prompts for a username and password, creates the first admin, receives the first API key, and stores that API key in the named local profile. The API key is not printed.

Login is for adding an existing Brain API key to a local profile:

1. `./bin/ovek auth login --profile vps-trial --host http://brain.localhost:8088 --api-key <api-key>`

Use profiles when you work with more than one Brain install:

1. `./bin/ovek auth profiles`
2. `./bin/ovek auth use <profile>`
3. `./bin/ovek auth status`

## API Keys

Create a labeled API key when you want a separate credential for another laptop, CI job, or short-lived test:

1. `./bin/ovek auth key create --label <label>`

The new API key is shown once. Store it somewhere safe before closing the terminal.

List key metadata:

1. `./bin/ovek auth keys`

Revoke a key:

1. `./bin/ovek auth key rm <key-id>`

Revoked keys stop working immediately. List responses show metadata only; Brain never returns existing API key secrets.

## Reauth

In production auth mode, critical mutations require a short-lived reauth token. The CLI handles this by prompting for the Brain owner password when Brain returns `reauth_required`.

Examples that may prompt for reauth:

1. `./bin/ovek run <project> <capsule-ref>`
2. `./bin/ovek db init <project> --app-secrets`
3. `./bin/ovek registry login <host> --username <user> --password-stdin`
4. `./bin/ovek auth key create --label <label>`
5. `./bin/ovek auth key rm <key-id>`

Change the owner password:

1. `./bin/ovek auth password`

Password changes require the current password and a new password. Outstanding reauth tokens are revoked after the password changes.

New and changed passwords require at least 12 Unicode code points after the
existing surrounding-whitespace trimming, and at most 1,024 encoded bytes before
trimming. There are no uppercase, number or symbol requirements. Existing short
passwords continue to authenticate; verification inputs are capped at 1,024 bytes
before database/hash work. Invalid new passwords return 400 with the policy;
incorrect current passwords remain generic authentication failures.

## Forgotten Owner Password

Use an administrator shell on the VPS. The reset works offline against the
existing Brain database, including while a recovery hold is active. It preserves
projects, encrypted secrets, API keys and workflow settings, revokes outstanding
reauth tokens, and records an `auth.password_reset` audit event.

Plan a maintenance window, wait for active work to finish, and take a consistent
[backup](backup-restore.md) with Brain stopped. Keep the stopped service and any
other Brain instance that uses this database offline until the reset finishes.
The commands below use Bash with shell tracing disabled and the default VPS
install paths. Replace
`/var/lib/ovek` with the resolved data directory for a custom install.

1. `brain_image=$(sudo podman inspect --format '{{.Image}}' brain)`
2. `sudo systemctl stop ovek.service`
3. `sudo -v`
4. `IFS= read -r -s -p 'New Ovek owner password: ' ovek_new_password`
5. `printf '%s\n' "$ovek_new_password" | sudo -n podman run --rm -i --network=none --pull=never --security-opt label=disable -v /var/lib/ovek:/var/lib/ovek "$brain_image" reset-owner-password`
6. `unset ovek_new_password`
7. `sudo systemctl start ovek.service`

Continue after seeing `Owner password reset.` Verify the new password at the next
owner reauth prompt. If a recovery hold is in place, the reset leaves it in place.
If the reset reports an error, clear the shell variable and resolve the error
before bringing the service back.

## Authentication Failure Limits

Brain allows five failures per connection source within a minute. The fifth
failure starts a one-minute cooldown; subsequent authentication attempts return
429 with `Retry-After`. A shared installation budget allows 100 failures per
minute. Successful authentication does not consume a failure budget or erase
earlier failures. Concurrent verification reserves available slots, so bursts
can temporarily receive 429 even before the failure budget is exhausted.

The same limiter covers bootstrap, API keys, password reauthentication/password
changes, critical-mutation reauth tokens, workflow tokens and oversized credential
headers. Limited requests skip credential verification and additional failure
audit/log writes. Admitted failures are audited without passwords or tokens.

Sources come from the actual connection address; `X-Forwarded-For` is ignored.
SSH tunnels and proxies can therefore share a source. State is in memory, capped
at 1,024 sources with expired entries reclaimed, and resets when Brain restarts.
After the cooldown expires, the owner can authenticate again. `/healthz` remains
available during auth cooldowns.

## Registry Credentials

Private capsule images use Brain-managed registry credentials keyed by registry host:

1. `printf '<registry-token>' | ./bin/ovek registry login ghcr.io --username <user> --password-stdin`
2. `./bin/ovek registry list`
3. `./bin/ovek registry rm ghcr.io`

Credentials are encrypted at rest in Brain's data directory. API and CLI list output never includes the token/password. Use the least-privileged pull token your registry supports.

## CLI Request Bounds

Configure an absolute `http://` or `https://` Brain host without URL credentials,
query parameters, or a fragment. API keys belong in the CLI profile, not the URL.
The client refuses requests and redirects to another origin, including changes
to scheme or port, before sending API keys or reauthentication tokens there.

Ordinary requests have a 30-second timeout. Workflow image registration,
PocketBase initialization, and runtime lifecycle operations have a separate
10-minute ceiling for image pulls and cleanup. A shorter caller context still
applies. A timeout does not prove that a mutation did not complete; inspect its
job/runtime state before retrying.

JSON responses are limited to 4 MiB, error responses to 64 KiB, and non-followed
logs to 16 MiB. Reduce list limits or use followed logs when needed. Successful
log streams and PocketBase tunnels remain controlled by their caller context;
they do not inherit the ordinary timeout or response-size limits.

## Tunnel And TLS

The current VPS trial reaches Brain through an SSH tunnel, for example `http://brain.localhost:8088`. Keep that tunnel private to your machine and treat local CLI profiles as secrets because they contain Brain API keys.

Brain is published directly on server loopback port 8081. Traefik routes only
apps; it never routes Brain, even for a caller-supplied `Host: brain.localhost`.
`OVEK_PUBLIC_BRAIN_ENABLED=true` is rejected. `TRAEFIK_BRAIN_SERVICE_URL` is no
longer used. Upgrades remove the legacy `brain.yaml` route.

Forward a laptop port to the private listener:

1. `ssh -N -L 8088:127.0.0.1:8081 <user>@<vps-host>`

Local CLI defaults now use `http://127.0.0.1:8081`. Existing profiles keep their
saved URL. Update an existing local profile with:

1. `ovek auth login --profile <profile> --host http://127.0.0.1:8081 --api-key <api-key>`

VPS profiles using laptop port 8088 can keep their URL after changing the SSH
tunnel destination to 8081.

The production VPS stack always runs Brain in production auth mode and does not pass the development `BRAIN_API_KEY`. It also disables Traefik's insecure API/dashboard and does not publish dashboard port 8080. Development auth and the local Traefik dashboard remain limited to the local and legacy builder compose stacks.

Do not expose Brain directly on the public internet without TLS and a deliberate domain configuration. The next TLS/domain stack is scoped in [tls-domain-design.md](tls-domain-design.md).

Project-scoped server-side dashboard credentials use `X-Ovek-Project-Token`; see [project application tokens](project-app-tokens.md) for explicit workflow scopes, lifecycle and restrictions. Supply one credential type per request.
