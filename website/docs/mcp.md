---
title: MCP Setup
nav_order: 5
---

# MCP Setup

The MCP allocation service (`mcp`) is a remote [Model Context Protocol](https://modelcontextprotocol.io/) server that hands short-lived RISC-V machines to AI agents. An agent allocates a machine through MCP tools, then reaches it over SSH through the jumpbox.

Access is not self-service: agent tokens are issued by the operators of the service.

## Connect an agent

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
