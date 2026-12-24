#!/bin/bash
# SPDX-License-Identifier: MIT
# Starts containerd and dockerd, then stays in the foreground until SIGTERM
# or until either daemon exits. Shared by every workload's entrypoint.
set -eux -o pipefail

cleanup() {
    echo "Stopping dockerd and containerd..."
    [ -n "${DOCKERD_PID:-}" ] && sudo kill "$DOCKERD_PID" 2>/dev/null && wait "$DOCKERD_PID" 2>/dev/null || true
    [ -n "${CONTAINERD_PID:-}" ] && sudo kill "$CONTAINERD_PID" 2>/dev/null && wait "$CONTAINERD_PID" 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 0' TERM INT

# --- PID cleanup ---
sudo find /run /var/run -iname 'docker*.pid' -delete || :

# --- iptables legacy vs nf_tables detection ---
# (ported from dind/dockerd-entrypoint.sh)
iptablesLegacy=
if [ -n "${DOCKER_IPTABLES_LEGACY+x}" ]; then
    iptablesLegacy="$DOCKER_IPTABLES_LEGACY"
    if [ -n "$iptablesLegacy" ]; then
        sudo modprobe ip_tables || :
        sudo modprobe ip6_tables || :
    else
        sudo modprobe nf_tables || :
    fi
elif (
    for f in /proc/net/ip_tables_names /proc/net/ip6_tables_names /proc/net/arp_tables_names; do
        if b="$(sudo cat "$f")" && [ -n "$b" ]; then exit 0; fi
    done
    exit 1
); then
    iptablesLegacy=1
elif ! iptables -nL > /dev/null 2>&1; then
    sudo modprobe nf_tables || :
    if ! iptables -nL > /dev/null 2>&1; then
        sudo modprobe ip_tables || :
        sudo modprobe ip6_tables || :
        if /usr/local/sbin/.iptables-legacy/iptables -nL > /dev/null 2>&1; then
            iptablesLegacy=1
        fi
    fi
fi
if [ -n "$iptablesLegacy" ]; then
    export PATH="/usr/local/sbin/.iptables-legacy:$PATH"
fi

# --- Start containerd ---
sudo containerd &> >(sudo tee /var/log/containerd.log >/dev/null) &
CONTAINERD_PID=$!

# --- Start dockerd ---
sudo dockerd \
    --host=unix:///var/run/docker.sock \
    --containerd=/run/containerd/containerd.sock \
    --mtu=1450 \
    &> >(sudo tee /var/log/dockerd.log >/dev/null) &
DOCKERD_PID=$!

rc=0
wait -n "$CONTAINERD_PID" "$DOCKERD_PID" || rc=$?
echo "containerd or dockerd exited with status $rc"
exit 1
