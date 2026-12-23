package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	vaulticv1 "github.com/vaultic/k8s-operator/api/v1"
	"github.com/vaultic/k8s-operator/internal/auth"
)

// VaulticSecretReconciler materializes each VaulticSecret's referenced Vaultic environment as
// a native Kubernetes Secret, refreshing on both Kubernetes-side changes to the CR and a
// periodic timer (spec.RefreshIntervalSeconds) so it also picks up secret changes made purely
// on the Vaultic side, which the Kubernetes API server has no way to notify us about.
type VaulticSecretReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	HTTPClient *http.Client
	// Tokens resolves the bearer token for each CR. Defaults to a Resolver built from Client.
	Tokens auth.TokenSource

	defaultTokens lazyTokens
}

// +kubebuilder:rbac:groups=vaultic.dev,resources=vaulticsecrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=vaultic.dev,resources=vaulticsecrets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=vaultic.dev,resources=vaulticsecrets/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get
// +kubebuilder:rbac:groups="",resources=serviceaccounts/token,verbs=create

func (r *VaulticSecretReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var vs vaulticv1.VaulticSecret
	if err := r.Get(ctx, req.NamespacedName, &vs); err != nil {
		// object deleted: the target Secret is garbage-collected via its OwnerReference,
		// nothing else to do here.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	refreshInterval := time.Duration(vs.RefreshIntervalSecondsOrDefault()) * time.Second

	values, err := r.fetchEnvironment(ctx, req.Namespace, &vs)
	if err != nil {
		logger.Error(err, "failed to fetch secrets from Vaultic")
		if statusErr := r.setReady(ctx, &vs, false, auth.Reason(err, "FetchFailed"), err.Error()); statusErr != nil {
			logger.Error(statusErr, "failed to update VaulticSecret status")
		}
		// Return the error (rather than a fixed RequeueAfter) so controller-runtime's
		// workqueue rate limiter applies exponential backoff: fast retry on a transient
		// blip, without hammering Vaultic during a sustained outage.
		return ctrl.Result{}, err
	}

	data, err := buildTargetData(&vs, values)
	if err != nil {
		// The spec or the Vaultic data needs fixing; the target Secret is left untouched and the
		// next refresh picks up a fix made on the Vaultic side. No error return: retrying sooner
		// with backoff cannot help.
		var invalid *invalidDataError
		reason := "InvalidData"
		if errors.As(err, &invalid) {
			reason = invalid.reason
		}
		logger.Info("target Secret data is invalid, not syncing", "reason", reason, "message", err.Error())
		if statusErr := r.setReady(ctx, &vs, false, reason, err.Error()); statusErr != nil {
			logger.Error(statusErr, "failed to update VaulticSecret status")
		}
		return ctrl.Result{RequeueAfter: refreshInterval}, nil
	}

	if err := r.applyTargetSecret(ctx, &vs, data); err != nil {
		logger.Error(err, "failed to apply target Secret")
		reason := "ApplyFailed"
		var mismatch *typeMismatchError
		if errors.As(err, &mismatch) {
			reason = "SecretTypeMismatch"
		}
		if statusErr := r.setReady(ctx, &vs, false, reason, err.Error()); statusErr != nil {
			logger.Error(statusErr, "failed to update VaulticSecret status")
		}
		return ctrl.Result{}, err
	}

	vs.Status.SyncedKeyCount = int32(len(data))
	now := metav1.Now()
	vs.Status.LastSyncTime = &now
	if err := r.setReady(ctx, &vs, true, "Synced", fmt.Sprintf("synced %d key(s)", len(data))); err != nil {
		logger.Error(err, "failed to update VaulticSecret status")
	}

	return ctrl.Result{RequeueAfter: refreshInterval}, nil
}

// fetchQueries lists the export requests a VaulticSecret needs: spec.path, unless spec.keys only
// names keys by absolute path, plus one per folder such keys are in. Results of the latter are
// keyed by prefix + key ("/db/HOST").
func fetchQueries(vs *vaulticv1.VaulticSecret) []exportQuery {
	var queries []exportQuery
	needsPath := len(vs.Spec.Keys) == 0
	folders := map[string]bool{}
	for _, m := range vs.Spec.Keys {
		folder, _, absolute := m.Folder()
		if !absolute {
			needsPath = true
			continue
		}
		if folders[folder] {
			continue
		}
		folders[folder] = true
		queries = append(queries, exportQuery{
			params: url.Values{"path": {folder}},
			prefix: strings.TrimSuffix(folder, "/") + "/",
		})
	}
	if needsPath {
		// Only what is set, so a VaulticSecret without folders sends the request it always did.
		params := url.Values{}
		if vs.Spec.Path != "" {
			params.Set("path", vs.Spec.Path)
		}
		if vs.Spec.Recursive {
			params.Set("recursive", "true")
		}
		if vs.Spec.Flatten != "" {
			params.Set("flatten", vs.Spec.Flatten)
		}
		queries = append(queries, exportQuery{params: params})
	}
	return queries
}

type exportQuery struct {
	params url.Values
	prefix string
}

// fetchEnvironment resolves the bearer token (static Secret or workload identity exchange) and
// calls Vaultic's environment export endpoint, which returns the fully inheritance- and
// reference-resolved key/value map for that environment (the same data `vaultic export`/`vaultic run`
// use), one request per fetchQueries entry. A 401 invalidates the token and retries once.
func (r *VaulticSecretReconciler) fetchEnvironment(ctx context.Context, namespace string, vs *vaulticv1.VaulticSecret) (map[string]string, error) {
	authReq := auth.Request{
		Namespace: namespace,
		ServerURL: vs.Spec.ServerURL,
		Workspace: vs.Spec.Workspace,
		SecretRef: vs.Spec.TokenSecretRef,
		Workload:  vs.Spec.WorkloadIdentity,
	}
	exportURL := fmt.Sprintf(
		"%s/workspaces/%s/projects/%s/environments/%s/export",
		strings.TrimRight(vs.Spec.ServerURL, "/"), vs.Spec.Workspace, vs.Spec.Project, vs.Spec.Environment,
	)
	tokens := r.defaultTokens.get(r.Tokens, r.Client, r.HTTPClient)

	return withTokenRetry(ctx, tokens, authReq, func(token string) (map[string]string, error) {
		all := map[string]string{}
		for _, q := range fetchQueries(vs) {
			target := exportURL
			if len(q.params) > 0 {
				target += "?" + q.params.Encode()
			}
			body, err := getVaultic(ctx, r.HTTPClient, vs.Spec.ServerURL, target, token)
			if err != nil {
				return nil, err
			}
			var values map[string]string
			if err := json.Unmarshal(body, &values); err != nil {
				return nil, fmt.Errorf("decoding vaultic response: %w", err)
			}
			for k, v := range values {
				all[q.prefix+k] = v
			}
		}
		return all, nil
	})
}

// invalidDataError means the spec and the fetched Vaultic values cannot produce a valid target
// Secret; reason becomes the Ready condition's reason.
type invalidDataError struct {
	reason  string
	message string
}

func (e *invalidDataError) Error() string { return e.message }

// typeMismatchError means an existing target Secret has another type and is not controlled by
// this VaulticSecret, so the operator will not delete it to recreate it.
type typeMismatchError struct {
	name     string
	existing corev1.SecretType
	want     corev1.SecretType
}

func (e *typeMismatchError) Error() string {
	return fmt.Sprintf("Secret %q exists with type %q, want %q, and is not owned by this VaulticSecret; delete it to let the operator recreate it",
		e.name, e.existing, e.want)
}

// buildTargetData selects and renames the Vaultic values per spec.keys (all keys under their own
// names when unset) and checks the result against spec.targetSecretType.
func buildTargetData(vs *vaulticv1.VaulticSecret, values map[string]string) (map[string][]byte, error) {
	var data map[string][]byte
	if len(vs.Spec.Keys) == 0 {
		data = make(map[string][]byte, len(values))
		for k, v := range values {
			data[k] = []byte(v)
		}
	} else {
		data = make(map[string][]byte, len(vs.Spec.Keys))
		var missing []string
		for _, m := range vs.Spec.Keys {
			to := m.ToOrDefault()
			if _, dup := data[to]; dup {
				return nil, &invalidDataError{"InvalidKeyMapping", fmt.Sprintf("target key %q is mapped more than once in spec.keys", to)}
			}
			v, ok := values[m.From]
			if !ok {
				missing = append(missing, m.From)
				continue
			}
			data[to] = []byte(v)
		}
		if len(missing) > 0 {
			return nil, &invalidDataError{"KeyNotFound", fmt.Sprintf("key(s) %s listed in spec.keys not found in Vaultic environment %s/%s",
				strings.Join(missing, ", "), vs.Spec.Project, vs.Spec.Environment)}
		}
	}

	switch t := vs.TargetSecretTypeOrDefault(); t {
	case corev1.SecretTypeOpaque:
	case corev1.SecretTypeDockerConfigJson:
		raw, ok := data[corev1.DockerConfigJsonKey]
		if !ok {
			return nil, &invalidDataError{"MissingDockerConfigJSON", fmt.Sprintf("type %s requires the key %q; map a Vaultic key to it with spec.keys", t, corev1.DockerConfigJsonKey)}
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, &invalidDataError{"InvalidDockerConfigJSON", fmt.Sprintf("key %q is not a valid JSON object", corev1.DockerConfigJsonKey)}
		}
	default:
		return nil, &invalidDataError{"UnsupportedSecretType", fmt.Sprintf("unsupported targetSecretType %q", t)}
	}
	return data, nil
}

// applyTargetSecret creates or updates the native v1.Secret, owned by the VaulticSecret so it's
// garbage-collected automatically when the VaulticSecret is deleted. Kubernetes does not allow
// changing a Secret's type, so an existing owned Secret of another type is deleted and recreated.
func (r *VaulticSecretReconciler) applyTargetSecret(ctx context.Context, vs *vaulticv1.VaulticSecret, data map[string][]byte) error {
	name := vs.TargetSecretNameOrDefault()
	wantType := vs.TargetSecretTypeOrDefault()

	var existing corev1.Secret
	err := r.Get(ctx, types.NamespacedName{Namespace: vs.Namespace, Name: name}, &existing)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return err
	case secretTypeOrOpaque(existing.Type) != wantType:
		if !metav1.IsControlledBy(&existing, vs) {
			return &typeMismatchError{name: name, existing: secretTypeOrOpaque(existing.Type), want: wantType}
		}
		log.FromContext(ctx).Info("recreating target Secret to change its type",
			"secret", name, "from", secretTypeOrOpaque(existing.Type), "to", wantType)
		// Preconditions make sure only the exact Secret inspected above is deleted.
		if err := r.Delete(ctx, &existing, client.Preconditions{UID: &existing.UID, ResourceVersion: &existing.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting Secret %q to change its type: %w", name, err)
		}
		target := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: vs.Namespace},
			Type:       wantType,
			Data:       data,
		}
		if err := controllerutil.SetControllerReference(vs, target, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, target); err != nil {
			return fmt.Errorf("recreating Secret %q with type %s: %w", name, wantType, err)
		}
		return nil
	}

	target := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: vs.Namespace},
	}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, target, func() error {
		// Always set: on a stale cache read the API server rejects a type change instead of
		// silently keeping the old type.
		target.Type = wantType
		target.Data = data
		target.StringData = nil
		return controllerutil.SetControllerReference(vs, target, r.Scheme)
	})
	return err
}

// secretTypeOrOpaque maps an empty type (the API server's default) to Opaque.
func secretTypeOrOpaque(t corev1.SecretType) corev1.SecretType {
	if t == "" {
		return corev1.SecretTypeOpaque
	}
	return t
}

// setReady updates the VaulticSecret's status subresource; NotFound (CR deleted mid-reconcile)
// and Conflict (a concurrent update lost the race) are both fine to swallow — the next
// reconcile picks it back up.
func (r *VaulticSecretReconciler) setReady(ctx context.Context, vs *vaulticv1.VaulticSecret, ready bool, reason, message string) error {
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	meta := metav1.Condition{
		Type:               "Ready",
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: vs.Generation,
	}
	setCondition(&vs.Status.Conditions, meta)

	if err := r.Status().Update(ctx, vs); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			return nil
		}
		return err
	}
	return nil
}

func setCondition(conditions *[]metav1.Condition, next metav1.Condition) {
	for i, c := range *conditions {
		if c.Type == next.Type {
			if c.Status == next.Status {
				next.LastTransitionTime = c.LastTransitionTime
			}
			(*conditions)[i] = next
			return
		}
	}
	*conditions = append(*conditions, next)
}

func (r *VaulticSecretReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		// Only spec changes (generation bumps) trigger a reconcile from the CR itself. Without
		// this, every status write (lastSyncTime, Ready message) fires an update event that
		// immediately re-queues the object, bypassing both RequeueAfter and the error backoff,
		// so each CR hot-loops against the Vaultic API and trips its rate limit.
		For(&vaulticv1.VaulticSecret{}, builder.WithPredicates(specChangedPredicate())).
		Owns(&corev1.Secret{}).
		Complete(r)
}
