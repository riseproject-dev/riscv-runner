---
title: MCP Setup
nav_order: 5
---

# MCP Setup

The service exposes a remote [Model Context Protocol](https://modelcontextprotocol.io/) (MCP) server that gives AI agents short-lived RISC-V machines. An agent allocates a machine through MCP tools, then works on it over SSH.

Each machine is a fresh container on physical RISC-V hardware, with the same Ubuntu image and tools as the CI runners, Docker included.

## Requirements

- **An access token.** Access is not self-service. Request a token from the [RISE project team](https://github.com/riseproject-dev/riscv-runner/issues).
- **An MCP client** that supports remote servers over HTTP, such as Claude Code.
- **An OpenSSH client** on the computer the agent runs on.

## Add the server

The server URL is:

```
https://riseriscvrunnerappqdvknz9s-mcp.functions.fnc.fr-par.scw.cloud/mcp
```

With Claude Code:

```sh
claude mcp add --transport http rise-riscv-runner \
  https://riseriscvrunnerappqdvknz9s-mcp.functions.fnc.fr-par.scw.cloud/mcp \
  --header "Authorization: Bearer <token>"
```

For clients configured through a JSON file:

```json
{
  "mcpServers": {
    "rise-riscv-runner": {
      "type": "http",
      "url": "https://riseriscvrunnerappqdvknz9s-mcp.functions.fnc.fr-par.scw.cloud/mcp",
      "headers": {
        "Authorization": "Bearer <token>"
      }
    }
  }
}
```

Anyone who holds the token can allocate machines. Keep it out of files that are committed to a repository.

## Tools

| Tool | Purpose |
|---|---|
| `list_configs` | Lists the machine types that can be allocated, with free and total counts |
| `allocate` | Allocates a machine of a given type. Waits up to about 90 seconds for it to boot |
| `status` | Shows a machine and renews its lease by 15 minutes |
| `keepalive` | Renews the lease to between 15 and 60 minutes from now. Never shortens it |
| `release` | Releases a machine. Its SSH key stops working and the machine is deleted |
| `list_machines` | Lists the machines currently allocated with this token |

The machine types currently offered:

| Name | Hardware |
|---|---|
| `scaleway-em-rv1` | Scaleway Elastic Metal RV1 (T-Head TH1520, 4 cores, RV64GC) |
| `spacemit-k3` | SpacemiT K3 (RVA23) |

## Use a machine

Ask the agent for a RISC-V machine. It calls `list_configs`, then `allocate`, and sets up SSH from the result.

`allocate` returns the machine and a `connection` object: an SSH private key, `known_hosts` entries and an `ssh_config` block. The connection is returned only once, so the agent has to save it right away. Its `instructions` field lists the steps:

1. Write `private_key` to `~/.ssh/<machine_id>` with mode `0600`.
2. Append `known_hosts` to `~/.ssh/rise-riscv-runner_known_hosts`.
3. Append `ssh_config` to `~/.ssh/config`.

The machine is then reachable from the same computer, by the agent or by hand:

```sh
ssh <machine_id>
```

The login user is `runner`. If `allocate` returns while the machine is still `provisioning`, the agent polls `status` until it is `ready`.

## Leases and limits

- **Lease.** A machine is reclaimed when its `lease_deadline` passes. A `status` or `keepalive` call renews the lease, and so does SSH traffic. A machine with no renewal is reclaimed after 15 minutes.
- **Maximum lifetime.** No renewal goes past the machine's `hard_deadline`. The maximum lifetime is set per token.
- **Concurrent machines.** Each token has a limit on the number of machines allocated at the same time.
- **Nothing persists.** A released or reclaimed machine is deleted with everything on it. Copy results off the machine before that.

Call `release` when the work is done, so the hardware returns to the pool.
