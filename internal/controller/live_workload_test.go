package controller

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vaulticv1 "github.com/vaultic/k8s-operator/api/v1"
	"github.com/vaultic/k8s-operator/internal/auth"
)

// TestVaulticSecretReconciler_LiveWorkloadIdentity runs the workload identity flow end to end
// against a real cluster (the current kubeconfig, e.g. kind) and a running Vaultic server. It is
// skipped unless VAULTIC_LIVE_WORKLOAD_PROVIDER is set. See README "Live workload identity test"
// for the one-time Vaultic setup (provider with the cluster's issuer and pasted JWKS, and a trust
// rule for system:serviceaccount:<namespace>:vaultic-reader).
//
// Environment:
//
//	VAULTIC_LIVE_WORKLOAD_PROVIDER   provider slug (required)
//	VAULTIC_LIVE_WORKLOAD_SERVER     Vaultic API base URL (default http://localhost:4000)
//	VAULTIC_LIVE_WORKLOAD_WORKSPACE  workspace slug (required)
//	VAULTIC_LIVE_WORKLOAD_PROJECT    project slug (required)
//	VAULTIC_LIVE_WORKLOAD_ENV        environment slug (required)
//	VAULTIC_LIVE_WORKLOAD_NAMESPACE  namespace to create the test objects in (default vaultic-live)
//
// The CRDs must be installed in the cluster (make install). The namespace is deleted afterwards.
func TestVaulticSecretReconciler_LiveWorkloadIdentity(t *testing.T) {
	provider := os.Getenv("VAULTIC_LIVE_WORKLOAD_PROVIDER")
	if provider == "" {
		t.Skip("VAULTIC_LIVE_WORKLOAD_PROVIDER not set, skipping live workload identity test")
	}
	required := map[string]string{}
	for _, k := range []string{"VAULTIC_LIVE_WORKLOAD_WORKSPACE", "VAULTIC_LIVE_WORKLOAD_PROJECT", "VAULTIC_LIVE_WORKLOAD_ENV"} {
		v := os.Getenv(k)
		if v == "" {
			t.Fatalf("%s must be set", k)
		}
		required[k] = v
	}
	serverURL := envOr("VAULTIC_LIVE_WORKLOAD_SERVER", "http://localhost:4000")
	namespace := envOr("VAULTIC_LIVE_WORKLOAD_NAMESPACE", "vaultic-live")

	cfg, err := ctrl.GetConfig()
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	scheme := newTestScheme(t)
	k8s, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("kubernetes client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	if err := k8s.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create namespace: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), ns) })

	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Namespace:   namespace,
		Name:        "vaultic-reader",
		Annotations: map[string]string{auth.AllowedAnnotation: auth.AllowedAnnotationValue},
	}}
	if err := k8s.Create(ctx, sa); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create ServiceAccount: %v", err)
	}

	vs := &vaulticv1.VaulticSecret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "live-workload"},
		Spec: vaulticv1.VaulticSecretSpec{
			ServerURL:   serverURL,
			Workspace:   required["VAULTIC_LIVE_WORKLOAD_WORKSPACE"],
			Project:     required["VAULTIC_LIVE_WORKLOAD_PROJECT"],
			Environment: required["VAULTIC_LIVE_WORKLOAD_ENV"],
			WorkloadIdentity: &vaulticv1.WorkloadIdentityAuth{
				Provider:           provider,
				ServiceAccountName: "vaultic-reader",
			},
			RefreshIntervalSeconds: 60,
		},
	}
	if err := k8s.Create(ctx, vs); err != nil {
		t.Fatalf("create VaulticSecret (are the CRDs installed? make install): %v", err)
	}

	httpClient := &http.Client{Timeout: 10 * time.Second}
	r := &VaulticSecretReconciler{
		Client:     k8s,
		Scheme:     scheme,
		HTTPClient: httpClient,
		Tokens: auth.NewResolver(auth.Options{
			Secrets:                k8s,
			ServiceAccounts:        k8s,
			TokenRequester:         auth.ClientTokenRequester{Client: k8s},
			HTTPClient:             httpClient,
			AllowInsecureServerURL: strings.HasPrefix(serverURL, "http://"),
		}),
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: "live-workload"}}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("live reconcile failed: %v", err)
	}

	var target corev1.Secret
	if err := k8s.Get(ctx, req.NamespacedName, &target); err != nil {
		t.Fatalf("target Secret not created: %v", err)
	}
	if len(target.Data) == 0 {
		t.Fatal("target Secret has no keys; seed the environment with at least one secret")
	}

	var updated vaulticv1.VaulticSecret
	if err := k8s.Get(ctx, req.NamespacedName, &updated); err != nil {
		t.Fatalf("get VaulticSecret: %v", err)
	}
	cond := findCondition(updated.Status.Conditions, "Ready")
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("expected Ready=True, got %+v", cond)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
