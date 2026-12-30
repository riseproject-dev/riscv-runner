---
title: Runbooks
parent: Operations
nav_order: 2
---

# Runbooks

Day-to-day operational tasks for the service.

## Inspecting live state

The scheduler exposes read-only HTML dashboards over the public function URL:

- `/usage` — active jobs and workers grouped by `(entity_id, labels)`. Useful for "is anything currently running".
- `/jobs` (alias `/history`) — paginated job history with status filtering.
- `/workers` — paginated worker history including `failure_info` for failed pods.

Each page has a `.json` variant returning paginated JSON with a GitHub-style `Link` header. Query params: `start`, `end` (`YYYY-MM-DD` or `-Xd`), `page`, `per_page` (default 100).

Each job line in the HTML views renders as `[status][conclusion]  recorded_at  (duration)  labels  pod  link — job_name`. The conclusion bracket and duration are populated from `job_conclusion` / `job_started_at` / `job_completed_at`, which come from the GitHub `workflow_job` payload. `(running 12m)` appears when the job has started but is not yet finished; old rows that pre-date the timing columns omit the duration. The trailing `— job_name` is the workflow step name (e.g. `ubuntu-cpu-riscv64-native`).

## Cleaning up terminated runner pods

Runner pods stay alive for 6 hours after reaching `Succeeded` or `Failed` so their logs and events stay inspectable via `kubectl`. The worker row in PostgreSQL transitions to `completed`/`failed` immediately on phase change, so pool supply accounting stays correct throughout the grace period.

To force cleanup ahead of the grace period:

```sh
kubectl delete pods \
  -l app=rise-riscv-runner \
  --field-selector=status.phase!=Running,status.phase!=Pending,status.phase!=Unknown
```

The scheduler's `DeleteTerminalPods` phase runs the same logic on its own once pods are past `PodDeleteGrace`. The manual command above is for situations where you want the slot freed up sooner.

## Inspecting database state

Use the connection string in Secret Manager (`rise-riscv-runner-postgres-url`). The database only accepts the private network, so run this from a control plane node:

```sh
psql "$(scw secret version access 8c5a2dbd-4dcd-4b81-9c82-e6499dd5d84a revision=latest_enabled raw=true region=fr-par)"
```

Common queries:

```sql
-- Current demand for a label set
SELECT COUNT(*) FROM staging.jobs
WHERE entity_id = :entity_id
  AND job_labels = '["ubuntu-24.04-riscv"]'
  AND status IN ('pending', 'running');

-- Current supply for a label set
SELECT COUNT(*) FROM staging.workers
WHERE entity_id = :entity_id
  AND job_labels = '["ubuntu-24.04-riscv"]'
  AND status IN ('pending', 'running');

-- Single job
SELECT * FROM staging.jobs WHERE job_id = :job_id;

-- Recent failed workers
SELECT pod_name, entity_id, k8s_selector, failure_info
FROM staging.workers
WHERE status = 'failed'
ORDER BY completed_at DESC
LIMIT 10;

-- Workers that never registered with GitHub
SELECT pod_name, entity_name, completed_at
FROM staging.workers
WHERE status = 'failed'
  AND failure_info->>'reason' = 'runner_never_registered'
ORDER BY completed_at DESC
LIMIT 20;

-- Failure-reason histogram for the last day
SELECT failure_info->>'reason' AS reason, COUNT(*)
FROM staging.workers
WHERE status = 'failed'
  AND completed_at > now() - interval '24 hours'
GROUP BY 1;
```

`failure_info->>'reason'` values: `pod_failed` (Kubernetes `Failed` phase), `pod_stuck_pending` (never reached Running), `runner_never_registered` (Running but never appeared in the GitHub API), `runner_idle` (registered with GitHub but stayed idle past the timeout), `node_unreachable` (pod was stranded on a node tainted with `node.kubernetes.io/unreachable`).

Substitute `prod.` for `staging.` when inspecting the production schema.

## Debugging an installation

When a user's jobs stop getting picked up, walk the [installation event log](../architecture/installation-events):

```sh
# The trace secret lives in Secret Manager (rise-riscv-runner-trace-api-secret).
export TRACE_API_SECRET=$(scw secret version access 892d2e8c-8e73-4d55-abdd-df4f87198c01 revision=latest_enabled raw=true region=fr-par)

# By installation_id, if you have it from the user's settings page:
python3 scripts/trace_installation.py --installation-id 12345

# By account login (resolves via `gh api /users` / `/orgs`):
python3 scripts/trace_installation.py --entity-name luhenry

# Starting from a specific job ID (resolves entity via jobs.entity_id):
python3 scripts/trace_installation.py --job-id 56781234
```

The CLI renders a chronological table with rule-based diagnosis hints. Common diagnoses are tabulated in [Installation Event Log § State reconstruction](../architecture/installation-events#state-reconstruction).

## MCP users

A person uses the MCP allocation service by signing in with GitHub from their agent. Signing in is by allowlist: it works only for a GitHub user who has a row in the `tokens` table of the stage (`mcp-prod` or `mcp-staging`, see [MCP schemas](../architecture/database#mcp-schemas)). The row also sets the quota. `mcp` reads the table at each request, so none of this needs a deploy.

Open a database session as in [Inspecting database state](#inspecting-database-state). The statements below are written for prod.

**Allow a user.** The row is keyed by the numeric GitHub ID, which survives a rename of the account. Read it from the login:

```sh
gh api users/<login> --jq .id
```

```sql
INSERT INTO "mcp-prod".tokens (id, github_id, description, max_machines, max_lifetime)
VALUES ('gh-<login>', <id>, '<login>: <who they are and why they have access>', 2, '8 hours');
```

`max_machines` is how many machines the user may hold at once, and `max_lifetime` how long one machine may live. The user then adds the server to their agent and signs in:

```sh
claude mcp add --transport http rise-riscv <MCP_PUBLIC_URL>/mcp
```

In Claude Code, `/mcp` then **Authenticate** opens the GitHub page, followed by a consent page served by `mcp`.

**Change a quota.**

```sql
UPDATE "mcp-prod".tokens SET max_machines = 4 WHERE id = 'gh-<login>';
```

**Remove a user.** Disabling the row takes effect at the user's next request: every agent of the user is refused, signing in again is refused, and the row stays for the history of its machines.

```sql
UPDATE "mcp-prod".tokens SET disabled = true WHERE id = 'gh-<login>';
```

Machines the user already holds keep running until their lease ends. To end them now, see step 5 of [MCP sign-in tokens](secrets#mcp-sign-in-tokens).

**See who is signed in.**

```sql
SELECT t.id, c.name AS agent, g.created_at, g.refresh_expires_at
FROM "mcp-prod".oauth_grants g
JOIN "mcp-prod".tokens t ON t.id = g.token_id
JOIN "mcp-prod".oauth_clients c ON c.id = g.client_id
ORDER BY g.created_at;
```

**A user cannot sign in.** The `mcp` logs say why:

| Log message | Meaning |
|---|---|
| `OAuth sign-in refused` with `known=false` | The GitHub user has no row. Compare `github_id` in the log line with the row |
| `OAuth sign-in refused` with `known=true` | The row is disabled |
| `GitHub sign-in failed` | GitHub refused the code or the client secret. If it happens for every user, check the client secret (see [MCP sign-in client secret](secrets#mcp-sign-in-client-secret)) and the callback URL below |
| no line at all, and GitHub shows "The redirect_uri is not associated with this application" | `<MCP_PUBLIC_URL>/oauth/github/callback` is missing from the **Callback URL** list of [the MCP sign-in App](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-mcp) |
| no line at all, and the agent reports that the server does not support sign-in | `MCP_GITHUB_CLIENT_ID` is empty for that stage, or `MCP_PUBLIC_URL` is not the URL the user added to the agent |

## Changing the public URL of the MCP service

The URL users add to their agent is `MCP_PUBLIC_URL` followed by `/mcp`. The sign-in metadata is built from that variable, and agents refuse metadata that names another URL than the one they connected to. To move the service to a new URL:

1. In [the MCP sign-in App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-mcp), add `<new URL>/oauth/github/callback` to the **Callback URL** list. Keep the old one for now.
2. Set the `MCP_PUBLIC_URL` variable of the environment to the new URL, without a trailing `/mcp`, then deploy `deploy-control-plane.yml`.
3. Tell users to remove the server from their agent, add it again with the new URL, and sign in. Sessions opened on the old URL stop being usable from the agent's side.
4. Remove the old callback URL from the App.

## Changing secrets

The inventory of secrets and the step-by-step procedure to change them are on the [Secrets](secrets) page.

## Build a runner image locally

For experimenting with the runner image without going through CI:

```sh
cd runner/images
docker buildx bake ci-ubuntu-24-04
```

Use `ci-ubuntu-26-04` for the 26.04 image, `mcp-ubuntu-24-04` for the MCP machine image, `OS_VERSION=24.04` with no target for both 24.04 images, or no target at all to build every image. See the [images architecture page](../architecture/images#versions-and-build-args) for how pinned versions are passed in.

Best run on a RISC-V host so no emulation is involved. On x86_64, `binfmt_misc` with QEMU will let the build complete, slowly.

## Rolling out an image update

1. Merge a PR that changes `images/**`. CI builds `/ci/ubuntu-24.04:sha-<sha>` and `/mcp/ubuntu-24.04:sha-<sha>` (and the 26.04 ones) and pushes them.
2. `test-runner` starts that image as an ephemeral runner and `smoke-test` runs a job on it. If either fails, nothing is deployed: check the `test-runner-diag` artifact for the image's logs and `_diag/`.
3. `deploy-staging` retags as `/ci/ubuntu-24.04:staging` (and the MCP image as `/mcp/ubuntu-24.04:staging`), then `kubectl rollout restart daemonset/rise-riscv-runner-device-plugin -n kube-system`. The init container in the daemonset pre-pulls the new image to every node.
4. The `deploy-prod` job waits for an environment-gated approval before retagging as `/ci/ubuntu-24.04:prod`. New runner pods provisioned after that point pull the new image.

A runner pod that is currently running an old image will keep that image for the duration of its job. Image updates are not retroactive.
