#!/bin/sh
set -eu

case "${OVEK_ACME_STAGING:-false}" in
  true|True|TRUE|t|T|1)
    ca_server=https://acme-staging-v02.api.letsencrypt.org/directory
    storage_file=acme-staging.json
    ;;
  false|False|FALSE|f|F|0|'')
    ca_server=https://acme-v02.api.letsencrypt.org/directory
    storage_file=acme.json
    ;;
  *)
    printf '%s\n' 'OVEK_ACME_STAGING must be a boolean' >&2
    exit 1
    ;;
esac

# Load one store so an untrusted staging certificate cannot mask production.
exec traefik \
  --log.level=INFO \
  --providers.file.directory=/var/lib/ovek/traefik/dynamic \
  --providers.file.watch=true \
  --entrypoints.web.address=:80 \
  --entrypoints.localweb.address=:8082 \
  --entrypoints.websecure.address=:443 \
  "--certificatesresolvers.ovek.acme.email=${OVEK_ACME_EMAIL:-}" \
  "--certificatesresolvers.ovek.acme.storage=/var/lib/ovek/traefik/acme/${storage_file}" \
  "--certificatesresolvers.ovek.acme.caserver=${ca_server}" \
  --certificatesresolvers.ovek.acme.httpchallenge=true \
  --certificatesresolvers.ovek.acme.httpchallenge.entrypoint=web
