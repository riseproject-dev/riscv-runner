---
title: MCP Setup
nav_order: 5
---

# MCP Setup

The MCP allocation service (`mcp`) is a remote [Model Context Protocol](https://modelcontextprotocol.io/) server that hands short-lived RISC-V machines to AI agents. An agent allocates a machine through MCP tools, then reaches it over SSH through the jumpbox.

This page covers two setups:

- [Connect a local agent](#connect-a-local-agent) to a deployed service. This is the setup for using the machines.
- [Run the service locally](#run-the-service-locally). This is the setup for working on [`control-plane/cmd/mcp`](https://github.com/riseproject-dev/riscv-runner/tree/main/control-plane/cmd/mcp).

Access is not self-service: agent tokens are issued by the operators of the service.

## Connect a local agent

The service speaks streamable HTTP at `<MCP_PUBLIC_URL>/mcp` and authenticates each request with a bearer token.

### Prerequisites

| Item | Where it comes from |
|---|---|
| Service URL | The `MCP_PUBLIC_URL` variable of the `staging` or `prod` GitHub environment |
| Agent token | Scaleway Secret Manager: `rise-riscv-runner-mcp-staging-agent-token` or `rise-riscv-runner-mcp-prod-agent-token` (see [Secrets](operations/secrets#inventory)) |
| OpenSSH client | Installed on the machine the agent runs on |

Operators can read both values from the command line:

```sh
gh variable get MCP_PUBLIC_URL --env staging --repo riseproject-dev/riscv-runner
```

```sh
scw secret version access 7dc69ac0-6e10-41ae-832d-d64e14c617be revision=latest_enabled raw=true region=fr-par
```

### Register the server

With Claude Code:

```sh
claude mcp add --transport http rise-riscv-runner "<MCP_PUBLIC_URL>/mcp" \
  --header "Authorization: Bearer <agent token>"
```

Any other MCP client works with the equivalent configuration: transport `http` (streamable HTTP), URL `<MCP_PUBLIC_URL>/mcp`, and an `Authorization: Bearer <agent token>` header. For clients configured through a JSON file:

```json
{
  "mcpServers": {
    "rise-riscv-runner": {
      "type": "http",
      "url": "<MCP_PUBLIC_URL>/mcp",
      "headers": {
        "Authorization": "Bearer <agent token>"
      }
    }
  }
}
```

The token grants machine allocation. Keep it out of files that are committed to a repository.

### Tools

| Tool | Purpose |
|---|---|
| `list_configs` | Lists the machine configs that can be allocated, with free and total counts |
| `allocate` | Allocates a machine of a given config. Waits up to about 90 seconds for it to boot |
| `status` | Shows a machine and renews its lease by 15 minutes if it is active |
| `keepalive` | Renews the lease to now plus 15 to 60 minutes. Never shortens it |
| `release` | Releases a machine. Its SSH key stops working and its pod is deleted |
| `list_machines` | Lists the caller's active machines |

The configs currently offered are `scaleway-em-rv1` (Scaleway Elastic Metal RV1, T-Head TH1520, 4 cores, RV64GC) and `spacemit-k3` (SpacemiT K3, RVA23). `list_configs` is the authoritative list.

### Connect to a machine

`allocate` returns a `connection` object. It is returned once and cannot be fetched again, because the service does not store private keys. Its `instructions` field describes three steps:

1. Write `private_key` to `~/.ssh/<machine_id>` with mode `0600`.
2. Append `known_hosts` to `~/.ssh/rise-riscv-runner_known_hosts`. It pins the jumpbox host key and the machine's own host key.
3. Append `ssh_config` to `~/.ssh/config`.

Then:

```sh
ssh <machine_id>
```

The login user is `runner`. The connection goes through the jumpbox with a `ProxyCommand`, so no direct route to the machine is needed. If `allocate` returns while the machine is still `provisioning`, poll `status` until it is `ready`.

### Leases

A machine is reclaimed when its `lease_deadline` passes. A `status` or `keepalive` call renews the lease, and so does SSH traffic. No renewal goes past `hard_deadline`, which is the allocation time plus the `max_lifetime` of the token. Each token also caps the number of concurrent machines (`max_machines`).

Call `release` when the work is done, so the node returns to the pool.

## Run the service locally

`mcp` has no standalone mode: it needs a PostgreSQL database and a Kubernetes cluster with RISC-V nodes. Read [Do not share a cluster across databases](#do-not-share-a-cluster-across-databases) before pointing it at an existing cluster. For changes that do not need a live allocation, the tests cover the service with in-memory fakes:

```sh
cd control-plane
go test -race ./cmd/mcp/...
```

### Database

Apply the DDL from [MCP schemas](architecture/database#mcp-schemas) under the schema `mcp-staging`, then add a token. `mcp` stores the SHA-256 of each token, never the token itself:

```sh
openssl rand -hex 32 | tr -d '\n' > agent-token.local
sha256sum agent-token.local
```

```sql
INSERT INTO "mcp-staging".tokens (id, token_hash, description, max_machines, max_lifetime)
VALUES ('local-dev', decode('<hash>', 'hex'), 'local development', 1, interval '2 hours');
```

### Start the service

A secret set directly as an environment variable takes precedence over Scaleway Secret Manager, so a local run needs no Scaleway API key. From `control-plane/`:

```sh
PROD=false \
POSTGRES_URL='postgresql://...' \
K8S_KUBECONFIG="$(cat <kubeconfig file>)" \
MCP_PUBLIC_URL='https://<address the pods can reach>' \
MCP_JB_HOST_KEYS="$(gh variable get MCP_JB_HOST_KEYS --env staging --repo riseproject-dev/riscv-runner)" \
go run ./cmd/mcp
```

The service listens on port 8080. Check it with:

```sh
curl http://localhost:8080/health
```

Then register it as in [Register the server](#register-the-server), with `http://localhost:8080/mcp` as the URL and the content of `agent-token.local` as the token.

`PROD=false` selects the `mcp-staging` schema, the `riscv-runner-mcp-staging-` pod name prefix and the `:staging` image. The full list of variables is in the [`control-plane` README](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/README.md#configuration).

### Limits of a local run

Listing configs works with the setup above. A complete allocation, up to an SSH session, needs two more things:

- **The pods call the service back.** Each pod posts to `MCP_PUBLIC_URL` (`/runner/v1/ready`, then `/runner/v1/pulse`). `localhost` is not reachable from the cluster, so `MCP_PUBLIC_URL` must be a routable address or a tunnel to the local port. Without it, machines stay in `provisioning`.
- **The jumpbox asks its own `mcp` about keys.** The deployed staging jumpbox looks keys up in the deployed staging service, which does not know machines allocated by a local one. SSH works only through a jumpbox that points at the local service: run [`cmd/jumpbox`](https://github.com/riseproject-dev/riscv-runner/tree/main/control-plane/cmd/jumpbox) with `JUMPBOX_STAGING_MCP_URL` set to the local service and `JUMPBOX_HOST_KEYS_PEM` set to a host key, put the public half of that key in `MCP_JB_HOST_KEYS`, and set `MCP_JB_ADDR` to an address of that jumpbox that the pods can reach.

### Do not share a cluster across databases

The reaper deletes every MCP pod in the cluster that has no active row in its own database. It does not tell stages or instances apart. Two `mcp` instances on one cluster with different databases therefore delete each other's machines: a local service with its own database, pointed at the staging cluster, ends the machines of the deployed staging service within one reaper period, and the reverse.

Use a cluster that no other `mcp` instance serves. If the local service must run against a cluster that a deployed `mcp` also serves, give it the same database and schema as that instance, so both reapers see the same rows. The capacity check is then no longer serialized, because that lock is held per process.
