# Jumpbox deployment

The jumpbox serves SSH, which Scaleway Serverless Containers cannot carry. It runs instead on a Scaleway Ubuntu 26.04 VM as one container, managed by systemd through a [Podman Quadlet](https://docs.podman.io/en/latest/markdown/podman-systemd.unit.5.html) unit (`jumpbox.service`). [`cloud-init.yaml`](cloud-init.yaml) sets the VM up on first boot. The same process serves both stages, each on its own port and backed by that stage's `mcp` service:

The address is the server's Scaleway-provided DNS name, `internal.MCPJumpboxHost` in the control plane; recreating the server changes it.

| Stage | Address | `mcp` setting |
|---|---|---|
| prod | `347b1616-6284-463c-a350-d4525a71a792.pub.instances.scw.cloud:2022` | `MCP_JB_ADDR` and `MCP_JB_PORT` defaults in prod |
| staging | `347b1616-6284-463c-a350-d4525a71a792.pub.instances.scw.cloud:2222` | `MCP_JB_ADDR` and `MCP_JB_PORT` defaults in staging |

Both stages share the host keys, so the same public lines go in `MCP_JB_HOST_KEYS` for prod and staging. Tunnels are kept per stage: a staging pod is never reachable through the prod port. The VM's own sshd stays on port 22 for operators.

## Secrets

The secrets live in Scaleway Secret Manager (project `03a2e06e-e7c1-45a6-9f05-775d813c2e28`, `fr-par`). `cloud-init.yaml` holds only their IDs:

| Secret | Content |
|---|---|
| `rise-riscv-runner-jumpbox-host-keys` | One OpenSSH PEM host private key per enabled version |

Every time the service starts, `jumpbox-fetch-secrets` downloads every enabled version of each into `/run/jumpbox`, concatenated oldest first. That directory is tmpfs, readable only by root, removed when the service stops, and mounted read-only into the container. Plaintext secrets never hit disk.

The VM authenticates to Secret Manager with an API key stored in the server's `scw-secret-key` user-data entry, not in `cloud-init.yaml`. Scaleway serves user-data only to requests from a privileged source port, so only root on the VM can read it. The key belongs to a dedicated IAM application whose only policy grants `SecretManagerSecretAccess` and `SecretManagerReadOnly` on the project. The second is needed to list a secret's enabled versions, without which Scaleway answers 404. That policy covers every secret in the project, not just the jumpbox ones, so keep secrets the jumpbox must not read in another project.

## First deployment

1. Generate the host key, and it them in Secret Manager:

   ```sh
   ssh-keygen -t rsa -b 4096 -N '' -C '' -f jumpbox_host_key
   ```

   If you recreate a secret, update its ID in `cloud-init.yaml`. Set the public line of `jumpbox_host_key.pub` as `MCP_JB_HOST_KEYS` in each GitHub environment (`mcp` reads the token secrets itself, so update their IDs in `../serverless.yml` too), and publish the public key on the website. Then delete the local files.

2. Fill in the `mcp` URLs in `/etc/jumpbox/jumpbox.env` inside `cloud-init.yaml`.

3. Run the rest from this directory, in one shell. Every command names the project and zone explicitly, so nothing lands in the CLI's default project:

   ```sh
   P=03a2e06e-e7c1-45a6-9f05-775d813c2e28   # RISE - RISC-V Runners
   Z=fr-par-2
   ```

4. Create the IAM application and its policy:

   ```sh
   app=$(scw iam application create name=rise-riscv-runner-jumpbox -o json | jq -r .id)
   scw iam policy create name=rise-riscv-runner-jumpbox application-id="$app" \
       rules.0.permission-set-names.0=SecretManagerSecretAccess \
       rules.0.permission-set-names.1=SecretManagerReadOnly rules.0.project-ids.0="$P"
   ```

5. Create a security group that drops every inbound packet except SSH (22, operators), the two jumpbox ports, HTTPS (443, the WebSocket bridge) and ICMP, over IPv4 and IPv6. Stateful, so replies to the VM's own outbound traffic (Secret Manager, GHCR, the `mcp` services) still get in:

   ```sh
   sg=$(scw instance security-group create name=riscv-runner-jumpbox project-id="$P" zone="$Z" \
       inbound-default-policy=drop outbound-default-policy=accept stateful=true -o json | jq -r .security_group.id)
   for range in 0.0.0.0/0 ::/0; do
       for port in 22 2022 2222 443; do
           scw instance security-group create-rule security-group-id="$sg" zone="$Z" protocol=TCP \
               direction=inbound action=accept ip-range="$range" dest-port-from="$port" dest-port-to="$port"
       done
       scw instance security-group create-rule security-group-id="$sg" zone="$Z" protocol=ICMP \
           direction=inbound action=accept ip-range="$range"
   done
   ```

6. Create the server, stopped so it does not boot before it has its API key:

   ```sh
   id=$(scw instance server create name=riscv-runner-jumpbox type=POP2-2C-8G image=ubuntu_resolute \
       root-volume=sbs:50GB:5000 ip=both security-group-id="$sg" project-id="$P" zone="$Z" \
       cloud-init=@cloud-init.yaml stopped=true -o json | jq -r .id)
   ```

   This is a POP2-2C-8G on Ubuntu 26.04 (`ubuntu_resolute`) with a 50 GB, 5K IOPS block root volume and one public IPv4 and one public IPv6. Scaleway installs every SSH key of the project on the VM at boot, so whoever has a key in the project's IAM SSH keys can log in as `root`; add or remove keys there.

7. Create the API key and hand it straight to the server's user-data. The secret goes through a private tmpfs file and is never printed; nobody needs to see it, since only the VM uses it:

   ```sh
   (
       umask 077
       f=$(mktemp -p /dev/shm)
       scw iam api-key create application-id="$app" default-project-id="$P" \
           description=riscv-runner-jumpbox -o json | jq -j .secret_key > "$f"
       scw instance user-data set server-id="$id" zone="$Z" key=scw-secret-key content=@"$f" >/dev/null
       rm -f "$f"
   )
   scw instance server start "$id" zone="$Z"
   ```

   Do not run `scw instance user-data list` or `get` on this server: they print the key. If `jumpbox.service` cannot fetch the secrets, it keeps retrying every few seconds and comes up on its own once the key is fixed.

If the image on GHCR is private, log in on the VM with `podman login --authfile /etc/containers/auth.json ghcr.io`.

## Upgrade and operate

The service runs `jumpbox:prod`. The unit sets `AutoUpdate=registry`, and cloud-init enables `podman-auto-update.timer` (set to every minute): it pulls the tag that the deploy workflow moves after prod approval, and restarts the service if the image changed. To roll out right away, run `podman auto-update` on the VM.

- Logs: `journalctl -u jumpbox`. Every line carries `stage=prod` or `stage=staging`.
- A restart drops every tunnel and session on both stages; pods reconnect within seconds and agents retry.
- Change a token, the host key or the API key: follow [Operations: Secrets](https://riscv-runners.riseproject.dev/docs/operations/secrets). The jumpbox reads every enabled version of each secret when it starts, so a change takes effect at `systemctl restart jumpbox`.
- To change host keys without breaking pinned `known_hosts`, keep the old and the new key enabled in the host-keys secret, and both in `MCP_JB_HOST_KEYS`, until every machine allocated with the old key has ended. The jumpbox serves the oldest enabled key.
- cloud-init runs only on first boot. To change the configuration, edit the files on the VM, or recreate the server from the updated `cloud-init.yaml`.

## WebSocket bridge

A second container on the same VM, `wsbridge.service`, serves `wss://<host>/ssh/prod` and `wss://<host>/ssh/staging` on port 443 and forwards each WebSocket to the matching jumpbox port on localhost. One bridge serves both stages. It keeps its ACME certificate in the `wsbridge-certs` volume and holds one capability, `CAP_NET_BIND_SERVICE`, to bind port 443.

## Container hardening

The container uses the host network, so source IPs reach the per-IP rate limit and the audit log unchanged. It runs with a read-only root filesystem, `no-new-privileges`, and no capabilities: both ports are above 1024, so it needs no privilege to bind them.
