# k8s-operator (Vaultic)

A Kubernetes operator that materializes Vaultic environments as native `v1.Secret` resources (`Opaque`,
or `kubernetes.io/dockerconfigjson` for image pull secrets) and Vaultic certificates as `kubernetes.io/tls` Secrets, refreshed automatically on an interval.

Built with [controller-runtime](https://github.com/kubernetes-sigs/controller-runtime), following
standard kubebuilder project conventions (`controller-gen` is used for CRD YAML and `DeepCopyObject`
generation). Separate Go module outside the pnpm workspace, like `terraform-provider-vaultic/`.

## Compatibility

`VaulticSecret` works against any Vaultic server. `VaulticCertificate` requires the full Vaultic
product's Certificate Manager and a service token created with Certificate Manager access — it
isn't implemented in the open-source, self-hosted `open-vaultic` server, so every
`VaulticCertificate` reconcile against `open-vaultic` fails with a 404.

Not sure whether your server is the full Vaultic product or self-hosted `open-vaultic`? Both
expose an unauthenticated `GET /version`:

```bash
curl -s "$SERVER_URL/version"
# {"product":"vaultic","version":"1.4.2"}       -> full Vaultic: both CRDs work
# {"product":"open-vaultic","version":"0.1.0"}  -> self-hosted OSS: VaulticSecret only
```

`open-vaultic` is also single-workspace: it only accepts `workspace: default` in the CR spec and
returns 404 for any other value.

## Custom Resources

### 1. `VaulticSecret` (Secrets Manager)

Materializes fully resolved environment secrets (inheritance + `${...}` references) as an `Opaque` Kubernetes `Secret`
(or a `kubernetes.io/dockerconfigjson` one, see [Image pull secrets](#image-pull-secrets)):

```yaml
apiVersion: vaultic.dev/v1
kind: VaulticSecret
metadata:
  name: backend-api-production
spec:
  serverURL: http://vaultic-server.default.svc.cluster.local:4000
  workspace: acme   # use "default" against a self-hosted open-vaultic server
  project: backend-api
  environment: production
  tokenSecretRef:
    name: vaultic-token   # an existing Secret holding a Vaultic service token
    key: token
  targetSecretName: backend-api-production   # the v1.Secret this controller creates/updates
  refreshIntervalSeconds: 60
  # path: /db                                # optional: a folder instead of the root folder
  # recursive: true                          # also every folder below it
  # flatten: prefix                          # HOST in /db becomes DB__HOST
  # targetSecretType: Opaque                 # default; or kubernetes.io/dockerconfigjson
  # keys:                                    # optional: sync only these keys, renamed
  #   - from: DATABASE_URL                   # Vaultic key
  #     to: database-url                     # key in the Secret (defaults to `from`)
```

#### Folders

By default only the environment's root folder is synced. `path` picks another folder and `recursive`
adds the ones below it. The same key in two folders then fails the sync, unless `flatten: prefix` puts
the folder in the name. `keys[].from` also accepts a full name such as `/db/HOST`, whatever `path` is,
and writes it as `HOST` unless `to` is set.

A missing folder or a collision sets `Ready=False` (`FetchFailed`) and leaves the Secret untouched.
Folders need a Vaultic server that supports them: an older one ignores these fields and returns the
root folder.

#### Image pull secrets

Set `targetSecretType: kubernetes.io/dockerconfigjson` and map the Vaultic key holding the docker
config JSON to `.dockerconfigjson` with `keys`:

```yaml
spec:
  # serverURL, workspace, project, environment, auth as above
  targetSecretName: ghcr-pull
  targetSecretType: kubernetes.io/dockerconfigjson
  keys:
    - from: DOCKERCONFIGJSON
      to: .dockerconfigjson
```

Then reference `ghcr-pull` in the Pod's `imagePullSecrets`. When `keys` is set, only the listed
keys are synced. The data must contain `.dockerconfigjson` with valid JSON, otherwise the CR goes
`Ready=False` and the Secret is not touched. Changing `targetSecretType` on an existing CR deletes
and recreates the target Secret (Kubernetes cannot change a Secret's type), only if the
`VaulticSecret` owns it. Full walkthrough with a private GHCR image:
[docs/image-pull-secrets.md](docs/image-pull-secrets.md); sample:
`config/samples/vaultic_v1_vaulticsecret_dockerconfigjson.yaml`.

### 2. `VaulticCertificate` (Certificate Manager)

Requires the full Vaultic product and a service token with Certificate Manager access — see
[Compatibility](#compatibility) above. Materializes a Vaultic certificate and its private key as
a standard `kubernetes.io/tls` Kubernetes `Secret`:

```yaml
apiVersion: vaultic.dev/v1
kind: VaulticCertificate
metadata:
  name: backend-api-tls
spec:
  serverURL: http://vaultic-server.default.svc.cluster.local:4000
  workspace: acme
  application: backend-api
  commonName: api.internal
  tokenSecretRef:
    name: vaultic-token
    key: token
  targetSecretName: backend-api-tls
  refreshIntervalSeconds: 60
```

See `config/samples/` for complete examples including token Secret definitions, and
`config/samples/vaultic_v1_vaulticsecret_workloadidentity.yaml` for workload identity.

## Authentication

Each `VaulticSecret` / `VaulticCertificate` uses exactly one of two methods (the API server rejects
a CR that sets both or neither):

| Method | Field | Stored in the cluster |
|---|---|---|
| Static service token | `spec.tokenSecretRef` | A Vaultic service token in a Secret |
| Workload identity | `spec.workloadIdentity` | Nothing |

### Static service token

```yaml
spec:
  tokenSecretRef:
    name: vaultic-token   # Secret in the CR's namespace
    key: token            # default
```

Create the token with `vaultic tokens create k8s-operator --read-only`.

### Workload identity (no stored token)

The CR names a ServiceAccount **in its own namespace**. On each sync the operator:

1. requests a short-lived token for that ServiceAccount through the Kubernetes TokenRequest API
   (audience `vaultic`, 600 s by default), kept in memory only;
2. exchanges it at Vaultic's `POST /auth/workload` for a short-lived Vaultic token, scoped by the
   matching Vaultic trust rule;
3. caches the Vaultic token in memory until shortly before it expires (the larger of 60 s or 20%
   of its lifetime). On a `401` from Vaultic it drops the cached token, exchanges again and retries
   once.

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: vaultic-reader
  namespace: demo-project-production
  annotations:
    vaultic.dev/workload-identity: "allowed"   # required opt-in
---
apiVersion: vaultic.dev/v1
kind: VaulticSecret
metadata:
  name: backend
  namespace: demo-project-production
spec:
  serverURL: https://vaultic.dev/api
  workspace: acme
  project: demo-project
  environment: production
  workloadIdentity:
    provider: home-k3s               # provider slug (or its name, resolved within `workspace`)
    serviceAccountName: vaultic-reader
    # audience: vaultic              # default; must match the provider's audience
    # expirationSeconds: 600         # default; Kubernetes minimum is 600
  targetSecretName: backend-env
```

Because each namespace uses its own ServiceAccount, `system:serviceaccount:demo-project-staging:vaultic-reader`
and `system:serviceaccount:demo-project-production:vaultic-reader` are different subjects, and
Vaultic trust rules map each namespace to exactly one environment.

Rules enforced by the operator:

- The ServiceAccount must carry the annotation `vaultic.dev/workload-identity: "allowed"`.
  Without it the CR goes `Ready=False` with reason `TokenRequestFailed`.
- `serverURL` must be `https://`. For local development only, start the manager with
  `--allow-insecure-server-url` to permit `http://`.

#### Vaultic-side setup (once per cluster)

Run as a workspace admin, from a directory linked to the workspace:

```bash
# The cluster's issuer and signing keys
kubectl get --raw /.well-known/openid-configuration   # "issuer" field
kubectl get --raw /openid/v1/jwks > jwks.json

# One provider for the cluster. --jwks-file pins (pastes) the JWKS for private clusters whose
# discovery endpoint the Vaultic server cannot reach.
vaultic workload-identity create home-k3s --kind kubernetes \
  --issuer https://kubernetes.default.svc.cluster.local --jwks-file jwks.json

# One rule per namespace -> environment, read-only
vaultic workload-identity rules add home-k3s demo-project-production \
  --claim "sub=system:serviceaccount:demo-project-production:vaultic-reader" \
  -p demo-project -e production --read-only --ttl 15m
```

`vaultic workload-identity create` prints the provider's slug; use it as `workloadIdentity.provider`.
Use the issuer value your cluster reports, not the example above.

#### Ready conditions

`kubectl get vaulticsecret -o wide` / `kubectl describe` show why a sync failed:

| Reason | Meaning |
|---|---|
| `TokenRequestFailed` | ServiceAccount missing, not annotated, or the operator lacks RBAC |
| `WorkloadExchangeFailed` | Vaultic refused the exchange; the message has the server code, e.g. `workload_no_matching_rule`, `workload_audience_mismatch`, `workload_jwks_unavailable`, `workload_provider_disabled`, `workload_provider_not_found` |
| `FetchFailed` | Reading the static token Secret or calling Vaultic's API failed |
| `ApplyFailed` | Writing the target Secret failed |
| `KeyNotFound`, `InvalidKeyMapping`, `MissingDockerConfigJSON`, `InvalidDockerConfigJSON`, `SecretTypeMismatch` | `keys` / `targetSecretType` problems, see [docs/image-pull-secrets.md](docs/image-pull-secrets.md#ready-condition-reasons) |

#### Signing key rotation (pinned JWKS)

With a pinned JWKS, Vaultic rejects tokens once the cluster's ServiceAccount signing key changes
(CRs go `Ready=False`, `WorkloadExchangeFailed`) until the new JWKS is uploaded. After rotating
the cluster's signing key:

```bash
kubectl get --raw /openid/v1/jwks > jwks.json
```

then upload it to the existing provider (keeps its slug and trust rules). The provider id is shown
by `vaultic workload-identity list`; the request needs a workspace admin's bearer token:

```bash
curl -fsS -X PATCH "$VAULTIC_URL/workspaces/<workspace>/workload-providers/<provider-id>" \
  -H "authorization: Bearer $VAULTIC_ADMIN_TOKEN" -H "content-type: application/json" \
  --data "$(jq -n --rawfile jwks jwks.json '{jwksJson: $jwks}')"
```

#### Security note

The operator's ClusterRole can create tokens for any ServiceAccount (`serviceaccounts/token`
`create`) and read ServiceAccounts (`get`). Anyone who can create a `VaulticSecret` in a namespace
can therefore make the operator request a token, with the Vaultic audience only, for a
ServiceAccount in that namespace. That is no more than they could already do by creating a Pod
with that ServiceAccount. The annotation opt-in additionally stops a CR from borrowing an
unrelated ServiceAccount by mistake.

## What the controllers do

### VaulticSecret Reconcile
1. Resolves a bearer token: reads `spec.tokenSecretRef` (same namespace as the `VaulticSecret`; the token is never stored inline in the CR spec), or exchanges a ServiceAccount token via `spec.workloadIdentity` (see [Authentication](#authentication)).
2. Calls `GET /workspaces/:ws/projects/:proj/environments/:env/export` on the Vaultic server (for `spec.path`, plus once per folder named in `spec.keys`) — the same fully-resolved key/value map `vaultic export` and `vaultic run` use.
3. Selects and renames keys per `spec.keys` (all keys when unset) and checks the result against `spec.targetSecretType` (`.dockerconfigjson` with valid JSON for `kubernetes.io/dockerconfigjson`); on a problem it sets `Ready=False`, leaves the Secret untouched and retries at the next refresh.
4. Creates or updates a native `v1.Secret` of type `spec.targetSecretType` (default `Opaque`) named `spec.targetSecretName` (defaults to the CR's own name) with that data, owned by the `VaulticSecret` via `OwnerReference` — so deleting the CR garbage-collects the Secret automatically with no finalizers required. Stale keys removed on the Vaultic side are pruned cleanly from the materialized Kubernetes Secret. If an owned Secret exists with another type, it is deleted and recreated, since Kubernetes cannot change a Secret's type.
5. Sets a standard `Ready` condition with `ObservedGeneration` and `status.syncedKeyCount` on the CR.
6. Requeues itself after `spec.refreshIntervalSeconds` (default 60, min 5) — enabling auto-refresh even with zero Kubernetes-side events. On fetch or apply errors, it returns the error so controller-runtime's workqueue rate limiter retries with exponential backoff (fast retry for a transient blip, without hammering Vaultic during a sustained outage).

### VaulticCertificate Reconcile
1. Resolves a bearer token from `spec.tokenSecretRef` or `spec.workloadIdentity`, as above.
2. Calls `GET /workspaces/:ws/certificate-manager/applications/:app/certificates/:cn/fetch` on the Vaultic server.
3. Creates or updates a native `kubernetes.io/tls` `v1.Secret` with `tls.crt` (certificate + chain) and `tls.key` (private key), owned by the `VaulticCertificate` via `OwnerReference`.
4. Sets standard `Ready` condition with `ObservedGeneration` and `status.version` on the CR.
5. Requeues periodically to pick up server-side certificate rotations and renewals automatically.

Single controller manager process by default (`replicas: 1` in `config/manager/deployment.yaml`).
Pass `--leader-elect` to run more than one replica — the ClusterRole already includes the
`coordination.k8s.io`/`leases` permissions leader election needs.

The manager serves metrics over HTTPS on `:8080` by default, authenticating and authorizing
scrapers via the Kubernetes API server (`--metrics-secure=false` to fall back to plain HTTP).
Bind a scraper's ServiceAccount to the `vaultic-operator-metrics-reader` ClusterRole
(`config/rbac/metrics_reader_role.yaml`) to allow it to read `/metrics`.

Besides the standard controller-runtime metrics, the operator exports:

| Metric | Meaning |
|---|---|
| `vaultic_operator_token_exchanges_total{result="success"\|"error"}` | Workload identity exchanges with Vaultic |
| `vaultic_operator_token_cache_hits_total` | Workload identity tokens served from the in-memory cache |

## Building & Testing

```bash
cd k8s-operator

make fmt vet test build   # gofmt check, vet, unit tests, binary build
make docker-build          # container image (vaultic/k8s-operator:dev)
```

Equivalent raw commands (what the Makefile wraps) are in [.github/workflows/ci.yml](.github/workflows/ci.yml),
which runs on every push/PR.

The live-server integration test (`internal/controller/live_server_test.go`) is skipped unless
`VAULTIC_LIVE_TOKEN` is set to a service token for a Vaultic instance running on `localhost:4000` —
never hardcode a real token in that file; it's a live credential and would end up committed to git
history.

### Live workload identity test

`internal/controller/live_workload_test.go` runs the workload identity flow against a real cluster
(current kubeconfig) and a running Vaultic server. It is skipped unless
`VAULTIC_LIVE_WORKLOAD_PROVIDER` is set.

```bash
kind create cluster --name vaultic
make install                                          # CRDs
kubectl get --raw /.well-known/openid-configuration   # note "issuer"
kubectl get --raw /openid/v1/jwks > jwks.json

vaultic workload-identity create kind-live --kind kubernetes --issuer <issuer> --jwks-file jwks.json
vaultic workload-identity rules add kind-live live \
  --claim "sub=system:serviceaccount:vaultic-live:vaultic-reader" -p <project> -e <env> --read-only

VAULTIC_LIVE_WORKLOAD_PROVIDER=<slug printed above> \
VAULTIC_LIVE_WORKLOAD_SERVER=http://localhost:4000 \
VAULTIC_LIVE_WORKLOAD_WORKSPACE=<workspace> \
VAULTIC_LIVE_WORKLOAD_PROJECT=<project> \
VAULTIC_LIVE_WORKLOAD_ENV=<env> \
go test ./internal/controller -run LiveWorkloadIdentity -v
```

The test creates namespace `vaultic-live` (override with `VAULTIC_LIVE_WORKLOAD_NAMESPACE`), an
annotated `vaultic-reader` ServiceAccount and a `VaulticSecret`, reconciles once, checks that the
target Secret has keys and that `Ready=True`, then deletes the namespace. The environment needs at
least one secret.

## Deploying into a Kubernetes cluster

### Production (a released, published image)

Each [GitHub Release](#releases) attaches a rendered `install.yaml` (CRDs, RBAC, namespace and the
Deployment, with the image set to that release's tag):

```bash
kubectl apply -f https://github.com/vaultic-dev/vaultic-k8s-operator/releases/download/v0.2.1/install.yaml
```

Or apply the same set from a checkout with Kustomize. `config/default/kustomization.yaml` pins the
image tag; bump `newTag` to the version you want:

```bash
kubectl apply -k config/default
```

For GitOps, point a Flux `Kustomization` (or Argo CD Application) at `./config/default` on a
release tag of this repo.

Then apply your CRs, for example the samples:

```bash
kubectl apply -f config/samples/vaultic_v1_vaulticsecret.yaml
kubectl apply -f config/samples/vaultic_v1_vaulticcertificate.yaml
```

`make install` / `make deploy` (and their `uninstall`/`undeploy` counterparts) wrap steps 1–3;
`make deploy` defaults to `IMG`'s value (`vaultic/k8s-operator:dev` — see below) rather than the
file's checked-in image, so pass `IMG` explicitly for a production deploy through `make`:

```bash
IMG=ghcr.io/vaultic-dev/vaultic-k8s-operator:v0.2.1 make deploy
```

### Local development (`:dev`, unpublished, no registry)

Unchanged from before there was a registry — the local `:dev` tag never leaves your machine:

```bash
make docker-build                                          # builds vaultic/k8s-operator:dev
kind load docker-image vaultic/k8s-operator:dev             # kind
# or: minikube image load vaultic/k8s-operator:dev          # minikube
make deploy                                                 # applies with IMG=vaultic/k8s-operator:dev (the default)
```

Or skip the image entirely and run the manager as a plain local process against whatever cluster
your kubeconfig points at:

```bash
make run   # or: go run ./cmd
```

### Production notes

- **RBAC scope**: the ClusterRole grants `secrets` create/get/list/watch/update/patch/delete
  cluster-wide (not just in namespaces where `VaulticSecret`/`VaulticCertificate` CRs exist),
  because those CRDs are namespaced and can be created in any namespace. This is the standard
  pattern for this class of operator (comparable to `external-secrets`/`cert-manager`), but it
  means RBAC on *who can create `VaulticSecret`/`VaulticCertificate` objects* is doing real
  security work — restrict it per-namespace via your own `Role`/`RoleBinding`s if the cluster is
  multi-tenant.
- **`spec.serverURL`** is fully controlled by whoever can create these CRs (only validated as a
  well-formed `http(s)://` URL). Anyone with permission to create a `VaulticSecret`/
  `VaulticCertificate` can point it at an arbitrary host, so treat CR-creation RBAC as sensitive,
  and prefer `https://` server URLs to avoid sending the bearer token in cleartext. With
  `workloadIdentity`, `https://` is required unless the manager runs with
  `--allow-insecure-server-url`.
- **Workload identity RBAC**: see the [security note](#security-note) above.

## Releases

Released images are published to **[GHCR](https://github.com/vaultic-dev/vaultic-k8s-operator/pkgs/container/vaultic-k8s-operator)**:

```
ghcr.io/vaultic-dev/vaultic-k8s-operator:<version>
```

```bash
docker pull ghcr.io/vaultic-dev/vaultic-k8s-operator:v0.2.1
```

Each release publishes three tags built from the same image:

| Tag | Meaning |
|---|---|
| `vX.Y.Z` | The exact semantic-version tag that was pushed — immutable by convention, never re-pushed. |
| `sha-<shortsha>` | A second, independently-immutable reference tied to the exact commit, regardless of whether the version tag is ever moved. |
| `latest` | Only published for a stable `vX.Y.Z` tag (no prerelease suffix) — points at the most recently released stable version. |

### How a release is built

[`.github/workflows/release.yml`](.github/workflows/release.yml) builds the image with Docker
Buildx and pushes it to GHCR, authenticating with the Actions-provided `GITHUB_TOKEN` (scoped to
`packages: write`/`contents: write` for that job only — no registry credentials are stored in the
repo). It runs `gofmt`/`vet`/`build`/`test` first and never tags or publishes on top of a failing
build.

**Automatic — merge a PR into `main` with the `release` label.** Once tests pass against the
merge commit, a patch-bumped tag is computed from the latest existing `vX.Y.Z` tag (`v0.1.0` if
none exist yet) and pushed automatically, then that version is built, published to GHCR, and
turned into a GitHub Release with generated notes and an `install.yaml` asset (`make install-yaml`). A PR merged *without* the `release` label
doesn't release anything — add the label before (or at) merge time to ship that change.

**Manual override — for a deliberate minor/major bump or a prerelease.** Push a `vX.Y.Z` tag
yourself and the same workflow builds and publishes exactly that tag instead of computing one:

```bash
git checkout main
git pull
git tag v1.0.0
git push origin v1.0.0
```

The next automatic release after a manual tag continues from it (e.g. a manual `v1.0.0` is
followed by an automatic `v1.0.1` the next time a `release`-labeled PR is merged).

Local development never touches GHCR: `vaultic/k8s-operator:dev` (built with `make docker-build`)
stays a throwaway, unpublished tag loaded directly into a local kind/minikube cluster — see
[Local development](#local-development-dev-unpublished-no-registry) above.

There's no Helm chart in this repo (plain YAML manifests and Kustomize under `config/`).

## Project Layout

```
cmd/main.go                                        manager entrypoint
api/v1/vaulticsecret_types.go                      VaulticSecret CRD Go types
api/v1/vaulticcertificate_types.go                 VaulticCertificate CRD Go types
api/v1/zz_generated.deepcopy.go                     generated DeepCopy methods
internal/controller/vaulticsecret_controller.go    VaulticSecret Reconcile loop
internal/controller/vaulticcertificate_controller.go VaulticCertificate Reconcile loop
internal/controller/vaultic_client.go              shared Vaultic GET + 401 retry
internal/auth/                                     token resolution: static Secret or workload identity
config/default/                                    Kustomize entrypoint: everything to run the operator
config/crd/                                        CRD manifests
config/rbac/                                        ServiceAccount, ClusterRole, ClusterRoleBinding(s)
config/manager/                                    Namespace + Deployment for operator
config/samples/                                    Example CR and Secret manifests
docs/                                              feature docs (image pull secrets, workload identity plan)
Dockerfile                                         multi-stage build -> distroless static image
Makefile                                            fmt/vet/test/build/docker-build/deploy targets
.github/workflows/ci.yml                            CI: fmt, vet, build, test, docker build
.github/workflows/release.yml                       on vX.Y.Z tag push: build + publish to GHCR, attach install.yaml
```
