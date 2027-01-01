# control-plane

GitHub App webhook handler (`ghfe`), demand-matching scheduler, the MCP allocation service (`mcp`), the public dashboard (`dashboard`), and the SSH jumpbox (`jumpbox`). The first four are deployed together as Scaleway Container Functions; the jumpbox runs on a Scaleway Instance, because Serverless Containers carry HTTP only.

- `cmd/ghfe`: receives `workflow_job` webhooks, writes job state to PostgreSQL, serves `/setup/*` and `/trace/*`. No GitHub API or Kubernetes calls.
- `cmd/scheduler`: reads job state, provisions runner pods on Kubernetes, reconciles with GitHub, cleans up completed pods.
- `cmd/mcp`: remote MCP server (`/mcp`) that allocates RISC-V pods to AI agents, its OAuth authorization server (`/oauth/*`, sign-in with GitHub), plus the jumpbox key lookup (`/jb/v1/lookup`) and the pod readiness API (`/runner/v1/ready`, `/runner/v1/pulse`). Runs the reaper that ends expired machines and deletes MCP pods.
- `cmd/dashboard`: read-only pages about both workloads, without authentication: `/usage`, `/runners`, `/jobs`, `/history`, `/workers`, `/stats/weekly-usage`. Its kubeconfig is read-only.
- `cmd/jumpbox`: internet-facing SSH server. Pods register a reverse tunnel (`tcpip-forward` for their own name, port 22), agents open `direct-tcpip` to their own pod, and the jumpbox splices the two. Every key decision comes from `/jb/v1/lookup` on `mcp`, which only answers requests signed with a jumpbox host key; there is no DB and no state beyond live connections. Imports nothing from `internal/` except logging.

Code used by only one workload is named for it, in a file named for it: `CI` (`CIConfig`, `CIDB`, `ProvisionCIRunner` in `ci.go`) or `MCP` (`MCPDB`, `ProvisionMCPRunner` in `mcp.go`). The same goes for `Dashboard` (`DashboardDB` in `dashboard.go`). Unprefixed code and files in `internal/` are shared, and every interface lives in `contract.go`. Pods carry `riseproject.dev/workload=ci` or `=mcp`, and `Pod.Workload` exposes it.

For architecture, sequence diagrams, the database schema, the demand-matching algorithm, the installation event log, and ops runbooks, see the [website](https://riscv-runners.riseproject.dev/). This README covers only what a contributor working in `control-plane/` needs to know.

Go module: `github.com/riseproject-dev/riscv-runner/control-plane`.

## Layout

```
control-plane/
├── cmd/
│   ├── ghfe/                webhook handler, /setup/*, /trace/*, health
│   ├── scheduler/           reconciler (5 phases), demand match
│   ├── mcp/                 MCP allocation service: MCP tools, jumpbox and pod APIs, reaper
│   ├── dashboard/           /usage, /runners, /jobs, /history, /workers, /stats/weekly-usage
│   └── jumpbox/             SSH jumpbox: pod tunnels, agent forwarding, revocation sweep
├── internal/
│   ├── constants.go         shared constants, boards, providers, shared Config, RandSuffix
│   ├── contract.go          every interface (CIDB, MCPDB, DashboardDB, GitHubClient, KubeClient) and shared pod types
│   ├── db.go                shared pgx pool and transaction plumbing
│   ├── k8s.go               client-go pod operations, shared runner pod shape
│   ├── selector.go          NodeSelector
│   ├── log.go               slog initialisation
│   ├── github.go            GitHub App auth + REST client (CI only)
│   ├── ci.go                CI types, constants and CIConfig; CIDB on prod/staging; ProvisionCIRunner
│   ├── mcp.go               MCP types and constants; MCPDB on mcp-{prod,staging}; ProvisionMCPRunner
│   ├── dashboard.go         DashboardDB, read-only over both schemas
│   └── testutil/            in-memory fakes: fakes.go (FakeKube), ci_fakes.go, mcp_fakes.go, dashboard_fakes.go
├── jumpbox/                 cloud-init that provisions the jumpbox VM
├── Dockerfile               multi-stage build producing the ghfe, scheduler, mcp, dashboard and jumpbox images
└── serverless.yml           Scaleway Serverless deployment manifest
```

External dependencies: `github.com/golang-jwt/jwt/v5`, `github.com/jackc/pgx/v5`, `k8s.io/client-go`, `github.com/modelcontextprotocol/go-sdk`, `golang.org/x/crypto/ssh`, `golang.org/x/time/rate`.

Test infrastructure lives in `internal/testutil/`: in-memory fakes for the interfaces declared in `internal/contract.go`. Tests in `cmd/*` use those fakes; no live PostgreSQL, GitHub API, or Kubernetes cluster is required.

## Develop

From `control-plane/`:

```sh
go vet ./...
gofmt -l .              # exits 0 with no output if everything is formatted
go test -race ./...
```

CI mirrors this in [`.github/workflows/deploy-control-plane.yml`](../.github/workflows/deploy-control-plane.yml) before building images.

## Build a local image

```sh
docker buildx build \
  --target ghfe \
  --tag ghfe:local \
  -f Dockerfile .
docker buildx build \
  --target scheduler \
  --tag scheduler:local \
  -f Dockerfile .
docker buildx build \
  --target mcp \
  --tag mcp:local \
  -f Dockerfile .
docker buildx build \
  --target dashboard \
  --tag dashboard:local \
  -f Dockerfile .
```

The `Dockerfile` produces five binaries on top of `gcr.io/distroless/base-debian13`. CGO is disabled. The Scaleway deploy targets `linux/amd64`.

## Configuration

`ghfe` and `scheduler` share the `CIConfig` struct (loaded by `internal.LoadGHFEConfig` and `internal.LoadSchedulerConfig`), which embeds the `Config` shared with `mcp`. Each binary loads only what it uses. Environment variables consumed at startup:

| Variable | Required | Purpose |
|---|:-:|---|
| `PROD` | yes | `true` selects the `prod` schema and `*-prod` image tags; otherwise `staging`/`*-staging` |
| `PROD_URL`, `STAGING_URL` | ghfe | URLs of the prod/staging ghfe; used by the staging proxy |
| `LOGLEVEL` | no | `DEBUG`/`INFO`/`WARN`/`ERROR` (default `INFO`) |

and these secrets:

| Secret | Read by | Purpose |
|---|:-:|---|
| `POSTGRES_URL` | all | `postgresql://...?sslmode=require` |
| `K8S_KUBECONFIG` | scheduler, mcp, dashboard | Kubeconfig as a string |
| `GHAPP_ORG_PRIVATE_KEY` | ghfe, scheduler | RSA private key for the org App (PEM) |
| `GHAPP_PERSONAL_PRIVATE_KEY` | ghfe, scheduler | RSA private key for the personal App (PEM) |
| `GHAPP_WEBHOOK_SECRET` | ghfe | Shared HMAC secret. Several values accepted |
| `TRACE_API_SECRET` | ghfe | Bearer token gating `/trace/*`. Several values accepted |

A secret `X` comes from one of two places (`Env.Secret` in [`internal/constants.go`](internal/constants.go)):

- The variable `X` itself, when set. This is for tests and local runs. A secret that accepts several values takes one per line.
- Otherwise Scaleway Secret Manager: `X_SECRET_ID` holds the secret's ID, and the binary reads it at startup with the API key in `SECRET_MANAGER_API_KEY` (`SECRET_MANAGER_REGION` defaults to `fr-par`). It reads the newest enabled version, or every enabled version for a secret that accepts several values, so the old and the new value both work while one is being changed.

Deployed containers use Secret Manager only: `SECRET_MANAGER_API_KEY` is the one secret they are given, and a binary that cannot read a secret exits. Values read from Secret Manager are trimmed of surrounding whitespace.

Hardcoded CI constants (App IDs, timeouts, `EntityConfigs` overrides) live in [`internal/ci.go`](internal/ci.go).

`dashboard` reads `PROD`, `LOGLEVEL`, `POSTGRES_URL` and `K8S_KUBECONFIG`, and nothing else.

`mcp` reads `PROD`, `LOGLEVEL` and its secrets as above (its tables live in the `mcp-prod`/`mcp-staging` schema), plus:

| Variable | Required | Purpose |
|---|:-:|---|
| `MCP_JB_HOST_KEYS` | yes | Jumpbox host public keys, one `authorized_keys` line each; copied into agent `known_hosts` and the pod secret |
| `MCP_PUBLIC_URL` | yes | `https` base URL of this service, given to pods as `RISE_RISCV_RUNNER_AS_URL`. It is also the OAuth issuer, and `MCP_PUBLIC_URL/mcp` must be the URL users add to their agent |
| `MCP_GITHUB_CLIENT_ID` | yes | Client ID of the GitHub App users sign in with |
| `MCP_GITHUB_CLIENT_SECRET` | yes | Its client secret, read as a secret (see above) |
| `MCP_GITHUB_PRIVATE_KEY` | yes | A private key of the same App (PEM), read as a secret. `mcp` uses it to ask GitHub where the App is installed |
| `MCP_JB_ADDR` | no | Jumpbox host name, without port (default `347b1616-6284-463c-a350-d4525a71a792.pub.instances.scw.cloud`). Agents also reach the jumpbox over a WebSocket at `wss://<MCP_JB_ADDR>/ssh/<stage>`, which `allocate` returns as `ssh_config_websocket` |
| `MCP_JB_PORT` | no | Jumpbox SSH port (default `2022` in prod, `2222` in staging) |
| `MCP_SSH_KEY_TYPE` | no | Key type for new machines: `rsa-<bits>`, 2048 to 8192 (default `rsa-4096`) |
| `MCP_RUNNER_IMAGE` | no | MCP pod image (default `ghcr.io/riseproject-dev/riscv-runner/mcp/ubuntu-24.04:{prod,staging}`) |

Who may allocate what is the `MCPUserConfigs` table in [`internal/mcp.go`](internal/mcp.go): one entry per GitHub user with a grant, and one entry for every user. Each sets a quota (`MaxMachines`, `MaxLifetime`) and the boards it opens, as node selectors. A user gets the boards of their own entry on top of those of every user, and sees no other in `list_configs`. A board is offered as `provider/board`.

An agent authenticates to `/mcp` with an access token that resolves to a row of the `tokens` table. It obtains the token by signing in with GitHub ([`cmd/mcp/oauth.go`](cmd/mcp/oauth.go)). `mcp` is the OAuth authorization server the agent talks to, and GitHub only tells it who the user is. The agent discovers the endpoints from the 401 of `/mcp`, registers itself (`/oauth/register`), and sends the browser to `/oauth/authorize` with a PKCE challenge. `mcp` sends it on to GitHub, reads the user's numeric ID on the way back (`/oauth/github/callback`), and discards the GitHub token. Any GitHub user may sign in: the first sign-in creates their `tokens` row. After a click on the consent page (`/oauth/consent`), the agent gets a one-time code and redeems it at `/oauth/token` for an access token (one hour) and a refresh token (30 days, replaced at each use).

A GitHub Actions workflow cannot sign in with a browser. It exchanges the OIDC token of its run at `/oauth/token` (grant type `urn:ietf:params:oauth:grant-type:jwt-bearer`, [`cmd/mcp/github_oidc_login.go`](cmd/mcp/github_oidc_login.go)) for an access token of six hours, without refresh token. `mcp` checks the token against GitHub's public keys, requires `MCP_PUBLIC_URL/mcp` as its audience, and asks GitHub whether the sign-in App is installed on the account that owns the repository of the run. The App has no permission, so an installation covers the whole account. The principal is the account that owns the repository: its row, quota and grants are those of that user or organization.

A client that attaches the OIDC token itself, such as the MCP gateway of GitHub Agentic Workflows, sends it as the bearer of `/mcp` without exchanging it. `mcp` then runs the same checks at each call, and remembers for five minutes that the App is installed for a repository.

Authorization codes are only sent to loopback URLs or to those listed in `oauthRedirectURIs` ([`cmd/mcp/oauth.go`](cmd/mcp/oauth.go)). A registration naming any other callback is refused whole, so the list holds every callback an agent registers, not only the one it uses:

| Agent | Callbacks | Source |
|---|---|---|
| Claude Code, Codex CLI, Gemini CLI, pi | loopback, nothing to list | |
| Claude (web, desktop, mobile) | `https://claude.ai/api/mcp/auth_callback` | [Claude docs](https://claude.com/docs/connectors/building/authentication) |
| ChatGPT | `https://chatgpt.com/connector_platform_oauth_redirect` | [OpenAI docs](https://developers.openai.com/apps-sdk/build/auth) |
| Antigravity | `https://antigravity.google/oauth-callback`, and `https://antigravity.google.com/oauth/callback` for Remote Agents | [Antigravity docs](https://antigravity.google/docs/mcp) |
| Cursor | `http://localhost:8787/callback` (loopback), `https://www.cursor.com/agents/mcp/oauth/callback`, `cursor://anysphere.cursor-mcp/oauth/callback` | [Cursor forum](https://forum.cursor.com/t/oauth-redirect-uri-changed-from-cursor-to-http-localhost-for-streamable-http-mcp/165019) |
| VS Code | `http://127.0.0.1:33418/` (loopback), `https://vscode.dev/redirect`, `https://insiders.vscode.dev/redirect` | [VS Code docs](https://code.visualstudio.com/api/extension-guides/ai/mcp) |
 Registration is unauthenticated and not rate limited; the reaper deletes clients that hold no session after 30 days. Granting hardware or quota and blocking users are in the [runbooks](https://riscv-runners.riseproject.dev/docs/operations/runbooks#mcp-users).

What `mcp` logs at `INFO` (filter on `msg`, or on `machine.pod_name` to follow one machine):

| Message | Meaning |
|---|---|
| `Starting server` | Effective configuration at boot |
| `Fleet status` | Every 5 minutes, from the reaper: active machines, MCP pods, free and total slots per config, and the jumpbox lookups and pod pulses served since the last line. Its absence means the reaper, PostgreSQL or Kubernetes is stuck |
| `MCP request` | One MCP method other than a tool call, with the token ID and the client's user agent |
| `Tool call` / `Tool call refused` / `Tool call failed` | One tool call with its token ID, arguments, duration and result code. Refused is a tool error returned to the agent (`WARN`), failed is an internal error (`ERROR`) |
| `Machine reserved`, `Machine pod created`, `Machine scheduled`, `Machine ready`, `Machine allocated`, `Machine finished` | The lifecycle of one machine, with timings |
| `Reaper ended machine` | A machine reclaimed by the reaper, with the reason and the pod state it was judged by |
| `OAuth client registered`, `OAuth consent given`, `OAuth consent denied`, `OAuth tokens issued` | The steps of one sign-in, with the client ID and, once known, the token ID and GitHub login |
| `OAuth sign-in refused`, `OAuth code refused`, `OAuth refresh refused` | A GitHub user whose row is disabled, or a bad code or refresh token (`WARN`) |
| `Agent token rejected`, `Unknown pod token on runner API`, `Key lookup rejected` | Authentication failures (`WARN`). A rejected key lookup carries the reason, and means agents cannot SSH in: check `MCP_JB_HOST_KEYS` against the jumpbox host keys |
| `HTTP request` | The access log: `ERROR` for 5xx, `WARN` for 401 and 403, `INFO` for other 4xx. Successful requests, health checks included, are logged at `DEBUG` only |

`LOGLEVEL=DEBUG` adds every HTTP request, key lookup, pod pulse, lease renewal, capacity check and reaper pass. Tokens are logged as an 8 hex digit fingerprint (`token_fp`), and keys and tool results are never logged.

`jumpbox` serves every configured stage from one process, each on its own listener and backed by that stage's `mcp`. A stage is enabled when its `JUMPBOX_<STAGE>_MCP_URL` is set (`<STAGE>` is `PROD` or `STAGING`). It reads:

| Variable | Required | Purpose |
|---|:-:|---|
| `JUMPBOX_HOST_KEYS_PEM` | yes | One or more OpenSSH PEM private keys, concatenated (any type; several during a key migration), shared by all stages. The first key of each type is served to SSH clients; all of them sign key lookups. Their public halves go in `MCP_JB_HOST_KEYS` |
| `JUMPBOX_<STAGE>_MCP_URL` | per stage | Base URL of that stage's `mcp` |
| `JUMPBOX_<STAGE>_LISTEN_ADDR` | no | Listen address (default `0.0.0.0:2022` for prod, `0.0.0.0:2222` for staging) |
| `LOGLEVEL` | no | As above |

`JUMPBOX_HOST_KEYS_PEM_FILE` name files to read instead; set only one of each pair. The VM deployment uses them to read systemd credentials.

`cmd/wsbridge` lets agents reach the jumpbox from networks that only let HTTPS out. It runs in its own container next to the jumpbox, serves `wss://<MCP_JB_ADDR>/ssh/<stage>` on port 443, and forwards each WebSocket byte for byte to that stage's SSH port on localhost. The jumpbox sees an ordinary SSH connection, so keys, tunnels and revocation work the same way. Pods do not use it. The bridge authenticates nobody: it only caps open connections, at 1024 in total and 32 per client address. It gets its certificate for the `MCP_JB_ADDR` default over ACME (TLS-ALPN-01), and takes no configuration. The jumpbox's own per-IP rate limit and logs see bridged connections as coming from localhost.

`TestOpenSSHInterop` in `cmd/jumpbox` drives the system `ssh` client through the jumpbox and is skipped when OpenSSH is not installed. `TestWebsocatClient` in `cmd/wsbridge` sends data through the bridge with `websocat` and is skipped without it. Set `JUMPBOX_TEST_LOGS=1` to see the jumpbox logs in tests.

`TestMCPDB_Postgres` in `internal/mcp_test.go` runs the MCP queries against a real PostgreSQL when `TEST_POSTGRES_URL` points at a database with the `staging` and `mcp-staging` DDL applied; it is skipped otherwise. `TestDashboardDB_Postgres` does the same for the dashboard queries. It empties `staging.jobs` and `staging.workers`: use a throwaway database.

## Deploy

Deploy runs through [`.github/workflows/deploy-control-plane.yml`](../.github/workflows/deploy-control-plane.yml). Push to `main` pushes the images, runs `npx serverless deploy --stage=staging`, triggers the staging sample workflow as a smoke test, then waits for an environment-gated approval before deploying to prod. Manual deploys are available via `workflow_dispatch`.

The deploy gives the containers one secret: the Scaleway API key it runs with (the `SCW_SECRET_KEY` GitHub secret), as their `SECRET_MANAGER_API_KEY`. See [Operations: Secrets](https://riscv-runners.riseproject.dev/docs/operations/secrets).

The Scaleway deployment spec is [`serverless.yml`](serverless.yml). The `scheduler` container is pinned to `minScale=1 maxScale=1` so the `LOCK TABLE workers` invariant is trivially preserved.

The workflow builds and tags the `jumpbox` image (`ghcr.io/riseproject-dev/riscv-runner/jumpbox:{staging,prod}`). One VM runs it as a single Podman Quadlet service serving both stages, provisioned by cloud-init, fetching its secrets from Scaleway Secret Manager, and updated by `podman auto-update`; see [`jumpbox/`](jumpbox/README.md).

## Further reading

- [Architecture — Webhook Handler](https://riscv-runners.riseproject.dev/docs/architecture/ghfe)
- [Architecture — Scheduler](https://riscv-runners.riseproject.dev/docs/architecture/scheduler)
- [Architecture: Dashboard](https://riscv-runners.riseproject.dev/docs/architecture/dashboard)
- [Architecture — Database Schema](https://riscv-runners.riseproject.dev/docs/architecture/database)
- [Architecture — Installation Event Log](https://riscv-runners.riseproject.dev/docs/architecture/installation-events)
- [Operations — Runbooks](https://riscv-runners.riseproject.dev/docs/operations/runbooks)
- [Operations — Secrets](https://riscv-runners.riseproject.dev/docs/operations/secrets)
- [Operations — Cluster Provisioning](https://riscv-runners.riseproject.dev/docs/operations/cluster-provisioning)
