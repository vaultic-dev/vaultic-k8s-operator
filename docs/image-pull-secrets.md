# Image pull secrets from Vaultic

A `VaulticSecret` can materialize a `kubernetes.io/dockerconfigjson` Secret, so Pods can pull
private images with a registry credential stored in Vaultic instead of in the cluster or in Git.

Two spec fields make this work:

| Field | Default | Meaning |
|---|---|---|
| `targetSecretType` | `Opaque` | Type of the target Secret: `Opaque` or `kubernetes.io/dockerconfigjson`. |
| `keys` | unset (all keys) | List of `{from, to}`. When set, only the listed Vaultic keys are synced, each under its `to` name (`to` defaults to `from`). |

Vaultic keys are env-style (`DOCKERCONFIGJSON`), while a dockerconfigjson Secret needs the key
`.dockerconfigjson`, so map one to the other with `keys`.

## Example: pull a private GHCR image

### 1. Create the registry credential

Create a GitHub personal access token (classic) with only the `read:packages` scope. Build the
docker config JSON locally, without applying anything to the cluster:

```bash
kubectl create secret docker-registry ghcr --dry-run=client -o jsonpath='{.data.\.dockerconfigjson}' \
  --docker-server=ghcr.io --docker-username=<github-user> --docker-password=<token> \
  | base64 -d > dockerconfig.json
```

### 2. Store it in Vaultic

From a directory linked to the Vaultic project that holds the credential:

```bash
vaultic secrets set DOCKERCONFIGJSON -e <environment> --from-file dockerconfig.json --type json
rm dockerconfig.json
```

### 3. Sync it into each namespace that pulls the image

```yaml
apiVersion: vaultic.dev/v1
kind: VaulticSecret
metadata:
  name: ghcr-pull
  namespace: my-app
spec:
  serverURL: https://vaultic.dev/api
  workspace: acme
  project: platform
  environment: ghcr
  workloadIdentity:
    provider: home-k3s
    serviceAccountName: vaultic-reader
  targetSecretName: ghcr-pull
  targetSecretType: kubernetes.io/dockerconfigjson
  keys:
    - from: DOCKERCONFIGJSON
      to: .dockerconfigjson
```

The ServiceAccount and Vaultic trust rule are set up as for any workload identity
`VaulticSecret` (see the README's *Workload identity* section). The trust rule for this
namespace must grant read on the environment holding the credential. `tokenSecretRef` works too.

### 4. Reference it from the workload

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: my-app
  namespace: my-app
spec:
  template:
    spec:
      imagePullSecrets:
        - name: ghcr-pull
      containers:
        - name: app
          image: ghcr.io/<owner>/<image>:<tag>
```

Check the sync:

```bash
kubectl -n my-app get vaulticsecret ghcr-pull
kubectl -n my-app get secret ghcr-pull -o jsonpath='{.type}'
```

## Behaviour

- **Validation.** With `kubernetes.io/dockerconfigjson`, the synced data must contain
  `.dockerconfigjson` holding a JSON object. Otherwise the CR goes `Ready=False` and the
  target Secret is not touched (an existing one keeps its last good data). The operator checks
  again at every refresh, so a fix made in Vaultic is picked up without touching the CR.
- **Missing keys.** If a `keys[].from` is not in the Vaultic environment, the CR goes
  `Ready=False` with reason `KeyNotFound` and the target Secret is not touched.
- **Changing the type.** Kubernetes does not allow changing a Secret's type. When
  `targetSecretType` differs from the existing target Secret's type, the operator deletes the
  Secret and recreates it with the new type, but only when the Secret is owned by this
  `VaulticSecret`. A Secret it does not own is never deleted: the CR goes `Ready=False` with
  reason `SecretTypeMismatch` until that Secret is removed or `targetSecretName` changed.
- **Unique target keys.** The API server rejects a `keys` list where two entries write the same
  target key. One Vaultic key may be listed more than once under different `to` names.

## Ready condition reasons

| Reason | Meaning |
|---|---|
| `KeyNotFound` | A `keys[].from` is not in the Vaultic environment |
| `InvalidKeyMapping` | Two `keys` entries write the same target key |
| `MissingDockerConfigJSON` | Type is `kubernetes.io/dockerconfigjson` but no `.dockerconfigjson` key is synced |
| `InvalidDockerConfigJSON` | `.dockerconfigjson` is not a JSON object |
| `SecretTypeMismatch` | The target Secret exists with another type and is not owned by this `VaulticSecret` |
