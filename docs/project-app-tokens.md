# Project tokens for server-side dashboards

A project token lets an application read workflow status and logs, or trigger explicitly named workflows, without an owner API key. Send it to private Brain in `X-Ovek-Project-Token`. Keep it in the dashboard's server-side secret environment; browser JavaScript, HTML and URLs must never contain it. The dashboard still needs its own user authentication and request-origin checks.

Owners create, list and revoke tokens:

```sh
ovek project token create trading --label dashboard --scopes workflow:read,workflow:run:preview,workflow:run:execute
ovek project token list trading
ovek project token rm trading <token-id>
```

Creation shows the `pat_` credential once. Brain stores only its hash. Listing returns metadata, scopes, last-use time and revocation time. Creation and revocation require owner authentication and production critical-mutation reauthentication. Tokens do not expire automatically; revoke them when replacing an application or suspecting disclosure. Full project removal deletes them. Removing an app while retaining its project retains its tokens.

Supported scopes are:

| Scope | Permission |
| --- | --- |
| `workflow:read` | Read this project's workflow definitions, run list/details, logs and log SSE streams. This covers all workflows in the project. |
| `workflow:run:<name>` | Create API-triggered runs of exactly that workflow name in this project. Each permitted name needs its own scope. |

Scopes are case-sensitive. Unknown scopes and wildcards are rejected. Permissions follow workflow names: deleting and recreating the same name retains a project token's permission. Revoke the project token to remove that access. This differs from per-workflow trigger tokens, which remain revoked after workflow recreation.

Project tokens cannot access project settings, env/secrets, registry credentials, deployments, application runtime controls, PocketBase, owner authentication, token administration or workflow definition mutations. Run IDs are checked against the route's project, including log/SSE requests. Read access includes the normal workflow metadata and logs, so avoid placing secrets in commands, arguments or unprotected log output.

The owner API provides `POST /v1/projects/{project}/tokens` with `{"label":"dashboard","scopes":["workflow:read","workflow:run:preview"]}`, `GET` on the same path, and `DELETE /v1/projects/{project}/tokens/{tokenID}`. The plaintext `token` field appears only in a successful creation response.

A server-side trigger sends `POST /v1/projects/{project}/workflows/{name}/runs`, the project-token header and an optional JSON body containing `triggerType: "api"` and `payload`. Omit `triggerType` to use `api`; project tokens cannot claim manual triggers. Use an `Idempotency-Key` for retryable requests. This uses the same durable queue, image/config/command/timeout snapshots and queue caps as owner and workflow-token requests. Revocation is rechecked inside admission, before an idempotent response or new insertion.

Supply exactly one credential header: `X-API-Key`, `X-Ovek-Workflow-Token` or `X-Ovek-Project-Token`. Duplicate credential headers and mixed credentials are rejected. Reauthentication headers belong only with owner credentials. Authentication failures share Brain's existing source/global throttling; audit records contain token IDs and scopes rather than plaintext credentials. Project-token-shaped credentials are redacted from managed output and bounded diagnostics.

Revocation blocks subsequent requests and admissions. It does not cancel already admitted runs or terminate an already authenticated SSE response; close existing connections when rotating a dashboard token. Workflow freshness, application locks, external-order reconciliation and safe trading mode remain application responsibilities.
