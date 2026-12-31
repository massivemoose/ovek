# Ubuntu VPS Trial

This is the canonical real-server trial for the public MVP. It installs the runtime-only Ovek stack on a fresh Ubuntu VPS, connects to Brain through an SSH tunnel, and runs the public signup capsule:

```text
ghcr.io/massivemoose/ovek-signup-example:latest
```

The VPS runs Brain, Traefik, app containers, and managed PocketBase sidecars through Podman. App builds happen elsewhere; this flow pulls the published Brain runtime image, Traefik image, and Ovek-owned pinned PocketBase image during install, then pulls and runs published OCI capsule images.

To test your own app after the signup trial, see [capsule-runs.md](capsule-runs.md#bring-your-own-app). The short version: build and publish an OCI image for the VPS architecture, make the app listen on `PORT=8080`, initialize app-facing database secrets with `ovek db init <project> --app-secrets` if needed, then run `ovek run <project> <capsule-ref>`.

## 1. Prepare The VPS

On a fresh Ubuntu VPS:

1. `git clone https://github.com/massivemoose/ovek`
2. `cd ovek`
3. `./scripts/ovek-vps-install.sh`
4. `./scripts/ovek-vps-check.sh`

Expected: `ovek.service` is enabled and running, `podman-restart.service` is enabled for reboot recovery, the runtime-only stack pulls and starts Brain and Traefik, the pinned PocketBase image is available for managed databases, and the read-only preflight check passes through Brain's private readiness endpoint. The default VPS stack always runs Brain with production authentication, disables Traefik's insecure API/dashboard, publishes no dashboard port, does not build Brain locally, and does not start server-side builder services.

By default, the installer pulls `ghcr.io/massivemoose/ovek-brain:<current-git-sha>` and uses `ghcr.io/massivemoose/ovek-pocketbase:v0.43.3` for managed project databases. To test different published images, set `OVEK_BRAIN_IMAGE` or `OVEK_POCKETBASE_IMAGE` when running the installer.

On success, the installer prints the next preflight, SSH tunnel, and laptop auth bootstrap commands. Re-running the installer preserves existing `/etc/ovek/ovek.env` secrets and existing runtime data under `/var/lib/ovek`, then force-recreates Brain and Traefik from the current production compose file. Existing auth-mode or development API-key entries in the preserved env file are ignored by the production stack. An older installation that relied on development auth must bootstrap its production owner after upgrading.

The installed service exports the resolved `OVEK_DATA_DIR` so Podman bind sources and Brain's host paths agree, including custom data roots. If invoking the VPS compose file directly, set this variable to the absolute, resolved location of the existing data; omission fails before startup. The `brain_data` symlink is retained for compatibility.

If the preflight reports that sudo cannot run non-interactively:

1. `sudo -v`
2. `./scripts/ovek-vps-check.sh`

For other preflight failures, follow the single `suggest:` command printed with the failure, then rerun:

1. `./scripts/ovek-vps-check.sh`

### Tiny VPS Swap

On very small VPSes, especially hosts with less than 768 MiB RAM, configure swap before running capsule trials. Ovek's steady-state footprint is small, but Ubuntu maintenance tasks, Podman image pulls, and first-run app/database startup can briefly need more memory than a tiny host has available. Without swap, that pressure can show up as high CPU in `kswapd0`, slow SSH sessions, or background service churn.

Check memory and swap:

1. `free -h`
2. `swapon --show`

If the host has no swap, add a 1 GiB swapfile:

1. `sudo fallocate -l 1G /swapfile`
2. `sudo chmod 600 /swapfile`
3. `sudo mkswap /swapfile`
4. `sudo swapon /swapfile`
5. `free -h`

Make it persistent:

1. `echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab`
2. `echo 'vm.swappiness=10' | sudo tee /etc/sysctl.d/99-ovek-swap.conf`
3. `sudo sysctl --system`

Expected: `swapon --show` lists `/swapfile`, and `./scripts/ovek-vps-check.sh` no longer warns about a tiny no-swap host.

## 2. Build The CLI On Your Laptop

From a local checkout on your laptop:

1. `git clone https://github.com/massivemoose/ovek`
2. `cd ovek`
3. `mkdir -p ./bin`
4. `go build -o ./bin/ovek ./cmd/ovek`

Expected: `./bin/ovek` exists.

## 3. Open The SSH Tunnel

From your laptop:

1. `ssh -N -L 8088:127.0.0.1:8081 -L 8089:127.0.0.1:8082 <user>@<vps-host>`

Keep this terminal open while you use Ovek from your laptop.

If your machine does not already resolve `.localhost` hostnames to loopback, add local host entries:

1. `echo '127.0.0.1 brain.localhost signup-demo.localhost' | sudo tee -a /etc/hosts`

Expected: `http://brain.localhost:8088` reaches the VPS through the tunnel.

## 4. Bootstrap CLI Auth

From your laptop checkout, with the SSH tunnel open:

1. `./bin/ovek auth bootstrap --profile vps-trial --host http://brain.localhost:8088`
2. `./bin/ovek auth status`

The bootstrap command prompts for a username and password. Save the password somewhere safe for this trial; protected mutations use it for reauth.

Expected: the active profile points at `http://brain.localhost:8088`.

For follow-up access, create a labeled API key and save it when it is printed:

1. `./bin/ovek auth key create --label laptop`

To switch profiles or inspect key metadata, see [auth.md](auth.md).

## 5. Initialize The Managed Database

1. `./bin/ovek db init signup-demo --app-secrets`
2. `./bin/ovek db status signup-demo`

The init command may prompt for your bootstrap password.

Expected: the managed PocketBase sidecar is running, initialized is `yes`, and app secrets are configured for the next capsule run.

## 6. Run The Signup Capsule

1. `./bin/ovek run signup-demo ghcr.io/massivemoose/ovek-workflow-example-digest:latest`

The run command may prompt for your bootstrap password.

Expected: the run succeeds after Podman pulls the public app image, starts the app and PocketBase sidecar, waits for readiness, and promotes the deployment.

Check status and logs:

1. `./bin/ovek status signup-demo`
2. `./bin/ovek logs signup-demo --no-follow`

Expected: status is `running`, the current runtime references the signup capsule image, and runtime logs return app output.

## 7. Open The App

From your laptop browser:

1. `open http://signup-demo.localhost:8089/`

Expected: the signup form loads. Submit an email address and confirm the app redirects to `/success`.

## 8. Validate Lifecycle Commands

Stop the app runtime without deleting the managed database:

1. `./bin/ovek stop signup-demo`
2. `./bin/ovek status signup-demo`

Expected: the app runtime is stopped and project status reports `stopped`.

Start it again:

1. `./bin/ovek start signup-demo`
2. `./bin/ovek status signup-demo`

Expected: the app runtime is running again.

Restart it:

1. `./bin/ovek restart signup-demo`
2. `./bin/ovek status signup-demo`

Expected: the app runtime remains healthy and status returns to `running`.

## 9. Inspect PocketBase

Ovek currently generates and stores app-facing PocketBase credentials without a reveal command. For dashboard inspection during this trial, create a separate dashboard-only PocketBase superuser on the VPS:

1. `sudo podman exec ovek-signup-demo-pb pocketbase --dir=/pb_data superuser upsert local-admin@signup-demo.ovek.local local-dev-password-please-change`

Start a PocketBase tunnel from your laptop checkout:

1. `./bin/ovek db tunnel signup-demo --listen 127.0.0.1:8091`

Open the dashboard from your laptop:

1. `open http://127.0.0.1:8091/_/`

Log in with:

```text
local-admin@signup-demo.ovek.local
local-dev-password-please-change
```

Expected: the `signups` collection exists, and submitted emails appear as records.

## 10. Clean Up The App Runtime

Remove only the app runtime and route:

1. `./bin/ovek rm signup-demo`
2. `./bin/ovek status signup-demo`
3. `./bin/ovek db status signup-demo`

Expected: the app runtime is removed, the project returns to `idle`, and the managed database is still present.

Remove the managed database when you are finished with the trial:

1. `./bin/ovek rm signup-demo --remove-database`
2. `./bin/ovek status signup-demo`

The removal command prompts you to type the project name.

Expected: app runtime, route, and managed database resources are cleaned up.

## 11. Wipe Ovek From The VPS

When you are done evaluating Ovek and want to remove the VPS runtime state entirely, run this on the VPS:

1. `./scripts/ovek-vps-cleanup.sh`

Expected: the script prints the systemd unit, runtime directories, Ovek containers, and Ovek networks it will remove, then asks you to type `remove ovek` before making changes.

For non-interactive test machines where you already reviewed the plan:

1. `./scripts/ovek-vps-cleanup.sh --yes`

The cleanup script is intentionally VPS/runtime-focused. It removes the Ovek systemd unit, Ovek install/config/data directories, the Brain/Traefik runtime stack, and Podman resources labeled or named as Ovek-managed. It does not remove unrelated Podman images, volumes, containers, or host packages.

## Troubleshooting On The VPS

Use these commands on the VPS only when the public CLI flow does not behave as expected:

1. `sudo systemctl status ovek.service`
2. `sudo journalctl -u ovek.service -n 100 --no-pager`
3. `sudo podman ps -a`
4. `sudo podman logs brain`
5. `sudo podman logs traefik`
6. `sudo podman logs ovek-signup-demo-app`
7. `sudo podman logs ovek-signup-demo-pb`

To restart Ovek after pulling new repo changes on the VPS:

1. `cd ovek`
2. `./scripts/ovek-vps-install.sh`
3. `./scripts/ovek-vps-check.sh`

## Public HTTPS apps

Public hosting requires a DNS base domain you control. For example, with
`OVEK_PUBLIC_BASE_DOMAIN=staging.example.com`, project `signup-demo` is served at
`https://signup-demo.staging.example.com`. Point that hostname (or a wildcard A
record for the base domain) at the VPS. Configure matching AAAA records only if
IPv6 routing to the VPS also works. Keep ports 80 and 443 reachable for HTTP-01
validation and HTTPS.

Set these entries in `/etc/ovek/ovek.env`, preserving its existing secrets:

- `OVEK_PUBLIC_BASE_DOMAIN=staging.example.com`
- `OVEK_PUBLIC_APPS_ENABLED=true`
- `OVEK_PUBLIC_BRAIN_ENABLED=false`
- `OVEK_ACME_EMAIL=`
- `OVEK_ACME_STAGING=true`

Replace the domain with your own. The certificate contact email is optional;
leave it empty, or supply an address you control. It is not used for Ovek
password recovery. Start with the staging certificate
service; its certificates are deliberately untrusted by browsers. Staging account
and certificate state uses `acme-staging.json`, while production uses `acme.json`.
Both persist in `/var/lib/ovek/traefik/acme/`, with directory mode 0700 and file
mode 0600. Switching `OVEK_ACME_STAGING=false` selects the separate production
store. Only the selected certificate store is loaded, so a staging certificate
cannot mask a trusted production certificate. Do not copy staging certificate
state into production.

1. `sudo systemctl restart ovek.service`
2. `sudo ./scripts/ovek-vps-check.sh`
3. `curl -I http://signup-demo.staging.example.com/`
4. `curl -kI https://signup-demo.staging.example.com/`

Expected: HTTP redirects to HTTPS and staging HTTPS reaches the app. `-k` is only
for the untrusted staging certificate. After switching to production and
restarting, validate without it:

1. `curl -I https://signup-demo.staging.example.com/`

Brain stays on server loopback port 8081 and is never routed by public Traefik,
including when callers supply `Host: brain.localhost`. Project names `brain` and
`traefik` are reserved for public app hosting. API project/job responses include
`appUrl`; successful `ovek run`, `ovek deploy`, and project status display it.

With public hosting disabled, apps use `.localhost` on the private Traefik
listener at server loopback port 8082. The documented SSH app tunnel forwards
laptop port 8089 there. Those local routes are not exposed on public ports 80/443.
Changing the public setting reconciles and replaces the prior routes on restart.

See the [Traefik ACME documentation](https://doc.traefik.io/traefik/v3.4/https/acme/)
for certificate resolver, staging CA and storage-permission details.

## No-database dashboard with scheduled workflows

Use the existing SSH tunnel and authenticated owner CLI profile. Substitute real immutable image references and a measured application timeout for these placeholders.

1. `ovek project settings set dashboard --database-mode none --create`
2. `ovek run dashboard <CAPSULE_DIGEST>`
3. `ovek workflow set dashboard daily --image <WORKFLOW_DIGEST> --schedule '0 9 * * 1-5' --timezone America/New_York --timeout <MEASURED_TIMEOUT>`
4. `ovek project token create dashboard --label dashboard --scopes workflow:read,workflow:run:daily`
5. `ovek secret set dashboard DASHBOARD_TOKEN`
6. `ovek run dashboard <CAPSULE_DIGEST>`
7. `ovek workflow status dashboard daily`

Paste the one-time token into the secret prompt in step 5; the replacement in step 6 adopts the new secret. Keep it in the dashboard backend, never browser code. Apps receive private `OVEK_BRAIN_URL`. Store shared SQLite/files under `OVEK_PROJECT_DATA_DIR`; workflows use the same directory and must implement their own locking/freshness checks. The timeout includes runtime overhead and does not itself confirm cancellation of external effects. See [shared data](project-data.md), [workflow execution](async-workflows.md) and [project tokens](project-app-tokens.md).

Initial hosting qualification is Linux/amd64 with rootful Podman. Use [combined hosting acceptance](podman-testing.md#combined-hosting-acceptance) on a disposable test box before accepting a candidate. That drill never sends trading orders and is separate from production artifact, TLS and recovery qualification.

### Infrastructure image qualification

The production compose uses the Ovek Traefik image, built from a digest-pinned supported upstream release with a minimal Alpine runtime. It includes the Dash shell for the VPS entrypoint, CA certificates and timezone data. Set `OVEK_TRAEFIK_IMAGE` to the qualified published digest when installing; the installer records the selection in its service configuration. Existing saved image overrides are preserved. Build with `podman build --platform linux/amd64 -f Dockerfile.traefik -t <TRAEFIK_IMAGE> .` and publish only after scan and routing/TLS/isolation acceptance. The `traefik-image` workflow prepares version and source-SHA tags; availability of a tag does not qualify it for production.

### PocketBase upgrades

The fresh-install image is PocketBase 0.43.3, downloaded from the maintainer's new release host with its release checksum verified during the image build. Existing installer environment files retain their saved `POCKETBASE_IMAGE`; reinstalling does not select a database upgrade for them.

Before changing an existing project's PocketBase image, back up the database and uploaded files, rehearse the upgrade on an isolated copy, and test its application. Versions after 0.38 change JSON handling and reject unknown or expired Authorization tokens; custom hooks, migrations and clients need separate checks. Roll back by restoring the pre-upgrade backup with its matching old image, rather than starting an old binary against migrated data. See the [vendor documentation and changelog](https://pocketbase.io/docs/). The known upstream image-thumbnail resource-exhaustion limitation remains; Algo Moose's migration uses database mode `none`.
