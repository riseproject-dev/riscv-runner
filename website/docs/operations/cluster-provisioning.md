---
title: Cluster Provisioning
parent: Operations
nav_order: 1
---

# Cluster Provisioning

Production and staging each have their own Kubernetes cluster on Scaleway, managed via [`scripts/scw.py`](https://github.com/riseproject-dev/riscv-runner/blob/main/scripts/scw.py).

## Provisioning subcommands

| Subcommand | Purpose |
|---|---|
| `scw.py control-plane create [--staging]` | Create a Kubernetes control plane (Scaleway POP2-2C-8G) with containerd, kubeadm, Flannel CNI, RBAC, and device plugins |
| `scw.py runner create --control-plane <name> <count>` | Create bare-metal RISC-V runner nodes (Scaleway EM-RV1) and join them to the cluster |
| `scw.py runner list --control-plane <name>` | List runners tagged to a control plane |
| `scw.py runner reinstall <runner-name>` | Reinstall the OS on a runner (wipes and re-joins the cluster). Accepts brace expansion: `riscv-runner-{6,25,27}` |
| `scw.py runner setup <runner-name>` | Re-run post-install configuration |
| `scw.py runner reboot <runner-name>` | Reboot the bare-metal server |
| `scw.py runner delete <runner-name>` | Delete a runner node |

Defaults: `ZONE=fr-par-2`, `PROJECT_ID=03a2e06e-…`, `PRIVATE_NETWORK_ID=58fa41d0-…`. Constants are hard-coded at the top of `scw.py`.

## Creating a new cluster from scratch

```sh
cd scripts
python3 -m venv .venv
source .venv/bin/activate
pip3 install -r requirements.txt

# 1. Create the control plane (--staging for the staging cluster).
python scw.py control-plane create

# 2. Add 3 bare-metal RISC-V runners.
python scw.py runner create --control-plane <control-plane-name> 3

# 3. Store the kubeconfigs. `scw.py` prints these commands with the right
#    host and secret IDs; the ones below are for the prod cluster.
SCW_QUERY='zone=fr-par-2 project-id=03a2e06e-e7c1-45a6-9f05-775d813c2e28'
SELECT_HOST='.[] | select(.name == "<control-plane-name>") | .public_ip.address'
HOST=$(scw instance server list $SCW_QUERY -o json | jq -r "$SELECT_HOST")
umask 077 && T=$(mktemp -d -p /dev/shm)

ssh root@$HOST cat /etc/kubernetes/kubeconfig-gh-app.conf > $T/gh-app
scw secret version create 04c93d80-9ae9-4269-a089-f471dc88e5a5 data=@$T/gh-app disable-previous=true region=fr-par

ssh root@$HOST cat /etc/kubernetes/kubeconfig-gh-deploy.conf > $T/gh-deploy
scw secret version create a37829b7-3482-4615-86a2-745c8d740aab data=@$T/gh-deploy disable-previous=true region=fr-par

ssh root@$HOST cat /etc/kubernetes/kubeconfig-gh-dashboard.conf > $T/gh-dashboard
DASHBOARD_SECRET=$(scw secret secret list name=rise-riscv-runner-kubeconfig-gh-dashboard region=fr-par -o json | jq -er '.[0].id')
scw secret version create $DASHBOARD_SECRET data=@$T/gh-dashboard disable-previous=true region=fr-par

rm -rf $T
```

`gh-app` is the kubeconfig used at runtime by the `scheduler` and `mcp` containers; it has `edit` access plus node list permission. They read it from Scaleway Secret Manager at startup, so deploy the control plane after storing it. `gh-deploy` is used by CI (`deploy-runner.yml`); it has cluster-admin. `gh-dashboard` is read-only, and the deploy gives it to the `dashboard` container. The [Secrets](secrets#inventory) page lists the secret IDs of both clusters.

## After provisioning

The control plane bootstraps with [`runner/device-plugin/k8s-ds-device-plugin.yaml`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/device-plugin/k8s-ds-device-plugin.yaml) applied. Each newly-joined node is auto-labelled by the device plugin; it also advertises `riseproject.com/runner: 1` so the scheduler can target it.

To verify a node is ready to accept jobs:

```sh
kubectl describe node <node-name> | grep -E 'riseproject|kubernetes.io/arch'
```

Expected:

```
  kubernetes.io/arch=riscv64
  riseproject.dev/board=scaleway-em-rv1       # or spacemit-k1, spacemit-k3, spacemit-v100
  riseproject.dev/provider=scaleway           # or cloudv10x, iscas
  riseproject.com/runner:  1                  # under "Allocatable"
```

### The provider label

`riseproject.dev/board` is applied automatically by the device plugin. `riseproject.dev/provider` is **not**: nothing in the hardware says who owns the machine, so it is applied by hand when a node joins:

```sh
kubectl label node <node-name> riseproject.dev/provider=<scaleway|cloudv10x|iscas|mengzhuo>
```

This matters because jobs are scheduled against both labels. A node missing the provider label matches no selector, so it silently accepts no work. To find any such node:

```sh
kubectl get nodes -l 'riseproject.dev/board,!riseproject.dev/provider'
```

That query should return nothing. The device plugin patches only the `board` key, so a hand-applied provider label survives plugin restarts.

## Kubernetes RBAC

RBAC is configured automatically by `scw.py control-plane create`. Three user identities matter:

- **`gh-app`**: used by the `scheduler` and `mcp` containers. `edit` access plus `nodes: list` for capacity checks. Stored in Scaleway Secret Manager.
- **`gh-dashboard`**: used by the `dashboard` container. `get` and `list` on nodes, pods and events, nothing else. Stored in Scaleway Secret Manager.
- **`gh-deploy`**: used by CI. `cluster-admin`. Stored in Scaleway Secret Manager.

Changing any of them is covered in [Secrets](secrets#kubernetes).

The device plugin has a ServiceAccount in `kube-system` with a ClusterRole granting `nodes: get, patch` (for labelling) and talks to the local kubelet via a Unix socket (no additional RBAC needed for device plugin registration).

## Adding a new board

When new RISC-V hardware enters the fleet:

1. Deploy the device plugin to a node of the new board and read the `riscv_hwprobe IDs: mvendorid=0x... marchid=0x... mimpid=0x...` line from its logs. Until the board is known, `Detect` errors and the plugin exits, which is expected.
2. Add an entry to the `socs` list in [`runner/device-plugin/pkg/soc/detect.go`](https://github.com/riseproject-dev/riscv-runner/blob/main/runner/device-plugin/pkg/soc/detect.go) with that triple and the board label. (A board whose kernel lacks `riscv_hwprobe`, like the Scaleway EM-RV1, is instead special-cased against the device tree in the same file.)
3. Label the node with its provider by hand (see [The provider label](#the-provider-label)). A node without it accepts no jobs.
4. If the new board needs a dedicated label, extend `matchLabelsToK8s` in [`control-plane/cmd/ghfe/payload.go`](https://github.com/riseproject-dev/riscv-runner/blob/main/control-plane/cmd/ghfe/payload.go) and add the label to [Runner Labels](../getting-started/labels). Board and provider names live in `control-plane/internal/selector.go`; board values must match the SoC names in `detect.go`.
5. Push and let the device-plugin deploy workflow roll out the new labeller.
