# SPDX-License-Identifier: MIT
#
# Commands for the "Secrets" runbook (website/docs/operations/secrets.md).
# Source it from bash, in the one terminal used for the whole change:
#
#   source scripts/secrets.sh
#
# No command here prints a secret. Values live in files under $T, a private
# folder in /dev/shm that the runbook deletes at the end.

if [ -z "${BASH_VERSION:-}" ]; then
    echo "Run this from bash: start 'bash', then 'source scripts/secrets.sh'." >&2
    return 1 2>/dev/null || exit 1
fi

umask 077
T=$(mktemp -d -p /dev/shm) && mkdir "$T/old" "$T/new" && echo "private folder: $T"
STAMP=$(date -u +%Y%m%d%H%M)
TODAY=$(date -u +%Y%m%d)
ORG=riseproject-dev
REPO=riseproject-dev/riscv-runner
PROJECT=03a2e06e-e7c1-45a6-9f05-775d813c2e28
DB_ID=218abfc6-35d1-4f57-a3f4-77b90562ba43
DB_HOST=172.16.16.38
JUMPBOX_ID=347b1616-6284-463c-a350-d4525a71a792
CI_APP=6181e0c1-45c5-4a94-8fe4-389deabd5b58
JB_APP=95bcc7ee-faff-4a00-bfef-8a4f59630dce
ORG_APP_ID=2167633
PERSONAL_APP_ID=3131217
GHFE_staging=https://riseriscvrunnerappst73ndwr0w-ghfe.functions.fnc.fr-par.scw.cloud
GHFE_prod=https://riseriscvrunnerappqdvknz9s-ghfe.functions.fnc.fr-par.scw.cloud
MCP_staging=https://riseriscvrunnerappst73ndwr0w-mcp.functions.fnc.fr-par.scw.cloud
MCP_prod=https://riseriscvrunnerappqdvknz9s-mcp.functions.fnc.fr-par.scw.cloud
JB_PORT_staging=2222
JB_PORT_prod=2022
KUBE_BINDINGS="gh-app-edit-binding:gh-app gh-app-node-reader-binding:gh-app gh-deploy-cluster-admin-binding:gh-deploy"

# Secret Manager IDs, by the short name the runbook uses.
declare -A SM=(
    [webhook]=f1999934-97fe-4545-9564-e4cda3149627
    [trace]=892d2e8c-8e73-4d55-abdd-df4f87198c01
    [org-key]=a535d471-0ffd-4c6b-9543-838d9f199496
    [personal-key]=8d918f43-78e0-4aca-a1dd-2b566257bd5e
    [pg-url]=8c5a2dbd-4dcd-4b81-9c82-e6499dd5d84a
    [jb-token-staging]=f9996b47-e44c-44a5-a5b4-0a502bbb5d69
    [jb-token-prod]=219fd116-ffce-45e3-8f07-717b7bd3d536
    [host-keys]=16c1de7a-eaa6-4384-a27d-e320a8e69890
    [kube-staging-gh-app]=2aad52ac-1e47-43c5-b18d-72bf700e37d5
    [kube-staging-gh-deploy]=a8b0d918-39fa-4c1a-827c-2849ac4d43e1
    [kube-prod-gh-app]=04c93d80-9ae9-4269-a089-f471dc88e5a5
    [kube-prod-gh-deploy]=a37829b7-3482-4615-86a2-745c8d740aab
    [agent-token-staging]=7dc69ac0-6e10-41ae-832d-d64e14c617be
    [agent-token-prod]=78db1d44-c777-4c7f-9b58-bd741134abd8
)

ip_of() { scw instance server list zone=fr-par-2 name="$1" -o json | jq -er --arg n "$1" '.[] | select(.name == $n) | .public_ip.address'; }
CP_staging=$(ip_of riscv-runner-control-plane-staging-0)
CP_prod=$(ip_of riscv-runner-control-plane-0)
JUMPBOX=$(ip_of riscv-runner-jumpbox)
echo "staging control plane $CP_staging, prod control plane $CP_prod, jumpbox $JUMPBOX"

# --- Secret Manager -------------------------------------------------------

# sm_get NAME FILE: write the current value to FILE.
sm_get() { scw secret version access "${SM[$1]}" revision=latest_enabled region=fr-par -o json | jq -er .data | base64 -d > "$2"; }

# sm_add NAME FILE: store FILE as a new version. Older versions stay enabled,
# so the services keep working until sm_prune.
sm_add() { scw secret version create "${SM[$1]}" data=@"$2" region=fr-par -o json | jq -r --arg n "$1" '"\($n): stored as revision \(.revision)"'; }

# Revisions that still hold a value, as "REVISION STATUS" lines.
sm_versions() { scw secret version list "${SM[$1]}" region=fr-par -o json | jq -r '.[] | select(.status == "enabled" or .status == "disabled") | "\(.revision) \(.status)"'; }

# sm_prune NAME: delete every version except the newest enabled one.
sm_prune() {
    local keep rev
    keep=$(sm_versions "$1" | awk '$2 == "enabled" && $1 > max { max = $1 } END { print max }')
    if [ -z "$keep" ]; then echo "FAIL  $1: no enabled version"; return 1; fi
    for rev in $(sm_versions "$1" | awk -v keep="$keep" '$1 != keep { print $1 }'); do
        scw secret version delete "${SM[$1]}" revision="$rev" region=fr-par > /dev/null && echo "$1: deleted revision $rev"
    done
    echo "$1: kept revision $keep"
}

# sm_undo NAME: delete the newest version, to go back to the one before it.
sm_undo() {
    local revs
    revs=$(sm_versions "$1" | awk '$2 == "enabled" { print $1 }' | sort -n)
    if [ "$(wc -l <<< "$revs")" -lt 2 ]; then echo "FAIL  $1: there is no older enabled version to go back to"; return 1; fi
    scw secret version delete "${SM[$1]}" revision="$(tail -1 <<< "$revs")" region=fr-par > /dev/null && echo "$1: deleted revision $(tail -1 <<< "$revs")"
}

# sm_status: every secret must hold exactly one version.
sm_status() {
    local name versions
    for name in $(printf '%s\n' "${!SM[@]}" | sort); do
        versions=$(sm_versions "$name" | tr '\n' ',')
        if [[ "$versions" =~ ^[0-9]+\ enabled,$ ]]; then echo "OK    $name: one version"; else echo "FAIL  $name: ${versions:-no version}"; fi
    done
}

# --- GitHub ---------------------------------------------------------------

# gh_put SECRET FILE: set a GitHub organization secret from a file.
gh_put() { gh secret set "$1" --org "$ORG" --visibility selected --repos riscv-runner < "$2" && echo "$1: set"; }

# deploy: build, deploy staging, then prod once approved. Fails if either does.
deploy() {
    local run
    gh workflow run deploy-control-plane.yml --repo $REPO --ref main || return 1
    sleep 10
    run=$(gh run list --repo $REPO --workflow deploy-control-plane.yml --event workflow_dispatch --limit 1 --json databaseId -q '.[0].databaseId')
    echo "Approve the prod deployment at https://github.com/$REPO/actions/runs/$run"
    gh run watch "$run" --repo $REPO --exit-status > /dev/null && echo "OK    deployed staging and prod" || { echo "FAIL  deploy: see the run"; return 1; }
}

# runtime_keys: each stage must hold exactly one runtime API key.
runtime_app() { gh variable get SCW_RUNTIME_APPLICATION_ID --env "$1" --repo $REPO; }
runtime_keys() {
    local env
    for env in staging prod; do
        check "$env has one runtime API key" "$(scw iam api-key list bearer-id="$(runtime_app $env)" -o json | jq length)" 1
    done
}

b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
# app_jwt KEYFILE APP_ID: an Authorization header that authenticates as the App.
app_jwt() { local now h p s; now=$(date +%s); h=$(printf '{"alg":"RS256","typ":"JWT"}' | b64url); p=$(printf '{"iat":%d,"exp":%d,"iss":"%s"}' $((now - 60)) $((now + 300)) "$2" | b64url); s=$(printf '%s.%s' "$h" "$p" | openssl dgst -sha256 -sign "$1" | b64url); printf 'Authorization: Bearer %s.%s.%s\n' "$h" "$p" "$s"; }
app_code() { app_jwt "$1" "$2" | code -H @- -H 'Accept: application/vnd.github+json' https://api.github.com/app; }
# app_fingerprint KEYFILE: the fingerprint GitHub shows next to the key.
app_fingerprint() { echo "SHA256:$(openssl rsa -in "$1" -pubout -outform DER 2> /dev/null | openssl dgst -sha256 -binary | openssl base64)"; }
# hook_set KEYFILE APP_ID SECRETFILE: make the App sign its webhooks with SECRETFILE.
hook_set() { jq -n --rawfile s "$3" '{secret: ($s | rtrimstr("\n"))}' | code -X PATCH -H @<(app_jwt "$1" "$2") -H 'Accept: application/vnd.github+json' --data @- https://api.github.com/app/hook/config; }
# hook_deliveries KEYFILE APP_ID: the last webhook deliveries and the status ghfe answered.
hook_deliveries() { curl -fsS -H @<(app_jwt "$1" "$2") -H 'Accept: application/vnd.github+json' 'https://api.github.com/app/hook/deliveries?per_page=5' | jq -r '.[] | "\(.delivered_at)  \(.event)  \(.status_code)"'; }

# --- Checks ---------------------------------------------------------------

check() { if [ "$2" = "$3" ]; then echo "OK    $1"; else echo "FAIL  $1: got '$2', want '$3'"; fi; }
refused() { check "$1 refused" "$2" 401; }
accepted() { if [ "$2" != 401 ] && [ "$2" != 000 ]; then echo "OK    $1 accepted ($2)"; else echo "FAIL  $1: got $2"; fi; }
code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
bearer() { printf 'Authorization: Bearer %s\n' "$(cat "$1")"; }
hook_code() { local body='{"zen":"rotation check"}' sig; sig=$(printf '%s' "$body" | openssl dgst -sha256 -hmac "$(cat "$2")" -r | cut -d' ' -f1); code -X POST -H 'X-Github-Event: ping' -H "X-Hub-Signature-256: sha256=$sig" -H "X-GitHub-Hook-Installation-Target-Id: $ORG_APP_ID" --data "$body" "$1/"; }
trace_code() { bearer "$2" | code -H @- "$1/trace/entity/1"; }
lookup_code() { bearer "$2" | code -H @- -X POST -H 'Content-Type: application/json' --data '{"fingerprints":["SHA256:rotation-check"]}' "$1/jb/v1/lookup"; }
agent_code() { bearer "$2" | code -H @- -X POST -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' --data '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"rotation-check","version":"0"}}}' "$1/mcp"; }
can_i() { kubectl --kubeconfig "$1" auth can-i "${@:2}" 2> /dev/null; }

# --- PostgreSQL -----------------------------------------------------------

new_pw() { printf '%s-Aa1' "$(openssl rand -hex 24)"; }
# Runs on the prod control plane: the database only accepts the private
# network. The password goes through stdin, so it never shows in a process list.
pg_as() { { cat "$2"; echo; cat; } | ssh root@"$CP_prod" "read -r PGPASSWORD; export PGPASSWORD; psql 'host=$DB_HOST port=5432 dbname=rdb user=$1 sslmode=require' -X -q -At -v ON_ERROR_STOP=1"; }
pg_admin_login() { new_pw > "$T/admin.pw" && scw rdb user update instance-id=$DB_ID name=riscv-runner-admin password="$(cat "$T/admin.pw")" > /dev/null && scw rdb instance wait $DB_ID > /dev/null && echo "riscv-runner-admin: password reset"; }
pg_url_user() { python3 -I -c 'import sys, urllib.parse as u; print(u.urlsplit(open(sys.argv[1]).read().strip()).username)' "$1"; }
pg_url_pw() { python3 -I -c 'import sys, urllib.parse as u; sys.stdout.write(u.unquote(u.urlsplit(open(sys.argv[1]).read().strip()).password))' "$1"; }
pg_url_with() { python3 -I -c 'import sys, urllib.parse as u; p = u.urlsplit(open(sys.argv[1]).read().strip()); host = p.netloc.rsplit("@", 1)[1]; pw = u.quote(open(sys.argv[3]).read().strip(), safe=""); sys.stdout.write(u.urlunsplit(p._replace(netloc=u.quote(sys.argv[2], safe="") + ":" + pw + "@" + host)))' "$1" "$2" "$3"; }
