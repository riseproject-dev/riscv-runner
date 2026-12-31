---
title: Database Schema
parent: Architecture
nav_order: 5
---

# Database Schema

Persistent state for the service lives in a single Scaleway Managed PostgreSQL database. Tables are isolated by schema (`prod` or `staging`), selected per-connection via `SET search_path`. There is no auto-migration: the DDL below is the source of truth and must be applied by hand when it changes. Apply it after `SET ROLE app_owner;`, so new objects belong to the role every service user is a member of (see [Secrets](../operations/secrets#postgresql)).

The schema models three things:

- **`jobs`** records demand (each GitHub `workflow_job` becomes one row).
- **`workers`** records supply (each provisioned pod becomes one row; never deleted).
- **`installation_events`** is an append-only history of every webhook delivery and every scheduler GitHub-auth failure. See [Installation event log](installation-events).

The MCP allocation service (`cmd/mcp`) keeps its own tables in the `mcp-prod` and `mcp-staging` schemas of the same database, under the same credentials. See [MCP schemas](#mcp-schemas).

## Enums

```sql
CREATE TYPE status_enum      AS ENUM ('pending', 'running', 'completed', 'failed');
CREATE TYPE provider_enum    AS ENUM ('github', 'gitlab', 'azdo');
CREATE TYPE entity_type_enum AS ENUM ('Organization', 'User');
```

## `jobs`

```sql
CREATE TABLE jobs (
    job_id            BIGINT PRIMARY KEY,
    job_name          TEXT,
    job_conclusion    TEXT,                       -- success | failure | cancelled | skipped | neutral | timed_out | action_required
    job_created_at    TIMESTAMPTZ,
    job_started_at    TIMESTAMPTZ,
    job_completed_at  TIMESTAMPTZ,
    status            status_enum NOT NULL DEFAULT 'pending',
    failure_info      JSONB,
    provider          provider_enum NOT NULL,
    entity_id         BIGINT NOT NULL,
    entity_name       TEXT NOT NULL,
    entity_type       TEXT NOT NULL,              -- 'Organization' or 'User'
    repo_full_name    TEXT NOT NULL,
    installation_id   BIGINT NOT NULL,
    job_labels        JSONB NOT NULL DEFAULT '[]',-- sorted at write time
    k8s_selector      JSONB NOT NULL,             -- node labels the runner pod must match
    k8s_image         TEXT NOT NULL,
    k8s_pod           TEXT,
    html_url          TEXT,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_jobs_active    ON jobs (entity_id, job_labels, created_at) WHERE status != 'completed';
CREATE INDEX idx_jobs_reconcile ON jobs (installation_id)                   WHERE status != 'completed';
CREATE INDEX idx_jobs_created   ON jobs (created_at DESC);
CREATE INDEX idx_jobs_pod       ON jobs (k8s_pod);
```

Inserts come exclusively from [`ghfe`](ghfe), with `ON CONFLICT (job_id) DO NOTHING` so redelivered webhooks are no-ops. Every `INSERT` fires a trigger that emits `NOTIFY {schema}_queue_event`; the scheduler `LISTEN`s on that channel and wakes immediately rather than waiting for its 15-second tick.

Status transitions are forward-only: `pending → running → completed | failed`. All `UPDATE` queries enforce this with explicit `WHERE` clauses, so out-of-order webhook deliveries cannot regress state.

The `created_at` column is our wall-clock when the row was inserted (effectively when the webhook arrived); `job_created_at` / `job_started_at` / `job_completed_at` are GitHub's own timestamps from the `workflow_job` payload. The two need not match: GitHub created the job before the webhook reached us, and the runner started after we provisioned a pod. Writes use `COALESCE(col, $)` so the first non-null write wins; subsequent webhooks or reconciler ticks never clobber an earlier value.

## `workers`

```sql
CREATE TABLE workers (
    pod_name        TEXT PRIMARY KEY,
    provider        provider_enum NOT NULL,
    entity_id       BIGINT NOT NULL,
    entity_name     TEXT NOT NULL,
    entity_type     TEXT NOT NULL,                -- 'Organization' or 'User'
    installation_id BIGINT NOT NULL,              -- GitHub App installation
    repo_full_name  TEXT,                         -- set only for User entities; NULL for Organization
    job_labels      JSONB NOT NULL DEFAULT '[]',
    k8s_selector    JSONB NOT NULL,               -- node labels the runner pod must match
    k8s_image       TEXT NOT NULL,
    k8s_node        TEXT,
    status          status_enum NOT NULL DEFAULT 'pending',
    failure_info    JSONB,                        -- exhaustive diagnostics for Failed and stuck pods (version=2)
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    running_at      TIMESTAMPTZ,                  -- set when pod first reaches Running
    completed_at    TIMESTAMPTZ,                  -- set when status transitions to completed | failed
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_workers_active ON workers (entity_id, job_labels, k8s_selector) WHERE status != 'completed';
CREATE INDEX idx_workers_node   ON workers (k8s_node, created_at DESC);
```

Inserts come exclusively from the [scheduler](scheduler) as part of `tryProvision` (which retries on `ErrDuplicatePodName` to handle name collisions). CI pods are named `riscv-runner-ci-*` and MCP pods `riscv-runner-mcp-*`, so the two workloads never compete for a name and neither checks the other's table. Worker rows are **never deleted**: terminal rows with `failure_info` populated are kept for post-mortem debugging. The `(entity_id, job_labels)` index supports demand matching.

A worker row's lifecycle is decoupled from its pod's. The row transitions to `completed` or `failed` on pod phase change, even though the pod itself stays around for the 6-hour delete grace so its logs and events remain inspectable.

## `installation_events`

```sql
CREATE TABLE installation_events (
    id                BIGSERIAL PRIMARY KEY,
    source            TEXT NOT NULL,              -- 'webhook' or 'scheduler'
    event             TEXT NOT NULL,              -- '{X-GitHub-Event}.{payload.action}' or 'auth_attempt.{status}'
    outcome           TEXT NOT NULL,              -- WebhookOutcome value (open-set TEXT, no migration on add)
    installation_id   BIGINT,
    app_id            BIGINT,                     -- GHAppOrgID or GHAppPersonalID
    entity_type       entity_type_enum,
    entity_id         BIGINT,                     -- installation.target_id = account.id (stable across renames)
    entity_name       TEXT,                       -- account login
    payload           JSONB NOT NULL,             -- full webhook body, or synthesised payload for scheduler rows
    received_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_install_events_installation ON installation_events (installation_id, entity_id);
CREATE INDEX idx_install_events_entity       ON installation_events (entity_id, received_at DESC);
```

`ghfe` writes one row per accepted webhook; the scheduler writes one row per GitHub-auth failure. See [Installation event log](installation-events) for the read side, available diagnoses, and the trace endpoints.

## MCP schemas

The allocation service owns `tokens`, `machines` and the three `oauth_*` tables. The allocation service is the only one that writes to them; the [dashboard](dashboard) reads `machines` and `tokens`, and the jumpbox and the RVM pods reach this state through the HTTP APIs of the allocation service. Apply this once per stage, replacing `mcp-prod` with `mcp-staging` for staging:

```sql
CREATE SCHEMA "mcp-prod";
SET search_path TO "mcp-prod";

CREATE TABLE tokens (
    id            TEXT PRIMARY KEY,
    github_id     BIGINT NOT NULL UNIQUE,         -- numeric GitHub user ID that signs in as this row
    description   TEXT NOT NULL,
    disabled      BOOLEAN NOT NULL DEFAULT FALSE,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TYPE machine_status_enum AS ENUM ('provisioning', 'ready', 'finished', 'failed');

CREATE TABLE machines (
    pod_name          TEXT PRIMARY KEY,           -- riscv-runner-mcp[-staging]-<9 chars>, also the machine_id and SSH host name
    token_id          TEXT NOT NULL REFERENCES tokens(id),
    config            TEXT NOT NULL,
    status            machine_status_enum NOT NULL,
    agent_key_fp      TEXT UNIQUE,                -- SHA256:... fingerprint, any key type; NULL on a refusal, like the next four
    agent_public_key  TEXT,                       -- authorized_keys line, type embedded
    pod_key_fp        TEXT UNIQUE,
    pod_token_hash    BYTEA UNIQUE,               -- sha256 of the pod bearer token
    host_public_key   TEXT,                       -- pod sshd host key, authorized_keys line
    k8s_node          TEXT,
    created_at        TIMESTAMPTZ NOT NULL,
    ready_at          TIMESTAMPTZ,
    tunnel_seen_at    TIMESTAMPTZ,
    lease_deadline    TIMESTAMPTZ NOT NULL,
    hard_deadline     TIMESTAMPTZ NOT NULL,
    finished_at       TIMESTAMPTZ,
    finish_reason     TEXT                        -- released | lease_expired | max_lifetime | pod_failed | no_capacity | quota_exceeded
);

CREATE INDEX idx_machines_active ON machines (status) WHERE status IN ('provisioning', 'ready');
CREATE INDEX idx_machines_node   ON machines (k8s_node, created_at DESC);

CREATE TABLE oauth_clients (
    id             TEXT PRIMARY KEY,              -- client_id handed out by /oauth/register
    name           TEXT NOT NULL,                 -- shown on the consent page
    redirect_uris  TEXT[] NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL
);

CREATE TABLE oauth_requests (
    state_hash      BYTEA PRIMARY KEY,            -- sha256 of the state sent to GitHub and the consent form
    browser_hash    BYTEA NOT NULL,               -- sha256 of the cookie of the browser that started the sign-in
    client_id       TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
    redirect_uri    TEXT NOT NULL,
    client_state    TEXT NOT NULL,
    code_challenge  TEXT NOT NULL,                -- PKCE S256 challenge
    token_id        TEXT REFERENCES tokens(id),   -- set once GitHub has identified the user
    github_login    TEXT,
    code_hash       BYTEA UNIQUE,                 -- sha256 of the authorization code, set on consent
    expires_at      TIMESTAMPTZ NOT NULL
);

CREATE TABLE oauth_grants (
    id                  BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    token_id            TEXT NOT NULL REFERENCES tokens(id),
    client_id           TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
    access_hash         BYTEA NOT NULL UNIQUE,    -- sha256 of the access token
    access_expires_at   TIMESTAMPTZ NOT NULL,
    refresh_hash        BYTEA NOT NULL UNIQUE,    -- sha256 of the refresh token
    refresh_expires_at  TIMESTAMPTZ NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL
);

CREATE INDEX idx_oauth_grants_client ON oauth_grants (client_id);
CREATE INDEX idx_oauth_requests_client ON oauth_requests (client_id);
```

A schema created before sign-in with GitHub existed is migrated in two steps, because the version deployed before still reads the columns that go away. Before the deploy, add the three `oauth_*` tables and their indexes from the block above, and the new column:

```sql
SET search_path TO "mcp-prod";

ALTER TABLE tokens ALTER COLUMN token_hash DROP NOT NULL;
ALTER TABLE tokens ALTER COLUMN max_machines DROP NOT NULL;
ALTER TABLE tokens ALTER COLUMN max_lifetime DROP NOT NULL;
ALTER TABLE tokens ADD COLUMN github_id BIGINT UNIQUE;
```

Once the new version serves, the tokens issued by hand no longer work and quotas are in code. Remove their rows, with the history of their machines, and the old columns. A machine of theirs that is still active is stopped first, by setting its `hard_deadline` to `now()` and waiting for the reaper:

```sql
SET search_path TO "mcp-prod";

DELETE FROM machines WHERE token_id IN (SELECT id FROM tokens WHERE github_id IS NULL);
DELETE FROM tokens WHERE github_id IS NULL;
ALTER TABLE tokens ALTER COLUMN github_id SET NOT NULL;
ALTER TABLE tokens DROP COLUMN token_hash;
ALTER TABLE tokens DROP COLUMN max_machines;
ALTER TABLE tokens DROP COLUMN max_lifetime;
```

- A `tokens` row is a principal: it owns machines. It is reached by signing in with GitHub (`github_id`). Any GitHub user may sign in: the first sign-in creates the row `gh-<github_id>`, and later ones update its description with the current login. A user whose row is `disabled` is refused.
- What a token may do is in code, not in the row: `MCPUserConfigs` in [`internal/mcp.go`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/internal/mcp.go) holds the quota and the boards of every user, and of each user granted more. `list_configs` and `allocate` hide the boards a user has no grant for.
- An OAuth access token resolves to its `tokens` row through `oauth_grants` at each request, so disabling the row cuts off every agent of that user at once. Refreshing replaces both hashes of the grant in place.
- Only hashes of states, codes and tokens are stored. An `oauth_requests` row is deleted when its code is redeemed, so a code works once.
- The reaper deletes expired requests and grants, and the clients older than 30 days that hold neither. Registration is unauthenticated, so this is what bounds `oauth_clients`.
- Private keys are never stored, and no column records a key type: fingerprints and `authorized_keys` lines carry it.
- A machine's keys are accepted by the jumpbox only while its row is `provisioning` or `ready`. Moving the row to `finished` or `failed` revokes both keys at once.
- Inserts lock the token row (`SELECT ... FOR UPDATE`) before counting active machines, so concurrent allocations cannot exceed the `MaxMachines` of the token.
- An `allocate` call refused for lack of capacity or quota leaves a `failed` row without keys, with `finish_reason` `no_capacity` or `quota_exceeded`. It counts attempts: an agent that retries five times leaves five rows. No page shows them. The reaper deletes them after 30 days.
- The reaper claims active rows with `FOR UPDATE SKIP LOCKED`, so a second allocation service replica is harmless.

A schema created before the dashboard existed is migrated before the deploy. The previous version keeps working on the new schema. `CREATE INDEX CONCURRENTLY` does not block writers, and must run outside a transaction:

```sql
SET ROLE app_owner;

ALTER TABLE "mcp-prod".machines
  ALTER COLUMN agent_key_fp     DROP NOT NULL,
  ALTER COLUMN agent_public_key DROP NOT NULL,
  ALTER COLUMN pod_key_fp       DROP NOT NULL,
  ALTER COLUMN pod_token_hash   DROP NOT NULL,
  ALTER COLUMN host_public_key  DROP NOT NULL;

CREATE INDEX CONCURRENTLY idx_machines_node ON "mcp-prod".machines (k8s_node, created_at DESC);
CREATE INDEX CONCURRENTLY idx_workers_node  ON prod.workers (k8s_node, created_at DESC);
CREATE INDEX CONCURRENTLY idx_jobs_pod      ON prod.jobs (k8s_pod);
```

## Dashboard rights

The dashboard connects as a user of its own, a member of the `dashboard_reader` role. The role can read what the public pages show and nothing else: no key, no token hash, no OAuth table, no webhook payload. An admin creates the role:

```sql
CREATE ROLE dashboard_reader NOLOGIN;
GRANT CONNECT ON DATABASE rdb TO dashboard_reader;
```

The owner of the tables gives it its rights, once per stage (replace `prod` with `staging`):

```sql
SET ROLE app_owner;

GRANT USAGE ON SCHEMA prod, "mcp-prod" TO dashboard_reader;
GRANT SELECT ON prod.jobs, prod.workers TO dashboard_reader;
GRANT SELECT (id, github_id, description) ON "mcp-prod".tokens TO dashboard_reader;
GRANT SELECT (pod_name, token_id, config, status, k8s_node, created_at, ready_at, tunnel_seen_at,
              lease_deadline, hard_deadline, finished_at, finish_reason)
  ON "mcp-prod".machines TO dashboard_reader;
```

A column added to a page later needs its own `GRANT` when it is in `machines` or `tokens`.

## Demand matching query

The scheduler's `demandMatch` reduces to two `COUNT`s keyed by `(entity_id, job_labels)`. `job_labels` is the JSONB array sorted at write time, so equality matches without normalisation at read time.

```sql
-- demand
SELECT COUNT(*) FROM jobs
WHERE entity_id = $1 AND job_labels = $2
  AND status IN ('pending', 'running');

-- supply
SELECT COUNT(*) FROM workers
WHERE entity_id = $1 AND job_labels = $2
  AND status IN ('pending', 'running');
```

`failed` workers do not count toward supply, so the next loop iteration automatically re-provisions a runner for the same pending job.

## Transactional model

- **`ghfe`** writes the `jobs` side-effect and the `installation_events` row in **separate transactions**. If the log write fails after the side-effect has committed, the handler returns 500 and GitHub redelivers. Re-deliveries converge: `add_job` is idempotent and the worker-status updates are no-ops on a second run.
- **Scheduler** runs `syncWorkersState` inside `WithWorkerLock`, which opens a transaction, issues `LOCK TABLE workers IN EXCLUSIVE MODE`, and pins the same connection for all `mark_worker_*` calls. Concurrent scheduler instances block on the lock, never racing.
- The scheduler `WaitForJob` opens a separate `pgx.Conn` (outside the pool) for `LISTEN {schema}_queue_event` so the long-lived notification connection does not exhaust the connection pool.

- **Allocation service** opens its own pool with `search_path` set to the MCP schema and no `LISTEN` connection.
- **Dashboard** only reads. Its pool has both schemas of the stage in its `search_path`, and no `LISTEN` connection.

## Connection settings

The runtime opens a `pgxpool.Pool` with `PostgresMaxConn = 10` and a separate `pgx.Conn` for the `LISTEN` channel. The DSN is the `POSTGRES_URL` secret; the schema (`prod` or `staging`) is selected per-connection via `SET search_path` in the post-connect hook. SSL is required by Scaleway (`sslmode=require`).
