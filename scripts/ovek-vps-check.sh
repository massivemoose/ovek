#!/usr/bin/env bash

set -euo pipefail

env_file="${OVEK_ENV_FILE:-/etc/ovek/ovek.env}"
data_dir="${OVEK_DATA_DIR:-/var/lib/ovek}"
brain_url="${OVEK_CHECK_BRAIN_URL:-http://127.0.0.1:8081/readyz}"

failures=0
warnings=0
sudo_ready=0
sudo_cmd=()

ok() {
	printf 'ok: %s\n' "$*"
}

warn() {
	warnings=$((warnings + 1))
	printf 'warn: %s\n' "$*" >&2
}

fail() {
	failures=$((failures + 1))
	printf 'fail: %s\n' "$*" >&2
}

suggest() {
	printf 'suggest: %s\n' "$*" >&2
}

fail_with_suggestion() {
	message="$1"
	command="$2"
	fail "${message}"
	suggest "${command}"
}

run_priv() {
	"${sudo_cmd[@]}" "$@"
}

parse_bool_enabled() {
	case "$1" in
		1 | t | T | TRUE | true | True)
			return 0
			;;
		*)
			return 1
			;;
	esac
}

check_ubuntu() {
	if [ ! -r /etc/os-release ]; then
		fail "/etc/os-release is not readable"
		return
	fi

	# shellcheck disable=SC1091
	. /etc/os-release
	if [ "${ID:-}" != "ubuntu" ]; then
		fail "expected Ubuntu, detected ${ID:-unknown}"
		return
	fi

	ok "Ubuntu host detected${VERSION_ID:+ (${VERSION_ID})}"
}

check_sudo() {
	if [ "$(id -u)" -eq 0 ]; then
		sudo_ready=1
		sudo_cmd=()
		ok "running as root"
		return
	fi

	if ! command -v sudo >/dev/null 2>&1; then
		fail "sudo is required when not running as root"
		return
	fi

	sudo_cmd=(sudo -n)
	if ! sudo -n true >/dev/null 2>&1; then
		fail_with_suggestion "sudo credentials are not cached for non-interactive checks" "sudo -v"
		return
	fi

	sudo_ready=1
	ok "sudo is available without an interactive prompt"
}

check_podman() {
	if ! command -v podman >/dev/null 2>&1; then
		fail_with_suggestion "podman is not installed or not on PATH" "sudo apt-get install -y podman podman-compose"
		return
	fi

	podman_version="$(podman --version 2>/dev/null || true)"
	if [ -z "${podman_version}" ]; then
		fail_with_suggestion "podman is installed but did not report a version" "podman --version"
		return
	fi

	ok "${podman_version}"
}

check_compose() {
	if command -v podman >/dev/null 2>&1 && podman compose version >/dev/null 2>&1; then
		ok "podman compose provider is available"
		return
	fi

	if command -v podman-compose >/dev/null 2>&1 && podman-compose --version >/dev/null 2>&1; then
		ok "podman-compose provider is available"
		return
	fi

	fail_with_suggestion "no Podman compose provider found" "podman-compose --version"
}

check_memory_headroom() {
	if [ ! -r /proc/meminfo ]; then
		warn "cannot inspect memory headroom; /proc/meminfo is not readable"
		return
	fi

	mem_total_kib="$(awk '$1 == "MemTotal:" {print $2}' /proc/meminfo 2>/dev/null || true)"
	swap_total_kib="$(awk '$1 == "SwapTotal:" {print $2}' /proc/meminfo 2>/dev/null || true)"
	if [ -z "${mem_total_kib}" ] || [ -z "${swap_total_kib}" ]; then
		warn "cannot parse memory headroom from /proc/meminfo"
		return
	fi

	mem_total_mib=$((mem_total_kib / 1024))
	swap_total_mib=$((swap_total_kib / 1024))
	if [ "${mem_total_mib}" -lt 768 ] && [ "${swap_total_mib}" -eq 0 ]; then
		warn "host has ${mem_total_mib}MiB RAM and no swap; tiny VPSes may hit CPU pressure during image pulls or Ubuntu maintenance"
		suggest "add a 1G swapfile; see docs/vps-trial.md#tiny-vps-swap"
		return
	fi

	ok "memory headroom detected (${mem_total_mib}MiB RAM, ${swap_total_mib}MiB swap)"
}

check_service() {
	service_name="$1"
	suggested_command="$2"

	if ! command -v systemctl >/dev/null 2>&1; then
		fail "systemctl is not available; cannot inspect ${service_name}"
		return
	fi

	if systemctl is-active --quiet "${service_name}"; then
		ok "${service_name} is active"
		return
	fi

	if systemctl is-failed --quiet "${service_name}"; then
		fail_with_suggestion "${service_name} is failed" "${suggested_command}"
		return
	fi

	fail_with_suggestion "${service_name} is not active" "${suggested_command}"
}

check_enabled_service() {
	service_name="$1"
	suggested_command="$2"

	if ! command -v systemctl >/dev/null 2>&1; then
		fail "systemctl is not available; cannot inspect ${service_name}"
		return
	fi

	if systemctl is-enabled --quiet "${service_name}"; then
		ok "${service_name} is enabled"
		return
	fi

	fail_with_suggestion "${service_name} is not enabled" "${suggested_command}"
}

check_env_file() {
	if [ "${sudo_ready}" != "1" ]; then
		fail_with_suggestion "cannot inspect ${env_file} without non-interactive sudo" "sudo -v"
		return
	fi

	if ! env_content="$(run_priv cat "${env_file}" 2>/dev/null)"; then
		fail_with_suggestion "${env_file} is missing or not readable" "sudo cat ${env_file}"
		return
	fi

	if printf '%s\n' "${env_content}" | grep -Eq '^RUNTIME_ENGINE=podman$'; then
		ok "${env_file} sets RUNTIME_ENGINE=podman"
	else
		fail_with_suggestion "${env_file} does not set RUNTIME_ENGINE=podman" "sudo cat ${env_file}"
	fi

	if printf '%s\n' "${env_content}" | grep -Eq '^RUNTIME_HOST=unix:///run/podman/podman.sock$'; then
		ok "${env_file} points Brain at the Podman socket"
	else
		fail_with_suggestion "${env_file} does not set RUNTIME_HOST=unix:///run/podman/podman.sock" "sudo cat ${env_file}"
	fi
}

public_hosting_enabled() {
	if [ "${sudo_ready}" != "1" ]; then
		return 1
	fi

	env_content="$(run_priv cat "${env_file}" 2>/dev/null || true)"
	public_apps_enabled="$(printf '%s\n' "${env_content}" | awk -F= '$1 == "OVEK_PUBLIC_APPS_ENABLED" {print substr($0, index($0, "=") + 1)}' | tail -n 1)"
	public_brain_enabled="$(printf '%s\n' "${env_content}" | awk -F= '$1 == "OVEK_PUBLIC_BRAIN_ENABLED" {print substr($0, index($0, "=") + 1)}' | tail -n 1)"
	if parse_bool_enabled "${public_apps_enabled}" || parse_bool_enabled "${public_brain_enabled}"; then
		return 0
	fi
	return 1
}

check_public_port_listener() {
	port="$1"

	if ! command -v ss >/dev/null 2>&1; then
		warn "cannot inspect public port ${port}; ss is not installed"
		return
	fi

	if ! listeners="$(run_priv ss -H -ltn "sport = :${port}" 2>/dev/null)"; then
		warn "could not inspect public port ${port}"
		return
	fi
	if [ -z "${listeners}" ]; then
		warn "public hosting is enabled but TCP port ${port} is not listening locally"
		return
	fi

 if ! printf '%s\n' "${listeners}" | awk '{print $4}' | grep -Ev '^(127\.|\[?::1\]?:)' >/dev/null; then
  fail "public hosting is enabled but TCP port ${port} is loopback-only"
  return
 fi
	ok "public TCP port ${port} is listening locally"
}

check_public_hosting() {
	if ! public_hosting_enabled; then
		ok "public hosting is disabled"
		return
	fi

	check_public_port_listener 80
	check_public_port_listener 443

	acme_dir="${data_dir}/traefik/acme"
	if ! run_priv test -d "${acme_dir}"; then
		fail_with_suggestion "ACME storage directory ${acme_dir} is missing" "sudo mkdir -p ${acme_dir} && sudo chmod 0700 ${acme_dir}"
		return
	fi
	if ! run_priv test -w "${acme_dir}"; then
		fail_with_suggestion "ACME storage directory ${acme_dir} is not writable" "sudo chmod 0700 ${acme_dir}"
		return
	fi

 for acme_file in acme.json acme-staging.json; do
  if [ "$(run_priv stat -c %a "${acme_dir}/${acme_file}" 2>/dev/null)" != "600" ]; then fail "ACME file ${acme_file} must exist with mode 0600";fi
 done
	ok "ACME storage directory ${acme_dir} is writable"
}

check_containers() {
	if [ "${sudo_ready}" != "1" ]; then
		fail_with_suggestion "cannot inspect Podman containers without non-interactive sudo" "sudo -v"
		return
	fi

	if ! container_names="$(run_priv podman ps --format '{{.Names}}' 2>/dev/null)"; then
		fail_with_suggestion "sudo podman ps failed" "sudo podman ps -a"
		return
	fi

	if printf '%s\n' "${container_names}" | grep -Fxq brain; then
		ok "brain container is running"
	else
		fail_with_suggestion "brain container is not running" "sudo podman ps -a"
	fi

	if printf '%s\n' "${container_names}" | grep -Fxq traefik; then
		ok "traefik container is running"
	else
		fail_with_suggestion "traefik container is not running" "sudo podman ps -a"
	fi
}

check_runtime_security() {
	if [ "${sudo_ready}" != "1" ]; then
		fail_with_suggestion "cannot inspect runtime security without non-interactive sudo" "sudo -v"
		return
	fi
	if ! brain_ports="$(run_priv podman port brain 2>/dev/null)"; then
		fail "cannot inspect Brain published ports"
	elif [ "${brain_ports}" != "8081/tcp -> 127.0.0.1:8081" ]; then
		fail "Brain must publish only 127.0.0.1:8081"
	else
		ok "Brain is published only on host loopback"
	fi
	if run_priv test -e "${data_dir}/traefik/dynamic/brain.yaml"; then
		fail "legacy public Brain route still exists"
	fi

	if ! brain_env="$(run_priv podman inspect --format '{{range .Config.Env}}{{println .}}{{end}}' brain 2>/dev/null)"; then
		fail_with_suggestion "cannot inspect Brain authentication mode" "sudo podman inspect brain"
		return
	fi
	brain_auth_modes="$(printf '%s\n' "${brain_env}" | awk -F= '$1 == "OVEK_AUTH_MODE" {print substr($0, index($0, "=") + 1)}')"
	if [ "${brain_auth_modes}" = "prod" ]; then
		ok "Brain uses production authentication"
	else
		fail_with_suggestion "Brain is not running with production authentication" "./scripts/ovek-vps-install.sh"
	fi

	if ! traefik_command="$(run_priv podman exec traefik cat /proc/1/cmdline 2>/dev/null | tr '\000' '\n')"; then
		fail_with_suggestion "cannot inspect Traefik command arguments" "sudo podman inspect traefik"
		return
	fi
	if printf '%s\n' "${traefik_command}" | grep -Fxq -- '--api.insecure=true'; then
		fail_with_suggestion "Traefik insecure API/dashboard is enabled" "./scripts/ovek-vps-install.sh"
	else
		ok "Traefik insecure API/dashboard is disabled"
	fi

	if ! traefik_ports="$(run_priv podman port traefik 2>/dev/null)"; then
		fail_with_suggestion "cannot inspect Traefik published ports" "sudo podman port traefik"
		return
	fi
 if ! printf '%s\n' "${traefik_ports}" | grep -Fxq '8082/tcp -> 127.0.0.1:8082';then
  fail "private app listener must publish only 127.0.0.1:8082"
 fi
 if printf '%s\n' "${traefik_ports}" | grep '^8082/tcp' | grep -Fv '8082/tcp -> 127.0.0.1:8082' >/dev/null;then
  fail "private app listener has an additional non-loopback binding"
 fi
	if printf '%s\n' "${traefik_ports}" | grep -Eq '^8080/tcp([[:space:]]|$)'; then
		fail_with_suggestion "Traefik dashboard port 8080 is published" "./scripts/ovek-vps-install.sh"
	else
		ok "Traefik dashboard port 8080 is not published"
	fi
}

check_brain() {
	if ! command -v curl >/dev/null 2>&1; then
		fail "curl is not installed or not on PATH"
		return
	fi

	if curl_output="$(curl --connect-timeout 5 --max-time 10 -fsS "${brain_url}" 2>&1 >/dev/null)"; then
		ok "Brain is reachable at ${brain_url}"
		return
	fi

	if [ -n "${curl_output}" ]; then
		fail "Brain did not respond at ${brain_url}: ${curl_output}"
	else
		fail "Brain did not respond at ${brain_url}"
	fi
	suggest "sudo podman logs brain"
}

main() {
	check_ubuntu
	check_sudo
	check_podman
	check_compose
	check_memory_headroom
	check_service podman.socket "sudo systemctl status podman.socket"
	check_enabled_service podman-restart.service "sudo systemctl enable --now podman-restart.service"
	check_service ovek.service "sudo systemctl status ovek.service"
	check_env_file
	check_public_hosting
	check_containers
	check_runtime_security
	check_brain

	if [ "${warnings}" -gt 0 ]; then
		printf 'warnings: %s\n' "${warnings}" >&2
	fi
	if [ "${failures}" -gt 0 ]; then
		printf 'failures: %s\n' "${failures}" >&2
		exit 1
	fi

	printf 'Ovek VPS preflight passed.\n'
}

main "$@"
