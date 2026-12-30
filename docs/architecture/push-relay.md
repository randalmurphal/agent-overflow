# Push Relay (`cmd/ao-push-relay`)

Stateless-feel Go HTTP relay hosted on Google Cloud Run with one regional
Firestore Native database. It removes all Firebase/APNs credentials from
Agent Overflow hosts and Android APKs while preserving end-to-end encryption
of notification content.

## Security Boundaries

- **What the relay stores:** `installations/{id}` (SHA-256 hash of phone-only
  management secret, platform, verified push address, address generation,
  temporary pending challenge) and `grants/{id}` (owning installation ID,
  SHA-256 hash of per-host bearer `sendSecret`, expiry).
- **What the relay never sees:** thread titles, notification bodies, computer
  names, backend IDs, routes, or Agent Overflow credentials. Every notification
  payload is AES-256-GCM encrypted with a per-grant key exchanged directly
  between the phone and the paired host over their authenticated session.
- **No static service-account JSON keys:** Cloud Run runs under a dedicated
  least-privilege GCP service account using Application Default Credentials
  (ADC) for Firestore and FCM HTTP v1.

## Provisioning and Redeploying

The official Cloud Run service lives at
`https://ao-push-relay-133095181688.us-central1.run.app` (project
`agent-overflow-f6b7e`, region `us-central1`). Clients authenticate with
`X-AO-Authorization: Bearer <secret>` (Cloud Run's Google Frontend reserves
`Authorization: Bearer` for IAM OIDC JWTs and reserves `/healthz`, so the
public health endpoint is `GET /v1/health`).

```bash
# One-time setup (replace <PROJECT> and <REGION>)
gcloud services enable run.googleapis.com cloudbuild.googleapis.com \
  artifactregistry.googleapis.com firestore.googleapis.com fcm.googleapis.com \
  --project=<PROJECT>

gcloud firestore databases create --project=<PROJECT> \
  --database="(default)" --location=<REGION> --type=firestore-native
gcloud firestore fields ttls update expiresAt --project=<PROJECT> \
  --collection-group=installations --enable-ttl
gcloud firestore fields ttls update expiresAt --project=<PROJECT> \
  --collection-group=grants --enable-ttl

gcloud iam service-accounts create ao-push-relay --project=<PROJECT>
gcloud projects add-iam-policy-binding <PROJECT> \
  --member="serviceAccount:ao-push-relay@<PROJECT>.iam.gserviceaccount.com" \
  --role="roles/datastore.user"
gcloud projects add-iam-policy-binding <PROJECT> \
  --member="serviceAccount:ao-push-relay@<PROJECT>.iam.gserviceaccount.com" \
  --role="roles/firebasecloudmessaging.admin"

# Deploy or redeploy after editing cmd/ao-push-relay/
TMPBUILD=$(mktemp -d)
cp go.mod go.sum "$TMPBUILD/"
cp cmd/ao-push-relay/Dockerfile "$TMPBUILD/Dockerfile"
mkdir -p "$TMPBUILD/third_party/modernc-memory" "$TMPBUILD/cmd"
cp third_party/modernc-memory/go.mod "$TMPBUILD/third_party/modernc-memory/go.mod"
cp -R cmd/ao-push-relay "$TMPBUILD/cmd/"

gcloud run deploy ao-push-relay --project=<PROJECT> --region=<REGION> \
  --source="$TMPBUILD" \
  --service-account="ao-push-relay@<PROJECT>.iam.gserviceaccount.com" \
  --allow-unauthenticated \
  --min-instances=0 --max-instances=2 --cpu=1 --memory=256Mi --concurrency=80 \
  --set-env-vars="GCP_PROJECT_ID=<PROJECT>"
rm -rf "$TMPBUILD"
```

Set a GCP Billing Budget alert on `<PROJECT>`. If a custom domain is mapped to
the Cloud Run service later, update `DefaultRelayURL` in
`internal/push/relay.go` and `pushRelayUrl` in `mobile/android/app/build.gradle`.
