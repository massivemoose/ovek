# Shared project data

Every app and workflow receives one read-write project directory at `/var/lib/ovek/project`, with `OVEK_PROJECT_DATA_DIR` set to that path. Use this directory for files and SQLite state that must survive app replacement, workflow completion, stop/start, app removal, installer upgrades and host reboot. PocketBase keeps its existing separate `pb_data` directory.

The host source is `<PROJECTS_HOST_DATA_DIR>/<project>/data`. Brain must see `PROJECTS_HOST_DATA_DIR` through a read-write bind at the same absolute path used by the Podman host. Runtime preparation verifies that mapping before creating data. The supplied compose files retain this second mount alongside Brain's `/var/lib/ovek` state mount. Do not replace it with a directory private to Brain's filesystem.

`OVEK_HOST_DATA_DIR` names the host source of Brain's control-plane state, while Brain continues writing its own state at `/var/lib/ovek`. Compose supplies the host path explicitly so workflow payload mounts still work when the installer uses a custom install or data directory. An existing installation must receive the updated compose file along with the new Brain image.

## Image and ownership contract

Data-using images run as UID/GID `65532:65532`. New data directories receive that owner and mode `0750`. Project parent directories remain under Brain's ownership and must not be writable by project processes. Brain must run as root for initial ownership setup on the supported rootful Linux Podman deployment. Other application UIDs are not automatically supported by a UID configuration system.

Existing data must already satisfy the ownership/mode contract. Ovek fails with repair guidance instead of recursively changing files. After inspecting and backing up the exact project directory, an operator can repair its directory metadata:

1. `sudo ls -ld <PROJECT_DATA_DIR>`
2. `sudo chown 65532:65532 <PROJECT_DATA_DIR>`
3. `sudo chmod 0750 <PROJECT_DATA_DIR>`

Replace `<PROJECT_DATA_DIR>` with the verified host path for this one project. These commands do not migrate existing file ownership; inspect those files and migrate specific files deliberately if necessary. Do not run a recursive chown across the host data tree. Symlinks at the projects root, project parent or data entry are rejected. Data roots must be clean absolute paths; reserved Ovek env values cannot be overridden by project configuration.

Shared data binds use Podman's shared `:z` labeling, so an app and workflow do not repeatedly apply conflicting private labels to the same directory. Each project receives only its own data bind. Data isolation depends on these mounts; the common UID does not isolate projects if operators manually mount another project's files into a capsule.

## Payloads and lifecycle

Workflow payloads are separate files mounted read-only at `/var/run/ovek/workflow-payload.json`. The host payload directory is private to Brain (`0700`); each file is owned by root with group `65532` and mode `0440`. Only that workflow's file is mounted, with private labeling. Apps never receive the payload directory. Existing payload files are not overwritten on retry.

App removal, including explicit PocketBase removal, retains shared project data. Ovek has no automatic shared-data destruction command. A deliberate operator cleanup is a separate action after backup. Restore procedures must preserve both contents and directory ownership, and must not replace owned directory boundaries with symlinks.

Existing app containers without the new data mount/environment fail explicit validation with a redeploy message during deployment/start/recovery. Redeploy the app image to adopt the mount; Ovek does not silently add a bind to an existing container or erase its data. An upgrade is not evidence that an older running app has adopted this contract.

Sharing files does not coordinate concurrent execution. Apps must still handle SQLite contention, atomic state writes and cross-container locks. Those application safety checks remain part of Algo Moose integration.
