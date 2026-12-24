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

Use the `POSTGRES_URL` secret's connection string:

```sh
psql "$POSTGRES_URL"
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
# By installation_id, if you have it from the user's settings page:
TRACE_API_SECRET=... python3 scripts/trace_installation.py --installation-id 12345

# By account login (resolves via `gh api /users` / `/orgs`):
TRACE_API_SECRET=... python3 scripts/trace_installation.py --entity-name luhenry

# Starting from a specific job ID (resolves entity via jobs.entity_id):
TRACE_API_SECRET=... python3 scripts/trace_installation.py --job-id 56781234
```

The CLI renders a chronological table with rule-based diagnosis hints. Common diagnoses are tabulated in [Installation Event Log § State reconstruction](../architecture/installation-events#state-reconstruction).

## Required secrets

Deploys read their secrets from GitHub organization secrets (`riseproject-dev`, visible to `riscv-runner` only). GitHub secrets cannot be read back, so Scaleway Secret Manager (project `RISE - RISC-V Runners`, `fr-par`) keeps a readable copy of each one. Both copies must always hold the same value. [Rotating secrets](#rotating-secrets) updates both.

| GitHub org secret | Secret Manager copy (ID) | Used by |
|---|---|---|
| `RISCV_RUNNER_GHAPP_WEBHOOK_SECRET` | `rise-riscv-runner-ghapp-webhook-secret` (`f1999934-97fe-4545-9564-e4cda3149627`) | `ghfe` |
| `RISCV_RUNNER_GHAPP_ORG_PRIVATE_KEY` | `rise-riscv-runner-ghapp-org-private-key` (`a535d471-0ffd-4c6b-9543-838d9f199496`) | `ghfe`, `scheduler` |
| `RISCV_RUNNER_GHAPP_PERSONAL_PRIVATE_KEY` | `rise-riscv-runner-ghapp-personal-private-key` (`8d918f43-78e0-4aca-a1dd-2b566257bd5e`) | `ghfe`, `scheduler` |
| `RISCV_RUNNER_POSTGRES_URL` | `rise-riscv-runner-postgres-url` (`8c5a2dbd-4dcd-4b81-9c82-e6499dd5d84a`) | `ghfe`, `scheduler`, `mcp` |
| `RISCV_RUNNER_TRACE_API_SECRET` | `rise-riscv-runner-trace-api-secret` (`892d2e8c-8e73-4d55-abdd-df4f87198c01`) | `ghfe`, `trace_installation.py` |
| `RISCV_RUNNER_SCW_SECRET_KEY` | `rise-riscv-runner-scw-api-key` (`8e2b3847-2788-4d2d-9c63-7435f09e2249`), as `{"<access key>": "<secret key>"}` | `serverless deploy` |
| `RISCV_RUNNER_STAGING_K8S_KUBECONFIG_GH_APP` | `rise-riscv-runner-kubeconfig-staging-gh-app` (`2aad52ac-1e47-43c5-b18d-72bf700e37d5`) | staging `scheduler`, `mcp` |
| `RISCV_RUNNER_PROD_K8S_KUBECONFIG_GH_APP` | `rise-riscv-runner-kubeconfig-gh-app` (`04c93d80-9ae9-4269-a089-f471dc88e5a5`) | prod `scheduler`, `mcp` |
| `RISCV_RUNNER_STAGING_K8S_KUBECONFIG_GH_DEPLOY` | `rise-riscv-runner-kubeconfig-staging-gh-deploy` (`a8b0d918-39fa-4c1a-827c-2849ac4d43e1`) | staging device-plugin deploy |
| `RISCV_RUNNER_PROD_K8S_KUBECONFIG_GH_DEPLOY` | `rise-riscv-runner-kubeconfig-gh-deploy` (`a37829b7-3482-4615-86a2-745c8d740aab`) | prod device-plugin deploy |
| `RISCV_RUNNER_STAGING_MCP_JB_TOKEN_SHA256` | SHA-256 of `rise-riscv-runner-jumpbox-staging-mcp-token` (`f9996b47-e44c-44a5-a5b4-0a502bbb5d69`) | staging `mcp` |
| `RISCV_RUNNER_PROD_MCP_JB_TOKEN_SHA256` | SHA-256 of `rise-riscv-runner-jumpbox-prod-mcp-token` (`219fd116-ffce-45e3-8f07-717b7bd3d536`) | prod `mcp` |

`ghfe` and `mcp` accept several values for the webhook secret, the trace secret and the jumpbox token hash, one per line. During a rotation these GitHub secrets hold the old and the new value.

These live outside GitHub:

| Secret | Where | Used by |
|---|---|---|
| Jumpbox tokens | Secret Manager (IDs above) | the jumpbox VM, read when its service starts |
| Jumpbox SSH host key | Secret Manager `rise-riscv-runner-jumpbox-host-keys` (`16c1de7a-eaa6-4384-a27d-e320a8e69890`); its public half is the `MCP_JB_HOST_KEYS` variable of the `staging` and `prod` environments | the jumpbox VM; MCP pods pin the public half |
| Jumpbox Scaleway API key (IAM application `rise-riscv-runner-jumpbox`) | user-data `scw-secret-key` of the `riscv-runner-jumpbox` VM | the jumpbox VM, to read its secrets |
| MCP agent tokens | Secret Manager `rise-riscv-runner-mcp-staging-agent-token` (`7dc69ac0-6e10-41ae-832d-d64e14c617be`) and `rise-riscv-runner-mcp-prod-agent-token` (`78db1d44-c777-4c7f-9b58-bd741134abd8`); their SHA-256 in the `tokens` table of `mcp-staging` and `mcp-prod` | MCP agents |

These stay as plain GitHub Actions secrets:

| Secret | Used by | Purpose |
|---|---|---|
| `RISEPROJECT_GHA_TESTING_APP_CLIENT_ID`, `RISEPROJECT_GHA_TESTING_APP_PRIVATE_KEY` | `deploy-runner.yml` (`test-runner`) | GitHub App with `administration: write` on this repository, to register the smoke-test runner |
| `RISCV_RUNNER_SAMPLE_ACCESS_TOKEN`, `RISCV_RUNNER_SAMPLE_STAGING_ACCESS_TOKEN` | both deploy workflows | PATs for triggering the sample workflow after a prod or staging deploy |

## Rotating secrets

Do this when any secret leaks. Rotate **all of them**, in one go, in the order below. Plan for about an hour.

The service stays up: step 5 adds each new value next to the old one, and both work until step 8 removes the old one. Two things do break:

- MCP machines that are running when the jumpbox restarts (step 7) lose their tunnel for good, because the jumpbox host key changes. Their users must allocate new ones.
- Run steps 5 and 6 without a break. If the jumpbox restarts on its own in between, it would present a token that `mcp` does not accept yet.

Rules:

- Use **one terminal** for every step. The commands keep their state in shell variables and in a private folder in `/dev/shm`.
- Copy each block as a whole, paste it, and press Enter.
- No command prints a secret. If one ever does, stop and treat that secret as leaked too.
- If a command prints an error, or a check prints `FAIL`, **stop**. Do not go on to the next step.

You need `bash`, `scw`, `gh`, `jq`, `openssl`, `curl`, `kubectl`, `python3` and `ssh-keygen`, a `scw` profile for the project, `gh` logged in as an owner of `riseproject-dev`, and SSH as root to both control planes and to the jumpbox. Run every block on a machine nobody else is logged in to: a few commands pass secrets on their command line.

### 1. Stop the spread

1. Cancel workflow runs that could print the secret again, and do not approve pending prod jobs.
2. Delete the copy you can reach, for example a run's logs:

   ```sh
   gh api -X DELETE repos/riseproject-dev/riscv-runner/actions/runs/<run id>/logs
   ```

   Assume it was already read.
3. If a workflow printed it, fix the workflow on `main` first.

### 2. Prepare the terminal

Start `bash`:

```sh
bash
```

Paste this block. It creates the private folder and the commands used in the next steps:

```bash
umask 077
T=$(mktemp -d -p /dev/shm) && mkdir "$T/old" "$T/new" && echo "private folder: $T"
STAMP=$(date -u +%Y%m%d%H%M)
TODAY=$(date -u +%Y%m%d)
ORG=riseproject-dev
REPO=riseproject-dev/riscv-runner
PROJECT=03a2e06e-e7c1-45a6-9f05-775d813c2e28
DB_ID=218abfc6-35d1-4f57-a3f4-77b90562ba43
DB_HOST=172.16.16.38
JUMPBOX_ID=347b1616-6284-463c-a350-d4525a71a792
CI_APP=6181e0c1-45c5-4a94-8fe4-389deabd5b58
JB_APP=95bcc7ee-faff-4a00-bfef-8a4f59630dce
ORG_APP_ID=2167633
PERSONAL_APP_ID=3131217
GHFE_staging=https://riseriscvrunnerappst73ndwr0w-ghfe.functions.fnc.fr-par.scw.cloud
GHFE_prod=https://riseriscvrunnerappqdvknz9s-ghfe.functions.fnc.fr-par.scw.cloud
MCP_staging=https://riseriscvrunnerappst73ndwr0w-mcp.functions.fnc.fr-par.scw.cloud
MCP_prod=https://riseriscvrunnerappqdvknz9s-mcp.functions.fnc.fr-par.scw.cloud
JB_PORT_staging=2222
JB_PORT_prod=2022

declare -A SM=(
  [webhook]=f1999934-97fe-4545-9564-e4cda3149627
  [trace]=892d2e8c-8e73-4d55-abdd-df4f87198c01
  [org-key]=a535d471-0ffd-4c6b-9543-838d9f199496
  [personal-key]=8d918f43-78e0-4aca-a1dd-2b566257bd5e
  [pg-url]=8c5a2dbd-4dcd-4b81-9c82-e6499dd5d84a
  [ci-scw]=8e2b3847-2788-4d2d-9c63-7435f09e2249
  [jb-token-staging]=f9996b47-e44c-44a5-a5b4-0a502bbb5d69
  [jb-token-prod]=219fd116-ffce-45e3-8f07-717b7bd3d536
  [host-keys]=16c1de7a-eaa6-4384-a27d-e320a8e69890
  [kube-staging-gh-app]=2aad52ac-1e47-43c5-b18d-72bf700e37d5
  [kube-staging-gh-deploy]=a8b0d918-39fa-4c1a-827c-2849ac4d43e1
  [kube-prod-gh-app]=04c93d80-9ae9-4269-a089-f471dc88e5a5
  [kube-prod-gh-deploy]=a37829b7-3482-4615-86a2-745c8d740aab
  [agent-token-staging]=7dc69ac0-6e10-41ae-832d-d64e14c617be
  [agent-token-prod]=78db1d44-c777-4c7f-9b58-bd741134abd8
)
KUBE_BINDINGS="gh-app-edit-binding:gh-app gh-app-node-reader-binding:gh-app gh-deploy-cluster-admin-binding:gh-deploy"

ip_of() { scw instance server list zone=fr-par-2 name="$1" -o json | jq -er --arg n "$1" '.[] | select(.name == $n) | .public_ip.address'; }
CP_staging=$(ip_of riscv-runner-control-plane-staging-0)
CP_prod=$(ip_of riscv-runner-control-plane-0)
JUMPBOX=$(ip_of riscv-runner-jumpbox)
echo "staging control plane $CP_staging, prod control plane $CP_prod, jumpbox $JUMPBOX"

# Secret Manager: read the current value into a file, or store a file as the new value.
sm_get() { scw secret version access "${SM[$1]}" revision=latest_enabled region=fr-par -o json | jq -er .data | base64 -d > "$2"; }
sm_put() { scw secret version create "${SM[$1]}" data=@"$2" disable-previous=true region=fr-par -o json | jq -r --arg n "$1" '"\($n): stored revision \(.revision)"'; }
# GitHub org secret, from a file.
gh_put() { gh secret set "$1" --org "$ORG" --visibility selected --repos riscv-runner < "$2" && echo "$1: set"; }
two() { printf '%s\n%s\n' "$(cat "$1")" "$(cat "$2")"; }
sha() { printf '%s' "$(cat "$1")" | sha256sum | cut -d' ' -f1; }
new_pw() { printf '%s-Aa1' "$(openssl rand -hex 24)"; }

# Checks.
check() { if [ "$2" = "$3" ]; then echo "OK    $1"; else echo "FAIL  $1: got '$2', want '$3'"; fi; }
refused() { check "$1 refused" "$2" 401; }
accepted() { if [ "$2" != 401 ] && [ "$2" != 000 ]; then echo "OK    $1 accepted ($2)"; else echo "FAIL  $1: got $2"; fi; }
code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
bearer() { printf 'Authorization: Bearer %s\n' "$(cat "$1")"; }
hook_code() { local body='{"zen":"rotation check"}' sig; sig=$(printf '%s' "$body" | openssl dgst -sha256 -hmac "$(cat "$2")" -r | cut -d' ' -f1); code -X POST -H 'X-Github-Event: ping' -H "X-Hub-Signature-256: sha256=$sig" -H "X-GitHub-Hook-Installation-Target-Id: $ORG_APP_ID" --data "$body" "$1/"; }
trace_code() { bearer "$2" | code -H @- "$1/trace/entity/1"; }
lookup_code() { bearer "$2" | code -H @- -X POST -H 'Content-Type: application/json' --data '{"fingerprints":["SHA256:rotation-check"]}' "$1/jb/v1/lookup"; }
agent_code() { bearer "$2" | code -H @- -X POST -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' --data '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"rotation-check","version":"0"}}}' "$1/mcp"; }
b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
app_code() { local now h p s; now=$(date +%s); h=$(printf '{"alg":"RS256","typ":"JWT"}' | b64url); p=$(printf '{"iat":%d,"exp":%d,"iss":"%s"}' $((now - 60)) $((now + 300)) "$2" | b64url); s=$(printf '%s.%s' "$h" "$p" | openssl dgst -sha256 -sign "$1" | b64url); printf 'Authorization: Bearer %s.%s.%s\n' "$h" "$p" "$s" | code -H @- -H 'Accept: application/vnd.github+json' https://api.github.com/app; }
can_i() { kubectl --kubeconfig "$1" auth can-i "${@:2}" 2>/dev/null; }

# PostgreSQL, run from the prod control plane (the database only accepts the private network).
# The password goes through stdin, so it never shows in a process list.
pg_as() { { cat "$2"; echo; cat; } | ssh root@"$CP_prod" "read -r PGPASSWORD; export PGPASSWORD; psql 'host=$DB_HOST port=5432 dbname=rdb user=$1 sslmode=require' -X -q -At -v ON_ERROR_STOP=1"; }
pg_admin_login() { new_pw > "$T/admin.pw" && scw rdb user update instance-id=$DB_ID name=riscv-runner-admin password="$(cat "$T/admin.pw")" >/dev/null && scw rdb instance wait $DB_ID >/dev/null && echo "riscv-runner-admin: password reset"; }
pg_url_user() { python3 -I -c 'import sys, urllib.parse as u; print(u.urlsplit(open(sys.argv[1]).read().strip()).username)' "$1"; }
pg_url_pw() { python3 -I -c 'import sys, urllib.parse as u; sys.stdout.write(u.unquote(u.urlsplit(open(sys.argv[1]).read().strip()).password))' "$1"; }
pg_url_with() { python3 -I -c 'import sys, urllib.parse as u; p = u.urlsplit(open(sys.argv[1]).read().strip()); host = p.netloc.rsplit("@", 1)[1]; pw = u.quote(open(sys.argv[3]).read().strip(), safe=""); sys.stdout.write(u.urlunsplit(p._replace(netloc=u.quote(sys.argv[2], safe="") + ":" + pw + "@" + host)))' "$1" "$2" "$3"; }

# Re-run the deploy job of the last successful control-plane deploy: no rebuild, current secrets.
RUN=$(gh run list --repo $REPO --workflow deploy-control-plane.yml --branch main --status success --limit 1 --json databaseId -q '.[0].databaseId')
gh run view $RUN --repo $REPO --json createdAt,displayTitle -q '"last successful deploy: \(.createdAt)  \(.displayTitle)"'
deploy() { gh run rerun $RUN --repo $REPO --job "$(gh run view $RUN --repo $REPO --json jobs -q ".jobs[] | select(.name == \"deploy to $1\") | .databaseId")" && sleep 15 && gh run watch $RUN --repo $REPO --exit-status; }
```

Check the last line it printed. That run must come after the switch to GitHub organization secrets, and must be less than 30 days old (GitHub refuses to re-run older ones). If it is not, run `gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main` once, wait for it to succeed, then paste the block again.

### 3. One-time setup

Skip this step if `riscv-runner-admin` already exists:

```bash
scw rdb user list instance-id=$DB_ID -o json | jq -r '.[].name'
```

The database gets one user per rotation (`app-<UTC date>`). Those users own nothing: their rights come from the `app_owner` role, which owns every table. `riscv-runner-admin` hands out that role. Its password is reset each time it is used and stored nowhere.

1. Install the PostgreSQL client on the prod control plane:

   ```bash
   ssh root@$CP_prod 'apt-get update -q >/dev/null && apt-get install -y -q postgresql-client >/dev/null && psql --version'
   ```

2. Create `riscv-runner-admin` and check that it can create roles:

   ```bash
   new_pw > "$T/admin.pw"
   scw rdb user create instance-id=$DB_ID name=riscv-runner-admin password="$(cat "$T/admin.pw")" is-admin=true >/dev/null
   scw rdb instance wait $DB_ID >/dev/null
   check "riscv-runner-admin can create roles" "$(pg_as riscv-runner-admin "$T/admin.pw" <<< 'SELECT rolcreaterole FROM pg_roles WHERE rolname = current_user;')" t
   ```

3. Create `app_owner` and give it every table:

   ```bash
   sm_get pg-url "$T/old/pg-url"
   pg_url_pw "$T/old/pg-url" > "$T/old/pg.pw"
   OLD_PG_USER=$(pg_url_user "$T/old/pg-url"); echo "current database user: $OLD_PG_USER"
   pg_as riscv-runner-admin "$T/admin.pw" <<EOF
   CREATE ROLE app_owner NOLOGIN;
   GRANT app_owner TO "$OLD_PG_USER";
   EOF
   pg_as "$OLD_PG_USER" "$T/old/pg.pw" <<< 'REASSIGN OWNED BY CURRENT_USER TO app_owner;'
   check "everything belongs to app_owner" "$(pg_as riscv-runner-admin "$T/admin.pw" <<'EOF'
   SELECT n.nspname || '.' || c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE n.nspname IN ('prod', 'staging', 'mcp-prod', 'mcp-staging') AND c.relowner <> 'app_owner'::regrole
   UNION ALL
   SELECT nspname FROM pg_namespace
   WHERE nspname IN ('prod', 'staging', 'mcp-prod', 'mcp-staging') AND nspowner <> 'app_owner'::regrole;
   EOF
   )" ""
   ```

   From now on, apply DDL changes after `SET ROLE app_owner;`, so new tables belong to `app_owner` too.

### 4. Save the old values

```bash
for s in webhook trace org-key personal-key pg-url jb-token-staging jb-token-prod kube-staging-gh-app kube-staging-gh-deploy kube-prod-gh-app kube-prod-gh-deploy agent-token-staging agent-token-prod; do
  sm_get $s "$T/old/$s" && echo "saved $s"
done
pg_url_pw "$T/old/pg-url" > "$T/old/pg.pw"
OLD_PG_USER=$(pg_url_user "$T/old/pg-url"); echo "old database user: $OLD_PG_USER"
for env in staging prod; do gh variable get MCP_JB_HOST_KEYS --env $env --repo $REPO > "$T/old/host-keys-$env.pub" && echo "saved $env host key"; done
OLD_CI_KEYS=$(scw iam api-key list bearer-id=$CI_APP -o json | jq -r '[.[].access_key] | join(" ")'); echo "old CI Scaleway keys: $OLD_CI_KEYS"
OLD_JB_KEYS=$(scw iam api-key list bearer-id=$JB_APP -o json | jq -r '[.[].access_key] | join(" ")'); echo "old jumpbox Scaleway keys: $OLD_JB_KEYS"
```

You should see 13 `saved` lines, two `saved ... host key` lines, and the database user and Scaleway keys.

### 5. Create the new values

Each block creates a new value and stores it. The old value keeps working.

**a. Webhook secret and trace secret.** The GitHub secret gets the old and new value; Secret Manager gets the new one:

```bash
for s in webhook trace; do
  openssl rand -hex 32 | tr -d '\n' > "$T/new/$s"
  two "$T/old/$s" "$T/new/$s" > "$T/both-$s"
  sm_put $s "$T/new/$s"
done
gh_put RISCV_RUNNER_GHAPP_WEBHOOK_SECRET "$T/both-webhook"
gh_put RISCV_RUNNER_TRACE_API_SECRET "$T/both-trace"
```

**b. Jumpbox tokens.** The GitHub secret gets the hashes of the old and new token:

```bash
for env in staging prod; do
  printf 'riscv_runner_jb_%s' "$(openssl rand -hex 32)" > "$T/new/jb-token-$env"
  printf '%s\n%s\n' "$(sha "$T/old/jb-token-$env")" "$(sha "$T/new/jb-token-$env")" > "$T/both-jb-$env"
  gh_put RISCV_RUNNER_${env^^}_MCP_JB_TOKEN_SHA256 "$T/both-jb-$env"
  sm_put jb-token-$env "$T/new/jb-token-$env"
done
```

**c. Jumpbox host key.** MCP pods created from now on trust the old and the new key:

```bash
ssh-keygen -q -t rsa -b 4096 -m PEM -N '' -C '' -f "$T/new/host-key"
sm_put host-keys "$T/new/host-key"
for env in staging prod; do
  two "$T/old/host-keys-$env.pub" "$T/new/host-key.pub" | gh variable set MCP_JB_HOST_KEYS --env $env --repo $REPO && echo "$env MCP_JB_HOST_KEYS: old and new"
done
```

**d. Jumpbox Scaleway key.** Scaleway accepts both keys until step 8:

```bash
scw iam api-key create application-id=$JB_APP default-project-id=$PROJECT description=riscv-runner-jumpbox-$STAMP -o json > "$T/new/jb-scw.json"
jq -j .secret_key "$T/new/jb-scw.json" > "$T/new/jb-scw"
scw instance user-data set server-id=$JUMPBOX_ID key=scw-secret-key content=@"$T/new/jb-scw" zone=fr-par-2 >/dev/null && echo "jumpbox Scaleway key: set"
```

**e. CI Scaleway key.** Scaleway accepts both keys until step 8:

```bash
scw iam api-key create application-id=$CI_APP default-project-id=$PROJECT description=riscv-runner-ci-$STAMP -o json > "$T/new/ci-scw.json"
jq -j .secret_key "$T/new/ci-scw.json" > "$T/new/ci-scw"
jq -c '{(.access_key): .secret_key}' "$T/new/ci-scw.json" > "$T/new/ci-scw-sm"
gh_put RISCV_RUNNER_SCW_SECRET_KEY "$T/new/ci-scw"
sm_put ci-scw "$T/new/ci-scw-sm"
```

**f. GitHub App private keys.** GitHub accepts every key listed on an App, so the old and new keys both work.

1. Open [the org App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners). Scroll to **Private keys**, click **Generate a private key**. Your browser downloads a `.pem` file.
2. Open [the personal App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-personal) and do the same.
3. Move both files into the private folder and store them. On WSL, set `DL=/mnt/c/Users/<your Windows user>/Downloads` instead of `~/Downloads`:

   ```bash
   DL=~/Downloads
   mv "$(ls -t "$DL"/rise-risc-v-runners.20*.private-key.pem | head -1)" "$T/new/org-key"
   mv "$(ls -t "$DL"/rise-risc-v-runners-personal.20*.private-key.pem | head -1)" "$T/new/personal-key"
   check "new org App key works" "$(app_code "$T/new/org-key" $ORG_APP_ID)" 200
   check "new personal App key works" "$(app_code "$T/new/personal-key" $PERSONAL_APP_ID)" 200
   ```

4. If both checks print `OK`, store them:

   ```bash
   gh_put RISCV_RUNNER_GHAPP_ORG_PRIVATE_KEY "$T/new/org-key"; sm_put org-key "$T/new/org-key"
   gh_put RISCV_RUNNER_GHAPP_PERSONAL_PRIVATE_KEY "$T/new/personal-key"; sm_put personal-key "$T/new/personal-key"
   ```

**g. Kubeconfigs.** Kubernetes cannot revoke a client certificate, so each rotation issues certificates for new user names (`gh-app-<STAMP>`, `gh-deploy-<STAMP>`) and adds them to the RBAC bindings next to the old ones:

```bash
for env in staging prod; do
  cp=CP_$env; cp=${!cp}
  for role in gh-app gh-deploy; do
    f="$T/new/kube-$env-$role"
    ssh root@$cp "kubeadm kubeconfig user --client-name=$role-$STAMP" 2>/dev/null > "$f"
    kubectl --kubeconfig "$f" config set-cluster "$(kubectl --kubeconfig "$f" config view -o jsonpath='{.clusters[0].name}')" --server="https://$cp:6443" >/dev/null
  done
  for b in $KUBE_BINDINGS; do
    ssh root@$cp "kubectl --kubeconfig /etc/kubernetes/admin.conf patch clusterrolebinding ${b%%:*} --type=json -p '[{\"op\":\"add\",\"path\":\"/subjects/-\",\"value\":{\"apiGroup\":\"rbac.authorization.k8s.io\",\"kind\":\"User\",\"name\":\"${b#*:}-$STAMP\"}}]'" >/dev/null && echo "$env: added ${b#*:}-$STAMP to ${b%%:*}"
  done
  check "$env new gh-app can create pods" "$(can_i "$T/new/kube-$env-gh-app" create pods)" yes
  check "$env new gh-app can list nodes" "$(can_i "$T/new/kube-$env-gh-app" list nodes)" yes
  check "$env new gh-deploy is cluster-admin" "$(can_i "$T/new/kube-$env-gh-deploy" '*' '*')" yes
done
```

If all six checks print `OK`, store them:

```bash
for env in staging prod; do
  for role in gh-app gh-deploy; do
    r=${role^^}; r=${r//-/_}
    gh_put RISCV_RUNNER_${env^^}_K8S_KUBECONFIG_$r "$T/new/kube-$env-$role"
    sm_put kube-$env-$role "$T/new/kube-$env-$role"
  done
done
```

**h. PostgreSQL.** A new user, `app-<today>`, works next to the old one. Only one rotation per day is possible: the name is taken after that.

```bash
NEW_PG_USER=app-$TODAY
new_pw > "$T/new/pg.pw"
scw rdb user create instance-id=$DB_ID name=$NEW_PG_USER password="$(cat "$T/new/pg.pw")" is-admin=false >/dev/null && echo "created $NEW_PG_USER"
scw rdb privilege set instance-id=$DB_ID database-name=rdb user-name=$NEW_PG_USER permission=all >/dev/null
pg_admin_login
pg_as riscv-runner-admin "$T/admin.pw" <<< "GRANT app_owner TO \"$NEW_PG_USER\";"
check "$NEW_PG_USER can use every table" "$(pg_as $NEW_PG_USER "$T/new/pg.pw" <<'EOF'
SELECT count(*) > 0 AND bool_and(has_schema_privilege(n.oid, 'USAGE') AND has_table_privilege(c.oid, 'SELECT, INSERT, UPDATE, DELETE'))
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname IN ('prod', 'staging', 'mcp-prod', 'mcp-staging') AND c.relkind = 'r';
EOF
)" t
```

If the check prints `OK`, store the new URL:

```bash
pg_url_with "$T/old/pg-url" $NEW_PG_USER "$T/new/pg.pw" > "$T/new/pg-url"
gh_put RISCV_RUNNER_POSTGRES_URL "$T/new/pg-url"
sm_put pg-url "$T/new/pg-url"
```

**i. MCP agent tokens.** The `tokens` table gets a row for the new token, with the same limits as the old one:

```bash
for env in staging prod; do
  openssl rand -hex 32 | tr -d '\n' > "$T/new/agent-token-$env"
  check "$env agent token added" "$(pg_as $NEW_PG_USER "$T/new/pg.pw" <<EOF
INSERT INTO "mcp-$env".tokens (id, token_hash, description, max_machines, max_lifetime)
SELECT 'agent-$STAMP', sha256(convert_to('$(cat "$T/new/agent-token-$env")', 'UTF8')), description, max_machines, max_lifetime
FROM "mcp-$env".tokens WHERE token_hash = sha256(convert_to('$(cat "$T/old/agent-token-$env")', 'UTF8'))
RETURNING id;
EOF
)" agent-$STAMP
  sm_put agent-token-$env "$T/new/agent-token-$env"
done
```

Give the new tokens to the agents that use them before step 8. Each one reads its token from Secret Manager (`rise-riscv-runner-mcp-<stage>-agent-token`).

### 6. Deploy with the old and new values

```bash
deploy staging
```

When it finishes, check that staging accepts both values:

```bash
for v in old new; do
  accepted "staging webhook ($v)" "$(hook_code $GHFE_staging "$T/$v/webhook")"
  accepted "staging trace ($v)" "$(trace_code $GHFE_staging "$T/$v/trace")"
  accepted "staging jumpbox token ($v)" "$(lookup_code $MCP_staging "$T/$v/jb-token-staging")"
  accepted "staging agent token ($v)" "$(agent_code $MCP_staging "$T/$v/agent-token-staging")"
done
```

If all eight print `OK`, deploy prod. The command waits for your approval: open the run in the Actions tab, click **Review deployments**, tick **prod**, then **Approve and deploy**.

```bash
deploy prod
```

Then the same checks for prod:

```bash
for v in old new; do
  accepted "prod webhook ($v)" "$(hook_code $GHFE_prod "$T/$v/webhook")"
  accepted "prod trace ($v)" "$(trace_code $GHFE_prod "$T/$v/trace")"
  accepted "prod jumpbox token ($v)" "$(lookup_code $MCP_prod "$T/$v/jb-token-prod")"
  accepted "prod agent token ($v)" "$(agent_code $MCP_prod "$T/$v/agent-token-prod")"
done
```

### 7. Move GitHub and the jumpbox to the new values

1. Copy the new webhook secret to the clipboard (on macOS, use `pbcopy` instead of `clip.exe`):

   ```bash
   clip.exe < "$T/new/webhook"
   ```

2. Open [the org App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners). Under **Webhook**, paste into **Webhook secret**, then click **Save changes** at the bottom of the page.
3. Do the same in [the personal App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-personal).
4. In each App, open **Advanced → Recent deliveries** and check that deliveries made after the change have a green tick.
5. Restart the jumpbox. It loads the new tokens, host key and Scaleway key. Its tunnels drop and new MCP pods reconnect within seconds:

   ```bash
   ssh root@$JUMPBOX 'systemctl restart jumpbox && sleep 10 && systemctl is-active jumpbox'
   for env in staging prod; do
     port=JB_PORT_$env
     check "$env jumpbox serves the new host key" "$(ssh-keyscan -t rsa -p ${!port} $JUMPBOX 2>/dev/null | awk '{print $2, $3}')" "$(awk '{print $1, $2}' "$T/new/host-key.pub")"
   done
   ```

   The first command must print `active`.

### 8. Revoke the old values

**a. Webhook, trace, jumpbox tokens and host key.** The GitHub copies get the new value only. The services drop the old one at the next deploy (step 9):

```bash
gh_put RISCV_RUNNER_GHAPP_WEBHOOK_SECRET "$T/new/webhook"
gh_put RISCV_RUNNER_TRACE_API_SECRET "$T/new/trace"
for env in staging prod; do
  sha "$T/new/jb-token-$env" > "$T/new/jb-hash-$env"
  gh_put RISCV_RUNNER_${env^^}_MCP_JB_TOKEN_SHA256 "$T/new/jb-hash-$env"
  gh variable set MCP_JB_HOST_KEYS --env $env --repo $REPO < "$T/new/host-key.pub" && echo "$env MCP_JB_HOST_KEYS: new only"
done
```

**b. Kubeconfigs.** Each binding keeps only the new user, and `/etc/kubernetes/clusterroles.yml` is updated so reapplying it does not bring the old users back. The last command prints `3` for each stage:

```bash
for env in staging prod; do
  cp=CP_$env; cp=${!cp}
  for b in $KUBE_BINDINGS; do
    ssh root@$cp "kubectl --kubeconfig /etc/kubernetes/admin.conf patch clusterrolebinding ${b%%:*} --type=merge -p '{\"subjects\":[{\"apiGroup\":\"rbac.authorization.k8s.io\",\"kind\":\"User\",\"name\":\"${b#*:}-$STAMP\"}]}'" >/dev/null && echo "$env: only ${b#*:}-$STAMP left in ${b%%:*}"
  done
  ssh root@$cp "sed -i -E 's/^( *name: )gh-(app|deploy)(-[0-9]{12})?\$/\1gh-\2-$STAMP/' /etc/kubernetes/clusterroles.yml && grep -cE 'name: gh-(app|deploy)-$STAMP\$' /etc/kubernetes/clusterroles.yml"
done
```

**c. PostgreSQL.** Close the old user's connections, then delete it:

```bash
pg_as "$OLD_PG_USER" "$T/old/pg.pw" <<< 'SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE usename = current_user AND pid <> pg_backend_pid();'
scw rdb user delete instance-id=$DB_ID name="$OLD_PG_USER" >/dev/null && echo "deleted $OLD_PG_USER"
```

**d. MCP agent tokens:**

```bash
for env in staging prod; do
  check "$env old agent token disabled" "$(pg_as $NEW_PG_USER "$T/new/pg.pw" <<EOF
UPDATE "mcp-$env".tokens SET disabled = true
WHERE token_hash = sha256(convert_to('$(cat "$T/old/agent-token-$env")', 'UTF8'))
RETURNING disabled;
EOF
)" t
done
```

**e. Scaleway keys** (CI and jumpbox):

```bash
for k in $OLD_CI_KEYS $OLD_JB_KEYS; do scw iam api-key delete $k && echo "deleted $k"; done
```

**f. GitHub App private keys.** This prints the fingerprint of each old key:

```bash
for k in org-key personal-key; do
  echo "$k: SHA256:$(openssl rsa -in "$T/old/$k" -pubout -outform DER 2>/dev/null | openssl dgst -sha256 -binary | openssl base64)"
done
```

In [the org App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners), under **Private keys**, click **Delete** next to the key with the `org-key` fingerprint. Do the same in [the personal App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-personal) with the `personal-key` fingerprint.

### 9. Deploy with only the new values

```bash
deploy staging
```

Approve prod as in step 6:

```bash
deploy prod
```

### 10. Check that every old value is refused

```bash
for env in staging prod; do
  g=GHFE_$env; g=${!g}; m=MCP_$env; m=${!m}
  refused  "$env webhook (old)" "$(hook_code $g "$T/old/webhook")"
  accepted "$env webhook (new)" "$(hook_code $g "$T/new/webhook")"
  refused  "$env trace (old)" "$(trace_code $g "$T/old/trace")"
  accepted "$env trace (new)" "$(trace_code $g "$T/new/trace")"
  refused  "$env jumpbox token (old)" "$(lookup_code $m "$T/old/jb-token-$env")"
  accepted "$env jumpbox token (new)" "$(lookup_code $m "$T/new/jb-token-$env")"
  refused  "$env agent token (old)" "$(agent_code $m "$T/old/agent-token-$env")"
  accepted "$env agent token (new)" "$(agent_code $m "$T/new/agent-token-$env")"
  check "$env old gh-app cannot create pods" "$(can_i "$T/old/kube-$env-gh-app" create pods)" no
  check "$env old gh-deploy is not cluster-admin" "$(can_i "$T/old/kube-$env-gh-deploy" '*' '*')" no
  check "$env new gh-app can create pods" "$(can_i "$T/new/kube-$env-gh-app" create pods)" yes
  check "$env new gh-deploy is cluster-admin" "$(can_i "$T/new/kube-$env-gh-deploy" '*' '*')" yes
done
check "old org App key refused" "$(app_code "$T/old/org-key" $ORG_APP_ID)" 401
check "old personal App key refused" "$(app_code "$T/old/personal-key" $PERSONAL_APP_ID)" 401
check "new org App key works" "$(app_code "$T/new/org-key" $ORG_APP_ID)" 200
check "new personal App key works" "$(app_code "$T/new/personal-key" $PERSONAL_APP_ID)" 200
check "old database user refused" "$(pg_as "$OLD_PG_USER" "$T/old/pg.pw" <<< 'SELECT 1;' 2>/dev/null)" ""
check "new database user works" "$(pg_as $NEW_PG_USER "$T/new/pg.pw" <<< 'SELECT 1;')" 1
for k in $OLD_CI_KEYS $OLD_JB_KEYS; do check "Scaleway key $k gone" "$(scw iam api-key get $k >/dev/null 2>&1 && echo exists)" ""; done
```

Every line must print `OK`. A `FAIL` means that old value still works somewhere: go back to its part of step 8.

### 11. Clean up

1. Delete the GitHub copies from before the switch to organization secrets. `not found` errors are fine:

   ```bash
   for s in GHAPP_ORG_PRIVATE_KEY GHAPP_PERSONAL_PRIVATE_KEY GHAPP_WEBHOOK_SECRET POSTGRES_URL TRACE_API_SECRET SCW_ACCESS_KEY_ID SCW_SECRET_KEY; do gh secret delete $s --repo $REPO; done
   for env in staging prod; do for s in K8S_KUBECONFIG K8S_KUBECONFIG_GH_APP K8S_KUBECONFIG_GH_DEPLOY; do gh secret delete $s --repo $REPO --env $env; done; done
   ```

2. Delete the private folder, then close the terminal:

   ```bash
   rm -rf "$T"
   ```

### Not covered yet

These are not rotated by the steps above:

- `rise-riscv-runner-jumpbox-ansible-password` in Secret Manager: its use is not documented.
- `cockpit_metrics_token` and `github_probe_token` on the runner nodes, set by `scripts/scw.py` through Ansible.
- `RISEPROJECT_GHA_TESTING_APP_PRIVATE_KEY`, an org secret also used by `riseproject-dev/github-actions-runner`.
- `RISCV_RUNNER_SAMPLE_ACCESS_TOKEN` and `RISCV_RUNNER_SAMPLE_STAGING_ACCESS_TOKEN`, personal access tokens.
- The org secrets `GHAPP_ORG_PRIVATE_KEY`, `GHAPP_PERSONAL_PRIVATE_KEY`, `GHAPP_WEBHOOK_SECRET`, `POSTGRES_URL`, `REDIS_URL` and `SCW_ACCESS_KEY_ID`, left over from `riseproject-dev/riscv-runner-app`.
- The Kubernetes cluster CAs and node join tokens.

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
