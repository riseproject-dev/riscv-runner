---
title: Secrets
parent: Operations
nav_order: 3
---

# Secrets

Where each secret lives, how the services get it, and how to change one.

## How the services get their secrets

Scaleway Secret Manager (project `RISE - RISC-V Runners`, `fr-par`) is the source of truth. `ghfe`, `scheduler` and `mcp` read it themselves:

1. The deploy job runs [`control-plane/bin/deploy.sh`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/bin/deploy.sh). It mints a Scaleway API key for the stage's runtime IAM application (`rise-riscv-runner-app-staging` or `rise-riscv-runner-app-prod`), which may only read Secret Manager.
2. That key is the only secret a container is given, as `SECRET_MANAGER_API_KEY`. The secrets it must read are named by ID in plain variables (`POSTGRES_URL_SECRET_ID` and so on, in [`serverless.yml`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/serverless.yml)).
3. At startup, each binary reads the secrets it uses, and only those. If one cannot be read, the binary exits, the deploy fails, and the previous version keeps serving.
4. Once every container is ready, the deploy deletes the keys minted by earlier deploys. Each stage therefore holds one runtime key, replaced at every deploy.

What follows from this:

- **A new value reaches a service at its next deploy**, not before. Changing a secret is always: store the new value, deploy.
- **Three secrets accept an old and a new value together**: the webhook secret, the trace secret and the jumpbox token. The binaries accept every enabled version of these, so the other side (GitHub, the jumpbox, operators) can switch without an outage. For every other secret the binaries read the newest enabled version, and the issuing system (GitHub, PostgreSQL, Kubernetes, Scaleway) is what accepts old and new together.
- **A version left enabled is a value left valid.** After a change, old versions are deleted (`sm_prune`), and `sm_status` checks that every secret holds exactly one.
- **A cold start needs Secret Manager.** If it is down, a container that starts (after a deploy, or `ghfe` scaling up from zero) fails until it is back. Running instances are not affected.
- **Deploys are rolling.** Scaleway starts the new instance, sends it traffic once it answers `/health`, then stops the old one. `scheduler` and `mcp` briefly run two instances.

## Inventory

Read by the services at startup:

| Secret | Secret Manager (ID) | Read by | Issued by |
|---|---|---|---|
| Webhook secret | `rise-riscv-runner-ghapp-webhook-secret` (`f1999934-97fe-4545-9564-e4cda3149627`) | `ghfe` | a random value, set on both GitHub Apps |
| Trace secret | `rise-riscv-runner-trace-api-secret` (`892d2e8c-8e73-4d55-abdd-df4f87198c01`) | `ghfe`, `trace_installation.py` | a random value |
| Org App private key | `rise-riscv-runner-ghapp-org-private-key` (`a535d471-0ffd-4c6b-9543-838d9f199496`) | `ghfe`, `scheduler` | GitHub |
| Personal App private key | `rise-riscv-runner-ghapp-personal-private-key` (`8d918f43-78e0-4aca-a1dd-2b566257bd5e`) | `ghfe`, `scheduler` | GitHub |
| PostgreSQL URL | `rise-riscv-runner-postgres-url` (`8c5a2dbd-4dcd-4b81-9c82-e6499dd5d84a`) | `ghfe`, `scheduler`, `mcp` | Scaleway Managed Database |
| `gh-app` kubeconfig, staging | `rise-riscv-runner-kubeconfig-staging-gh-app` (`2aad52ac-1e47-43c5-b18d-72bf700e37d5`) | staging `scheduler`, `mcp` | the staging cluster |
| `gh-app` kubeconfig, prod | `rise-riscv-runner-kubeconfig-gh-app` (`04c93d80-9ae9-4269-a089-f471dc88e5a5`) | prod `scheduler`, `mcp` | the prod cluster |
| Jumpbox token, staging | `rise-riscv-runner-jumpbox-staging-mcp-token` (`f9996b47-e44c-44a5-a5b4-0a502bbb5d69`) | staging `mcp`, the jumpbox | a random value |
| Jumpbox token, prod | `rise-riscv-runner-jumpbox-prod-mcp-token` (`219fd116-ffce-45e3-8f07-717b7bd3d536`) | prod `mcp`, the jumpbox | a random value |
| Runtime API key | nowhere: it exists only in the containers | `ghfe`, `scheduler`, `mcp` | each deploy |

GitHub organization secrets (`riseproject-dev`, visible to `riscv-runner` only), read by the workflows themselves:

| GitHub secret | Secret Manager copy (ID) | Used by |
|---|---|---|
| `RISCV_RUNNER_SCW_SECRET_KEY` | none: a lost key is replaced, not recovered | `deploy.sh`, to deploy and to mint the runtime key (the CI IAM application, `6181e0c1-45c5-4a94-8fe4-389deabd5b58`) |
| `RISCV_RUNNER_STAGING_K8S_KUBECONFIG_GH_DEPLOY` | `rise-riscv-runner-kubeconfig-staging-gh-deploy` (`a8b0d918-39fa-4c1a-827c-2849ac4d43e1`) | staging device-plugin deploy |
| `RISCV_RUNNER_PROD_K8S_KUBECONFIG_GH_DEPLOY` | `rise-riscv-runner-kubeconfig-gh-deploy` (`a37829b7-3482-4615-86a2-745c8d740aab`) | prod device-plugin deploy |
| `RISEPROJECT_GHA_TESTING_APP_CLIENT_ID`, `RISEPROJECT_GHA_TESTING_APP_PRIVATE_KEY` | none | `deploy-runner.yml` (`test-runner`): GitHub App with `administration: write` on this repository, to register the smoke-test runner |
| `RISCV_RUNNER_SAMPLE_ACCESS_TOKEN`, `RISCV_RUNNER_SAMPLE_STAGING_ACCESS_TOKEN` | none | both deploy workflows: PATs that trigger the sample workflow after a deploy |

Outside both:

| Secret | Where | Used by |
|---|---|---|
| Jumpbox SSH host key | Secret Manager `rise-riscv-runner-jumpbox-host-keys` (`16c1de7a-eaa6-4384-a27d-e320a8e69890`); its public half is the `MCP_JB_HOST_KEYS` variable of the `staging` and `prod` environments | the jumpbox VM; MCP pods pin the public half |
| Jumpbox Scaleway API key (IAM application `rise-riscv-runner-jumpbox`) | user-data `scw-secret-key` of the `riscv-runner-jumpbox` VM | the jumpbox VM, to read its secrets |
| MCP agent tokens | Secret Manager `rise-riscv-runner-mcp-staging-agent-token` (`7dc69ac0-6e10-41ae-832d-d64e14c617be`) and `rise-riscv-runner-mcp-prod-agent-token` (`78db1d44-c777-4c7f-9b58-bd741134abd8`); their SHA-256 in the `tokens` table of `mcp-staging` and `mcp-prod` | MCP agents |

Both runtime applications and the jumpbox application can read every secret of the project. Keep a secret they must not read in another project.

## Changing a secret

Do this when a secret leaks, or may have. It works for one secret or for all of them. The service stays up throughout, with two exceptions: restarting the jumpbox drops its tunnels for a few seconds, and changing the [jumpbox host key](#jumpbox-host-key) cuts off the MCP machines that are running.

Every change is the same five steps:

| Step | What happens | Old value | New value |
|---|---|---|---|
| 1. Prepare | Open a terminal, load the commands | works | does not exist |
| 2. **New value** | Create the new credential in the system that issues it, store it in Secret Manager | works | exists, unused |
| 3. Deploy | The services load the new value | works | works |
| 4. **Revoke** | Move the other side to the new value, remove the old one from the issuing system, delete old Secret Manager versions | refused by the issuer | works |
| 5. Deploy and check | The services forget the old value | refused everywhere | works |

Rules:

- Use **one terminal** for all five steps. The commands keep their state in shell variables and in a private folder in `/dev/shm`.
- Copy each block as a whole, paste it, and press Enter.
- No command prints a secret. If one ever does, treat that secret as leaked too.
- If a command prints an error, or a check prints `FAIL`, **stop**. Do not go on to the next step. [If a deploy fails](#if-a-deploy-fails) covers the deploy.
- Do not leave a change half done. Between steps 2 and 4 the old and the new value are both valid.

After a leak, first stop the spread: cancel workflow runs that could print the secret again, delete the copy you can reach (`gh api -X DELETE repos/riseproject-dev/riscv-runner/actions/runs/<run id>/logs` for a run's logs), and fix on `main` whatever printed it. Assume the value was read.

### 1. Prepare

You need `bash`, `scw`, `gh`, `jq`, `openssl`, `curl`, `kubectl`, `python3` and `ssh-keygen`, a `scw` profile for the project, `gh` logged in as an owner of `riseproject-dev`, and SSH as root to both control planes and to the jumpbox. Use a machine nobody else is logged in to: a few commands pass secrets on their command line.

From a checkout of `main`:

```bash
bash
```

```bash
source scripts/secrets.sh
```

It prints the private folder and the three machine addresses. Then decide which secrets you change. After a leak whose extent you do not know, change **all** of them.

### 2. New value

Run the **New value** block of each secret you change, from [the sections below](#webhook-secret).

### 3. Deploy

```bash
deploy
```

This runs the deploy workflow on `main`: build, staging, then prod. It waits for you: open the link it prints, click **Review deployments**, tick **prod**, then **Approve and deploy**. It must end with `OK    deployed staging and prod`.

### 4. Revoke

Run the **Revoke** block of each secret you changed.

### 5. Deploy and check

```bash
deploy
```

Then run the **Check** block of each secret you changed, and these two:

```bash
sm_status
runtime_keys
```

Every line must print `OK`. `sm_status` fails for a secret that still holds an old version: run `sm_prune <name>` for it. Then delete the private folder and close the terminal:

```bash
rm -rf "$T"
```

### Webhook secret

GitHub signs every webhook with it. A GitHub App holds one secret, so `ghfe` accepts the old and the new one while GitHub is switched.

**New value**

```bash
sm_get webhook "$T/old/webhook"
openssl rand -hex 32 | tr -d '\n' > "$T/new/webhook"
sm_add webhook "$T/new/webhook"
```

**Revoke.** First check that `ghfe` accepts both values:

```bash
for v in old new; do
  accepted "staging webhook ($v)" "$(hook_code $GHFE_staging "$T/$v/webhook")"
  accepted "prod webhook ($v)" "$(hook_code $GHFE_prod "$T/$v/webhook")"
done
```

If all four print `OK`, give the new secret to both GitHub Apps, then delete the old version:

```bash
sm_get org-key "$T/org-key" && sm_get personal-key "$T/personal-key"
check "org App signs with the new secret" "$(hook_set "$T/org-key" $ORG_APP_ID "$T/new/webhook")" 200
check "personal App signs with the new secret" "$(hook_set "$T/personal-key" $PERSONAL_APP_ID "$T/new/webhook")" 200
sm_prune webhook
```

**Check.** The old secret is refused, and GitHub's last deliveries got a `200`:

```bash
for env in staging prod; do
  g=GHFE_$env
  refused "$env webhook (old)" "$(hook_code ${!g} "$T/old/webhook")"
  accepted "$env webhook (new)" "$(hook_code ${!g} "$T/new/webhook")"
done
hook_deliveries "$T/org-key" $ORG_APP_ID
```

A delivery with another status after the switch was lost: open the App settings, **Advanced**, and click **Redeliver** on it (possible for 3 days).

### Trace secret

Bearer token of `/trace/*`. Operators read it from Secret Manager when they need it, so there is no other side to switch.

**New value**

```bash
sm_get trace "$T/old/trace"
openssl rand -hex 32 | tr -d '\n' > "$T/new/trace"
sm_add trace "$T/new/trace"
```

**Revoke**

```bash
sm_prune trace
```

**Check**

```bash
for env in staging prod; do
  g=GHFE_$env
  refused "$env trace (old)" "$(trace_code ${!g} "$T/old/trace")"
  accepted "$env trace (new)" "$(trace_code ${!g} "$T/new/trace")"
done
```

### GitHub App private keys

GitHub issues them and accepts every key listed on an App, so the old and the new key both work until the old one is deleted. GitHub has no API for this: both steps happen in the browser.

**New value**

1. Open [the org App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners). Scroll to **Private keys**, click **Generate a private key**. Your browser downloads a `.pem` file.
2. Open [the personal App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-personal) and do the same.
3. Move both files into the private folder and check them. On WSL, set `DL=/mnt/c/Users/<your Windows user>/Downloads` instead of `~/Downloads`:

   ```bash
   DL=~/Downloads
   sm_get org-key "$T/old/org-key" && sm_get personal-key "$T/old/personal-key"
   mv "$(ls -t "$DL"/rise-risc-v-runners.20*.private-key.pem | head -1)" "$T/new/org-key"
   mv "$(ls -t "$DL"/rise-risc-v-runners-personal.20*.private-key.pem | head -1)" "$T/new/personal-key"
   check "new org App key works" "$(app_code "$T/new/org-key" $ORG_APP_ID)" 200
   check "new personal App key works" "$(app_code "$T/new/personal-key" $PERSONAL_APP_ID)" 200
   ```

4. If both checks print `OK`, store them:

   ```bash
   sm_add org-key "$T/new/org-key"
   sm_add personal-key "$T/new/personal-key"
   ```

**Revoke.** Print the fingerprint of each old key:

```bash
echo "org-key: $(app_fingerprint "$T/old/org-key")"
echo "personal-key: $(app_fingerprint "$T/old/personal-key")"
```

In [the org App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners), under **Private keys**, click **Delete** next to the key with the `org-key` fingerprint. Do the same in [the personal App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-personal) with the `personal-key` fingerprint. Then:

```bash
sm_prune org-key
sm_prune personal-key
```

**Check**

```bash
check "old org App key refused" "$(app_code "$T/old/org-key" $ORG_APP_ID)" 401
check "old personal App key refused" "$(app_code "$T/old/personal-key" $PERSONAL_APP_ID)" 401
check "new org App key works" "$(app_code "$T/new/org-key" $ORG_APP_ID)" 200
check "new personal App key works" "$(app_code "$T/new/personal-key" $PERSONAL_APP_ID)" 200
```

Installation tokens the services obtained with the old key stay valid for up to one hour.

### PostgreSQL

A PostgreSQL user has one password, so each change creates a new user (`app-<UTC date>`) next to the old one, then deletes the old one. The users own nothing: their rights come from the `app_owner` role, which owns every table (see [One-time setup](#one-time-setup)). Only one change per day is possible: the name is taken after that.

**New value**

```bash
sm_get pg-url "$T/old/pg-url"
pg_url_pw "$T/old/pg-url" > "$T/old/pg.pw"
OLD_PG_USER=$(pg_url_user "$T/old/pg-url"); echo "old database user: $OLD_PG_USER"
NEW_PG_USER=app-$TODAY
new_pw > "$T/new/pg.pw"
scw rdb user create instance-id=$DB_ID name=$NEW_PG_USER password="$(cat "$T/new/pg.pw")" is-admin=false >/dev/null && echo "created $NEW_PG_USER"
scw rdb privilege set instance-id=$DB_ID database-name=rdb user-name=$NEW_PG_USER permission=all >/dev/null
pg_admin_login
pg_as riscv-runner-admin "$T/admin.pw" <<< "GRANT app_owner TO \"$NEW_PG_USER\";"
check "$NEW_PG_USER can use every table" "$(pg_as $NEW_PG_USER "$T/new/pg.pw" <<'EOF'
SELECT count(*) > 0 AND bool_and(has_schema_privilege(n.oid, 'USAGE') AND has_table_privilege(c.oid, 'SELECT, INSERT, UPDATE, DELETE'))
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname IN ('prod', 'staging', 'mcp-prod', 'mcp-staging') AND c.relkind = 'r';
EOF
)" t
```

If the check prints `OK`, store the new URL:

```bash
pg_url_with "$T/old/pg-url" $NEW_PG_USER "$T/new/pg.pw" > "$T/new/pg-url"
sm_add pg-url "$T/new/pg-url"
```

**Revoke.** Close the old user's connections, delete it, then delete the old version:

```bash
pg_as "$OLD_PG_USER" "$T/old/pg.pw" <<< 'SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE usename = current_user AND pid <> pg_backend_pid();'
scw rdb user delete instance-id=$DB_ID name="$OLD_PG_USER" >/dev/null && echo "deleted $OLD_PG_USER"
sm_prune pg-url
```

**Check**

```bash
check "old database user refused" "$(pg_as "$OLD_PG_USER" "$T/old/pg.pw" <<< 'SELECT 1;' 2>/dev/null)" ""
check "new database user works" "$(pg_as $NEW_PG_USER "$T/new/pg.pw" <<< 'SELECT 1;')" 1
```

### Kubernetes credentials

The `gh-app` kubeconfig (read by `scheduler` and `mcp`) and the `gh-deploy` kubeconfig (a GitHub secret, used by `deploy-runner.yml`) of both clusters. Kubernetes cannot revoke a client certificate, so each change issues certificates for new user names (`gh-app-<STAMP>`, `gh-deploy-<STAMP>`), adds them to the RBAC bindings next to the old ones, then removes the old ones from the bindings.

**New value**

```bash
for env in staging prod; do
  cp=CP_$env; cp=${!cp}
  for role in gh-app gh-deploy; do
    sm_get kube-$env-$role "$T/old/kube-$env-$role"
    f="$T/new/kube-$env-$role"
    ssh root@$cp "kubeadm kubeconfig user --client-name=$role-$STAMP" 2>/dev/null > "$f"
    kubectl --kubeconfig "$f" config set-cluster "$(kubectl --kubeconfig "$f" config view -o jsonpath='{.clusters[0].name}')" --server="https://$cp:6443" >/dev/null
  done
  for b in $KUBE_BINDINGS; do
    ssh root@$cp "kubectl --kubeconfig /etc/kubernetes/admin.conf patch clusterrolebinding ${b%%:*} --type=json -p '[{\"op\":\"add\",\"path\":\"/subjects/-\",\"value\":{\"apiGroup\":\"rbac.authorization.k8s.io\",\"kind\":\"User\",\"name\":\"${b#*:}-$STAMP\"}}]'" >/dev/null && echo "$env: added ${b#*:}-$STAMP to ${b%%:*}"
  done
  check "$env new gh-app can create pods" "$(can_i "$T/new/kube-$env-gh-app" create pods)" yes
  check "$env new gh-app can list nodes" "$(can_i "$T/new/kube-$env-gh-app" list nodes)" yes
  check "$env new gh-deploy is cluster-admin" "$(can_i "$T/new/kube-$env-gh-deploy" '*' '*')" yes
done
```

If all six checks print `OK`, store them. The `gh-deploy` ones also go to GitHub:

```bash
for env in staging prod; do
  sm_add kube-$env-gh-app "$T/new/kube-$env-gh-app"
  sm_add kube-$env-gh-deploy "$T/new/kube-$env-gh-deploy"
  gh_put RISCV_RUNNER_${env^^}_K8S_KUBECONFIG_GH_DEPLOY "$T/new/kube-$env-gh-deploy"
done
```

**Revoke.** Each binding keeps only the new user, and `/etc/kubernetes/clusterroles.yml` is updated so reapplying it does not bring the old users back. The `grep` prints `3` for each cluster:

```bash
for env in staging prod; do
  cp=CP_$env; cp=${!cp}
  for b in $KUBE_BINDINGS; do
    ssh root@$cp "kubectl --kubeconfig /etc/kubernetes/admin.conf patch clusterrolebinding ${b%%:*} --type=merge -p '{\"subjects\":[{\"apiGroup\":\"rbac.authorization.k8s.io\",\"kind\":\"User\",\"name\":\"${b#*:}-$STAMP\"}]}'" >/dev/null && echo "$env: only ${b#*:}-$STAMP left in ${b%%:*}"
  done
  ssh root@$cp "sed -i -E 's/^( *name: )gh-(app|deploy)(-[0-9]{12})?\$/\1gh-\2-$STAMP/' /etc/kubernetes/clusterroles.yml && grep -cE 'name: gh-(app|deploy)-$STAMP\$' /etc/kubernetes/clusterroles.yml"
  sm_prune kube-$env-gh-app
  sm_prune kube-$env-gh-deploy
done
```

**Check**

```bash
for env in staging prod; do
  check "$env old gh-app cannot create pods" "$(can_i "$T/old/kube-$env-gh-app" create pods)" no
  check "$env old gh-deploy is not cluster-admin" "$(can_i "$T/old/kube-$env-gh-deploy" '*' '*')" no
  check "$env new gh-app can create pods" "$(can_i "$T/new/kube-$env-gh-app" create pods)" yes
  check "$env new gh-deploy is cluster-admin" "$(can_i "$T/new/kube-$env-gh-deploy" '*' '*')" yes
done
```

The old certificates stay valid until they expire (one year after they were issued) but carry no rights. Never reuse an old user name in a binding.

### Jumpbox tokens

The jumpbox presents its stage's token to `mcp`, which accepts the old and the new one until the jumpbox has restarted. Run step 3 right after this block: a jumpbox that restarts on its own before the deploy would present a token `mcp` does not accept yet.

**New value**

```bash
for env in staging prod; do
  sm_get jb-token-$env "$T/old/jb-token-$env"
  printf 'riscv_runner_jb_%s' "$(openssl rand -hex 32)" > "$T/new/jb-token-$env"
  sm_add jb-token-$env "$T/new/jb-token-$env"
done
```

**Revoke.** Restart the jumpbox so it loads the new tokens. Its tunnels drop, and MCP pods reconnect within seconds. The first command must print `active`:

```bash
ssh root@$JUMPBOX 'systemctl restart jumpbox && sleep 10 && systemctl is-active jumpbox'
for env in staging prod; do sm_prune jb-token-$env; done
```

**Check**

```bash
for env in staging prod; do
  m=MCP_$env
  refused "$env jumpbox token (old)" "$(lookup_code ${!m} "$T/old/jb-token-$env")"
  accepted "$env jumpbox token (new)" "$(lookup_code ${!m} "$T/new/jb-token-$env")"
done
```

### Scaleway API keys

**The runtime keys** need no step of their own: every deploy mints a new one and deletes the others. To revoke the current ones, run `deploy`.

**The CI key** (`RISCV_RUNNER_SCW_SECRET_KEY`) deploys the containers and mints the runtime keys. Scaleway accepts several keys per application, so the old one works until it is deleted.

**New value**

```bash
OLD_CI_KEYS=$(scw iam api-key list bearer-id=$CI_APP -o json | jq -r '[.[].access_key] | join(" ")'); echo "old CI keys: $OLD_CI_KEYS"
scw iam api-key create application-id=$CI_APP default-project-id=$PROJECT description=riscv-runner-ci-$STAMP -o json | jq -j .secret_key > "$T/new/ci-scw"
gh_put RISCV_RUNNER_SCW_SECRET_KEY "$T/new/ci-scw"
```

**Revoke.** The deploy of step 3 has proven that the new key works:

```bash
for k in $OLD_CI_KEYS; do scw iam api-key delete $k && echo "deleted $k"; done
```

**Check**

```bash
for k in $OLD_CI_KEYS; do check "CI key $k gone" "$(scw iam api-key get $k >/dev/null 2>&1 && echo exists)" ""; done
```

**The jumpbox key** lets the jumpbox VM read its secrets. It lives in the VM's user-data.

**New value**

```bash
OLD_JB_KEYS=$(scw iam api-key list bearer-id=$JB_APP -o json | jq -r '[.[].access_key] | join(" ")'); echo "old jumpbox keys: $OLD_JB_KEYS"
scw iam api-key create application-id=$JB_APP default-project-id=$PROJECT description=riscv-runner-jumpbox-$STAMP -o json | jq -j .secret_key > "$T/new/jb-scw"
scw instance user-data set server-id=$JUMPBOX_ID key=scw-secret-key content=@"$T/new/jb-scw" zone=fr-par-2 >/dev/null && echo "jumpbox key: set"
```

**Revoke.** Restart the jumpbox so it reads its secrets with the new key, then delete the old ones. The first command must print `active`:

```bash
ssh root@$JUMPBOX 'systemctl restart jumpbox && sleep 10 && systemctl is-active jumpbox'
for k in $OLD_JB_KEYS; do scw iam api-key delete $k && echo "deleted $k"; done
```

**Check**

```bash
for k in $OLD_JB_KEYS; do check "jumpbox key $k gone" "$(scw iam api-key get $k >/dev/null 2>&1 && echo exists)" ""; done
check "jumpbox running" "$(ssh root@$JUMPBOX systemctl is-active jumpbox)" active
```

### Jumpbox host key

MCP pods and agents pin the jumpbox's public host key. Pods created after step 3 trust the old and the new key. **Machines allocated before step 3 lose their tunnel for good** when the jumpbox restarts with the new key: their users must allocate new ones. If the key did not leak, wait for those machines to end before the Revoke block. Run step 3 right after the New value block: a jumpbox that restarts on its own before the deploy would serve a key no pod trusts yet.

**New value**

```bash
ssh-keygen -q -t rsa -b 4096 -m PEM -N '' -C '' -f "$T/new/host-key"
sm_add host-keys "$T/new/host-key"
for env in staging prod; do
  gh variable get MCP_JB_HOST_KEYS --env $env --repo $REPO > "$T/old/host-keys-$env.pub"
  { cat "$T/old/host-keys-$env.pub"; echo; cat "$T/new/host-key.pub"; } | gh variable set MCP_JB_HOST_KEYS --env $env --repo $REPO && echo "$env MCP_JB_HOST_KEYS: old and new"
done
```

**Revoke.** Restart the jumpbox, check that it serves the new key, then trust only that one:

```bash
ssh root@$JUMPBOX 'systemctl restart jumpbox && sleep 10 && systemctl is-active jumpbox'
for env in staging prod; do
  port=JB_PORT_$env
  check "$env jumpbox serves the new host key" "$(ssh-keyscan -t rsa -p ${!port} $JUMPBOX 2>/dev/null | awk '{print $2, $3}')" "$(awk '{print $1, $2}' "$T/new/host-key.pub")"
  gh variable set MCP_JB_HOST_KEYS --env $env --repo $REPO < "$T/new/host-key.pub" && echo "$env MCP_JB_HOST_KEYS: new only"
done
sm_prune host-keys
```

**Check**

```bash
for env in staging prod; do check "$env trusts one host key" "$(gh variable get MCP_JB_HOST_KEYS --env $env --repo $REPO | grep -c .)" 1; done
```

Publish the new public key wherever the old one was published.

### MCP agent tokens

An agent's token is a row of the `tokens` table. The change adds a row for the new token, with the same limits, then disables the old row. `mcp` reads the table at each request, so these need no deploy.

**New value**

```bash
sm_get pg-url "$T/pg-url" && pg_url_pw "$T/pg-url" > "$T/pg.pw" && PG_USER=$(pg_url_user "$T/pg-url")
for env in staging prod; do
  sm_get agent-token-$env "$T/old/agent-token-$env"
  openssl rand -hex 32 | tr -d '\n' > "$T/new/agent-token-$env"
  check "$env agent token added" "$(pg_as "$PG_USER" "$T/pg.pw" <<EOF
INSERT INTO "mcp-$env".tokens (id, token_hash, description, max_machines, max_lifetime)
SELECT 'agent-$STAMP', sha256(convert_to('$(cat "$T/new/agent-token-$env")', 'UTF8')), description, max_machines, max_lifetime
FROM "mcp-$env".tokens WHERE token_hash = sha256(convert_to('$(cat "$T/old/agent-token-$env")', 'UTF8'))
RETURNING id;
EOF
)" agent-$STAMP
  sm_add agent-token-$env "$T/new/agent-token-$env"
done
```

Give the new tokens to the agents that use them. Each one reads its token from Secret Manager (`rise-riscv-runner-mcp-<stage>-agent-token`).

**Revoke.** If you also change the PostgreSQL user, run this block before the PostgreSQL one:

```bash
for env in staging prod; do
  check "$env old agent token disabled" "$(pg_as "$PG_USER" "$T/pg.pw" <<EOF
UPDATE "mcp-$env".tokens SET disabled = true
WHERE token_hash = sha256(convert_to('$(cat "$T/old/agent-token-$env")', 'UTF8'))
RETURNING disabled;
EOF
)" t
  sm_prune agent-token-$env
done
```

**Check**

```bash
for env in staging prod; do
  m=MCP_$env
  refused "$env agent token (old)" "$(agent_code ${!m} "$T/old/agent-token-$env")"
  accepted "$env agent token (new)" "$(agent_code ${!m} "$T/new/agent-token-$env")"
done
```

## If a deploy fails

The service is still up: Scaleway keeps the previous version serving. It does so **for 24 hours**. After that, a container whose deploy failed stops answering, so fix it the same day.

1. Find the cause. Open the failed container's logs in the Scaleway console (**Serverless Containers**, the namespace, the container, **Logs**). A binary that cannot start prints one `init:` line:

   | Log line | Cause | Fix |
   |---|---|---|
   | `unreadable secrets: X (secret <id>): ... HTTP 404` | The secret has no enabled version, or the ID in `serverless.yml` is wrong | Store a version (`sm_add`), or fix the ID |
   | `unreadable secrets: ... HTTP 403` | The runtime application may not read Secret Manager | Give it back its policy ([One-time setup](#one-time-setup), step 1) |
   | `unreadable secrets: ... HTTP 401` | The runtime key was deleted by hand | Deploy again |
   | `missing required env: ...` | A variable is not set in `serverless.yml` or in the workflow | Set it |
   | `init gh:`, `init k8s:`, `init db:` | The newest version of that secret is malformed | `sm_undo <name>` deletes that version, so the previous one is read again. Then redo its **New value** block |

   A value that is well formed but wrong (a password PostgreSQL refuses) does not always fail the deploy. That is why each **New value** block checks the credential before it stores it.

2. The Serverless plugin refuses to update a container whose last deploy failed (status `error`). Once the cause is fixed, redeploy that container by hand. It restarts with the key of the failed deploy, which was kept for this:

   ```bash
   scw container container list region=fr-par -o json | jq -r '.[] | "\(.id)  \(.name)  \(.status)"'
   scw container container redeploy <container id> region=fr-par
   ```

   On a `scw` older than 2.56, the last command is `scw container container deploy`.

3. Run `deploy` again. A deploy that succeeds deletes every earlier runtime key, including those failed deploys left behind.

`deploy.sh` refuses to mint a key when a stage already holds 10, which takes ten failed deploys in a row. Find out why they fail first. Then delete the keys in between, keeping the oldest (the last deploy that worked) and the newest, and deploy at once: until that deploy succeeds, a container that restarts may fail to read its secrets.

```bash
scw iam api-key list bearer-id=$(runtime_app staging) -o json | jq -r '.[] | "\(.access_key)  \(.created_at)  \(.description)"'
scw iam api-key delete <access key>
```

## One-time setup

**1. Runtime applications.** One IAM application per stage, allowed to list and read the project's secrets, and nothing else. Its ID goes in the `SCW_RUNTIME_APPLICATION_ID` variable of the GitHub environment:

```bash
for env in staging prod; do
  app=$(scw iam application create name=rise-riscv-runner-app-$env -o json | jq -r .id)
  scw iam policy create name=rise-riscv-runner-app-$env application-id=$app \
    rules.0.permission-set-names.0=SecretManagerReadOnly \
    rules.0.permission-set-names.1=SecretManagerSecretAccess \
    rules.0.project-ids.0=$PROJECT >/dev/null
  gh variable set SCW_RUNTIME_APPLICATION_ID --env $env --repo $REPO --body $app && echo "$env runtime application: $app"
done
```

**2. Let the CI key mint runtime keys.** The CI application needs `IAMApplicationManager`, which Scaleway only grants for a whole Organization:

```bash
scw iam policy create name=rise-riscv-runner-ci-api-keys application-id=$CI_APP \
  rules.0.permission-set-names.0=IAMApplicationManager \
  rules.0.organization-id=$(scw iam application get $CI_APP -o json | jq -r .organization_id) >/dev/null && echo "CI application: can manage application API keys"
```

With it, the CI key can create an API key for any application of the Organization. Treat `RISCV_RUNNER_SCW_SECRET_KEY` accordingly.

**3. Remove the CI key from Secret Manager.** The runtime applications can read every secret of the project, so a copy of the CI key there would let a container mint keys:

```bash
scw secret secret delete 8e2b3847-2788-4d2d-9c63-7435f09e2249 region=fr-par && echo "deleted rise-riscv-runner-scw-api-key"
```

**4. One version per secret.** `ghfe` and `mcp` accept every enabled version of the webhook secret, the trace secret and the jumpbox tokens. An old version that is still enabled would be accepted again:

```bash
sm_status
```

Run `sm_prune <name>` for each line that prints `FAIL`, until all print `OK`.

**5. Deploy**, then check that each stage holds one runtime key:

```bash
deploy
runtime_keys
```

**6. Delete the GitHub secrets the deploy no longer reads**, and the repository copies from before them. `not found` errors are fine:

```bash
for s in GHAPP_WEBHOOK_SECRET GHAPP_ORG_PRIVATE_KEY GHAPP_PERSONAL_PRIVATE_KEY POSTGRES_URL TRACE_API_SECRET STAGING_K8S_KUBECONFIG_GH_APP PROD_K8S_KUBECONFIG_GH_APP STAGING_MCP_JB_TOKEN_SHA256 PROD_MCP_JB_TOKEN_SHA256; do
  gh secret delete RISCV_RUNNER_$s --org $ORG
done
for s in GHAPP_ORG_PRIVATE_KEY GHAPP_PERSONAL_PRIVATE_KEY GHAPP_WEBHOOK_SECRET POSTGRES_URL TRACE_API_SECRET SCW_ACCESS_KEY_ID SCW_SECRET_KEY; do gh secret delete $s --repo $REPO; done
for env in staging prod; do for s in K8S_KUBECONFIG K8S_KUBECONFIG_GH_APP K8S_KUBECONFIG_GH_DEPLOY; do gh secret delete $s --repo $REPO --env $env; done; done
```

**7. PostgreSQL roles.** Skip this if `riscv-runner-admin` already exists (`scw rdb user list instance-id=$DB_ID -o json | jq -r '.[].name'`). `riscv-runner-admin` hands out the `app_owner` role. Its password is reset each time it is used and stored nowhere.

1. Install the PostgreSQL client on the prod control plane:

   ```bash
   ssh root@$CP_prod 'apt-get update -q >/dev/null && apt-get install -y -q postgresql-client >/dev/null && psql --version'
   ```

2. Create `riscv-runner-admin` and check that it can create roles:

   ```bash
   new_pw > "$T/admin.pw"
   scw rdb user create instance-id=$DB_ID name=riscv-runner-admin password="$(cat "$T/admin.pw")" is-admin=true >/dev/null
   scw rdb instance wait $DB_ID >/dev/null
   check "riscv-runner-admin can create roles" "$(pg_as riscv-runner-admin "$T/admin.pw" <<< 'SELECT rolcreaterole FROM pg_roles WHERE rolname = current_user;')" t
   ```

3. Create `app_owner` and give it every table:

   ```bash
   sm_get pg-url "$T/old/pg-url"
   pg_url_pw "$T/old/pg-url" > "$T/old/pg.pw"
   OLD_PG_USER=$(pg_url_user "$T/old/pg-url"); echo "current database user: $OLD_PG_USER"
   pg_as riscv-runner-admin "$T/admin.pw" <<EOF
   CREATE ROLE app_owner NOLOGIN;
   GRANT app_owner TO "$OLD_PG_USER";
   EOF
   pg_as "$OLD_PG_USER" "$T/old/pg.pw" <<< 'REASSIGN OWNED BY CURRENT_USER TO app_owner;'
   check "everything belongs to app_owner" "$(pg_as riscv-runner-admin "$T/admin.pw" <<'EOF'
   SELECT n.nspname || '.' || c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE n.nspname IN ('prod', 'staging', 'mcp-prod', 'mcp-staging') AND c.relowner <> 'app_owner'::regrole
   UNION ALL
   SELECT nspname FROM pg_namespace
   WHERE nspname IN ('prod', 'staging', 'mcp-prod', 'mcp-staging') AND nspowner <> 'app_owner'::regrole;
   EOF
   )" ""
   ```

   From now on, apply DDL changes after `SET ROLE app_owner;`, so new tables belong to `app_owner` too.

## Not covered

These are not changed by the steps above:

- `rise-riscv-runner-jumpbox-ansible-password` in Secret Manager: its use is not documented.
- `cockpit_metrics_token` and `github_probe_token` on the runner nodes, set by `scripts/scw.py` through Ansible.
- `RISEPROJECT_GHA_TESTING_APP_PRIVATE_KEY`, an org secret also used by `riseproject-dev/github-actions-runner`.
- `RISCV_RUNNER_SAMPLE_ACCESS_TOKEN` and `RISCV_RUNNER_SAMPLE_STAGING_ACCESS_TOKEN`, personal access tokens.
- The org secrets `GHAPP_ORG_PRIVATE_KEY`, `GHAPP_PERSONAL_PRIVATE_KEY`, `GHAPP_WEBHOOK_SECRET`, `POSTGRES_URL`, `REDIS_URL` and `SCW_ACCESS_KEY_ID`, left over from `riseproject-dev/riscv-runner-app`.
- The Kubernetes cluster CAs and node join tokens.
