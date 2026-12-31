---
title: Secrets
parent: Operations
nav_order: 3
---

# Secrets

Where each secret lives, how the services get it, and how to change one.

## How the services get their secrets

Scaleway Secret Manager (project `RISE - RISC-V Runners`, `fr-par`) is the source of truth. `ghfe`, `scheduler` and `mcp` read it themselves (the `dashboard` does not, see [below](#the-dashboard)):

1. The deploy job gives each of these containers one secret: the Scaleway API key in the `SCW_SECRET_KEY` GitHub secret, as `SECRET_MANAGER_API_KEY`. It is the key the job itself deploys with.
2. The secrets a container must read are named by ID in plain variables (`POSTGRES_URL_SECRET_ID` and so on, in [`serverless.yml`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/serverless.yml)).
3. At startup, each binary reads the secrets it uses, and only those. If one cannot be read, the binary exits, the deploy fails, and the previous version keeps serving.

What follows from this:

- **A new value reaches a service at its next deploy**, not before. Changing a secret is always: store the new value, deploy.
- **Three secrets accept an old and a new value together**: the webhook secret, the trace secret and the jumpbox host key. The binaries read every enabled version of these, so the other side (GitHub, operators, MCP pods and agents) can switch without an outage. For every other secret the binaries read the newest enabled version, and the issuing system (GitHub, PostgreSQL, Kubernetes, Scaleway) is what accepts old and new together.
- **A version left enabled is a value left valid.** Every change ends by deleting the old versions, so that each secret holds exactly one.
- **A cold start needs Secret Manager.** If it is down, a container that starts (after a deploy, or `ghfe` scaling up from zero) fails until it is back. Running instances are not affected.
- **These containers hold the key that deploys them.** It can read every secret of the project and change the containers. A key of their own, limited to reading Secret Manager, is not in place yet.
- **Deploys are rolling.** Scaleway starts the new instance, sends it traffic once it answers `/health`, then stops the old one. `scheduler` and `mcp` briefly run two instances.

### The dashboard

The [`dashboard`](../architecture/dashboard) is public and has no authentication, so it does not hold the Scaleway API key. The deploy job reads its two secrets from Secret Manager, by name, and gives it the values as `POSTGRES_URL` and `K8S_KUBECONFIG`. Both are read-only credentials that no other service uses:

- The PostgreSQL user can `SELECT` what the pages show ([Dashboard rights](../architecture/database#dashboard-rights)). It cannot read the keys, the token hashes, the OAuth tables or the webhook payloads.
- The Kubernetes user `gh-dashboard` can `get` and `list` nodes, pods and events. It cannot read Kubernetes secrets or pod logs.

If either secret cannot be read, the deploy job stops before it changes any container. As for the other services, a new value reaches the dashboard at its next deploy. To replace or recreate them, see [Dashboard user](#dashboard-user) and [Kubernetes](#kubernetes).

## Inventory

Read by the services at startup, or by the deploy for the dashboard:

| Secret | Secret Manager (ID) | Read by | Issued by |
|---|---|---|---|
| Webhook secret | `rise-riscv-runner-ghapp-webhook-secret` (`f1999934-97fe-4545-9564-e4cda3149627`) | `ghfe` | a random value, set on both GitHub Apps |
| Trace secret | `rise-riscv-runner-trace-api-secret` (`892d2e8c-8e73-4d55-abdd-df4f87198c01`) | `ghfe`, `trace_installation.py` | a random value |
| Org App private key | `rise-riscv-runner-ghapp-org-private-key` (`a535d471-0ffd-4c6b-9543-838d9f199496`) | `ghfe`, `scheduler` | GitHub |
| Personal App private key | `rise-riscv-runner-ghapp-personal-private-key` (`8d918f43-78e0-4aca-a1dd-2b566257bd5e`) | `ghfe`, `scheduler` | GitHub |
| PostgreSQL URL | `rise-riscv-runner-postgres-url` (`8c5a2dbd-4dcd-4b81-9c82-e6499dd5d84a`) | `ghfe`, `scheduler`, `mcp` | Scaleway Managed Database |
| `gh-app` kubeconfig, staging | `rise-riscv-runner-kubeconfig-staging-gh-app` (`2aad52ac-1e47-43c5-b18d-72bf700e37d5`) | staging `scheduler`, `mcp` | the staging cluster |
| `gh-app` kubeconfig, prod | `rise-riscv-runner-kubeconfig-gh-app` (`04c93d80-9ae9-4269-a089-f471dc88e5a5`) | prod `scheduler`, `mcp` | the prod cluster |
| Dashboard PostgreSQL URL | `rise-riscv-runner-dashboard-postgres-url` (looked up by name) | the deploy, for `dashboard` | Scaleway Managed Database |
| `gh-dashboard` kubeconfig, staging | `rise-riscv-runner-kubeconfig-staging-gh-dashboard` (looked up by name) | the deploy, for staging `dashboard` | the staging cluster |
| `gh-dashboard` kubeconfig, prod | `rise-riscv-runner-kubeconfig-gh-dashboard` (looked up by name) | the deploy, for prod `dashboard` | the prod cluster |
| MCP sign-in client secret | `rise-riscv-runner-mcp-github-client-secret` (`b72f26dd-ac76-4bd4-9c51-a1c6ca452b5c`) | `mcp` | GitHub (the MCP sign-in App) |
| MCP sign-in private key | `rise-riscv-runner-mcp-github-private-key` (`e122bff2-8276-48ce-8657-4ae42e840d1f`) | `mcp` | GitHub (the MCP sign-in App) |
| Scaleway API key | `rise-riscv-runner-scw-api-key` (`8e2b3847-2788-4d2d-9c63-7435f09e2249`); given to the containers by the deploy | `ghfe`, `scheduler`, `mcp` | Scaleway IAM (the CI application, `6181e0c1-45c5-4a94-8fe4-389deabd5b58`) |

GitHub organization secrets (`riseproject-dev`, visible to `riscv-runner` only), read by the workflows themselves:

| GitHub secret | Secret Manager copy (ID) | Used by |
|---|---|---|
| `SCW_SECRET_KEY` | `rise-riscv-runner-scw-api-key` (`8e2b3847-2788-4d2d-9c63-7435f09e2249`) | the control-plane deploy, which also gives it to `ghfe`, `scheduler` and `mcp` |
| `RISEPROJECT_GHA_TESTING_APP_CLIENT_ID`, `RISEPROJECT_GHA_TESTING_APP_PRIVATE_KEY` | none | `deploy-runner.yml` (`test-runner`): GitHub App with `administration: write` on this repository, to register the smoke-test runner |
| `RISCV_RUNNER_SAMPLE_ACCESS_TOKEN`, `RISCV_RUNNER_SAMPLE_STAGING_ACCESS_TOKEN` | none | both deploy workflows: PATs that trigger the sample workflow after a deploy |

Outside both:

| Secret | Where | Used by |
|---|---|---|
| Jumpbox SSH host key | Secret Manager `rise-riscv-runner-jumpbox-host-keys` (`16c1de7a-eaa6-4384-a27d-e320a8e69890`); its public half is the `MCP_JB_HOST_KEYS` variable of the `staging` and `prod` environments | the jumpbox VM; MCP pods pin the public half |
| Jumpbox Scaleway API key (IAM application `rise-riscv-runner-jumpbox`) | user-data `scw-secret-key` of the `riscv-runner-jumpbox` VM | the jumpbox VM, to read its secrets |
| MCP sign-in tokens | held by each user's agent; their SHA-256 in the `oauth_grants` table of `mcp-staging` and `mcp-prod` | MCP agents of users who signed in with GitHub |

The CI application (and so every container but the dashboard) and the jumpbox application can read every secret of the project. Keep a secret they must not read in another project.

## Changing a secret

Do this when a secret leaks, or may have. Each section below covers one system and is complete on its own: run its blocks from top to bottom, one block at a time, and read what each prints before running the next. After a leak whose extent is unknown, do every section.

Every section has the same shape:

1. Create the new credential in the system that issues it. The old one keeps working.
2. Store it in Secret Manager as a new version.
3. Deploy, so the services load it.
4. Remove the old credential from the system that issued it.
5. Delete the old version from Secret Manager.

Rules:

- If a command prints an error, **stop**. Do not run the next block.
- Finish a section once it is started. In the middle of it, the old and the new credential are both valid.
- After a leak, first stop the spread: cancel workflow runs that could print the secret again, delete the logs that show it, and fix on `main` whatever printed it. Assume the value was read.

### Before you start

You need `scw`, `gh`, `jq`, `openssl`, `kubectl`, `curl` and `ssh`, a `scw` profile for the project, `gh` logged in as an owner of `riseproject-dev`, and SSH as root to both control planes and to the jumpbox. Use a machine nobody else is logged in to: a few commands pass a secret on their command line.

Use one `bash` terminal for a whole section. Files created from now on are readable by you only:

```bash
umask 077
```

Work in a folder that lives in memory. Every file name in the sections below is relative to it:

```bash
mkdir /dev/shm/secrets && cd /dev/shm/secrets
```

When everything is done, delete it:

```bash
cd ~ && rm -rf /dev/shm/secrets
```

### Deploy

Several steps say "Deploy". That means this command:

```bash
gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
```

Then open [the workflow's runs](https://github.com/riseproject-dev/riscv-runner/actions/workflows/deploy-control-plane.yml) and open the new run. Wait for the staging job to turn green, click **Review deployments**, tick **prod**, click **Approve and deploy**, and wait for the whole run to turn green. Do not go on before it is green. If it turns red, see [If a deploy fails](#if-a-deploy-fails).

## PostgreSQL

A PostgreSQL user has one password, so the change creates a new user (`app-<UTC date>`) next to the old one, then deletes the old one. The users own nothing: their rights come from the `app_owner` role, which owns every table. Only one change per day is possible, because the name is taken after that.

The database only accepts connections from the private network, so `psql` runs on the prod control plane.

The dashboard has a user of its own: see [Dashboard user](#dashboard-user).

1. Choose the name of the new user. It prints the name:

   ```bash
   NEW_USER=app-$(date -u +%Y%m%d); echo $NEW_USER
   ```

2. Find the prod control plane. It prints an IP address:

   ```bash
   CP=$(scw instance server list zone=fr-par-2 name=riscv-runner-control-plane-0 -o json | jq -r '.[0].public_ip.address'); echo $CP
   ```

3. Save the current URL, and read the name of the old user from it. It prints the name:

   ```bash
   scw secret version access 8c5a2dbd-4dcd-4b81-9c82-e6499dd5d84a revision=latest_enabled raw=true region=fr-par > pg-url.old
   ```

   ```bash
   OLD_USER=$(sed -E 's|.*//([^:]+):.*|\1|' pg-url.old); echo $OLD_USER
   ```

4. Generate the new password:

   ```bash
   echo "$(openssl rand -hex 24)-Aa1" > pg.password
   ```

5. Create the new user and give it access to the database:

   ```bash
   scw rdb user create instance-id=218abfc6-35d1-4f57-a3f4-77b90562ba43 name=$NEW_USER password="$(cat pg.password)" is-admin=false
   ```

   ```bash
   scw rdb privilege set instance-id=218abfc6-35d1-4f57-a3f4-77b90562ba43 database-name=rdb user-name=$NEW_USER permission=all
   ```

6. Give the admin user `riscv-runner-admin` a fresh password. That password is used once and stored nowhere:

   ```bash
   echo "$(openssl rand -hex 24)-Aa1" > admin.password
   ```

   ```bash
   scw rdb user update instance-id=218abfc6-35d1-4f57-a3f4-77b90562ba43 name=riscv-runner-admin password="$(cat admin.password)"
   ```

   ```bash
   scw rdb instance wait 218abfc6-35d1-4f57-a3f4-77b90562ba43
   ```

7. Print the admin password and copy it:

   ```bash
   cat admin.password
   ```

8. Open a database session as the admin. Paste the password when asked:

   ```bash
   ssh -t root@$CP psql -h 172.16.16.38 -U riscv-runner-admin rdb
   ```

9. At the `rdb=>` prompt, make the new user a member of `app_owner`. Replace the name with the one step 1 printed. It must answer `GRANT ROLE`:

   ```sql
   GRANT app_owner TO "app-20270131";
   ```

   Then leave the session:

   ```sql
   \q
   ```

10. Write the new URL: the old one with the new user and password:

    ```bash
    sed -E "s|//[^@]+@|//$NEW_USER:$(cat pg.password)@|" pg-url.old > pg-url.new
    ```

11. Check that the new URL works. It must print a number, not an error:

    ```bash
    ssh root@$CP 'psql "$(cat)" -c "SELECT count(*) FROM prod.jobs"' < pg-url.new
    ```

12. Store the new URL:

    ```bash
    scw secret version create 8c5a2dbd-4dcd-4b81-9c82-e6499dd5d84a data=@pg-url.new region=fr-par
    ```

13. [Deploy](#deploy). The services now connect as the new user:

    ```bash
    gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
    ```

14. Delete the old user:

    ```bash
    scw rdb user delete instance-id=218abfc6-35d1-4f57-a3f4-77b90562ba43 name=$OLD_USER
    ```

15. Check that the old URL is refused. It must print an authentication error:

    ```bash
    ssh root@$CP 'psql "$(cat)" -c "SELECT 1"' < pg-url.old
    ```

16. Delete the old version from Secret Manager. List the versions, then delete every revision except the highest one:

    ```bash
    scw secret version list 8c5a2dbd-4dcd-4b81-9c82-e6499dd5d84a region=fr-par
    ```

    ```bash
    scw secret version delete 8c5a2dbd-4dcd-4b81-9c82-e6499dd5d84a revision=<number> region=fr-par
    ```

### Dashboard user

Do this in the terminal of the section above, or run its steps 2 and 6 first: it needs `$CP` and a fresh `admin.password`. The rights come from the `dashboard_reader` role, so the new user needs nothing else.

If there is no current user to replace, skip steps 6 and 7, and change these:

- The secret does not exist: create it with `scw secret secret create name=rise-riscv-runner-dashboard-postgres-url project-id=03a2e06e-e7c1-45a6-9f05-775d813c2e28 region=fr-par`.
- It has no usable version: in step 1, set `DASH_SECRET` only, then `cp pg-url.old dash-url.old`. `pg-url.old` comes from step 3 of the section above.
- The role does not exist: create it and give it its rights ([Dashboard rights](../architecture/database#dashboard-rights)) before step 3.

1. Find the secret, and save the current URL. The last command prints the name of the old user:

   ```bash
   DASH_SECRET=$(scw secret secret list name=rise-riscv-runner-dashboard-postgres-url region=fr-par -o json | jq -er '.[0].id'); echo $DASH_SECRET
   scw secret version access $DASH_SECRET revision=latest_enabled raw=true region=fr-par > dash-url.old
   OLD_DASH_USER=$(sed -E 's|.*//([^:]+):.*|\1|' dash-url.old); echo $OLD_DASH_USER
   ```

2. Create the new user. Do not use `scw rdb privilege set`: it grants more than the dashboard may have:

   ```bash
   NEW_DASH_USER=dashboard-$(date -u +%Y%m%d); echo $NEW_DASH_USER
   echo "$(openssl rand -hex 24)-Aa1" > dash.password
   scw rdb user create instance-id=218abfc6-35d1-4f57-a3f4-77b90562ba43 name=$NEW_DASH_USER password="$(cat dash.password)" is-admin=false
   ```

3. Open a database session as the admin, with the password that `cat admin.password` prints:

   ```bash
   ssh -t root@$CP psql -h 172.16.16.38 -U riscv-runner-admin rdb
   ```

   Make the new user a member of `dashboard_reader`. Replace the name with the one step 2 printed:

   ```sql
   GRANT dashboard_reader TO "dashboard-20270131";
   \q
   ```

4. Write the new URL, then check it. The first query must print a number, the second must answer `permission denied`:

   ```bash
   sed -E "s|//[^@]+@|//$NEW_DASH_USER:$(cat dash.password)@|" dash-url.old > dash-url.new
   ssh root@$CP 'psql "$(cat)" -c "SELECT count(*) FROM prod.jobs"' < dash-url.new
   ssh root@$CP 'psql "$(cat)" -c "SELECT pod_token_hash FROM \"mcp-prod\".machines LIMIT 1"' < dash-url.new
   ```

5. Store it, then [deploy](#deploy):

   ```bash
   scw secret version create $DASH_SECRET data=@dash-url.new region=fr-par
   ```

6. Delete the old user, and check that its URL is refused. The last command must print an authentication error:

   ```bash
   scw rdb user delete instance-id=218abfc6-35d1-4f57-a3f4-77b90562ba43 name=$OLD_DASH_USER
   ssh root@$CP 'psql "$(cat)" -c "SELECT 1"' < dash-url.old
   ```

7. Delete the old version from Secret Manager. List the versions, then delete every revision except the highest one:

   ```bash
   scw secret version list $DASH_SECRET region=fr-par
   scw secret version delete $DASH_SECRET revision=<number> region=fr-par
   ```

## Kubernetes

Each cluster issues three credentials: the `gh-app` kubeconfig (read by `scheduler` and `mcp`), the `gh-dashboard` kubeconfig (given to `dashboard` by the deploy) and the `gh-deploy` kubeconfig (a GitHub secret, used by `deploy-runner.yml`). Kubernetes cannot revoke a client certificate, so the change issues certificates for new user names (`gh-app-<time>`, `gh-dashboard-<time>`, `gh-deploy-<time>`), gives them the rights, then takes the rights away from the old names.

Do the whole section for one cluster, then again for the other.

If the dashboard has no credential to replace, skip the commands that use `gh-dashboard.old`, and do this once step 2 is done. The first command is for a missing secret, the others for missing rights:

```bash
scw secret secret create name=$DASHBOARD_NAME project-id=03a2e06e-e7c1-45a6-9f05-775d813c2e28 region=fr-par
ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf create clusterrole gh-dashboard-reader --verb=get,list --resource=nodes,pods,events
ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf create clusterrolebinding gh-dashboard-reader-binding --clusterrole=gh-dashboard-reader --user=gh-dashboard
```

1. Choose the cluster. For staging:

   ```bash
   CP_NAME=riscv-runner-control-plane-staging-0
   APP_SECRET=2aad52ac-1e47-43c5-b18d-72bf700e37d5
   DEPLOY_SECRET=a8b0d918-39fa-4c1a-827c-2849ac4d43e1
   DASHBOARD_NAME=rise-riscv-runner-kubeconfig-staging-gh-dashboard
   ```

   For prod:

   ```bash
   CP_NAME=riscv-runner-control-plane-0
   APP_SECRET=04c93d80-9ae9-4269-a089-f471dc88e5a5
   DEPLOY_SECRET=a37829b7-3482-4615-86a2-745c8d740aab
   DASHBOARD_NAME=rise-riscv-runner-kubeconfig-gh-dashboard
   ```

2. Find its control plane. It prints an IP address:

   ```bash
   CP=$(scw instance server list zone=fr-par-2 name=$CP_NAME -o json | jq -r '.[0].public_ip.address'); echo $CP
   ```

3. Choose the suffix of the new user names. It prints the suffix:

   ```bash
   STAMP=$(date -u +%Y%m%d%H%M); echo $STAMP
   ```

4. Find the secret of the dashboard. It prints an ID:

   ```bash
   DASHBOARD_SECRET=$(scw secret secret list name=$DASHBOARD_NAME region=fr-par -o json | jq -er '.[0].id'); echo $DASHBOARD_SECRET
   ```

5. Save the current kubeconfigs, to check at the end that they are refused:

   ```bash
   scw secret version access $APP_SECRET revision=latest_enabled raw=true region=fr-par > gh-app.old
   scw secret version access $DEPLOY_SECRET revision=latest_enabled raw=true region=fr-par > gh-deploy.old
   scw secret version access $DASHBOARD_SECRET revision=latest_enabled raw=true region=fr-par > gh-dashboard.old
   ```

6. Issue the new kubeconfigs:

   ```bash
   ssh root@$CP kubeadm kubeconfig user --client-name=gh-app-$STAMP > gh-app.new
   ssh root@$CP kubeadm kubeconfig user --client-name=gh-deploy-$STAMP > gh-deploy.new
   ssh root@$CP kubeadm kubeconfig user --client-name=gh-dashboard-$STAMP > gh-dashboard.new
   ```

7. Point them at the public address of the control plane:

   ```bash
   sed -i -E "s|server: .*|server: https://$CP:6443|" gh-app.new gh-deploy.new gh-dashboard.new
   ```

8. Give the new users their rights. The old users keep theirs for now:

   ```bash
   ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf set subject clusterrolebinding gh-app-edit-binding --user=gh-app-$STAMP
   ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf set subject clusterrolebinding gh-app-node-reader-binding --user=gh-app-$STAMP
   ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf set subject clusterrolebinding gh-deploy-cluster-admin-binding --user=gh-deploy-$STAMP
   ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf set subject clusterrolebinding gh-dashboard-reader-binding --user=gh-dashboard-$STAMP
   ```

9. Check the new kubeconfigs. Each of these must print `yes`, except the last one, which must print `no`:

   ```bash
   kubectl --kubeconfig gh-app.new auth can-i create pods
   kubectl --kubeconfig gh-app.new auth can-i list nodes
   kubectl --kubeconfig gh-deploy.new auth can-i '*' '*'
   kubectl --kubeconfig gh-dashboard.new auth can-i list pods
   kubectl --kubeconfig gh-dashboard.new auth can-i get secrets
   ```

10. Store them. The `gh-deploy` one also goes to GitHub:

    ```bash
    scw secret version create $APP_SECRET data=@gh-app.new region=fr-par
    scw secret version create $DEPLOY_SECRET data=@gh-deploy.new region=fr-par
    scw secret version create $DASHBOARD_SECRET data=@gh-dashboard.new region=fr-par
    ```

11. [Deploy](#deploy). `scheduler` and `mcp` now use the new `gh-app` kubeconfig, and `dashboard` the new `gh-dashboard` one:

    ```bash
    gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
    ```

12. Take the rights away from the old users: each binding is replaced by one that names the new user only:

    ```bash
    ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf create clusterrolebinding gh-app-edit-binding --clusterrole=edit --user=gh-app-$STAMP --dry-run=client -o yaml | ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf replace -f -
    ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf create clusterrolebinding gh-app-node-reader-binding --clusterrole=gh-app-node-reader --user=gh-app-$STAMP --dry-run=client -o yaml | ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf replace -f -
    ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf create clusterrolebinding gh-deploy-cluster-admin-binding --clusterrole=cluster-admin --user=gh-deploy-$STAMP --dry-run=client -o yaml | ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf replace -f -
    ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf create clusterrolebinding gh-dashboard-reader-binding --clusterrole=gh-dashboard-reader --user=gh-dashboard-$STAMP --dry-run=client -o yaml | ssh root@$CP kubectl --kubeconfig /etc/kubernetes/admin.conf replace -f -
    ```

13. Put the new names in `/etc/kubernetes/clusterroles.yml` too, so that applying that file again does not bring the old users back. The second command must print four lines:

    ```bash
    ssh root@$CP "sed -i -E 's/name: gh-(app|deploy|dashboard)(-[0-9]+)?\$/name: gh-\1-$STAMP/' /etc/kubernetes/clusterroles.yml"
    ssh root@$CP grep -n "name: gh-.*-$STAMP" /etc/kubernetes/clusterroles.yml
    ```

14. Check that the old kubeconfigs have no rights left. Each of these must print `no`:

    ```bash
    kubectl --kubeconfig gh-app.old auth can-i create pods
    kubectl --kubeconfig gh-deploy.old auth can-i '*' '*'
    kubectl --kubeconfig gh-dashboard.old auth can-i list pods
    ```

15. Delete the old versions from Secret Manager. For each of the three secrets, list the versions, then delete every revision except the highest one:

    ```bash
    scw secret version list $APP_SECRET region=fr-par
    scw secret version delete $APP_SECRET revision=<number> region=fr-par
    scw secret version list $DEPLOY_SECRET region=fr-par
    scw secret version delete $DEPLOY_SECRET revision=<number> region=fr-par
    scw secret version list $DASHBOARD_SECRET region=fr-par
    scw secret version delete $DASHBOARD_SECRET revision=<number> region=fr-par
    ```

16. Remove the files before doing the other cluster:

    ```bash
    rm gh-app.old gh-app.new gh-deploy.old gh-deploy.new gh-dashboard.old gh-dashboard.new
    ```

The old certificates stay valid until they expire (one year after they were issued) but carry no rights. Never put an old user name back in a binding.

## GitHub Apps

There are three Apps. [The org App](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners) and [the personal App](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-personal) run the CI service: they share one webhook secret and each has its own private key. [The MCP sign-in App](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-mcp) identifies the users of `mcp` and the accounts whose workflows may use it: it has a client secret and a private key, no webhook and no permission.

### Webhook secret

GitHub signs every webhook with it. An App holds one webhook secret at a time, so `ghfe` accepts the old and the new one while GitHub is switched.

1. Generate the new secret:

   ```bash
   openssl rand -hex 32 | tr -d '\n' > webhook.new
   ```

2. Store it:

   ```bash
   scw secret version create f1999934-97fe-4545-9564-e4cda3149627 data=@webhook.new region=fr-par
   ```

3. [Deploy](#deploy). `ghfe` now accepts both secrets:

   ```bash
   gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
   ```

4. Copy the new secret to the clipboard. On macOS use `pbcopy` instead of `clip.exe`, on Linux `xclip -selection clipboard`:

   ```bash
   clip.exe < webhook.new
   ```

5. Open [the org App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners). Under **Webhook**, paste into **Webhook secret**, then click **Save changes** at the bottom of the page.
6. Do the same in [the personal App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-personal). Then copy something else, so the secret leaves the clipboard.
7. Delete the old version from Secret Manager. List the versions, then delete every revision except the highest one:

   ```bash
   scw secret version list f1999934-97fe-4545-9564-e4cda3149627 region=fr-par
   ```

   ```bash
   scw secret version delete f1999934-97fe-4545-9564-e4cda3149627 revision=<number> region=fr-par
   ```

8. [Deploy](#deploy). `ghfe` forgets the old secret:

   ```bash
   gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
   ```

9. In each App's settings, open **Advanced**. Under **Recent deliveries**, the deliveries made after step 6 must have a green tick. One that failed was lost: click **Redeliver** on it (possible for 3 days).

### Private keys

GitHub accepts every key listed on an App, so the old and the new key both work until the old one is deleted. GitHub has no API for keys: they are created and deleted in the browser.

1. Open [the org App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners). Under **Private keys**, click **Generate a private key**. The browser downloads a `.pem` file.
2. Do the same in [the personal App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-personal).
3. Move both files here. On WSL, the downloads folder is `/mnt/c/Users/<your Windows user>/Downloads`:

   ```bash
   mv ~/Downloads/rise-risc-v-runners.20*.private-key.pem org-key.new
   ```

   ```bash
   mv ~/Downloads/rise-risc-v-runners-personal.20*.private-key.pem personal-key.new
   ```

4. Check both files. Each of these must print `RSA key ok`:

   ```bash
   openssl rsa -in org-key.new -check -noout
   ```

   ```bash
   openssl rsa -in personal-key.new -check -noout
   ```

5. Store them:

   ```bash
   scw secret version create a535d471-0ffd-4c6b-9543-838d9f199496 data=@org-key.new region=fr-par
   ```

   ```bash
   scw secret version create 8d918f43-78e0-4aca-a1dd-2b566257bd5e data=@personal-key.new region=fr-par
   ```

6. [Deploy](#deploy). The services now sign with the new keys:

   ```bash
   gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
   ```

7. Print the fingerprint of the new org key:

   ```bash
   openssl rsa -in org-key.new -pubout -outform DER | openssl sha256 -binary | openssl base64
   ```

   In [the org App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners), under **Private keys**, keep the key whose fingerprint is `SHA256:` followed by that value. Click **Delete** on every other key.

8. Print the fingerprint of the new personal key:

   ```bash
   openssl rsa -in personal-key.new -pubout -outform DER | openssl sha256 -binary | openssl base64
   ```

   In [the personal App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-personal), keep the key with that fingerprint and delete every other key.

9. Delete the old versions from Secret Manager. For each of the two secrets, list the versions, then delete every revision except the highest one:

   ```bash
   scw secret version list a535d471-0ffd-4c6b-9543-838d9f199496 region=fr-par
   ```

   ```bash
   scw secret version delete a535d471-0ffd-4c6b-9543-838d9f199496 revision=<number> region=fr-par
   ```

   ```bash
   scw secret version list 8d918f43-78e0-4aca-a1dd-2b566257bd5e region=fr-par
   ```

   ```bash
   scw secret version delete 8d918f43-78e0-4aca-a1dd-2b566257bd5e revision=<number> region=fr-par
   ```

Installation tokens the services obtained with an old key stay valid for up to one hour.

### MCP sign-in client secret

`mcp` sends it to GitHub when a user signs in, to prove that the request comes from the MCP sign-in App. Whoever holds it, together with the public client ID, can pose as the App towards GitHub. It gives no access to `mcp` and none to a user's GitHub account. GitHub accepts every client secret listed on the App, so the old and the new one both work until the old one is deleted. GitHub has no API for client secrets: they are created and deleted in the browser.

Users who are already signed in are not affected: their agents hold tokens issued by `mcp`, which do not depend on this secret. To end those sessions, see [MCP sign-in tokens](#mcp-sign-in-tokens).

1. Open [the MCP sign-in App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-mcp). Under **Client secrets**, click **Generate a new client secret**. GitHub shows it once. Copy it.
2. Save it to a file. Run this, paste the secret, then press Enter. Nothing is shown while pasting:

   ```bash
   read -rs SECRET && printf '%s' "$SECRET" > mcp-client-secret.new && unset SECRET
   ```

   Then copy something else, so the secret leaves the clipboard.

3. Check the file. It must print `40`, or `41` with some terminals that add a newline:

   ```bash
   wc -c < mcp-client-secret.new
   ```

4. Store it:

   ```bash
   scw secret version create b72f26dd-ac76-4bd4-9c51-a1c6ca452b5c data=@mcp-client-secret.new region=fr-par
   ```

5. [Deploy](#deploy). `mcp` now signs users in with the new secret:

   ```bash
   gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
   ```

6. Check that signing in works with the new secret. In Claude Code, run `/mcp`, select the prod server, choose **Clear authentication**, then **Authenticate**, and go through the GitHub page and the consent page. The server must end up `connected`. If GitHub or `mcp` shows an error instead, **stop**: the old secret still works, so users are not affected. Look for `GitHub sign-in failed` in the `mcp` logs.
7. Back in [the MCP sign-in App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-mcp), under **Client secrets**, each secret shows its last characters and when it was last used. Keep the one whose last characters match `tail -c 8 mcp-client-secret.new`, and click **Delete** on every other client secret.
8. Delete the old version from Secret Manager. List the versions, then delete every revision except the highest one:

   ```bash
   scw secret version list b72f26dd-ac76-4bd4-9c51-a1c6ca452b5c region=fr-par
   ```

   ```bash
   scw secret version delete b72f26dd-ac76-4bd4-9c51-a1c6ca452b5c revision=<number> region=fr-par
   ```

### MCP sign-in private key

`mcp` signs with it the requests that ask GitHub where the MCP sign-in App is installed, which is what lets a GitHub Actions workflow of an account that installed the App get a token. The App has no permission: whoever holds the key learns which accounts installed the App, and nothing about their repositories. GitHub accepts every private key listed on the App, so the old and the new key both work until the old one is deleted.

Users and workflows that already hold a token are not affected.

1. Open [the MCP sign-in App settings](https://github.com/organizations/riseproject-dev/settings/apps/rise-risc-v-runners-mcp). Under **Private keys**, click **Generate a private key**. The browser downloads a `.pem` file.
2. Move the file here. On WSL, the downloads folder is `/mnt/c/Users/<your Windows user>/Downloads`:

   ```bash
   mv ~/Downloads/rise-risc-v-runners-mcp.20*.private-key.pem mcp-key.new
   ```

3. Check the file. It must print `RSA key ok`:

   ```bash
   openssl rsa -in mcp-key.new -check -noout
   ```

4. Store it:

   ```bash
   scw secret version create e122bff2-8276-48ce-8657-4ae42e840d1f data=@mcp-key.new region=fr-par
   ```

5. [Deploy](#deploy). `mcp` now signs with the new key:

   ```bash
   gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
   ```

6. Check that a workflow of a repository with the App installed still gets a token ([From a GitHub Actions workflow](../mcp#from-a-github-actions-workflow)). If it answers `could not reach GitHub`, **stop**: the old key still works, so fix the new version before going on.
7. Print the fingerprint of the new key:

   ```bash
   openssl rsa -in mcp-key.new -pubout -outform DER | openssl sha256 -binary | openssl base64
   ```

   Back in the App settings, under **Private keys**, keep the key whose fingerprint is `SHA256:` followed by that value. Click **Delete** on every other key.

8. Delete the old version from Secret Manager. List the versions, then delete every revision except the highest one:

   ```bash
   scw secret version list e122bff2-8276-48ce-8657-4ae42e840d1f region=fr-par
   ```

   ```bash
   scw secret version delete e122bff2-8276-48ce-8657-4ae42e840d1f revision=<number> region=fr-par
   ```

9. Delete the file:

   ```bash
   rm mcp-key.new
   ```

The client ID is not a secret. It is the `MCP_GITHUB_CLIENT_ID` variable of the `staging` and `prod` environments, and it changes only if the App is created again.

If the App is ever created again, these are its settings: no permission, no webhook, "Request user authorization (OAuth) during installation" and "Enable Device Flow" off, installable on any account, and one **Callback URL** per stage, `<MCP_PUBLIC_URL>/oauth/github/callback`. Accounts install it to let their workflows use the service. Then set `MCP_GITHUB_CLIENT_ID` to its client ID, store a client secret and a private key as above, and deploy.

## Trace secret

Bearer token of the `/trace/*` endpoints of `ghfe`. Operators read it from Secret Manager each time they need it, so nothing else has to be switched.

1. Generate the new secret:

   ```bash
   openssl rand -hex 32 | tr -d '\n' > trace.new
   ```

2. Store it:

   ```bash
   scw secret version create 892d2e8c-8e73-4d55-abdd-df4f87198c01 data=@trace.new region=fr-par
   ```

3. Delete the old version from Secret Manager. List the versions, then delete every revision except the highest one:

   ```bash
   scw secret version list 892d2e8c-8e73-4d55-abdd-df4f87198c01 region=fr-par
   ```

   ```bash
   scw secret version delete 892d2e8c-8e73-4d55-abdd-df4f87198c01 revision=<number> region=fr-par
   ```

4. [Deploy](#deploy). `ghfe` accepts the new secret and forgets the old one:

   ```bash
   gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
   ```

5. Check the new secret on prod. It must print anything but `401`:

   ```bash
   curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $(cat trace.new)" https://riseriscvrunnerappqdvknz9s-ghfe.functions.fnc.fr-par.scw.cloud/trace/entity/1
   ```

## Jumpbox

The jumpbox VM holds two credentials: its SSH host key, and the Scaleway API key it reads the first with. It reads them when its service starts, so each change ends with a restart. A restart drops the tunnels, and MCP pods reconnect within seconds.

Every part below needs the address of the jumpbox. It prints an IP address:

```bash
JUMPBOX=$(scw instance server list zone=fr-par-2 name=riscv-runner-jumpbox -o json | jq -r '.[0].public_ip.address'); echo $JUMPBOX
```

### Host key

MCP pods and agents pin the public half of the jumpbox's SSH host key, in the `MCP_JB_HOST_KEYS` variable, when their machine is allocated. Machines allocated after step 4 trust the old and the new key. Machines allocated before step 4 trust the old key only, so step 5 waits for them to end before the jumpbox switches keys in step 6.

The jumpbox reads every enabled version of the secret, oldest first. It serves the first key of each type and signs its key lookups with all of them. Until step 6 it therefore keeps serving the old key, even if it restarts on its own.

1. Generate the new key. It creates `host-key.new` and `host-key.new.pub`:

   ```bash
   ssh-keygen -q -t rsa -b 4096 -m PEM -N '' -C '' -f host-key.new
   ```

2. Store the private half as a new version. The old version stays enabled:

   ```bash
   scw secret version create 16c1de7a-eaa6-4384-a27d-e320a8e69890 data=@host-key.new region=fr-par
   ```

3. Add the public half to `MCP_JB_HOST_KEYS`, next to the old one, on both stages:

   ```bash
   gh variable get MCP_JB_HOST_KEYS --env staging --repo riseproject-dev/riscv-runner > host-keys-staging.old
   ```

   ```bash
   cat host-keys-staging.old host-key.new.pub | gh variable set MCP_JB_HOST_KEYS --env staging --repo riseproject-dev/riscv-runner
   ```

   ```bash
   gh variable get MCP_JB_HOST_KEYS --env prod --repo riseproject-dev/riscv-runner > host-keys-prod.old
   ```

   ```bash
   cat host-keys-prod.old host-key.new.pub | gh variable set MCP_JB_HOST_KEYS --env prod --repo riseproject-dev/riscv-runner
   ```

4. [Deploy](#deploy). New pods, their agents and `mcp` trust both keys:

   ```bash
   gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
   ```

5. Wait until every machine allocated before the deploy of step 4 has ended. No machine outlives the `MaxLifetime` of its token, so wait for the longest one in `MCPUserConfigs` ([`internal/mcp.go`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/internal/mcp.go)), counted from the end of that deploy.

   If the key leaked, do not wait. **The machines allocated before step 4 then lose their tunnel for good** in step 6: their users must allocate new ones.

6. Delete the old version from Secret Manager and restart the jumpbox, so it serves the new key. List the versions, then delete every revision except the highest one. The last command must print `active`:

   ```bash
   scw secret version list 16c1de7a-eaa6-4384-a27d-e320a8e69890 region=fr-par
   ```

   ```bash
   scw secret version delete 16c1de7a-eaa6-4384-a27d-e320a8e69890 revision=<number> region=fr-par
   ```

   ```bash
   ssh root@$JUMPBOX systemctl restart jumpbox
   ```

   ```bash
   ssh root@$JUMPBOX systemctl is-active jumpbox
   ```

7. Check the key it serves. The three commands must print the same `SHA256:` fingerprint:

   ```bash
   ssh-keygen -lf host-key.new.pub
   ```

   ```bash
   ssh-keyscan -t rsa -p 2222 $JUMPBOX 2>/dev/null | ssh-keygen -lf -
   ```

   ```bash
   ssh-keyscan -t rsa -p 2022 $JUMPBOX 2>/dev/null | ssh-keygen -lf -
   ```

8. Trust the new key only, on both stages:

   ```bash
   gh variable set MCP_JB_HOST_KEYS --env staging --repo riseproject-dev/riscv-runner < host-key.new.pub
   ```

   ```bash
   gh variable set MCP_JB_HOST_KEYS --env prod --repo riseproject-dev/riscv-runner < host-key.new.pub
   ```

9. [Deploy](#deploy). New pods stop trusting the old key:

   ```bash
   gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
   ```

Publish the new public key wherever the old one was published.

### Scaleway API key of the jumpbox

It lets the jumpbox VM read its host key. It lives in the VM's user-data, not in Secret Manager.

1. List the current keys of the jumpbox application. Note the value in the `ACCESS KEY` column of each line: these are the old keys.

   ```bash
   scw iam api-key list bearer-id=95bcc7ee-faff-4a00-bfef-8a4f59630dce
   ```

2. Create the new key:

   ```bash
   scw iam api-key create application-id=95bcc7ee-faff-4a00-bfef-8a4f59630dce default-project-id=03a2e06e-e7c1-45a6-9f05-775d813c2e28 description=riscv-runner-jumpbox -o json | jq -j .secret_key > jumpbox-key.new
   ```

3. Put it in the VM's user-data:

   ```bash
   scw instance user-data set server-id=347b1616-6284-463c-a350-d4525a71a792 key=scw-secret-key content=@jumpbox-key.new zone=fr-par-2
   ```

4. Restart the jumpbox, so it reads its secrets with the new key. The second command must print `active`:

   ```bash
   ssh root@$JUMPBOX systemctl restart jumpbox
   ```

   ```bash
   ssh root@$JUMPBOX systemctl is-active jumpbox
   ```

5. Delete each old key noted in step 1:

   ```bash
   scw iam api-key delete <old access key>
   ```

6. Restart once more, to prove that the jumpbox works with the new key alone. The second command must print `active`:

   ```bash
   ssh root@$JUMPBOX systemctl restart jumpbox
   ```

   ```bash
   ssh root@$JUMPBOX systemctl is-active jumpbox
   ```

## Scaleway API key

The key in `SCW_SECRET_KEY`. The deploy runs with it and gives it to the containers, which read Secret Manager with it. Scaleway accepts several keys per application, so the old one works until it is deleted.

1. List the current keys of the CI application. Note the value in the `ACCESS KEY` column of each line: these are the old keys.

   ```bash
   scw iam api-key list bearer-id=6181e0c1-45c5-4a94-8fe4-389deabd5b58
   ```

2. Create the new key:

   ```bash
   scw iam api-key create application-id=6181e0c1-45c5-4a94-8fe4-389deabd5b58 default-project-id=03a2e06e-e7c1-45a6-9f05-775d813c2e28 description=riscv-runner-ci -o json | jq -j .secret_key > scw-key.new
   ```

3. Store it in Secret Manager and in GitHub:

   ```bash
   scw secret version create 8e2b3847-2788-4d2d-9c63-7435f09e2249 data=@scw-key.new region=fr-par
   ```

   ```bash
   gh secret set SCW_SECRET_KEY --org riseproject-dev --visibility selected --repos riscv-runner < scw-key.new
   ```

4. [Deploy](#deploy). The run uses the new key and gives it to the containers. **Do not go on unless the run is green**: a container that still holds a deleted key cannot restart.

   ```bash
   gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
   ```

5. Delete each old key noted in step 1:

   ```bash
   scw iam api-key delete <old access key>
   ```

6. Delete the old version from Secret Manager. List the versions, then delete every revision except the highest one:

   ```bash
   scw secret version list 8e2b3847-2788-4d2d-9c63-7435f09e2249 region=fr-par
   ```

   ```bash
   scw secret version delete 8e2b3847-2788-4d2d-9c63-7435f09e2249 revision=<number> region=fr-par
   ```

## MCP sign-in tokens

A user who signs in with GitHub gets an access token (valid one hour) and a refresh token (valid 30 days, replaced at each use), both issued by `mcp`. They live on the user's machine, in the agent's credential store, and `mcp` keeps their SHA-256 in the `oauth_grants` table. There is nothing to rotate: a leaked token is revoked by deleting its row, and the agent then asks the user to sign in again. `mcp` reads the table at each request, so no deploy is needed.

The statements are written for prod. For staging, use the schema `"mcp-staging"`.

1. Find the prod control plane and fetch the database URL:

   ```bash
   CP=$(scw instance server list zone=fr-par-2 name=riscv-runner-control-plane-0 -o json | jq -r '.[0].public_ip.address'); echo $CP
   ```

   ```bash
   scw secret version access 8c5a2dbd-4dcd-4b81-9c82-e6499dd5d84a revision=latest_enabled raw=true region=fr-par > pg-url
   ```

2. Open a database session:

   ```bash
   ssh -t root@$CP "psql '$(cat pg-url)'"
   ```

3. If the tokens of one user leaked, find the ID of the user's row. It is `gh-` followed by the numeric GitHub ID, and the `OAuth tokens issued` log lines carry it as `token_id` next to the GitHub login:

   ```sql
   SELECT id, description, disabled FROM "mcp-prod".tokens WHERE github_id IS NOT NULL;
   ```

   Then end every session of that user. It answers `DELETE` followed by the number of sessions:

   ```sql
   DELETE FROM "mcp-prod".oauth_grants WHERE token_id = '<id>';
   ```

4. If the extent of the leak is unknown (a copy of the database does not count: it holds hashes only), end every session of every user instead:

   ```sql
   DELETE FROM "mcp-prod".oauth_grants;
   ```

5. Check that nothing a leaked token started is still running. Each row is a machine that is still reachable over SSH with a key the leaked token obtained:

   ```sql
   SELECT pod_name, token_id, created_at FROM "mcp-prod".machines WHERE status IN ('provisioning', 'ready');
   ```

   To end one, mark it finished. The jumpbox refuses its keys at once and the reaper deletes its pod within a minute:

   ```sql
   UPDATE "mcp-prod".machines SET status = 'finished', finish_reason = 'released', finished_at = now()
   WHERE pod_name = '<pod_name>' AND status IN ('provisioning', 'ready');
   ```

   Then leave the session:

   ```sql
   \q
   ```

Deleting sessions does not stop anyone from signing in again, the holder of a leaked token excepted: signing in takes the user's GitHub account. To keep a user out, see [MCP users](runbooks#mcp-users).

## If a deploy fails

The service is still up: Scaleway keeps the previous version serving. It does so **for 24 hours**. After that, a container whose deploy failed stops answering, so fix it the same day.

1. Find the cause. Open the failed container's logs in the Scaleway console (**Serverless Containers**, the namespace, the container, **Logs**). A binary that cannot start prints one `init:` line:

   | Log line | Cause | Fix |
   |---|---|---|
   | `unreadable secrets: X (secret <id>): ... HTTP 404` | The secret has no enabled version, or the ID in `serverless.yml` is wrong | Store a version, or fix the ID |
   | `unreadable secrets: ... HTTP 403` | The CI application may not read Secret Manager | Give it back its policy ([One-time setup](#one-time-setup), step 1) |
   | `unreadable secrets: ... HTTP 401` | The key in `SCW_SECRET_KEY` was deleted or has expired | Change it ([Scaleway API key](#scaleway-api-key)) |
   | `missing required env: ...` | A variable is not set in `serverless.yml` or in the workflow | Set it |
   | `init gh:`, `init k8s:`, `init db:` | The newest version of that secret is malformed | Delete that version (below), then redo the section that created it |

   When the job stops with `curl: (22)` in its "Deploy to Scaleway" step before any container is deployed, a secret of the dashboard is missing: 404 means that it does not exist or has no enabled version. Recreate it ([Dashboard user](#dashboard-user) or [Kubernetes](#kubernetes)).

2. To go back to the previous value of a secret, delete its newest version. This only works while the previous version has not been deleted. List the versions, then delete the highest revision:

   ```bash
   scw secret version list <secret id> region=fr-par
   ```

   ```bash
   scw secret version delete <secret id> revision=<highest number> region=fr-par
   ```

3. The Serverless plugin refuses to update a container whose last deploy failed (status `error`). Once the cause is fixed, list the containers and redeploy each one in `error` by hand:

   ```bash
   scw container container list region=fr-par
   ```

   ```bash
   scw container container redeploy <container id> region=fr-par
   ```

   On a `scw` older than 2.56, the last command is `scw container container deploy`.

4. [Deploy](#deploy) again.

A value that is well formed but wrong (a password PostgreSQL refuses) does not always fail the deploy. That is why each section checks the new credential before it stores it.

## One-time setup

**1. Let the CI key read Secret Manager.** The containers read their secrets with it, including the list of a secret's versions:

```bash
scw iam policy create name=rise-riscv-runner-ci-secrets application-id=6181e0c1-45c5-4a94-8fe4-389deabd5b58 rules.0.permission-set-names.0=SecretManagerReadOnly rules.0.permission-set-names.1=SecretManagerSecretAccess rules.0.project-ids.0=03a2e06e-e7c1-45a6-9f05-775d813c2e28
```

**2. One version per secret.** `ghfe` and `mcp` accept every enabled version of the webhook secret and the trace secret. An old version that is still enabled would be accepted again. List the versions of each of the four:

```bash
scw secret version list f1999934-97fe-4545-9564-e4cda3149627 region=fr-par
```

```bash
scw secret version list 892d2e8c-8e73-4d55-abdd-df4f87198c01 region=fr-par
```

Where a list shows more than one revision with the status `enabled`, delete every one except the highest:

```bash
scw secret version delete <secret id> revision=<number> region=fr-par
```

**3. [Deploy](#deploy).**

```bash
gh workflow run deploy-control-plane.yml --repo riseproject-dev/riscv-runner --ref main
```

**4. Delete the GitHub secrets the deploy no longer reads.** Do this once the deploy of step 3 is green:

```bash
gh secret delete RISCV_RUNNER_GHAPP_WEBHOOK_SECRET --org riseproject-dev
gh secret delete RISCV_RUNNER_GHAPP_ORG_PRIVATE_KEY --org riseproject-dev
gh secret delete RISCV_RUNNER_GHAPP_PERSONAL_PRIVATE_KEY --org riseproject-dev
gh secret delete RISCV_RUNNER_POSTGRES_URL --org riseproject-dev
gh secret delete RISCV_RUNNER_TRACE_API_SECRET --org riseproject-dev
gh secret delete RISCV_RUNNER_STAGING_K8S_KUBECONFIG_GH_APP --org riseproject-dev
gh secret delete RISCV_RUNNER_PROD_K8S_KUBECONFIG_GH_APP --org riseproject-dev
```

Older copies may remain as secrets of the repository or of its environments. List them, and delete those no workflow reads:

```bash
gh secret list --repo riseproject-dev/riscv-runner
```

```bash
gh secret list --repo riseproject-dev/riscv-runner --env staging
```

```bash
gh secret list --repo riseproject-dev/riscv-runner --env prod
```

**5. PostgreSQL roles.** The [PostgreSQL](#postgresql) section needs the admin user `riscv-runner-admin` and the `app_owner` role. Skip this step if the first command lists `riscv-runner-admin`:

```bash
scw rdb user list instance-id=218abfc6-35d1-4f57-a3f4-77b90562ba43
```

1. Find the prod control plane and install the PostgreSQL client on it:

   ```bash
   CP=$(scw instance server list zone=fr-par-2 name=riscv-runner-control-plane-0 -o json | jq -r '.[0].public_ip.address'); echo $CP
   ```

   ```bash
   ssh root@$CP apt-get install -y postgresql-client
   ```

2. Create the admin user:

   ```bash
   echo "$(openssl rand -hex 24)-Aa1" > admin.password
   ```

   ```bash
   scw rdb user create instance-id=218abfc6-35d1-4f57-a3f4-77b90562ba43 name=riscv-runner-admin password="$(cat admin.password)" is-admin=true
   ```

   ```bash
   scw rdb instance wait 218abfc6-35d1-4f57-a3f4-77b90562ba43
   ```

3. Save the current URL and read the name of the current user from it. It prints the name:

   ```bash
   scw secret version access 8c5a2dbd-4dcd-4b81-9c82-e6499dd5d84a revision=latest_enabled raw=true region=fr-par > pg-url
   ```

   ```bash
   sed -E 's|.*//([^:]+):.*|\1|' pg-url
   ```

4. Print the admin password and copy it, then open a database session as the admin and paste it when asked:

   ```bash
   cat admin.password
   ```

   ```bash
   ssh -t root@$CP psql -h 172.16.16.38 -U riscv-runner-admin rdb
   ```

5. At the prompt, create `app_owner` and make the current user a member. Replace the name with the one step 3 printed:

   ```sql
   CREATE ROLE app_owner NOLOGIN;
   ```

   ```sql
   GRANT app_owner TO "<current user>";
   ```

   ```sql
   \q
   ```

6. Open a database session as the current user:

   ```bash
   ssh -t root@$CP "psql '$(cat pg-url)'"
   ```

7. Give everything it owns to `app_owner`:

   ```sql
   REASSIGN OWNED BY CURRENT_USER TO app_owner;
   ```

8. Check that nothing is left behind. Both queries must answer `(0 rows)`:

   ```sql
   SELECT n.nspname, c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE n.nspname IN ('prod', 'staging', 'mcp-prod', 'mcp-staging') AND c.relowner <> 'app_owner'::regrole;
   ```

   ```sql
   SELECT nspname FROM pg_namespace
   WHERE nspname IN ('prod', 'staging', 'mcp-prod', 'mcp-staging') AND nspowner <> 'app_owner'::regrole;
   ```

   ```sql
   \q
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
