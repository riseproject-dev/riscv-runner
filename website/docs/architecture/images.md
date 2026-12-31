---
title: Container Images
parent: Architecture
nav_order: 4
---

# Container Images

Each CI runner pod uses a single unified container image: the GitHub Actions runner together with the full set of tools listed below. Machines handed to AI agents (the MCP workload) use a sibling image with the same tools, an SSH server and no GitHub runner. Both are built for `linux/riscv64` on a shared base image and stored in the Scaleway Container Registry.

**Source:** the [`runner/images/`](https://github.com/riseproject-dev/riscv-runner/tree/main/runner/images) directory.

## Runner image

**Dockerfiles:** the shared base [`Dockerfile.ubuntu`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/Dockerfile.ubuntu) and the CI layer [`ci/Dockerfile.ubuntu`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/ci/Dockerfile.ubuntu).

The base is a multi-stage build based on Ubuntu with every tool, runtime and the Docker daemon, but no entrypoint. The CI image adds the GitHub Actions runner and its entrypoint on top. The Dockerfiles hold no versions: every tool version and checksum is a build arg supplied by [`docker-bake.hcl`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/docker-bake.hcl). The build pipeline produces Ubuntu 24.04 and 26.04 images.

### Versions and build args

`docker-bake.hcl` defines three targets per Ubuntu release: the base (`ubuntu-base-24-04`, never pushed), the CI image (`ci-ubuntu-24-04`) and the MCP image (`mcp-ubuntu-24-04`), and likewise for 26.04. The CI and MCP targets build `FROM` the base through a `target:` context, so building them in one invocation gives both images identical base layers. Each target's args are `COMMON_ARGS` (Go, Node.js, Gradle, Maven, Rust, Docker tooling, the GitHub runner) merged with that release's entry in `OS_ARGS` (Python, whose tarballs are built per Ubuntu release), plus `OS_VERSION`. A key in `OS_ARGS` overrides the same key in `COMMON_ARGS`.

```sh
cd runner/images
docker buildx bake --print ci-ubuntu-26-04    # inspect resolved args
docker buildx bake ci-ubuntu-24-04            # build the CI image
OS_VERSION=24.04 docker buildx bake           # CI and MCP 24.04 images on one shared base
TAG=dev docker buildx bake                    # build every image, tagged :dev
docker buildx bake ci-ubuntu-24-04 --set ci-ubuntu-24-04.args.GO124_VERSION=1.24.14
```

CI runs the same targets through `docker/bake-action`, overriding `REGISTRY` and `TAG`.

### GitHub Actions Runner

The [GitHub Actions Runner for RISC-V](https://github.com/riseproject-dev/github-actions-runner). This is the process that registers with GitHub, receives the job, and executes workflow steps. The JIT runner config is passed in via the `RUNNER_JITCONFIG` environment variable; the scheduler obtains it from the GitHub API at pod creation time.

### Pre-installed software

| Category | Packages |
|----------|----------|
| **Languages** | Python 3.10–3.15 (including free-threaded variants), Node.js 20/22/24, Go 1.22–1.26, Rust, Java (Temurin 17/21/25), PHP, Ruby, Perl, Lua, R |
| **Compilers** | GCC 12/13/14, G++, Clang |
| **Build tools** | Make, CMake, Ninja, Autoconf, Automake, Libtool, Flex, Bison, Binutils, Gradle, Maven, Ant |
| **Container tooling** | Docker (CLI, Buildx, Compose, daemon), podman, buildah, skopeo, runc, kubectl, tini, crictl |
| **VCS** | Git, Mercurial, `gh` CLI |
| **Networking** | curl, wget, openssh-client, netcat, dnsutils |
| **Compression** | bzip2, lz4, xz, zip, 7z, aria2 |
| **Packaging** | dpkg, rpm, fakeroot |
| **Utilities** | jq, shellcheck, tree, rsync, sudo, parallel, sccache |

The image aims to track the [official GitHub Actions Ubuntu runner images](https://github.com/actions/runner-images). Pinned versions live in [`runner/images/versions-map.json`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/versions-map.json). If your workflow needs a package that is not in the image, [open an issue](https://github.com/riseproject-dev/riscv-runner/issues).

### Entrypoint and runtime

[`ci/entrypoint.sh`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/ci/entrypoint.sh), installed as `/usr/local/bin/riscv-runner-entrypoint.sh`, is the PID-1 entrypoint, wrapped by `tini` (`docker-init`). It:

1. Verifies the container runs as the `runner` user in `/home/runner`.
2. Starts the shared [`start-dockerd.sh`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/start-dockerd.sh) in the background. That script detects iptables legacy vs nf_tables, then runs `containerd` and `dockerd --mtu=1450` until SIGTERM.
3. Requires `RUNNER_VERSION` and `RUNNER_JITCONFIG` env vars.
4. Writes `.setup_info` in the runner's directory (see below).
5. Launches `run.sh --jitconfig "$RUNNER_JITCONFIG"`.
6. Forwards SIGTERM to the runner; a cleanup trap stops `start-dockerd.sh`, which stops `dockerd` and `containerd`.

### Set up job

The runner prints each entry of `.setup_info`, a JSON array of `Group` and `Detail`, as a group in the "Set up job" step of a job. [`ci/setup-info.sh`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/ci/setup-info.sh) generates it:

| Group | Content |
|------|------|
| Runner Image Provisioner, Operating System, Runner Image | The same groups as on GitHub-hosted runners. The image version is the tag it was built with (`sha-<sha>`). |
| Runner Instance | Board, device-tree model, node, kernel, ISA string, CPU, RAM, free disk, runner and Docker versions. |
| Timings | One row per provisioning step, with the time since the previous step and since the first. |

The scheduler passes the board in `RUNNER_BOARD` and its steps in `RUNNER_TIMINGS` (`step=unix_ms,...`): `job-created`, `job-received`, `runner-requested`, `runner-registered` and `pod-created`. The entrypoint adds `container-started`, then rewrites the file with `docker-ready` once `dockerd` answers. The time between `pod-created` and `container-started` is the scheduling of the pod and the pull of the image.

The `job-*` rows are for the job the runner was provisioned for. GitHub assigns a runner to any queued job with the same labels, so the job that prints the table can be another one.

The image creates a non-root `runner` user with passwordless sudo. All workflow steps run inside this single container. The pod runs with `privileged: true` and host network so the in-pod Docker daemon can program iptables and bridge devices.

## MCP machine image

**Dockerfile:** [`mcp/Dockerfile.ubuntu`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/mcp/Dockerfile.ubuntu).

The MCP image is the shared base plus OpenSSH `sshd` (with the distro host keys removed) and a Go entrypoint built from [`mcp/entrypoint/`](https://github.com/riseproject-dev/riscv-runner/tree/main/runner/images/mcp/entrypoint), cross-compiled on the build host. The entrypoint:

1. Copies the pod's Secret (keys and token) into `runner`-owned files under `~/.rise-riscv-runner/`.
2. Runs `start-dockerd.sh` like the CI image and waits up to 60 s for `docker info`.
3. Starts `sshd` as `runner` on `127.0.0.1:2222`, with the machine's host key, the agent's public key and the image environment for login shells.
4. Opens a reverse SSH tunnel to the jumpbox, pinning its host key, and reports readiness to the allocation service after every registration. It reconnects with backoff when the tunnel drops.
5. Reports tunnelled traffic to the allocation service at most once a minute, which renews the machine's lease.
6. Exits when the allocation service says the machine has ended, or on SIGTERM after stopping the tunnel, `sshd` and Docker.

## Build pipeline

**Workflow:** [`.github/workflows/deploy-runner.yml`](https://github.com/riseproject-dev/riscv-runner/blob/main/.github/workflows/deploy-runner.yml).

A single `build-runner` matrix job builds the runner image. Currently only `ubuntu 24.04` is enabled.

- **Trigger:** push or PR to `main` filtered to `runner/**`, daily schedule at 06:00 UTC, or manual dispatch.
- **Platform:** `linux/riscv64`, built natively on self-hosted `ubuntu-24.04-riscv` runners. No QEMU emulation in the build path.
- **Caching:** GitHub Actions Cache (`type=gha`) for Docker layer reuse. A concurrency group ensures only one build runs per scope.
- **Registry choice:** Scaleway for `riseproject-dev/main`, `ghcr.io` for other internal branches, a tar artifact for external PRs.
- **Smoke test:** before any deploy, `test-runner` runs the freshly built `/ci/ubuntu-24.04:sha-<sha>` image on an `ubuntu-24.04-riscv` runner, the same way the control plane runs it (`docker run --privileged` with `RUNNER_JITCONFIG`), registered as an ephemeral repository runner with the label `test-<run_id>-<run_attempt>`. The `smoke-test` job targets that label and runs `actions/checkout`. Both deploy jobs depend on both jobs. The image's logs and `_diag/` are uploaded as the `test-runner-diag` artifact. Skipped for fork PRs, whose images are not pushed.
- **Deploy:** after `main` builds and passes the smoke test, `deploy-staging` retags `/ci/ubuntu-24.04:staging`, then `deploy-prod` retags `/ci/ubuntu-24.04:prod` after an environment-gated approval. Both deploys `kubectl rollout restart daemonset/rise-riscv-runner-device-plugin` so each node pre-pulls the new image via the init container in the daemonset.

### Version sync

[`scripts/update-versions.py`](https://github.com/riseproject-dev/riscv-runner/blob/main/scripts/update-versions.py) fetches the latest `actions/runner-images` release for each Ubuntu version (`ubuntu24/*`, `ubuntu26/*`), downloads its `internal.ubuntuNN.json` manifest, walks `runner/images/versions-map.json`, and updates the matching values in `docker-bake.hcl`. Entries marked `"per_os": true` are written to each release's `OS_ARGS` block from that release's manifest; the others go to `COMMON_ARGS` from the 24.04 manifest. For Python, `*_BUILD` and `*_SHA256` are taken from the newest [riseproject-dev/python-versions](https://github.com/riseproject-dev/python-versions/releases) release tagged `<VERSION>-<BUILD>` that has a tarball for that Ubuntu release; if none exists, the entry is left unchanged. `RUNNER_VERSION`, `RUNNER_BUILD` and `RUNNER_CHECKSUM` come from the latest [riseproject-dev/github-actions-runner](https://github.com/riseproject-dev/github-actions-runner/releases) release tagged `v<VERSION>-riscv64-<BUILD>`. Other SHA256/SHA512 hashes are not updated; those must be edited manually before merging.

The weekly workflow [`update-images-versions-map.yml`](https://github.com/riseproject-dev/riscv-runner/blob/main/.github/workflows/update-images-versions-map.yml) runs the script every Monday at 00:00 UTC and opens a draft PR if anything changes.

## Registry

Images are stored in the GitHub Container Registry:

```
ghcr.io/riseproject-dev/riscv-runner
```

### Image tags

| Tag | Image | Source branch |
|-----|-------|---------------|
| `ci/ubuntu-<version>:prod` | CI runner image, Ubuntu 24.04 or 26.04 | `main` (deploy-prod) |
| `ci/ubuntu-<version>:staging` | CI runner image, Ubuntu 24.04 or 26.04 | `main` (deploy-staging) |
| `ci/ubuntu-<version>:sha-<sha>` | Per-commit build | every build |
| `mcp/ubuntu-<version>:prod` | MCP machine image, Ubuntu 24.04 or 26.04 | `main` (deploy-prod) |
| `mcp/ubuntu-<version>:staging` | MCP machine image, Ubuntu 24.04 or 26.04 | `main` (deploy-staging) |
| `mcp/ubuntu-<version>:sha-<sha>` | Per-commit build | every build |

## Source files

| File | Role |
|------|------|
| [`Dockerfile.ubuntu`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/Dockerfile.ubuntu) | Shared base image (multi-stage: tools, language runtimes, container tooling) |
| [`start-dockerd.sh`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/start-dockerd.sh) | Starts `containerd` and `dockerd`, shared by every workload |
| [`ci/Dockerfile.ubuntu`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/ci/Dockerfile.ubuntu) | CI image: base plus the GitHub Actions runner |
| [`ci/entrypoint.sh`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/ci/entrypoint.sh) | CI PID-1 entrypoint, runs `run.sh --jitconfig "$RUNNER_JITCONFIG"` |
| [`ci/setup-info.sh`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/ci/setup-info.sh) | Generates the groups shown in the "Set up job" step |
| [`mcp/Dockerfile.ubuntu`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/mcp/Dockerfile.ubuntu) | MCP image: base plus `sshd` and the Go entrypoint |
| [`mcp/entrypoint/`](https://github.com/riseproject-dev/riscv-runner/tree/main/runner/images/mcp/entrypoint) | MCP entrypoint (Go module): Docker, `sshd`, jumpbox tunnel, lease pulses |
| [`docker-bake.hcl`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/docker-bake.hcl) | Build targets and pinned versions/checksums for all bundled tools and runtimes |
| [`versions-map.json`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/images/versions-map.json) | Mapping from bake args to `actions/runner-images` manifest entries |
| [`.github/workflows/deploy-runner.yml`](https://github.com/riseproject-dev/riscv-runner/blob/main/.github/workflows/deploy-runner.yml) | Build, smoke test, staging deploy, prod deploy |
| [`.github/workflows/update-images-versions-map.yml`](https://github.com/riseproject-dev/riscv-runner/blob/main/.github/workflows/update-images-versions-map.yml) | Weekly version sync |
| [`scripts/update-versions.py`](https://github.com/riseproject-dev/riscv-runner/blob/main/scripts/update-versions.py) | Version sync script |
