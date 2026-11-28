# Plan: Kubernetes workload identity for the Vaultic operator

## Goal

Let `VaulticSecret` and `VaulticCertificate` authenticate to Vaultic **without a static service token**, by exchanging a short-lived Kubernetes ServiceAccount token for a short-lived Vaultic token through the existing server endpoint `POST /auth/workload`.

Static `tokenSecretRef` stays supported. Each CR chooses exactly one auth method.

## What already exists (no server changes needed)

Verified in the `Vaultic` repo:

| Piece | Where | Behaviour |
|---|---|---|
| Exchange endpoint | `packages/server/src/routes/auth-workload.ts`, registered under `/auth` (`app.ts:190`) | Unauthenticated; the OIDC token in the body is the credential |
| Request body | `WorkloadExchangeRequestSchema` (`packages/shared/src/workload-identity.ts:304`) | `{ provider, token, workspace?, dryRun? }` |
| Response | same file, `WorkloadExchangeResponseSchema` | `{ token, expiresAt, expiresInSeconds, workspaceSlug, rule, claims }` |
| Kubernetes preset | `packages/shared/src/workload-identity.ts` (`kubernetes`, `kubernetesPredicates`) | Rules match `sub = system:serviceaccount:<namespace>:<name>` |
| Audience | provider `audience`, default `"vaultic"` | Checked against the JWT `aud` |
| Signing keys | `packages/server/src/lib/workload-identity.ts` | Discovery, explicit `jwksUri`, or **pinned (pasted) JWKS** for private clusters |
| Scope | matched `WorkloadTrustRule` only | One rule = one project/environment + read/write; the request cannot widen it |
| TTL | `WORKLOAD_TTL_*` | 60 s min, 900 s default, 3600 s max |
| Error codes | `workload_no_matching_rule`, `workload_audience_mismatch`, `workload_jwks_unavailable`, `workload_provider_disabled`, `workload_provider_not_found` | Returned as `{ error, ... }` |

Current operator behaviour (`internal/controller/vaulticsecret_controller.go:87-110`, `vaulticcertificate_controller.go:84-105`): reads `spec.tokenSecretRef` and sends it as `Bearer`. Nothing else.

## Design

### Identity model: one ServiceAccount per CR namespace

The operator must **not** exchange its own ServiceAccount token. A single identity would match a single trust rule, so every namespace would get the same Vaultic scope.

Instead, the CR names a ServiceAccount **in its own namespace**. The operator calls the Kubernetes **TokenRequest API** (`serviceaccounts/<name>/token`) for that ServiceAccount with the provider's audience and a short expiry, then exchanges the result at `POST /auth/workload`.

Result: `demo-project-staging/vaultic-reader` and `demo-project-production/vaultic-reader` are different `sub` values, so Vaultic trust rules map each namespace to exactly one environment.

No projected-volume mount and no token stored anywhere: the Kubernetes token lives in memory for one HTTP call.

### API change (`api/v1`)

Add an optional `workloadIdentity` block next to `tokenSecretRef` on both `VaulticSecretSpec` and `VaulticCertificateSpec`, and make `tokenSecretRef` optional.

```go
// WorkloadIdentityAuth exchanges a Kubernetes ServiceAccount token for a short-lived Vaultic token.
type WorkloadIdentityAuth struct {
	// Provider is the Vaultic workload identity provider slug (globally unique),
	// or its name when Workspace is also set.
	// +kubebuilder:validation:MinLength=1
	Provider string `json:"provider"`

	// ServiceAccountName in the same namespace as this CR whose token is exchanged.
	// +kubebuilder:validation:MinLength=1
	ServiceAccountName string `json:"serviceAccountName"`

	// Audience requested for the Kubernetes token. Must match the provider's audience.
	// +kubebuilder:default=vaultic
	Audience string `json:"audience,omitempty"`

	// ExpirationSeconds for the Kubernetes token (Kubernetes minimum is 600).
	// +kubebuilder:default=600
	// +kubebuilder:validation:Minimum=600
	ExpirationSeconds int64 `json:"expirationSeconds,omitempty"`
}
```

Spec fields:

```go
// +optional
TokenSecretRef *SecretKeyRef `json:"tokenSecretRef,omitempty"`
// +optional
WorkloadIdentity *WorkloadIdentityAuth `json:"workloadIdentity,omitempty"`
```

Add a CEL rule on the spec so exactly one method is set:

```go
// +kubebuilder:validation:XValidation:rule="has(self.tokenSecretRef) != has(self.workloadIdentity)",message="set exactly one of tokenSecretRef or workloadIdentity"
```

`Workspace` (already in the spec) is passed as `workspace` in the exchange body so provider names resolve unambiguously.

Because no version has been released yet, changing `tokenSecretRef` to a pointer in `v1` is safe. Existing manifests keep working unchanged.

Example:

```yaml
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
    provider: home-k3s
    serviceAccountName: vaultic-reader
  targetSecretName: backend-env
```

### New package `internal/auth`

Move token handling out of both controllers into one place.

```go
type TokenSource interface {
	// Token returns a bearer token for this CR's auth spec.
	Token(ctx context.Context, req Request) (string, error)
	// Invalidate drops a cached token after a 401 from Vaultic.
	Invalidate(req Request)
}

type Request struct {
	Namespace  string
	ServerURL  string
	Workspace  string
	SecretRef  *vaulticv1.SecretKeyRef
	Workload   *vaulticv1.WorkloadIdentityAuth
}
```

Implementations behind one `Resolver`:

1. **Static**: today's logic, reading the Secret.
2. **Workload**:
   - Call TokenRequest through a small interface (`ServiceAccountTokenRequester`) so tests can fake it. Real implementation: `client.SubResource("token").Create(ctx, &corev1.ServiceAccount{...}, &authv1.TokenRequest{Spec: {Audiences: [audience], ExpirationSeconds: &exp}})`.
   - `POST {serverURL}/auth/workload` with `{ provider, token, workspace }`, header `x-vaultic-source: api`.
   - Cache the Vaultic token in memory keyed by `serverURL|workspace|provider|namespace|serviceAccount|audience`, until `expiresAt` minus a refresh margin (the larger of 60 s or 20% of TTL).
   - Guard the cache with a mutex; use `singleflight` so parallel reconciles for the same key do one exchange.
   - Never log either token.

### Controller changes

Both controllers:

- Replace the inline token read with `r.Tokens.Token(ctx, ...)`.
- On HTTP 401 from the export/fetch call: `Invalidate`, fetch a new token, retry **once**.
- New `Ready=False` reasons, so failures are readable with `kubectl get vaulticsecret`:
  - `TokenRequestFailed` (ServiceAccount missing or RBAC).
  - `WorkloadExchangeFailed` with the server error code in the message (for example `workload_no_matching_rule`).
  - Existing `FetchFailed` / `ApplyFailed` unchanged.
- Keep exponential backoff by returning the error, as today.

`cmd/main.go`: build one shared `auth.Resolver` with the HTTP client and inject it into both reconcilers.

### RBAC

Add to the operator's ClusterRole (via kubebuilder marker, then `make manifests`):

```go
// +kubebuilder:rbac:groups="",resources=serviceaccounts/token,verbs=create
```

Security note for the README: anyone who can create a `VaulticSecret` in a namespace can make the operator request tokens for **any** ServiceAccount in that namespace, with the Vaultic audience only. That is no more than they could already do by creating a Pod with that ServiceAccount.

**Recommended opt-in:** only exchange tokens for ServiceAccounts annotated `vaultic.dev/workload-identity: "allowed"`. It costs one `get` on the ServiceAccount (add `serviceaccounts` `get` to RBAC) and stops a CR from borrowing an unrelated ServiceAccount by mistake.

### Optional hardening (same release, small)

- Reject `http://` server URLs when `workloadIdentity` is used, unless the manager runs with `--allow-insecure-server-url` (for local dev).
- Metrics: `vaultic_operator_token_exchanges_total{result}` and `vaultic_operator_token_cache_hits_total`.

## Tests

Unit (no cluster):

- `internal/auth`:
  - Static source reads the right key; missing Secret/key errors.
  - Workload source sends the right body and audience; caches until the margin; re-exchanges after expiry; `Invalidate` forces a new exchange; concurrent callers trigger one exchange.
  - Server error codes surface in the error message.
- Controllers (existing fake-client tests):
  - CR with `workloadIdentity` syncs using an `httptest` server that serves `/auth/workload` and the export endpoint.
  - 401 on export → one retry with a fresh token → success.
  - Missing annotation (if the opt-in is implemented) → `Ready=False`.
- `api/v1` type tests: defaults for `audience` / `expirationSeconds`.
- CEL validation: cover with an envtest case if envtest is added; otherwise verify on a real cluster in the live test.

Live (extend `internal/controller/live_server_test.go`, skipped unless env vars are set):

1. kind cluster.
2. `kubectl get --raw /openid/v1/jwks` → create a `kubernetes` provider in Vaultic with the cluster issuer (`kubectl get --raw /.well-known/openid-configuration` shows it) and the **pasted JWKS**.
3. Trust rule: `sub = system:serviceaccount:<ns>:vaultic-reader` → one environment, read.
4. Apply a CR with `workloadIdentity`; assert the target Secret appears.

## Documentation

- README: new "Authentication" section covering both methods, the Vaultic-side setup commands, RBAC and the security note above.
- `config/samples/`: add a `workloadIdentity` sample with its ServiceAccount.
- The public docs page `vaultic.dev/docs/integrations/kubernetes/` still shows `vaultic.dev/v1alpha1` and the unpublished `:dev` image; update it to `v1`, the GHCR image and the new auth option.
- Document key rotation: with a pinned JWKS, Vaultic rejects tokens after the cluster's ServiceAccount signing key changes until the new JWKS is pasted. Add this to the operator runbook.

## Packaging for GitOps (small, recommended)

- Add `config/default/kustomization.yaml` that includes CRDs, RBAC, namespace and the Deployment with the image pinned by tag. Flux can then deploy the operator straight from a release tag of this repo.
- Attach a single rendered `install.yaml` to each GitHub Release.

## Release

- No tag exists yet (`git tag -l` and `git ls-remote --tags origin` are empty), so nothing is on GHCR.
- Ship this work as the first release, `v0.1.0`, so the first published API already contains both auth methods.
- After release, reference the image by digest in the infrastructure repo, like application images.

## Work order

1. `api/v1`: types, CEL rule, `make generate manifests`.
2. `internal/auth`: static + workload sources with unit tests.
3. Wire both controllers; 401 retry; new conditions.
4. RBAC marker (+ optional ServiceAccount opt-in annotation).
5. Samples, README, `config/default` kustomization.
6. Live test on kind.
7. Release `v0.1.0`.

## Platform-side setup this enables (for the infrastructure repo)

Per application environment namespace:

- A `ServiceAccount` `vaultic-reader` (annotated if the opt-in is implemented).
- `VaulticSecret` resources using `workloadIdentity`.

In Vaultic, once:

- One `kubernetes` workload identity provider for the K3s cluster, with the issuer URL and pasted JWKS.
- One trust rule per namespace → environment, `read` access, TTL 900 s.

No Vaultic token is stored in Git or in the cluster. SOPS is no longer needed for application secrets.
