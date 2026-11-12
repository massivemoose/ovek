# Public app HTTPS and private administration

Ovek implements one public base domain per installation. With `OVEK_PUBLIC_BASE_DOMAIN=apps.example.com` and `OVEK_PUBLIC_APPS_ENABLED=true`, project `dashboard` uses `https://dashboard.apps.example.com`. Point both the base-domain and wildcard app DNS records at the VPS. Project names `brain` and `traefik` are reserved for public hosting.

Traefik serves apps on ports 80/443, redirects app HTTP to HTTPS and uses ACME HTTP-01 on port 80. DNS wildcard records do not request wildcard certificates: each app receives its own certificate. Public custom domains and DNS-01 are not implemented.

`OVEK_ACME_STAGING=true` selects the staging CA and `acme-staging.json`; `false` selects the production CA and `acme.json`. Both persist under `/var/lib/ovek/traefik/acme/` with directory mode 0700 and file mode 0600. Only the selected store is loaded under resolver `ovek`, preventing a staging certificate from masking a production certificate. `OVEK_ACME_EMAIL` is an optional certificate-account contact, unrelated to Ovek login/password recovery.

Brain stays private on server loopback port 8081. `OVEK_PUBLIC_BRAIN_ENABLED` must remain false; public Brain routing is rejected. Public Traefik has no Brain router, including for spoofed `Host: brain.localhost` requests. Administer Brain through SSH forwarding. Dashboard backends use private container networking and scoped [project tokens](project-app-tokens.md); browsers never receive Brain credentials.

With public apps disabled, app routes use the private `localweb` listener on server loopback port 8082. Reconciliation replaces routes when the hosting mode changes. API/CLI app URLs use this same hosting configuration.

Follow the numbered commands in [the VPS trial](vps-trial.md#public-https-apps). Prove the actual hostname, trusted certificate, redirects and external Brain isolation for each installed candidate. Local Podman acceptance alone does not certify public HTTPS or renewal behavior.
