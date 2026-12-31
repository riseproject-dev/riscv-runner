#!/bin/bash
# SPDX-License-Identifier: MIT
#
# Prints the JSON the Actions runner reads from <runner root>/.setup_info and
# shows as groups in the "Set up job" step.
set -eu -o pipefail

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
    ]'
