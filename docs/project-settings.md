# Project database settings

Projects use managed PocketBase by default, including projects created before database settings were introduced. Apps and workflows for those projects receive `POCKETBASE_URL=http://db:8090`.

For an app that manages its own storage, explicitly create the project before deploying:

1. `ovek project settings set <project> --database-mode none --create`
2. `ovek project settings get <project>`
3. `ovek run <project> <capsule-ref>`

`--create` allows settings to create a missing project. Without it, a missing project returns an error. Repeating the same setting is idempotent. Each changed setting increments the stored version. The authenticated API is `GET /v1/projects/<project>/settings` and `PUT /v1/projects/<project>/settings`; PUT accepts `{"databaseMode":"none","create":true}` and requires the normal production reauthentication.

In `none`, Ovek still prepares the project network and app/workflow environment, but does not provision, wait for, initialize, or seed PocketBase, create its credentials, or inject `POCKETBASE_URL`. Database status reports “not configured”; `db init` returns a conflict until you explicitly select `pocketbase`. Image authors should leave `POCKETBASE_URL` out of images intended for no-database projects. Project env cannot override `PORT`, `POCKETBASE_URL`, or `OVEK_*`; legacy conflicting entries also fail runtime preparation.

A mode change requires no queued or active deployments/workflows and no current app deployment, including a stopped one. Stop scheduled admission and wait for existing work to finish before changing modes. Remove the app with `ovek rm <project>`; ordinary app removal retains its database. A mode change never removes database files.

To switch an existing PocketBase project to `none`, first back up and verify the database. Then explicitly remove its container and data:

1. `ovek rm <project> --remove-database --delete-database-data`
2. `ovek project settings set <project> --database-mode none`

The removal command destroys the managed database data and stored managed credential. Removing only the database container preserves its data and credential and therefore does not permit selecting `none`. Existing project env/secrets remain independently managed: unset any app-specific database credentials that the new app should no longer receive. Projects in `none` never remove a PocketBase container or data directory during cleanup, even when database-removal flags are supplied.

Switching back requires removing the current app and finishing active work, then explicitly setting `--database-mode pocketbase` before redeploying. Reboot recovery follows the stored setting and never creates workflow executions.
