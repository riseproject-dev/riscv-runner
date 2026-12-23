# Jumpbox deployment

The jumpbox serves SSH, which Scaleway Serverless Containers cannot carry. It runs instead on an Ubuntu 26.04 VM as one container, managed by systemd through a [Podman Quadlet](https://docs.podman.io/en/latest/markdown/podman-systemd.unit.5.html) unit (`jumpbox.service`). The same process serves both stages, each on its own port and backed by that stage's `mcp` service:

| Stage | Address | `mcp` setting |
|---|---|---|
| prod | `jumpbox.riseproject.dev:2022` | `MCP_JB_ADDR` default in prod |
| staging | `jumpbox.riseproject.dev:2222` | `MCP_JB_ADDR` default in staging |

Both stages share the host keys, so the same public lines go in `MCP_JB_HOST_KEYS` for prod and staging. Tunnels are kept per stage: a staging pod is never reachable through the prod port. The VM's own sshd stays on port 22 for operators and Ansible.

## Layout

- [`jumpbox.yml`](jumpbox.yml): the playbook.
- [`roles/jumpbox/`](roles/jumpbox/): installs podman, stores the secrets, writes `/etc/jumpbox/jumpbox.env` and the Quadlet unit, and starts the service. Re-runs are idempotent and only restart the service when something changed.
- [`inventory.example.yml`](inventory.example.yml), [`group_vars/jumpbox/`](group_vars/jumpbox/): the VM and its settings.

## Secrets

The host keys and the two jumpbox tokens come from Ansible Vault (`group_vars/jumpbox/vault.yml`, gitignored). On the VM they never sit in plaintext on disk:

- `ansible.cfg` enables pipelining, so module arguments travel over stdin instead of a temp file.
- The role encrypts them with `systemd-creds` into `/etc/credstore.encrypted/`, bound to the VM's TPM2 when it has one, otherwise to `/var/lib/systemd/credential.secret`.
- At start, systemd decrypts them into an in-memory directory that exists only while the service runs, and the unit mounts it read-only into the container.

| Vault variable | Content |
|---|---|
| `vault_jumpbox_host_keys` | Concatenated OpenSSH PEM host private keys |
| `vault_jumpbox_prod_mcp_token` | `riscv_runner_jb_...` token; its SHA-256 is the prod `MCP_JB_TOKEN_SHA256` |
| `vault_jumpbox_staging_mcp_token` | Same for staging |

## First deployment

1. Generate the host key and the tokens:

   ```sh
   ssh-keygen -t ed25519 -N '' -C '' -f jumpbox_host_key
   echo "riscv_runner_jb_$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=')"   # once per stage
   ```

   Put the private key and the tokens in `group_vars/jumpbox/vault.yml` (see `vault.example.yml`), run `ansible-vault encrypt group_vars/jumpbox/vault.yml`, then delete the plaintext key. Set the public line of `jumpbox_host_key.pub` as `MCP_JB_HOST_KEYS` and `printf %s <token> | sha256sum | cut -d' ' -f1` as `MCP_JB_TOKEN_SHA256` in each GitHub environment, and publish the public key on the website.

2. Fill in the `mcp` URLs in `group_vars/jumpbox/vars.yml`, and copy `inventory.example.yml` to `inventory.yml`.

3. Allow inbound TCP 2022 and 2222 in the VM's security group.

4. Deploy:

   ```sh
   ansible-playbook jumpbox.yml --ask-vault-pass
   ```

   The play stops before starting the service if anything other than the jumpbox holds port 2022 or 2222.

If the image on GHCR is private, log in on the VM first with `podman login --authfile /etc/containers/auth.json ghcr.io`.

## Upgrade and operate

The service runs `jumpbox:prod` (`jumpbox_image`). The unit sets `AutoUpdate=registry`, and the role enables `podman-auto-update.timer`: once a day it pulls the tag that the deploy workflow moves after prod approval, and restarts the service if the image changed. To roll out right away, run `podman auto-update` on the VM. Set `jumpbox_auto_update: false` to opt out.

- Logs: `journalctl -u jumpbox`. Every line carries `stage=prod` or `stage=staging`.
- A restart drops every tunnel and session on both stages; pods reconnect within seconds and agents retry.
- Rotate a token or the host keys: update the vault and re-run the playbook. To change host keys without breaking pinned `known_hosts`, list the old and the new key together in `vault_jumpbox_host_keys` and `MCP_JB_HOST_KEYS` until every machine allocated with the old key has ended.

## Container hardening

The container uses the host network, so source IPs reach the per-IP rate limit and the audit log unchanged. It runs with a read-only root filesystem, `no-new-privileges`, and no capabilities: both ports are above 1024, so it needs no privilege to bind them.
