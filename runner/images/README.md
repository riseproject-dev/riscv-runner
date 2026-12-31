# images

Container images for RISC-V (`linux/riscv64`): the CI image runs GitHub Actions workflows, the MCP image is the machine handed to AI agents. Both build on one shared base. Built natively on RISC-V hardware and pushed to the Scaleway Container Registry.

For the full image inventory (every preinstalled tool with its version), the build-and-deploy pipeline, image tags, and the version-sync script, see [Architecture — Container Images](https://riscv-runners.riseproject.dev/docs/architecture/images). This README covers only what a contributor working in `images/` needs to know.

## Layout

```
runner/images/
├── Dockerfile.ubuntu              Shared base: tools and Docker, no entrypoint (all versions passed as build args)
├── start-dockerd.sh               Shared: starts containerd and dockerd, stays in the foreground until SIGTERM
├── docker-bake.hcl                Targets (base, CI, MCP) per Ubuntu release and every pinned version/checksum
├── Dockerfile.kube-proxy          Multi-architecture Kubernetes kube-proxy image
├── Dockerfile.pause               Multi-architecture Kubernetes pause image
├── ci/
│   ├── Dockerfile.ubuntu          FROM base + GitHub Actions runner
│   ├── entrypoint.sh              PID-1 entrypoint: start-dockerd.sh, then run.sh --jitconfig "$RUNNER_JITCONFIG"
│   └── setup-info.sh              Prints the .setup_info JSON the runner shows as groups in "Set up job"
└── mcp/
    ├── Dockerfile.ubuntu          FROM base + sshd + the entrypoint binary
    └── entrypoint/                Go module: Docker, loopback sshd, reverse tunnel to the jumpbox, lease pulses
```

The CI and MCP targets take the base through a `target:` context (`FROM base`). Build them in one bake invocation so both images carry identical base layers.

Companion files outside `runner/images/`:

- [`versions-map.json`](versions-map.json): mapping from bake args to upstream version sources.
- [`../../scripts/update-versions.py`](../../scripts/update-versions.py): refreshes the values in `docker-bake.hcl` from the latest `actions/runner-images` releases.
- [`../../.github/workflows/deploy-runner.yml`](../../.github/workflows/deploy-runner.yml): build, smoke test, staging deploy, prod deploy.
- [`../../.github/workflows/update-images-versions-map.yml`](../../.github/workflows/update-images-versions-map.yml): weekly version sync.

## Build locally

```sh
docker buildx bake ci-ubuntu-24-04             # CI image; or ci-ubuntu-26-04; no target builds every image
OS_VERSION=24.04 docker buildx bake            # CI and MCP 24.04 images on one shared base, as CI does
docker buildx bake --print ci-ubuntu-26-04     # show the resolved build args
TAG=dev docker buildx bake                     # override the :local tag
docker buildx bake ci-ubuntu-24-04 --set ci-ubuntu-24-04.args.GO124_VERSION=1.24.14
```

Args for each target are `COMMON_ARGS` merged with that release's `OS_ARGS` entry (Python tarballs are built per Ubuntu release).

Best run on a RISC-V host so no emulation is involved. On x86_64, `binfmt_misc` with QEMU will let the build complete, slowly.

Build the Debian trixie-based kube-proxy image for all supported architectures:

```sh
docker buildx build \
  --platform linux/amd64,linux/arm64,linux/riscv64 \
  --file Dockerfile.kube-proxy \
  --tag ghcr.io/riseproject-dev/riscv-runner/kube-proxy:v1.35.0 \
  --push \
  .
```

Build the pause image for the same architectures:

```sh
docker buildx build \
  --platform linux/amd64,linux/arm64,linux/riscv64 \
  --file Dockerfile.pause \
  --tag ghcr.io/riseproject-dev/riscv-runner/pause:3.10 \
  --push \
  .
```

## MCP entrypoint

`mcp/entrypoint/` is its own Go module (only dependency: `golang.org/x/crypto`). Run `go vet ./...`, `gofmt -l .` and `go test -race ./...` there. `TestRunWithRealSSHD` drives the whole entrypoint against OpenSSH and skips when `/usr/sbin/sshd` is missing.

## Updating pinned versions

```sh
python3 ../scripts/update-versions.py
```

Reads the latest `ubuntu24/*` and `ubuntu26/*` releases of `actions/runner-images`, walks `versions-map.json`, and rewrites the matching values in `docker-bake.hcl`. For Python, `*_BUILD` and `*_SHA256` come from the newest matching [riseproject-dev/python-versions](https://github.com/riseproject-dev/python-versions/releases) release (tag `<VERSION>-<BUILD>`); a version with no build for that Ubuntu release is left unchanged. `RUNNER_VERSION`, `RUNNER_BUILD` and `RUNNER_CHECKSUM` come from the latest [riseproject-dev/github-actions-runner](https://github.com/riseproject-dev/github-actions-runner/releases) release (tag `v<VERSION>-riscv64-<BUILD>`). Other SHA256/SHA512 hashes are not updated automatically and must be edited by hand before merging. Set `GITHUB_TOKEN` to avoid API rate limits.

The weekly workflow runs the same script and opens a draft PR if anything changes.

## Adding a new entry to `versions-map.json`

Each entry maps a bake arg name to a field in the upstream runner-images manifest:

```json
{
  "arg": "PYTHON312_VERSION",
  "json_tool": "Cached Tools/Python",
  "match_prefix": "3.12",
  "per_os": true
}
```

`json_tool` is the path through the manifest tree; `match_prefix` filters list-valued entries (e.g. Python's multiple installed versions). With `per_os`, the value is written to every `OS_ARGS` block from that release's manifest; without it, to `COMMON_ARGS` from the 24.04 manifest. `python_build` (and `freethreaded`) also resolve `*_BUILD`, `*_SHA256` (and `*T_SHA256`) from riseproject-dev/python-versions. A new arg must also be added to `docker-bake.hcl` and declared with `ARG` in the Dockerfile that uses it.
