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

## Provisioning (One-Time Setup)

Replace `<PROJECT>`, `<REGION>` (e.g. `us-central1`), and `<DOMAIN>` (e.g.
`ao-push-relay-133095181688.us-central1.run.app`).

```bash
# 1. Enable APIs
gcloud services enable run.googleapis.com firestore.googleapis.com \
  artifactregistry.googleapis.com fcm.googleapis.com --project=<PROJECT>

# 2. Create a regional Firestore Native database + TTL policies on expiresAt
gcloud firestore databases create --project=<PROJECT> \
  --location=<REGION> --type=firestore-native
gcloud firestore fields ttls update expiresAt --project=<PROJECT> \
  --collection-group=installations --enable-ttl
gcloud firestore fields ttls update expiresAt --project=<PROJECT> \
  --collection-group=grants --enable-ttl

# 3. Create Artifact Registry repo with cleanup policy (keep 2 recent images)
gcloud artifacts repositories create ao-push-relay --project=<PROJECT> \
  --location=<REGION> --repository-format=docker

# 4. Create dedicated least-privilege runtime service account
gcloud iam service-accounts create ao-push-relay --project=<PROJECT>
gcloud projects add-iam-policy-binding <PROJECT> \
  --member="serviceAccount:ao-push-relay@<PROJECT>.iam.gserviceaccount.com" \
  --role="roles/datastore.user"
gcloud projects add-iam-policy-binding <PROJECT> \
  --member="serviceAccount:ao-push-relay@<PROJECT>.iam.gserviceaccount.com" \
  --role="roles/firebasecloudmessaging.admin"

# 5. Build and deploy to Cloud Run
gcloud builds submit --project=<PROJECT> --config=- . <<'EOF'
steps:
  - name: gcr.io/cloud-builders/docker
    args: ['build', '-f', 'cmd/ao-push-relay/Dockerfile', '-t', '<REGION>-docker.pkg.dev/<PROJECT>/ao-push-relay/relay:latest', '.']
images: ['<REGION>-docker.pkg.dev/<PROJECT>/ao-push-relay/relay:latest']
EOF

gcloud run deploy ao-push-relay --project=<PROJECT> --region=<REGION> \
  --image="<REGION>-docker.pkg.dev/<PROJECT>/ao-push-relay/relay:latest" \
  --service-account="ao-push-relay@<PROJECT>.iam.gserviceaccount.com" \
  --allow-unauthenticated \
  --min-instances=0 --max-instances=2 --cpu=1 --memory=256Mi \
  --set-env-vars="GCP_PROJECT_ID=<PROJECT>"
```

Map `<DOMAIN>` to the Cloud Run service (or point your DNS / Cloudflare
reverse proxy at the service) and set a GCP Billing Budget alert on `<PROJECT>`.
Never hardcode the `*.run.app` hostname into released binaries; ship your own
domain via `internal/push.DefaultRelayURL`.
