# Push Relay (`cmd/ao-push-relay`)

Stateless-feel Go HTTP relay running on Google Cloud Run (`us-central1`, project
`agent-overflow-f6b7e`) backed by Firestore Native `(default)` and FCM HTTP v1.

## Deployment and maintenance

You do not need to deploy manually after merging to `main`:

- **Automatic deploy on `main`**: `.github/workflows/push-relay-deploy.yml` runs
  after `CI` succeeds on `main` and calls `scripts/deploy-push-relay.sh --if-changed`.
  It compares a SHA-256 hash of `cmd/ao-push-relay/` (excluding tests), `go.mod`,
  `go.sum`, `third_party/modernc-memory/go.mod`, and `scripts/deploy-push-relay.sh`
  against the live Cloud Run service's `ao-source-hash` label, deploying only when
  inputs changed and verifying `GET /v1/health`.
- **Automatic monthly security rebuild**: the same workflow runs on the 1st of
  every month (`0 9 1 * *`) without `--if-changed` to pick up Go stdlib and
  `distroless/static-debian12:nonroot` security updates automatically.
- **No static keys**: GitHub Actions authenticates to GCP through Workload
  Identity Federation locked strictly to `randalmurphal/agent-overflow`
  `refs/heads/main`. Artifact Registry keeps only the 3 newest images.
- **Manual redeploy**: run `scripts/deploy-push-relay.sh` (or trigger the
  `Push relay deploy` workflow in GitHub Actions).

## Cloud Run and Firestore invariants

- **Auth header**: clients must send `X-AO-Authorization: Bearer <secret>`.
  Cloud Run's Google Frontend intercepts `Authorization: Bearer` as a Google IAM
  OIDC JWT even on `--allow-unauthenticated` services.
- **Health endpoint**: use `GET /v1/health`. Cloud Run reserves `/healthz`.
- **Firestore queries**: keep `CreateGrant`'s query on a single-field filter
  (`installationId == X`) and filter `expiresAt` in Go so no manual composite
  index is required.
- **Zero plaintext**: the relay never receives or logs thread titles, bodies,
  host names, backend IDs, routes, or AO credentials.
- **Dockerfile build context**: `go.mod` has a local `replace` pointing at
  `./third_party/modernc-memory`, so `Dockerfile` copies
  `third_party/modernc-memory/go.mod` and lets `go build` download only the
  relay's own dependencies.

## Validation

- `make go-test GO_TEST_PKGS=./cmd/ao-push-relay GO_TEST_FLAGS='-race -count=1'`
- Full protocol and provisioning reference: [push-relay.md](../../docs/architecture/push-relay.md)
