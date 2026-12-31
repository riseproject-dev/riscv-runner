---
title: Dashboard
parent: Architecture
nav_order: 7
---

# Dashboard

The dashboard is a Go service that serves read-only pages about both workloads: CI jobs and MCP machines. It has no authentication, so everything it shows is public. It writes nothing to PostgreSQL or Kubernetes.

**Source:** [`control-plane/cmd/dashboard/`](https://github.com/riseproject-dev/riscv-runner/tree/main/control-plane/cmd/dashboard)

## Pages

| Route | Purpose |
|-------|---------|
| `/usage`, `/usage.json` | What is active now, grouped by user |
| `/runners`, `/runners.json` | Every RISC-V node and what it is doing |
| `/runners/<node>`, `/runners/<node>.json` | One node: its current pod, its last 7 days, its last 50 runs. An unknown node answers 404 |
| `/jobs`, `/jobs.json` (alias `/history`) | Job history sorted by status then `created_at` |
| `/workers`, `/workers.json` | Worker history with `failure_info` |
| `/stats/weekly-usage`, `/stats/weekly-usage.csv` | CI usage per week |
| `/health` | Health check |

`/jobs.json` and `/workers.json` are paginated with a GitHub-style `Link` header. Parameters: `page`, `per_page` (default 100), `start` and `end` (`YYYY-MM-DD` or `-Xd`).

## `/usage`

CI and MCP rows are joined on the numeric GitHub ID, so an account that uses both has one group, with a `[CI]` part and an `[MCP]` part. In `Machines (1 of 8)`, 8 is the quota of the user across all pools.

`/usage.json` has `generated_at`, `jobs`, `workers` and `machines`.

## `/runners`

A runner is a node whose architecture is `riscv64` or that carries a board label. Runners are grouped by `provider/board`, and those that need attention come first.

`WORKLOAD` is `CI`, `MCP` or `<none>`, from the `riseproject.dev/workload` label of the pod on the node. `STATE` is one of:

| State | Workload | Meaning |
|---|---|---|
| `starting` | CI | The pod exists and has no job yet |
| `starting` | MCP | The machine is booting |
| `running` | CI | A job is running |
| `running` | MCP | SSH traffic was seen in the last 5 minutes |
| `idle` | MCP | No SSH traffic for more than 5 minutes |
| `finishing` | both | The job or the machine has ended, and the pod is still there |
| `free` | none | Ready to take a pod |
| `cordoned` | none | Kubernetes schedules nothing on it |
| `not_labelled` | none | The board or the provider label is missing, so no pod selects it |
| `not_ready` | any | The node is not ready, or the device plugin offers no `riseproject.com/runner` |
| `unreachable` | any | The node carries the `node.kubernetes.io/unreachable` taint |

A cordoned node that still works shows `running, cordoned`. In the JSON, `cordoned` is a separate field.

The scheduler deletes CI pods stranded on an unreachable node, so such a node often shows `<none>`.

## `/runners/<node>`

- **In use** is the share of the last 7 days during which a pod occupied the node, from the time the pod was running to its end.
- **Failed** counts workers and machines that failed. A job whose tests failed on a healthy worker is not counted.
- **Events** are those of the current pod. Kubernetes discards events after about an hour, so a long run may show none.

## Access

The dashboard reads its secrets from Scaleway Secret Manager at startup, like the other services. It has a PostgreSQL user limited to [what the pages show](database#dashboard-rights) and a kubeconfig limited to `get` and `list` on nodes, pods and events. See [Secrets](../operations/secrets).

## Related files

- [`control-plane/cmd/dashboard/handlers.go`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/cmd/dashboard/handlers.go): routes, job and worker history.
- [`control-plane/cmd/dashboard/usage.go`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/cmd/dashboard/usage.go): `/usage`.
- [`control-plane/cmd/dashboard/runners.go`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/cmd/dashboard/runners.go): `/runners` and `/runners/<node>`.
- [`control-plane/cmd/dashboard/weekly_usage.go`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/cmd/dashboard/weekly_usage.go): weekly usage.
- [`control-plane/internal/dashboard.go`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/internal/dashboard.go): configuration and queries.
