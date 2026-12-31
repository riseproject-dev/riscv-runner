#!/bin/bash
# SPDX-License-Identifier: MIT
set -eux -o pipefail

RUNNER_TIMINGS="${RUNNER_TIMINGS:+${RUNNER_TIMINGS},}container-started=$(date +%s%3N)"

# Some assertions before we get going
test "$(whoami)" = "runner" || (echo "Must run as runner"; exit 1)
test "$(realpath .)" = "/home/runner" || (echo "Must run from /home/runner"; exit 1)

cleanup() {
    echo "Shutting down..."
    [ -n "${DOCKERD_PID:-}" ] && kill "$DOCKERD_PID" 2>/dev/null && wait "$DOCKERD_PID" 2>/dev/null || true
}
trap cleanup EXIT

/usr/local/bin/start-dockerd.sh &
DOCKERD_PID=$!

# --- Run GitHub runner ---
# RUNNER_WAIT_FOR_DOCKER_IN_SECONDS (set by the k8s pod spec) makes run-helper.sh
# poll `docker ps` until dockerd is ready before launching Runner.Listener.
test -n "${RUNNER_VERSION+x}" || (echo "RUNNER_VERSION is not defined"; exit 1)
test -n "${RUNNER_JITCONFIG+x}" || (echo "RUNNER_JITCONFIG is not defined"; exit 1)

# --- "Set up job" groups ---
# The runner prints each entry of <runner root>/.setup_info as a group in the
# "Set up job" step.

# Renders tab-separated rows on stdin, header first, as an ASCII table.
table() {
    awk -F'\t' '
        { for (i = 1; i <= NF; i++) { cell[NR, i] = $i; if (length($i) > w[i]) w[i] = length($i) } cols = NF }
        function rule(   i, j, s) { s = "+"; for (i = 1; i <= cols; i++) { for (j = 0; j < w[i] + 2; j++) s = s "-"; s = s "+" } print s }
        END {
            rule()
            for (r = 1; r <= NR; r++) {
                line = "|"
                for (i = 1; i <= cols; i++) line = line sprintf(" %-" w[i] "s |", cell[r, i])
                print line
                if (r == 1) rule()
            }
            rule()
        }'
}

# Clocks differ between GitHub, the scheduler and the node: a negative
# duration is skew, shown as zero.
seconds() {
    local ms=$(($1 > 0 ? $1 : 0))
    printf '%d.%02ds' $((ms / 1000)) $((ms % 1000 / 10))
}

# RUNNER_TIMINGS is step=unix_ms,... in chronological order. Malformed entries
# are dropped: the value comes from the pod spec, not from this image.
timings() {
    local entry step at first="" prev="" rows=""
    local -a entries
    IFS=',' read -ra entries <<< "${RUNNER_TIMINGS:-}"
    for entry in "${entries[@]}"; do
        [[ "$entry" =~ ^([a-z][a-z-]*)=([0-9]{1,15})$ ]] || continue
        step=${BASH_REMATCH[1]}
        at=${BASH_REMATCH[2]}
        : "${first:=$at}" "${prev:=$at}"
        rows+="$(date -u -d "@$((at / 1000))" +%H:%M:%S).$(printf '%03d' $((at % 1000)))"
        rows+=$'\t'"$step"$'\t'"$(seconds $((at - prev)))"$'\t'"$(seconds $((at - first)))"$'\n'
        prev=$at
    done
    [ -n "$rows" ] || return 0
    printf 'TIME (UTC)\tSTEP\tDIFF\tTOTAL\n%s' "$rows" | table
    echo "job-* rows are for the job that requested this runner."
    echo "GitHub may have assigned it another job with the same labels."
}

instance() {
    local model="" isa mem disk
    [ -r /proc/device-tree/model ] && model=$(tr -d '\0' < /proc/device-tree/model)
    isa=$(awk -F': ' '/^isa/ { print $2; exit }' /proc/cpuinfo)
    mem=$(awk '/^MemTotal/ { printf "%.1f GiB", $2 / 1048576 }' /proc/meminfo)
    disk=$(df -h --output=avail,size "$HOME" | awk 'NR == 2 { print $1 " free of " $2 }')
    {
        printf 'INFO\tVALUE\n'
        printf 'Board\t%s\n' "${RUNNER_BOARD:-unknown}"
        [ -z "$model" ] || printf 'Model\t%s\n' "$model"
        printf 'Node\t%s\n' "$(hostname)"
        printf 'Kernel\t%s\n' "$(uname -r)"
        printf 'Architecture\t%s\n' "$(uname -m)"
        [ -z "$isa" ] || printf 'ISA\t%s\n' "$isa"
        printf 'CPU\t%s\n' "$(nproc)"
        printf 'RAM\t%s\n' "$mem"
        printf 'Disk\t%s\n' "$disk"
        printf 'Runner\t%s\n' "${RUNNER_VERSION:-unknown}"
        printf 'Docker\t%s\n' "$(dockerd --version 2>/dev/null | sed 's/^Docker version //' || echo unknown)"
    } | table
}

# The runner reads .setup_info when a job starts, so it can still be rewritten
# after run.sh is launched. A failure here must not cost the job.
write_setup_info() (
    set +x
    RUNNER_TIMINGS="$1"
    file=/home/runner/actions-runner/cached/${RUNNER_VERSION}/.setup_info
    . /etc/os-release

    provisioner=$'RISE RISC-V Runners\nhttps://riscv-runners.riseproject.dev/'
    os="${NAME}"$'\n'"${VERSION_ID}"$'\n'"${VERSION}"
    image="Image: ubuntu-${VERSION_ID}-riscv"$'\n'"Version: ${RUNNER_IMAGE_VERSION:-unknown}"
    image+=$'\n''Included Software: https://riscv-runners.riseproject.dev/docs/architecture/images'

    jq -n \
        --arg provisioner "$provisioner" \
        --arg os "$os" \
        --arg image "$image" \
        --arg instance "$(instance)" \
        --arg timings "$(timings)" \
        '[
            { Group: "Runner Image Provisioner", Detail: $provisioner },
            { Group: "Operating System", Detail: $os },
            { Group: "Runner Image", Detail: $image },
            { Group: "Runner Instance", Detail: $instance },
            { Group: "Timings", Detail: $timings }
        ]' > "${file}.tmp" && mv "${file}.tmp" "${file}"
)
write_setup_info "${RUNNER_TIMINGS}" || true
(
    for _ in $(seq 60); do
        if docker info >/dev/null 2>&1; then
            write_setup_info "${RUNNER_TIMINGS},docker-ready=$(date +%s%3N)" || true
            break
        fi
        sleep 1
    done
) &

/home/runner/actions-runner/cached/${RUNNER_VERSION}/run.sh --jitconfig --jitconfig "${RUNNER_JITCONFIG}" &
RUNNER_PID=$!

# tini only signals its direct child (this bash), so forward SIGTERM to the runner.
trap 'kill $RUNNER_PID 2>/dev/null' TERM

wait $RUNNER_PID || true
