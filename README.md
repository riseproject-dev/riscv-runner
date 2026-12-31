
# RISC-V GitHub Runners

The [RISC-V GitHub Runners](https://riscv-runners.riseproject.dev/) is a managed GitHub Actions runner service that executes CI/CD workflows on real RISC-V hardware. Install the GitHub App on your [organization](https://github.com/apps/rise-risc-v-runners) or [personal account](https://github.com/apps/rise-risc-v-runners-personal), set `runs-on: ubuntu-24.04-riscv` in your workflow, and your jobs run on dedicated RISC-V nodes with full Docker support. No emulation, no cross-compilation.

[RISE](https://riseproject.dev/) provides the service free of charge for open source projects. The [documentation site](https://riscv-runners.riseproject.dev/) is the source of truth for users and operators.

## Quick start

1. Install the GitHub App: [organization](https://github.com/apps/rise-risc-v-runners) or [personal account](https://github.com/apps/rise-risc-v-runners-personal).
2. Use `runs-on: ubuntu-24.04-riscv` in your workflow:

```yaml
jobs:
  build:
    runs-on: ubuntu-24.04-riscv
    steps:
      - uses: actions/checkout@v6
      - run: uname -m   # prints riscv64
```

See the [Getting Started guide](https://riscv-runners.riseproject.dev/docs/getting-started/) on the website for the full setup.

## Repository layout

This is a monorepo containing every component of the service.

| Path | Component | Component README |
|------|-----------|------------------|
| [`website/`](website) | Jekyll documentation site, deployed to [riscv-runners.riseproject.dev](https://riscv-runners.riseproject.dev/) | [`website/CLAUDE.md`](website/CLAUDE.md) |
| [`control-plane/`](control-plane) | GitHub App webhook handler (`ghfe`), demand-matching scheduler, MCP allocation service and dashboard (Go) | [`control-plane/README.md`](control-plane/README.md) |
| [`runner/images/`](runner/images) | Runner container images (Ubuntu + the standard CI tool set) for the CI and MCP workloads, built on `linux/riscv64` | [`runner/images/README.md`](runner/images/README.md) |
| [`runner/device-plugin/`](runner/device-plugin) | Kubernetes device plugin: node labelling and exclusive-access scheduling for RISC-V nodes (Go) | [`runner/device-plugin/README.md`](runner/device-plugin/README.md) |
| [`scripts/`](scripts) | Operator scripts (Scaleway provisioning, runner health probe, install-trace CLI, version sync) | — |
| [`.github/`](.github) | Workflows, dependabot config | — |
| [`LICENSE`](LICENSE) | MIT | — |

Architecture, the database schema, ops runbooks, and the full user guide live on the [website](https://riscv-runners.riseproject.dev/). Component READMEs are kept short and only cover what a contributor working in that directory needs (layout, dev/build/test commands, dependencies).

## CI/CD

Each component has its own workflow under `.github/workflows/`, scoped by `paths:` filter so an unrelated change does not trigger every pipeline.

| Workflow | Triggers | What it does |
|----------|----------|--------------|
| [`deploy-website.yml`](.github/workflows/deploy-website.yml) | `website/**`, manual | Build and deploy the Jekyll site to GitHub Pages |
| [`deploy-control-plane.yml`](.github/workflows/deploy-control-plane.yml) | `control-plane/**`, manual | Test, build, push, deploy `ghfe`, `scheduler`, `mcp` and `dashboard` to Scaleway (staging then prod with approval) |
| [`deploy-runner.yml`](.github/workflows/deploy-runner.yml) | `runner/**`, daily at 06:00 UTC, manual | Build the runner image on RISC-V hardware plus both DaemonSet images, push, smoke-test the Ubuntu 24.04 image, retag for staging then prod, roll out across the cluster |
| [`update-images-versions-map.yml`](.github/workflows/update-images-versions-map.yml) | weekly cron, manual | Run `scripts/update-versions.py` and open a draft PR if pinned versions changed |

## Components in 30 seconds

### `control-plane/`

Go binaries deployed together as Scaleway Container Functions, among them `ghfe` (webhook handler, no GitHub API or k8s calls, just signature validation, label routing, and PostgreSQL writes), `scheduler` (5-phase reconciler under `LOCK TABLE workers`, demand-matching, pod provisioning) and `dashboard` (public read-only pages at `/usage`, `/runners`, `/jobs`, `/workers`). PostgreSQL is the state store, woken by `LISTEN/NOTIFY` to avoid polling.

Full reference: [Architecture — Webhook Handler](https://riscv-runners.riseproject.dev/docs/architecture/ghfe) and [Scheduler](https://riscv-runners.riseproject.dev/docs/architecture/scheduler).

### `images/`

A shared Ubuntu base image, built for `linux/riscv64`, with the standard set of language runtimes and CI tools and a Docker-in-Docker daemon. The CI image adds the [GitHub Actions Runner for RISC-V](https://github.com/riseproject-dev/github-actions-runner) (`runner/images/ci/`); the MCP image adds `sshd` and an entrypoint that tunnels it to the jumpbox (`runner/images/mcp/`). Pinned tool versions live in [`runner/images/versions-map.json`](runner/images/versions-map.json) and are weekly-refreshed against [`actions/runner-images`](https://github.com/actions/runner-images).

Full reference: [Architecture — Container Images](https://riscv-runners.riseproject.dev/docs/architecture/images).

### `runner/device-plugin/`

A single Go binary that runs as a DaemonSet on every RISC-V worker node. It labels the node with `riseproject.dev/board=<board>` at startup (reading the SoC from `/sys/firmware/devicetree/base/compatible`), then registers a single `riseproject.com/runner` resource so the Kubernetes scheduler enforces one runner pod per node.

Full reference: [Architecture — Kubernetes Infrastructure](https://riscv-runners.riseproject.dev/docs/architecture/kubernetes).

### End-to-end flow

```
  ┌──────────────┐  workflow_job   ┌─────────────────┐
  │ User repo on │ ──────────────▶ │ control-plane/  │
  │ github.com   │   (webhook)     │   ghfe          │
  └──────────────┘                 │   scheduler     │
                                   └────────┬────────┘
                                            │  Pod with riseproject.com/runner=1
                                            ▼
                            ┌───────────────────────────────────┐
                            │ Kubernetes cluster on RISC-V      │
                            │                                   │
                            │  device-plugin   (DaemonSet)      │
                            │  runner pod      (runner/images)  │
                            └───────────────────────────────────┘
```

## Operations

The website has an [Operations](https://riscv-runners.riseproject.dev/docs/operations/) section covering cluster provisioning (`scripts/scw.py`) and day-to-day runbooks (inspecting database state, forcing pod cleanup, debugging installations via the trace endpoints, rotating secrets).

## Contributing

- Pick the right component README for the directory you are working in.
- Style guide for the documentation site is in [`website/CLAUDE.md`](website/CLAUDE.md). Engineer-to-engineer tone, no superlatives, no em dashes, no corporate filler.
- Issues: [riseproject-dev/riscv-runner](https://github.com/riseproject-dev/riscv-runner/issues).

## License

[MIT](LICENSE). All source files carry an `SPDX-License-Identifier: MIT` header.
