#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Usage: deploy.sh <serverless stage>
#
# Mints the Scaleway API key the containers read Secret Manager with, deploys,
# then deletes the keys of earlier deploys. Needs SCW_SECRET_KEY (allowed to
# deploy and to manage the application's API keys) and
# SCW_RUNTIME_APPLICATION_ID (the IAM application the containers run as).
set -euo pipefail

stage=${1:?usage: deploy.sh <serverless stage>}
: "${SCW_SECRET_KEY:?}" "${SCW_RUNTIME_APPLICATION_ID:?}" "${SCW_DEFAULT_PROJECT_ID:?}"
api=${SCW_API_URL:-https://api.scaleway.com}/iam/v1alpha1
# A failed deploy leaves its key behind, because some containers may already
# use it. Refuse to pile them up: an organization holds 100 keys at most.
max_keys=10

cd "$(dirname "$0")/.."

# The key goes through stdin so it never shows in the process list.
iam() {
    local method=$1 path=$2
    shift 2
    printf 'X-Auth-Token: %s\n' "$SCW_SECRET_KEY" |
        curl -fsS -H @- -H 'Content-Type: application/json' -X "$method" "$@" "$api$path"
}

# Filtered again here: if the API ignored the query filter, the cleanup below
# would delete every key of the organization.
previous=$(iam GET "/api-keys?bearer_id=$SCW_RUNTIME_APPLICATION_ID&bearer_type=application&page_size=100" --retry 3 |
    jq -r --arg app "$SCW_RUNTIME_APPLICATION_ID" '.api_keys[] | select(.application_id == $app) | .access_key')
count=$(wc -w <<<"$previous")
if [ "$count" -ge "$max_keys" ]; then
    echo "::error::The runtime application already has $count API keys, left by failed deploys. See 'If a deploy fails' in the runbook."
    exit 1
fi

description="riscv-runner $stage, run ${GITHUB_RUN_ID:-local}.${GITHUB_RUN_ATTEMPT:-0}"
created=$(iam POST /api-keys --data "$(jq -nc --arg app "$SCW_RUNTIME_APPLICATION_ID" \
    --arg project "$SCW_DEFAULT_PROJECT_ID" --arg description "$description" \
    '{application_id: $app, default_project_id: $project, description: $description}')")
RUNTIME_SCW_SECRET_KEY=$(jq -er .secret_key <<<"$created")
echo "::add-mask::$RUNTIME_SCW_SECRET_KEY"
export RUNTIME_SCW_SECRET_KEY
access_key=$(jq -er .access_key <<<"$created")
unset created
echo "Minted runtime key $access_key ($description)"

trap 'echo "::warning::Deploy failed. Runtime key $access_key is kept: some containers may already use it."' ERR
npm ci
npx serverless deploy --stage="$stage"
trap - ERR

# Every container is ready, so each one read its secrets with the new key.
for key in $previous; do
    iam DELETE "/api-keys/$key" --retry 3
    echo "Deleted runtime key $key"
done
