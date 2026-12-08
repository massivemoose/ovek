#!/usr/bin/env bash

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
install_dir="${OVEK_INSTALL_DIR:-/opt/ovek}"
config_dir="${OVEK_CONFIG_DIR:-/etc/ovek}"
data_dir="${OVEK_DATA_DIR:-/var/lib/ovek}"
env_file="${OVEK_ENV_FILE:-${config_dir}/ovek.env}"
service_file="${OVEK_SERVICE_FILE:-/etc/systemd/system/ovek.service}"
brain_image=""
brain_image_repo="ghcr.io/massivemoose/ovek-brain"
pocketbase_image_default="ghcr.io/massivemoose/ovek-pocketbase:v0.42.3"
pocketbase_image_legacy="docker.io/elestio/pocketbase:latest"
pocketbase_image="${OVEK_POCKETBASE_IMAGE:-${pocketbase_image_default}}"
vps_compose_file="podman-compose.vps.yml"
traefik_image="${OVEK_TRAEFIK_IMAGE:-ghcr.io/massivemoose/ovek-traefik:v3.7.20}"

log() {
	printf '==> %s\n' "$*"
}

fail() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}

fail_with_hints() {
	message="$1"
	shift
	printf 'error: %s\n' "${message}" >&2
	for hint in "$@"; do
		printf 'hint: %s\n' "${hint}" >&2
	done
	exit 1
}

require_ubuntu() {
	if [ ! -r /etc/os-release ]; then
		fail "this installer expects Ubuntu and could not read /etc/os-release"
	fi

	. /etc/os-release
	if [ "${ID:-}" != "ubuntu" ]; then
		fail "this installer currently supports Ubuntu only; detected ${ID:-unknown}"
	fi
}

require_sudo() {
	if [ "$(id -u)" -eq 0 ]; then
		sudo_cmd=()
		return
	fi

	if ! command -v sudo >/dev/null 2>&1; then
		fail "sudo is required when not running as root"
	fi
	sudo_cmd=(sudo)
}

run_sudo() {
	"${sudo_cmd[@]}" "$@"
}

install_packages() {
	log "Updating Ubuntu package metadata"
	if ! run_sudo apt-get update; then
		fail_with_hints \
			"apt-get update failed" \
			"retry: sudo apt-get update" \
			"check network, DNS, and Ubuntu apt mirror availability"
	fi

	log "Installing Podman and compose dependencies"
	if ! run_sudo apt-get install -y ca-certificates curl git make podman podman-compose; then
		fail_with_hints \
			"package installation failed" \
			"retry: sudo apt-get install -y ca-certificates curl git make podman podman-compose" \
			"check the apt output above for the package or repository that failed"
	fi
}

resolve_brain_image() {
	if [ -n "${OVEK_BRAIN_IMAGE:-}" ]; then
		brain_image="${OVEK_BRAIN_IMAGE}"
		log "Using Brain image from OVEK_BRAIN_IMAGE=${brain_image}"
		return
	fi

	if ! source_revision="$(git -C "${repo_root}" rev-parse HEAD 2>/dev/null)"; then
		fail_with_hints \
			"could not determine the current git revision for the Brain image tag" \
			"run the installer from a git checkout" \
			"or set OVEK_BRAIN_IMAGE=${brain_image_repo}:<tag> explicitly"
	fi

	brain_image="${brain_image_repo}:${source_revision}"
	log "Using Brain image ${brain_image}"
}

ensure_podman() {
	log "Enabling podman.socket"
	if ! run_sudo systemctl enable --now podman.socket; then
		fail_with_hints \
			"could not enable and start podman.socket" \
			"inspect: sudo systemctl status podman.socket" \
			"logs: sudo journalctl -u podman.socket -n 100 --no-pager"
	fi

	log "Enabling podman-restart.service"
	if ! run_sudo systemctl enable --now podman-restart.service; then
		fail_with_hints \
			"could not enable podman-restart.service" \
			"inspect: sudo systemctl status podman-restart.service" \
			"retry: sudo systemctl enable --now podman-restart.service"
	fi
}

compose_command() {
	printf '==> Detecting Podman compose provider\n' >&2

	if command -v podman >/dev/null 2>&1; then
		if compose_output="$(podman compose version 2>&1)"; then
			printf '==> Using podman compose\n' >&2
			printf '%s\n' "$(command -v podman) compose"
			return
		fi
		printf 'note: podman compose is unavailable: %s\n' "${compose_output}" >&2
	fi

	if command -v podman-compose >/dev/null 2>&1; then
		if compose_output="$(podman-compose --version 2>&1)"; then
			printf '==> Using podman-compose\n' >&2
			printf '%s\n' "$(command -v podman-compose)"
			return
		fi
		printf 'note: podman-compose is unavailable: %s\n' "${compose_output}" >&2
	fi

	fail_with_hints \
		"no Podman compose provider found after package installation" \
		"inspect: podman compose version" \
		"inspect: podman-compose --version" \
		"retry install: sudo apt-get install -y podman-compose"
}

install_runtime_files() {
	log "Installing runtime stack into ${install_dir}"
	if run_sudo test -d "${data_dir}"; then
		log "Preserving existing data directory ${data_dir}"
	fi

	if ! run_sudo mkdir -p "${install_dir}" "${install_dir}/scripts" "${config_dir}" "${data_dir}/projects" "${data_dir}/traefik/dynamic" "${data_dir}/traefik/acme" "${data_dir}/job-logs"; then
		fail_with_hints \
			"could not create runtime directories" \
			"inspect permissions for ${install_dir}, ${config_dir}, and ${data_dir}"
	fi
	# Podman reports resolved bind sources; the declared host paths must match.
	if ! data_dir="$(run_sudo realpath "${data_dir}")"; then
		fail "could not resolve the data directory"
	fi
	if ! run_sudo chmod 0755 "${install_dir}"; then
		fail "could not set permissions on ${install_dir}"
	fi
	if ! run_sudo chmod 0755 "${config_dir}"; then
		fail "could not set permissions on ${config_dir}"
	fi
	if ! run_sudo chmod 0750 "${data_dir}"; then
		fail "could not set permissions on ${data_dir}"
	fi
	if ! run_sudo chmod 0700 "${data_dir}/traefik/acme"; then
		fail "could not set permissions on ${data_dir}/traefik/acme"
	fi

 run_sudo touch "${data_dir}/traefik/acme/acme.json" "${data_dir}/traefik/acme/acme-staging.json"
 run_sudo chmod 0600 "${data_dir}/traefik/acme/acme.json" "${data_dir}/traefik/acme/acme-staging.json"

	if ! tar -C "${repo_root}" -cf - "${vps_compose_file}" | run_sudo tar -C "${install_dir}" -xf -; then
		fail_with_hints \
			"could not copy runtime files into ${install_dir}" \
			"confirm the checkout contains ${vps_compose_file}"
	fi

 run_sudo install -m 0644 -o root -g root "${repo_root}/scripts/traefik-vps-entrypoint.sh" "${install_dir}/scripts/traefik-vps-entrypoint.sh"

	if [ -L "${install_dir}/brain_data" ]; then
		log "Keeping existing ${install_dir}/brain_data symlink"
		return
	fi
	if [ -e "${install_dir}/brain_data" ]; then
		log "${install_dir}/brain_data already exists; leaving it in place"
		return
	fi
	if ! run_sudo ln -s "${data_dir}" "${install_dir}/brain_data"; then
		fail "could not link ${install_dir}/brain_data to ${data_dir}"
	fi
}

write_env_file() {
	if [ -f "${env_file}" ]; then
		log "Preserving existing ${env_file}; secrets and runtime data are unchanged"
		if run_sudo grep -qx "POCKETBASE_IMAGE=${pocketbase_image_legacy}" "${env_file}"; then
			log "Updating legacy PocketBase image default in ${env_file}"
			tmp_file="$(mktemp)"
			if ! run_sudo awk -v image_line="POCKETBASE_IMAGE=${pocketbase_image}" '
				/^POCKETBASE_IMAGE=/ {
					print image_line
					next
				}
				{ print }
			' "${env_file}" >"${tmp_file}"; then
				rm -f "${tmp_file}"
				fail "could not update legacy PocketBase image in ${env_file}"
			fi
			if ! run_sudo install -m 0600 -o root -g root "${tmp_file}" "${env_file}"; then
				rm -f "${tmp_file}"
				fail "could not save updated ${env_file}"
			fi
			rm -f "${tmp_file}"
		fi
		return
	fi

	log "Writing ${env_file}"
	secrets_key="$(head -c 32 /dev/urandom | base64)"
	tmp_file="$(mktemp)"
	cat >"${tmp_file}" <<EOF
OVEK_AUTH_MODE=prod
OVEK_RECOVERY_MODE=${OVEK_RECOVERY_MODE:-false}
OVEK_SECRETS_KEY=${secrets_key}
RUNTIME_ENGINE=podman
RUNTIME_HOST=unix:///run/podman/podman.sock
POCKETBASE_IMAGE=${pocketbase_image}
OVEK_TRAEFIK_IMAGE=${traefik_image}
OVEK_WORKFLOW_RUN_TIMEOUT=${OVEK_WORKFLOW_RUN_TIMEOUT:-10m}
OVEK_PUBLIC_BASE_DOMAIN=${OVEK_PUBLIC_BASE_DOMAIN:-}
OVEK_PUBLIC_APPS_ENABLED=${OVEK_PUBLIC_APPS_ENABLED:-false}
OVEK_PUBLIC_BRAIN_ENABLED=${OVEK_PUBLIC_BRAIN_ENABLED:-false}
OVEK_ACME_EMAIL=${OVEK_ACME_EMAIL:-}
OVEK_ACME_STAGING=${OVEK_ACME_STAGING:-false}
EOF
	if ! run_sudo install -m 0600 -o root -g root "${tmp_file}" "${env_file}"; then
		rm -f "${tmp_file}"
		fail_with_hints \
			"could not write ${env_file}" \
			"inspect: sudo ls -ld ${config_dir}" \
			"retry after fixing permissions"
	fi
	rm -f "${tmp_file}"
}

load_runtime_images_from_env() {
	if [ ! -f "${env_file}" ]; then
		return
	fi

	env_pocketbase_image="$(run_sudo awk -F= '$1 == "POCKETBASE_IMAGE" {print substr($0, index($0, "=") + 1)}' "${env_file}" | tail -n 1)"
	if [ -n "${env_pocketbase_image}" ]; then
		pocketbase_image="${env_pocketbase_image}"
	fi
	env_traefik_image="$(run_sudo awk -F= '$1 == "OVEK_TRAEFIK_IMAGE" {print substr($0, index($0, "=") + 1)}' "${env_file}" | tail -n 1)"
	if [ -n "${env_traefik_image}" ]; then
		traefik_image="${env_traefik_image}"
	fi
}

pull_runtime_images() {
	log "Pulling Brain image ${brain_image}"
	if ! run_sudo podman pull "${brain_image}"; then
		fail_with_hints \
			"could not pull Brain image ${brain_image}" \
			"inspect: sudo podman pull ${brain_image}" \
			"confirm the GHCR package is public and the brain-image workflow published this git SHA" \
			"temporary override: OVEK_BRAIN_IMAGE=${brain_image_repo}:main ./scripts/ovek-vps-install.sh"
	fi

	log "Pulling Traefik image ${traefik_image}"
	if ! run_sudo podman pull "${traefik_image}"; then
		fail_with_hints \
			"could not pull Traefik image ${traefik_image}" \
			"inspect: sudo podman pull ${traefik_image}" \
			"check network, DNS, and registry availability"
	fi

	log "Pulling PocketBase image ${pocketbase_image}"
	if ! run_sudo podman pull "${pocketbase_image}"; then
		fail_with_hints \
			"could not pull PocketBase image ${pocketbase_image}" \
			"inspect: sudo podman pull ${pocketbase_image}" \
			"confirm the GHCR package is public and the pocketbase-image workflow published this tag"
	fi
}

write_systemd_unit() {
	log "Writing ${service_file}"
	compose_cmd="$(compose_command)"
	tmp_file="$(mktemp)"
	cat >"${tmp_file}" <<EOF
[Unit]
Description=Ovek runtime
Wants=network-online.target podman.socket
After=network-online.target podman.socket

[Service]
Type=oneshot
RemainAfterExit=yes
WorkingDirectory=${install_dir}
EnvironmentFile=${env_file}
Environment=OVEK_DATA_DIR=${data_dir}
Environment=OVEK_BRAIN_IMAGE=${brain_image}
Environment=OVEK_TRAEFIK_IMAGE=${traefik_image}
ExecStartPre=/usr/bin/mkdir -p ${data_dir}/projects ${data_dir}/traefik/dynamic ${data_dir}/traefik/acme ${data_dir}/job-logs
ExecStartPre=/usr/bin/chmod 0700 ${data_dir}/traefik/acme
ExecStartPre=/usr/bin/touch ${data_dir}/traefik/acme/acme.json ${data_dir}/traefik/acme/acme-staging.json
ExecStartPre=/usr/bin/chmod 0600 ${data_dir}/traefik/acme/acme.json ${data_dir}/traefik/acme/acme-staging.json
ExecStartPre=/bin/sh -lc '/usr/bin/podman pull "\$OVEK_BRAIN_IMAGE"'
ExecStartPre=/usr/bin/podman pull ${traefik_image}
ExecStartPre=/usr/bin/podman pull ${pocketbase_image}
ExecStart=/bin/sh -lc '${compose_cmd} -f ${vps_compose_file} up -d --force-recreate'
ExecStop=/bin/sh -lc '${compose_cmd} -f ${vps_compose_file} stop -t 60'
TimeoutStartSec=600
TimeoutStopSec=150

[Install]
WantedBy=multi-user.target
EOF
	if ! run_sudo install -m 0644 -o root -g root "${tmp_file}" "${service_file}"; then
		rm -f "${tmp_file}"
		fail_with_hints \
			"could not write ${service_file}" \
			"inspect: sudo ls -ld $(dirname "${service_file}")"
	fi
	rm -f "${tmp_file}"
}

start_service() {
	# Remove legacy admin routing before Traefik can load it during an upgrade.
	run_sudo rm -f "${data_dir}/traefik/dynamic/brain.yaml"
	log "Reloading systemd"
	if ! run_sudo systemctl daemon-reload; then
		fail_with_hints \
			"systemd daemon-reload failed" \
			"inspect: sudo systemctl status ovek.service"
	fi

	log "Starting ovek.service"
	if ! run_sudo systemctl enable ovek.service || ! run_sudo systemctl restart ovek.service; then
		fail_with_hints \
			"ovek.service failed to start" \
			"inspect: sudo systemctl status ovek.service" \
			"logs: sudo journalctl -u ovek.service -n 100 --no-pager" \
			"containers: sudo podman ps -a"
	fi

	if ! run_sudo systemctl is-active --quiet ovek.service; then
		fail_with_hints \
			"ovek.service is not active after startup" \
			"inspect: sudo systemctl status ovek.service" \
			"logs: sudo journalctl -u ovek.service -n 100 --no-pager"
	fi
}

main() {
	require_ubuntu
	require_sudo
	install_packages
	resolve_brain_image
	ensure_podman
	install_runtime_files
	write_env_file
	load_runtime_images_from_env
	pull_runtime_images
	write_systemd_unit
	start_service

	log "Ovek runtime is installed"
	printf 'Next commands:\n'
	printf './scripts/ovek-vps-check.sh\n'
	printf '(On your laptop) ssh -N -L 8088:127.0.0.1:8081 <user>@<vps-host>\n'
	printf '(On your laptop) bin/ovek auth bootstrap --profile vps-trial --host http://brain.localhost:8088\n'
}

main "$@"
