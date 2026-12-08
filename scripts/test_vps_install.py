import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class VPSInstallerDataPaths(unittest.TestCase):
    def test_real_and_symlink_data_roots_export_the_resolved_path(self):
        repository = Path(__file__).resolve().parent.parent
        script = (repository / 'scripts/ovek-vps-install.sh').read_text()
        self.assertIn('\nmain "$@"', script)
        definitions = script.rsplit('\nmain "$@"', 1)[0]
        for symlink in [False, True]:
            with self.subTest(symlink=symlink), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                data = root / 'actual-data'
                data.mkdir()
                alias = root / 'data-alias'
                alias.symlink_to(data, target_is_directory=True)
                functions = root / 'installer-functions.sh'
                functions.write_text(definitions)
                env = {**os.environ, 'OVEK_DATA_DIR': str(alias if symlink else data),
                       'OVEK_INSTALL_DIR': str(root / 'install'), 'OVEK_CONFIG_DIR': str(root / 'config'),
                       'OVEK_ENV_FILE': str(root / 'config/ovek.env'),
                       'OVEK_SERVICE_FILE': str(root / 'ovek.service'),
                       'FIXTURE_FUNCTIONS': str(functions), 'FIXTURE_REPOSITORY': str(repository)}
                harness = '''
source "$FIXTURE_FUNCTIONS"
repo_root="$FIXTURE_REPOSITORY"
# Ignore root ownership only; exercise the real install/copy/permission operations.
run_sudo() {
    if [ "$1" = install ]; then
        command install -m "$3" "${@:8}"
    else
        "$@"
    fi
}
compose_command() { printf '%s\\n' 'podman compose'; }
systemctl() {
    if [ "$1" = restart ]; then
        cp "$service_file" "$service_file.active"
    fi
}
install_runtime_files
mkdir -p "$config_dir"
printf '%s\\n' 'OVEK_SECRETS_KEY=preserve-this-fixture-key' > "$env_file"
write_env_file
write_systemd_unit
start_service
'''
                subprocess.run(['bash', '-c', harness], env=env, check=True, capture_output=True, text=True)
                unit = (root / 'ovek.service').read_text()
                self.assertIn('Environment=OVEK_DATA_DIR=' + str(data.resolve()), unit)
                self.assertNotIn(str(alias) + '\n', unit)
                self.assertEqual((root / 'config/ovek.env').read_text(), 'OVEK_SECRETS_KEY=preserve-this-fixture-key\n')
                self.assertEqual((root / 'install/brain_data').resolve(), data.resolve())
                self.assertEqual((root / 'ovek.service.active').read_text(), unit)


if __name__ == '__main__':
    unittest.main()
