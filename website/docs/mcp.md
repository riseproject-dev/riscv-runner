---
title: MCP Setup
nav_order: 5
---

# MCP Setup

The service exposes a remote [Model Context Protocol](https://modelcontextprotocol.io/) (MCP) server that gives AI agents short-lived RISC-V machines. An agent allocates a machine through MCP tools, then works on it over SSH.

Each machine is a fresh container on physical RISC-V hardware, with the same Ubuntu image and tools as the CI runners, Docker included.

## Requirements

- **A GitHub account.** Users sign in with GitHub. The service only reads the account's ID and login. Workflows authenticate differently, see [From a GitHub Actions workflow](#from-a-github-actions-workflow).
- **An MCP client** that supports remote servers over HTTP and OAuth sign-in, such as Claude Code.
- **An OpenSSH client** on the computer the agent runs on.

## Add the server

The server URL is:

```
https://riseriscvrunnerappqdvknz9s-mcp.functions.fnc.fr-par.scw.cloud/mcp
```

With Claude Code:

```sh
claude mcp add --transport http rise-riscv-runner \
  https://riseriscvrunnerappqdvknz9s-mcp.functions.fnc.fr-par.scw.cloud/mcp
```

For clients configured through a JSON file:

```json
{
  "mcpServers": {
    "rise-riscv-runner": {
      "type": "http",
      "url": "https://riseriscvrunnerappqdvknz9s-mcp.functions.fnc.fr-par.scw.cloud/mcp"
    }
  }
}
```

Then sign in from the client. In Claude Code, run `/mcp`, select the server and choose to authenticate. The browser opens GitHub, then a page of the service that asks to confirm which agent gets access. The client stores the resulting token and renews it; signing in again is needed after 30 days without use.

## From a GitHub Actions workflow

A workflow has no browser to sign in with. It proves which repository it runs in with the OIDC token of the run, and receives an access token valid for six hours, the longest a job runs on a GitHub-hosted runner. No secret is stored in the repository.

1. Install the [RISE RISC-V Runners MCP](https://github.com/apps/rise-risc-v-runners-mcp/installations/new) GitHub App on the account that owns the repository. It covers every repository of that account: GitHub offers no choice of repositories. The App requests no permission.
2. Give the job the `id-token: write` permission, and exchange the token before starting the agent:

```yaml
jobs:
  agent:
    runs-on: ubuntu-latest
    permissions:
      id-token: write
      contents: read
    env:
      MCP_URL: https://riseriscvrunnerappqdvknz9s-mcp.functions.fnc.fr-par.scw.cloud
    steps:
      - name: Get an access token
        run: |
          oidc=$(curl -fsS -H "Authorization: bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
            "$ACTIONS_ID_TOKEN_REQUEST_URL&audience=$MCP_URL/mcp" | jq -r .value)
          token=$(curl -sS "$MCP_URL/oauth/token" \
            --data-urlencode grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer \
            --data-urlencode "assertion=$oidc" | jq -r '.access_token // error(.error_description)')
          echo "::add-mask::$token"
          echo "RISE_RISCV_RUNNER_TOKEN=$token" >> "$GITHUB_ENV"
      - name: Add the server
        run: |
          claude mcp add --transport http rise-riscv-runner "$MCP_URL/mcp" \
            --header "Authorization: Bearer $RISE_RISCV_RUNNER_TOKEN"
```

The machines of a workflow count against the account that owns the repository, a user or an organization, with the limits below. A job on a self-hosted runner that lasts longer repeats the first step.

### GitHub Agentic Workflows

The MCP gateway of [GitHub Agentic Workflows](https://github.github.com/gh-aw/) requests the OIDC token itself and sends it with each call, so the workflow needs no step and handles no token:

```yaml
permissions:
  id-token: write
mcp-servers:
  rise-riscv-runner:
    url: "https://riseriscvrunnerappqdvknz9s-mcp.functions.fnc.fr-par.scw.cloud/mcp"
    auth:
      type: github-oidc
      audience: "https://riseriscvrunnerappqdvknz9s-mcp.functions.fnc.fr-par.scw.cloud/mcp"
```

The audience is the server URL, `/mcp` included.

A pull request from a fork runs without the `id-token: write` permission, so it cannot get a token.

## Tools

| Tool | Purpose |
|---|---|
| `list_configs` | Lists the machine types that can be allocated, with free and total counts |
| `allocate` | Allocates a machine of a given type. Waits up to about 90 seconds for it to boot |
| `status` | Shows a machine and renews its lease by 15 minutes |
| `keepalive` | Renews the lease to between 15 and 60 minutes from now. Never shortens it |
| `release` | Releases a machine. Its SSH key stops working and the machine is deleted |
| `list_machines` | Lists the machines currently allocated by the user |

The machine type offered to every user is `scaleway/scaleway-em-rv1`: Scaleway Elastic Metal RV1 (T-Head TH1520, 4 cores, RV64GC). Other boards are granted per user: request one from the [RISE project team](https://github.com/riseproject-dev/riscv-runner/issues).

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

Some networks only let HTTPS out, and block the jumpbox's SSH port. Where the service offers it, the connection also carries `ssh_config_websocket`: the same configuration, with the hop to the jumpbox carried over a WebSocket on port 443. Use it in place of `ssh_config`. It needs [websocat](https://github.com/vi/websocat) on the agent's computer.

The login user is `runner`. If `allocate` returns while the machine is still `provisioning`, the agent polls `status` until it is `ready`.

## Leases and limits

- **Lease.** A machine is reclaimed when its `lease_deadline` passes. A `status` or `keepalive` call renews the lease, and so does SSH traffic. A machine with no renewal is reclaimed after 15 minutes.
- **Maximum lifetime.** No renewal goes past the machine's `hard_deadline`. The maximum lifetime is four hours, unless the user was granted more.
- **Concurrent machines.** A user holds one machine at a time, unless granted more.
- **Nothing persists.** A released or reclaimed machine is deleted with everything on it. Copy results off the machine before that.

Call `release` when the work is done, so the hardware returns to the pool.
