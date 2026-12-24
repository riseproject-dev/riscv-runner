#!/bin/bash
# SPDX-License-Identifier: MIT
set -eux -o pipefail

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
/home/runner/actions-runner/cached/${RUNNER_VERSION}/run.sh --jitconfig --jitconfig "${RUNNER_JITCONFIG}" &
RUNNER_PID=$!

# tini only signals its direct child (this bash), so forward SIGTERM to the runner.
trap 'kill $RUNNER_PID 2>/dev/null' TERM

wait $RUNNER_PID || true
