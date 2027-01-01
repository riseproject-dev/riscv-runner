---
title: Runbooks
parent: Operations
nav_order: 2
---

# Runbooks

Day-to-day operational tasks for the service.

## Inspecting live state

The [dashboard](../architecture/dashboard) serves read-only pages over its public function URL:

- `/usage`: active CI jobs and workers and MCP machines, grouped by user. Useful for "is anything currently running".
- `/runners`: every RISC-V node, with what it is doing. Nodes with a problem come first.
- `/runners/<node>`: one node, with its current pod, its last 7 days and its last 50 runs.
- `/jobs` (alias `/history`): paginated job history with status filtering.
- `/workers`: paginated worker history including `failure_info` for failed pods.
- `/stats/weekly-usage`: CI usage per week.

Each page has a `.json` variant (`.csv` for the weekly usage). `/jobs.json` and `/workers.json` are paginated, with a GitHub-style `Link` header. Query params: `start`, `end` (`YYYY-MM-DD` or `-Xd`), `page`, `per_page` (default 100).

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

-- MCP allocations refused in the last 30 days (older ones are deleted)
SELECT t.description, m.config, m.finish_reason, COUNT(*), MAX(m.created_at) AS last
FROM "mcp-staging".machines m
JOIN "mcp-staging".tokens t ON t.id = m.token_id
WHERE m.status = 'failed'
  AND m.finish_reason IN ('no_capacity', 'quota_exceeded')
GROUP BY 1, 2, 3
ORDER BY 4 DESC;
```

`failure_info->>'reason'` values: `pod_failed` (Kubernetes `Failed` phase), `pod_stuck_pending` (never reached Running), `runner_never_registered` (Running but never appeared in the GitHub API), `runner_idle` (registered with GitHub but stayed idle past the timeout), `node_unreachable` (pod was stranded on a node tainted with `node.kubernetes.io/unreachable`).

Substitute `prod.` for `staging.`, and `"mcp-prod"` for `"mcp-staging"`, when inspecting the production schemas.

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

A person uses the MCP allocation service by signing in with GitHub from their agent:

```sh
claude mcp add --transport http rise-riscv <MCP_PUBLIC_URL>/mcp
```

In Claude Code, `/mcp` then **Authenticate** opens the GitHub page, followed by a consent page served by `mcp`.

Any GitHub user may sign in. Who may allocate what is one table, `MCPUserConfigs` in [`internal/mcp.go`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/internal/mcp.go). Its entry without a `UserID` applies to every user: today one machine at a time, four hours per machine, on `scaleway/scaleway-em-rv1`. Every other entry grants more to one GitHub user.

**Grant a user more.** Users are named by their numeric GitHub ID, which survives a rename of the account:

```sh
gh api users/<login> --jq .id
```

Add the ID next to the others in [`internal/ci.go`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/internal/ci.go), then an entry for the user above the one of every user:

```go
{
    UserID:      OctocatUserID,
    MaxMachines: 5,
    MaxLifetime: 24 * time.Hour,
    Boards: []NodeSelector{
        {Board: BoardSpacemitK3, Provider: ProviderRISE},
    },
},
```

- `MaxMachines` is how many machines the user may hold at once, and `MaxLifetime` how long one machine may live. A field left out keeps the value of every user.
- `Boards` come on top of those of every user. Each is the node selector of the machines, and is offered to the user as `provider/board`.
- A user has at most one entry.

Merge and deploy. The grant reaches the user's agent at its next request after the deploy, without signing in again. Removing the entry takes the grant back: machines the user already holds keep running until their lease ends.

**Offer a new board.** List its selector in the `Boards` of the users who get it, or of every user. `list_configs` names it `provider/board`.

**Block a user.** This is the one change made in the database, so that it takes effect at the user's next request, without a deploy. Each stage keeps a row per user who signed in, in the `tokens` table of `mcp-prod` or `mcp-staging` (see [MCP schemas](../architecture/database#mcp-schemas)). Open a database session as in [Inspecting database state](#inspecting-database-state), then disable the row. Every agent of the user is refused, and so is signing in again. Do not delete the row: the next sign-in would create a fresh one.

```sql
UPDATE "mcp-prod".tokens SET disabled = true WHERE github_id = <id>;
```

It answers `UPDATE 0` for a user who never signed in. To block one ahead of time, create the row:

```sql
INSERT INTO "mcp-prod".tokens (id, github_id, description, disabled)
VALUES ('gh-<id>', <id>, 'GitHub user <login>', true);
```

Machines the user already holds keep running until their lease ends. To end them now, see step 5 of [MCP sign-in tokens](secrets#mcp-sign-in-tokens).

**See who is signed in.**

```sql
SELECT t.id, t.description, c.name AS agent, g.created_at, g.refresh_expires_at
FROM "mcp-prod".oauth_grants g
JOIN "mcp-prod".tokens t ON t.id = g.token_id
JOIN "mcp-prod".oauth_clients c ON c.id = g.client_id
ORDER BY g.created_at;
```

**A user cannot sign in.** The `mcp` logs say why:

| Log message | Meaning |
|---|---|
| `OAuth sign-in refused` | The user's row is disabled |
| `GitHub sign-in failed` | GitHub refused the code or the client secret. If it happens for every user, check the client secret (see [MCP sign-in client secret](secrets#mcp-sign-in-client-secret)) and the callback URL below |
| no line at all, and GitHub shows "The redirect_uri is not associated with this application" | `<MCP_PUBLIC_URL>/oauth/github/callback` is missing from the **Callback URL** list of [the MCP sign-in App](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-mcp) |
| no line at all, and the agent reports that it cannot find how to sign in | `MCP_PUBLIC_URL` is not the URL the user added to the agent |
| the agent reports `invalid_redirect_uri` when registering | The agent's callback is neither on loopback nor in `oauthRedirectURIs` ([`cmd/mcp/oauth.go`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/cmd/mcp/oauth.go)) |

**A workflow cannot get a token.** The `error_description` of the answer, shown in the workflow log, and the `Workflow token refused` line of the `mcp` logs say why. A workflow that sends its OIDC token as the bearer of `/mcp` gets a 401 with the same reasons, logged as `Workflow assertion rejected`. For such a workflow, uninstalling the App takes effect within five minutes:

| Reason | Meaning |
|---|---|
| `not a valid GitHub Actions token for audience ...` | The job lacks `id-token: write`, or it requested the token for another audience than `<MCP_PUBLIC_URL>/mcp` |
| `the GitHub App is not installed on <repository>` | [The MCP sign-in App](https://github.com/apps/rise-risc-v-runners-mcp) is not installed on the account that owns the repository, or is suspended |
| `this account may not use the service` | The row of the account is disabled |
| `could not reach GitHub` (status 503), with `Workflow identification failed` in the logs | GitHub did not answer, or refused the App's private key (see [MCP sign-in private key](secrets#mcp-sign-in-private-key)) |

An organization is granted boards or quota like a user: an entry of `MCPUserConfigs` with the organization's ID as `UserID` (`gh api orgs/<name> --jq .id`). Blocking one is the same `UPDATE`.

**A user does not see a config.** `list_configs` only returns the boards of every user and those of the user's own entry. An `allocate` of any other answers `unknown_config`. Check the `UserID` of the entry against the `token_id` of the user's `OAuth consent given` log lines, which is `gh-` followed by their ID, and check that the grant has been deployed to that stage.

## Changing the public URL of the MCP service

The URL users add to their agent is `MCP_PUBLIC_URL` followed by `/mcp`. The sign-in metadata is built from that variable, and agents refuse metadata that names another URL than the one they connected to. To move the service to a new URL:

1. In [the MCP sign-in App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-mcp), add `<new URL>/oauth/github/callback` to the **Callback URL** list. Keep the old one for now.
2. Set the `MCP_PUBLIC_URL` variable of the environment to the new URL, without a trailing `/mcp`, then deploy `deploy-control-plane.yml`.
3. Tell users to remove the server from their agent, add it again with the new URL, and sign in. Sessions opened on the old URL stop being usable from the agent's side.
4. Remove the old callback URL from the App.

## Rebuilding the jumpbox VM

The jumpbox VM runs two containers: `jumpbox`, which serves SSH for both stages on ports 2022 and 2222, and `wsbridge`, which serves the same connections over a WebSocket on port 443. [`cloud-init.yaml`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/jumpbox/cloud-init.yaml) installs both on first boot. Nothing on the VM has to be backed up: the host key is in Secret Manager, and the TLS certificate is issued again by the bridge.

A new VM gets a new DNS name, because Scaleway derives it from the instance ID. Agents and MCP pods are given that name at allocation, so machines allocated before the rebuild lose their connection for good.

1. Create the security group, the server and its API key with steps 3 to 7 of the [jumpbox deployment guide](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/jumpbox/README.md#first-deployment). The security group has to accept inbound TCP on 22, 2022, 2222 and 443, from `0.0.0.0/0` and `::/0`.

2. Get the ID and the address of the new server. The DNS name is the ID followed by `.pub.instances.scw.cloud`:

   ```bash
   scw instance server list zone=fr-par-2 name=riscv-runner-jumpbox -o json | jq -r '.[0] | .id, .public_ip.address'
   ```

3. Set `MCPJumpboxHost` in `control-plane/internal/mcp.go` to the new DNS name, and replace the old instance ID in the `user-data set` command of the [Secrets](secrets#scaleway-api-key-of-the-jumpbox) page. Merge, then deploy `deploy-control-plane.yml` to staging and prod. `mcp` hands the new name to agents, and the `wsbridge` image only requests a certificate for that name.

4. Set the address of the new VM, for the commands below and for the Secrets page:

   ```bash
   JUMPBOX=$(scw instance server list zone=fr-par-2 name=riscv-runner-jumpbox -o json | jq -r '.[0].public_ip.address'); echo $JUMPBOX
   ```

   Check that both services run. Each command must print `active`:

   ```bash
   ssh root@$JUMPBOX systemctl is-active jumpbox
   ```

   ```bash
   ssh root@$JUMPBOX systemctl is-active wsbridge
   ```

   `wsbridge` runs the image that was deployed in step 3. The VM pulls a new image once a day. To pull it now:

   ```bash
   ssh root@$JUMPBOX podman auto-update
   ```

5. Issue the TLS certificate and check it, as described in [TLS certificate of the WebSocket bridge](secrets#tls-certificate-of-the-websocket-bridge).

6. Check both SSH ports answer with the host key that `MCP_JB_HOST_KEYS` pins:

   ```bash
   ssh-keyscan -t rsa -p 2022 $JUMPBOX 2>/dev/null | ssh-keygen -lf -
   ```

   ```bash
   ssh-keyscan -t rsa -p 2222 $JUMPBOX 2>/dev/null | ssh-keygen -lf -
   ```

7. Allocate a machine on staging and connect to it, once with `ssh_config` and once with `ssh_config_websocket`.

8. Delete the old server and its security group, and the old API key of the jumpbox application.

### Opening a port on the existing VM

The firewall of the VM is its Scaleway security group, not a service on the VM. cloud-init does not manage it. To open a port, here 443, on the existing group:

```bash
sg=$(scw instance security-group list name=riscv-runner-jumpbox project-id=03a2e06e-e7c1-45a6-9f05-775d813c2e28 zone=fr-par-2 -o json | jq -r '.[0].id'); echo $sg
```

The command must print an ID, not `null`. Then add one rule for IPv4 and one for IPv6:

```bash
for range in 0.0.0.0/0 ::/0; do scw instance security-group create-rule security-group-id=$sg zone=fr-par-2 protocol=TCP direction=inbound action=accept ip-range=$range dest-port-from=443 dest-port-to=443; done
```

The rules apply at once. List them to check:

```bash
scw instance security-group list-rules security-group-id=$sg zone=fr-par-2
```

### Adding the WebSocket bridge to a VM created before it existed

cloud-init runs only on first boot, so a VM created from an older `cloud-init.yaml` has no `wsbridge` service.

1. Open port 443, as above.
2. Copy the `wsbridge.container` block of `cloud-init.yaml` to `/etc/containers/systemd/wsbridge.container` on the VM.
3. Start it. The second command must print `active`:

   ```bash
   ssh root@$JUMPBOX 'systemctl daemon-reload && systemctl start wsbridge'
   ```

   ```bash
   ssh root@$JUMPBOX systemctl is-active wsbridge
   ```

4. Issue the TLS certificate and check it, as described in [TLS certificate of the WebSocket bridge](secrets#tls-certificate-of-the-websocket-bridge).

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
