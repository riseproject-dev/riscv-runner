# control-plane

GitHub App webhook handler (`ghfe`), demand-matching scheduler, and the MCP allocation service (`mcp`). Three Go binaries deployed together as Scaleway Container Functions.

- `cmd/ghfe`: receives `workflow_job` webhooks, writes job state to PostgreSQL, serves `/setup/*` and `/trace/*`. No GitHub API or Kubernetes calls.
- `cmd/scheduler`: reads job state, provisions runner pods on Kubernetes, reconciles with GitHub, cleans up completed pods. Serves `/usage`, `/history`, `/jobs`, `/workers`, `/stats/weekly-usage`.
- `cmd/mcp`: remote MCP server (`/mcp`) that allocates RISC-V pods to AI agents, plus the jumpbox key lookup (`/jb/v1/lookup`) and the pod readiness API (`/runner/v1/ready`, `/runner/v1/pulse`). Runs the reaper that ends expired machines and deletes MCP pods.

Code used by only one workload is named for it, in a file named for it: `CI` (`CIConfig`, `CIDB`, `ProvisionCIRunner` in `ci.go`) or `MCP` (`MCPDB`, `ProvisionMCPRunner` in `mcp.go`). Unprefixed code and files in `internal/` are shared, and every interface lives in `contract.go`. Pods carry `riseproject.dev/workload=ci` or `=mcp`, and `Pod.Workload` exposes it.

For architecture, sequence diagrams, the database schema, the demand-matching algorithm, the installation event log, and ops runbooks, see the [website](https://riscv-runners.riseproject.dev/). This README covers only what a contributor working in `control-plane/` needs to know.

Go module: `github.com/riseproject-dev/riscv-runner/control-plane`.

## Layout

```
control-plane/
├── cmd/
│   ├── ghfe/                webhook handler, /setup/*, /trace/*, health
│   ├── scheduler/           reconciler (5 phases), demand match, /usage, /history, /jobs, /workers, /stats/weekly-usage
│   └── mcp/                 MCP allocation service: MCP tools, jumpbox and pod APIs, reaper
├── internal/
│   ├── constants.go         shared constants, boards, providers, shared Config, RandSuffix
│   ├── contract.go          every interface (CIDB, MCPDB, GitHubClient, KubeClient) and shared pod types
│   ├── db.go                shared pgx pool and transaction plumbing
│   ├── k8s.go               client-go pod operations, shared runner pod shape
│   ├── selector.go          NodeSelector
│   ├── log.go               slog initialisation
│   ├── github.go            GitHub App auth + REST client (CI only)
│   ├── ci.go                CI types, constants and CIConfig; CIDB on prod/staging; ProvisionCIRunner
│   ├── mcp.go               MCP types and constants; MCPDB on mcp-{prod,staging}; ProvisionMCPRunner
│   └── testutil/            in-memory fakes: fakes.go (FakeKube), ci_fakes.go, mcp_fakes.go
├── Dockerfile               multi-stage build producing the ghfe, scheduler and mcp images
└── serverless.yml           Scaleway Serverless deployment manifest
```

External dependencies: `github.com/golang-jwt/jwt/v5`, `github.com/jackc/pgx/v5`, `k8s.io/client-go`, `github.com/modelcontextprotocol/go-sdk`, `golang.org/x/crypto/ssh`.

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
```

The `Dockerfile` produces three binaries on top of `gcr.io/distroless/base-debian13`. CGO is disabled. The Scaleway deploy targets `linux/amd64`.

## Configuration

`ghfe` and `scheduler` share the `CIConfig` struct (loaded by `internal.LoadCIConfigFromEnv`), which embeds the `Config` shared with `mcp`. Environment variables consumed at runtime:

| Variable | Required | Purpose |
|---|:-:|---|
| `PROD` | yes | `true` selects the `prod` schema and `*-prod` image tags; otherwise `staging`/`*-staging` |
| `PROD_URL`, `STAGING_URL` | yes (ghfe) | URLs of the prod/staging ghfe; used by the staging proxy |
| `POSTGRES_URL` | yes | `postgresql://...?sslmode=require` |
| `K8S_KUBECONFIG` | yes (scheduler) | Kubeconfig as a string |
| `GHAPP_WEBHOOK_SECRET` | yes | Shared HMAC secret |
| `GHAPP_ORG_PRIVATE_KEY` | yes | RSA private key for the org App (PEM) |
| `GHAPP_PERSONAL_PRIVATE_KEY` | yes | RSA private key for the personal App (PEM) |
| `TRACE_API_SECRET` | yes (ghfe) | Bearer token gating `/trace/*` |
| `LOGLEVEL` | no | `DEBUG`/`INFO`/`WARN`/`ERROR` (default `INFO`) |

Hardcoded CI constants (App IDs, timeouts, `EntityConfigs` overrides) live in [`internal/ci.go`](internal/ci.go).

`mcp` reads `PROD`, `POSTGRES_URL`, `K8S_KUBECONFIG` and `LOGLEVEL` as above (its tables live in the `mcp-prod`/`mcp-staging` schema), plus:

| Variable | Required | Purpose |
|---|:-:|---|
| `MCP_JB_TOKEN_SHA256` | yes | Hex SHA-256 of the jumpbox bearer token for `/jb/v1/lookup` |
| `MCP_JB_HOST_KEYS` | yes | Jumpbox host public keys, one `authorized_keys` line each; copied into agent `known_hosts` and the pod secret |
| `MCP_PUBLIC_URL` | yes | Base URL of this service, given to pods as `RISE_RISCV_RUNNER_AS_URL` |
| `MCP_JB_ADDR` | no | Jumpbox `host:port` (default `jumpbox.riseproject.dev:22`) |
| `MCP_SSH_KEY_TYPE` | no | Key type for new machines: `rsa-<bits>`, `ed25519`, `ecdsa-p256`/`p384`/`p521` (default `rsa-4096`) |
| `MCP_RUNNER_IMAGE` | no | RVM image (default `ghcr.io/riseproject-dev/riscv-runner/runner/mcp/ubuntu-24.04:{prod,staging}`) |

The machine configs offered to agents are the `MCPMachineConfigs` table in [`internal/mcp.go`](internal/mcp.go).

`TestMCPDB_Postgres` in `internal/mcp_test.go` runs the MCP queries against a real PostgreSQL when `TEST_POSTGRES_URL` points at a database with the `staging` and `mcp-staging` DDL applied; it is skipped otherwise.

## Deploy

Deploy runs through [`.github/workflows/deploy-control-plane.yml`](../.github/workflows/deploy-control-plane.yml). Push to `main` pushes both images to the Scaleway registry, runs `npx serverless deploy --stage=staging`, triggers the staging sample workflow as a smoke test, then waits for an environment-gated approval before deploying to prod. Manual deploys are available via `workflow_dispatch`.

The Scaleway deployment spec is [`serverless.yml`](serverless.yml). The `scheduler` container is pinned to `minScale=1 maxScale=1` so the `LOCK TABLE workers` invariant is trivially preserved.

## Further reading

- [Architecture — Webhook Handler](https://riscv-runners.riseproject.dev/docs/architecture/ghfe)
- [Architecture — Scheduler](https://riscv-runners.riseproject.dev/docs/architecture/scheduler)
- [Architecture — Database Schema](https://riscv-runners.riseproject.dev/docs/architecture/database)
- [Architecture — Installation Event Log](https://riscv-runners.riseproject.dev/docs/architecture/installation-events)
- [Operations — Runbooks](https://riscv-runners.riseproject.dev/docs/operations/runbooks)
- [Operations — Cluster Provisioning](https://riscv-runners.riseproject.dev/docs/operations/cluster-provisioning)
