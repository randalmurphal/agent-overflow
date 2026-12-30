#!/usr/bin/env bash
# Deploy cmd/ao-push-relay to Google Cloud Run and verify /v1/health before
# switching production traffic.
#
# Shared by .github/workflows/push-relay-deploy.yml (keyless GitHub OIDC WIF
# on pushes to main + monthly security rebuilds) and local operator runs.
#
# Usage:
#   scripts/deploy-push-relay.sh              # always build, verify, and promote
#   scripts/deploy-push-relay.sh --if-changed # deploy only if source hash differs from serving revision
#   scripts/deploy-push-relay.sh --hash-only  # print the 16-char source hash and exit
set -euo pipefail

PROJECT_ID="${AO_PUSH_RELAY_PROJECT:-agent-overflow-f6b7e}"
REGION="${AO_PUSH_RELAY_REGION:-us-central1}"
SERVICE="${AO_PUSH_RELAY_SERVICE:-ao-push-relay}"
RUNTIME_SA="${AO_PUSH_RELAY_RUNTIME_SA:-ao-push-relay@${PROJECT_ID}.iam.gserviceaccount.com}"

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo"

# Parse Cloud Run service/revision JSON via python3 (gcloud --format does not
# support JMESPath [?...] predicates).
parse_cloud_run_json() {
  local query="$1"
  python3 -c '
import json, sys
mode = sys.argv[1]
doc = json.load(sys.stdin)
if mode == "serving-rev":
    traffic = doc.get("status", {}).get("traffic", []) or []
    rev = next((t.get("revisionName", "") for t in traffic if t.get("percent") == 100), "")
    print(rev)
elif mode == "env-hash":
    containers = doc.get("spec", {}).get("containers", []) or []
    val = ""
    for c in containers:
        for e in c.get("env", []) or []:
            if e.get("name") == "AO_SOURCE_HASH":
                val = e.get("value", "")
                break
        if val:
            break
    print(val)
elif mode == "verify-candidate":
    status = doc.get("status", {}) or {}
    latest = status.get("latestCreatedRevisionName", "")
    if not latest:
        sys.exit(0)
    traffic = status.get("traffic", []) or []
    cand = next((t for t in traffic if t.get("tag") == "verify"), None)
    if not cand:
        sys.exit(0)
    rev = cand.get("revisionName", "")
    url = cand.get("url", "")
    if rev != latest or not url:
        sys.exit(0)
    print(rev + "\t" + url)
elif mode == "service-url":
    print(doc.get("status", {}).get("url", ""))
else:
    sys.exit(2)
' "$query"
}

mode="force"
case "${1:-}" in
  "") ;;
  --if-changed) mode="if-changed" ;;
  --hash-only) mode="hash-only" ;;
  --parse-json)
    shift
    [ "${#}" -eq 1 ] || { echo "usage: $0 --parse-json <serving-rev|env-hash|verify-candidate|service-url>" >&2; exit 2; }
    parse_cloud_run_json "$1"
    exit 0
    ;;
  *) echo "usage: $0 [--if-changed|--hash-only]" >&2; exit 2 ;;
esac

# Content hash over every runtime input of cmd/ao-push-relay (excludes tests).
source_hash() {
  local sha_cmd="sha256sum"
  if ! command -v sha256sum >/dev/null 2>&1; then
    sha_cmd="shasum -a 256"
  fi
  git ls-files --stage -- \
    cmd/ao-push-relay \
    go.mod \
    go.sum \
    third_party/modernc-memory/go.mod \
    scripts/deploy-push-relay.sh \
    ':!cmd/ao-push-relay/*_test.go' \
    ':!cmd/ao-push-relay/*.md' \
    | eval "$sha_cmd" | cut -c1-16
}

HASH="$(source_hash)"
if [[ "$mode" == "hash-only" ]]; then
  printf '%s\n' "$HASH"
  exit 0
fi

# Reject dirty working-tree changes in relay inputs so the stamped hash always
# matches the exact bytes uploaded to Cloud Build.
DIRTY="$(git status --porcelain -- \
  cmd/ao-push-relay \
  go.mod \
  go.sum \
  third_party/modernc-memory/go.mod \
  scripts/deploy-push-relay.sh || true)"
if [[ -n "$DIRTY" ]]; then
  echo "ERROR: refusing to deploy with uncommitted changes in relay inputs:" >&2
  echo "$DIRTY" >&2
  exit 1
fi

SERVICE_JSON=""
SERVICE_EXISTS=0
DESCRIBE_ERR_FILE="$(mktemp)"
trap 'rm -f "$DESCRIBE_ERR_FILE"' EXIT
trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM

if SERVICE_JSON=`gcloud run services describe "$SERVICE" \
  --project="$PROJECT_ID" \
  --region="$REGION" \
  --format=json 2>"$DESCRIBE_ERR_FILE"`; then
  SERVICE_EXISTS=1
else
  DESCRIBE_ERR="$(cat "$DESCRIBE_ERR_FILE")"
  if [[ "$DESCRIBE_ERR" == *"Cannot find service"* || "$DESCRIBE_ERR" == *"NOT_FOUND"* || "$DESCRIBE_ERR" == *"was not found"* ]]; then
    SERVICE_EXISTS=0
  else
    echo "ERROR: failed to inspect existing Cloud Run service ${SERVICE} (refusing to fall back to unverified bootstrap deploy):" >&2
    echo "$DESCRIBE_ERR" >&2
    exit 1
  fi
fi
rm -f "$DESCRIBE_ERR_FILE"

if [[ "$mode" == "if-changed" && "$SERVICE_EXISTS" -eq 1 ]]; then
  # Read AO_SOURCE_HASH from the revision currently serving traffic (not a
  # mutable service label), so a failed candidate rollout or manual traffic
  # rollback never tricks --if-changed into skipping a needed deploy.
  SERVING_REV="$(printf '%s' "$SERVICE_JSON" | parse_cloud_run_json serving-rev)"
  LIVE_HASH=""
  if [[ -n "$SERVING_REV" ]]; then
    REV_JSON=`gcloud run revisions describe "$SERVING_REV" \
      --project="$PROJECT_ID" \
      --region="$REGION" \
      --format=json 2>/dev/null || true`
    if [[ -n "$REV_JSON" ]]; then
      LIVE_HASH="$(printf '%s' "$REV_JSON" | parse_cloud_run_json env-hash)"
    fi
  fi
  if [[ -n "$LIVE_HASH" && "$LIVE_HASH" == "$HASH" ]]; then
    echo "ao-push-relay serving revision ${SERVING_REV} is already up to date (AO_SOURCE_HASH=${HASH}); skipping deploy."
    exit 0
  fi
  echo "ao-push-relay inputs changed (${LIVE_HASH:-none} -> ${HASH}); deploying candidate."
fi

TMPBUILD="$(mktemp -d)"
trap 'rm -rf "$TMPBUILD" "$DESCRIBE_ERR_FILE"' EXIT
trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM

cp go.mod go.sum "$TMPBUILD/"
cp cmd/ao-push-relay/Dockerfile "$TMPBUILD/Dockerfile"
mkdir -p "$TMPBUILD/third_party/modernc-memory" "$TMPBUILD/cmd"
cp third_party/modernc-memory/go.mod "$TMPBUILD/third_party/modernc-memory/go.mod"
cp -R cmd/ao-push-relay "$TMPBUILD/cmd/"

if [[ "$SERVICE_EXISTS" -eq 0 ]]; then
  # First-time service creation cannot use --no-traffic; deploy and verify live URL.
  gcloud run deploy "$SERVICE" \
    --project="$PROJECT_ID" \
    --source="$TMPBUILD" \
    --region="$REGION" \
    --service-account="$RUNTIME_SA" \
    --allow-unauthenticated \
    --set-env-vars="GCP_PROJECT_ID=${PROJECT_ID},AO_SOURCE_HASH=${HASH}" \
    --min-instances=0 \
    --max-instances=2 \
    --memory=256Mi \
    --cpu=1 \
    --concurrency=80 \
    --quiet

  rm -rf "$TMPBUILD"

  AFTER_JSON=`gcloud run services describe "$SERVICE" \
    --project="$PROJECT_ID" \
    --region="$REGION" \
    --format=json`
  URL="$(printf '%s' "$AFTER_JSON" | parse_cloud_run_json service-url)"
  echo "==> Verifying first deploy at ${URL}/v1/health"
  HEALTH=`curl -fsS --retry 5 --retry-delay 2 "${URL}/v1/health"`
  echo "$HEALTH"
  if [[ "$HEALTH" != *'"status":"ok"'* ]]; then
    echo "ERROR: initial deploy failed health check: ${HEALTH}" >&2
    exit 1
  fi
  exit 0
fi

# Deploy candidate revision with --no-traffic and a verify tag so production
# traffic only moves once the new revision answers /v1/health cleanly.
gcloud run deploy "$SERVICE" \
  --project="$PROJECT_ID" \
  --source="$TMPBUILD" \
  --region="$REGION" \
  --service-account="$RUNTIME_SA" \
  --allow-unauthenticated \
  --no-traffic \
  --tag="verify" \
  --set-env-vars="GCP_PROJECT_ID=${PROJECT_ID},AO_SOURCE_HASH=${HASH}" \
  --min-instances=0 \
  --max-instances=2 \
  --memory=256Mi \
  --cpu=1 \
  --concurrency=80 \
  --quiet

rm -rf "$TMPBUILD"

AFTER_JSON=`gcloud run services describe "$SERVICE" \
  --project="$PROJECT_ID" \
  --region="$REGION" \
  --format=json`
CANDIDATE_LINE="$(printf '%s' "$AFTER_JSON" | parse_cloud_run_json verify-candidate)"
CANDIDATE_REV="${CANDIDATE_LINE%%	*}"
CANDIDATE_URL="${CANDIDATE_LINE#*	}"

if [[ -z "$CANDIDATE_LINE" || -z "$CANDIDATE_REV" || -z "$CANDIDATE_URL" ]]; then
  echo "ERROR: could not resolve verify-tagged latest candidate revision from Cloud Run service JSON" >&2
  exit 1
fi

echo "==> Verifying candidate ${CANDIDATE_REV} at ${CANDIDATE_URL}/v1/health"
HEALTH=`curl -fsS --retry 5 --retry-delay 2 "${CANDIDATE_URL}/v1/health"`
echo "$HEALTH"
if [[ "$HEALTH" != *'"status":"ok"'* ]]; then
  echo "ERROR: candidate failed health check: ${HEALTH}" >&2
  exit 1
fi

echo "==> Promoting verified revision ${CANDIDATE_REV} to 100% traffic"
gcloud run services update-traffic "$SERVICE" \
  --project="$PROJECT_ID" \
  --region="$REGION" \
  --to-revisions="${CANDIDATE_REV}=100" \
  --quiet
