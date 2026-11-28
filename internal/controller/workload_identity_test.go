package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vaulticv1 "github.com/vaultic/k8s-operator/api/v1"
	"github.com/vaultic/k8s-operator/internal/auth"
)

type stubTokenRequester struct{ calls atomic.Int32 }

func (s *stubTokenRequester) RequestToken(_ context.Context, namespace, serviceAccount, audience string, _ int64) (string, error) {
	s.calls.Add(1)
	return fmt.Sprintf("k8s:%s:%s:%s", namespace, serviceAccount, audience), nil
}

// workloadVaultic is a fake Vaultic serving /auth/workload plus one data endpoint. Exchanged
// tokens are "vaultic-<n>". rejectFirst makes the data endpoint 401 the first exchanged token.
type workloadVaultic struct {
	*httptest.Server
	exchanges   atomic.Int32
	dataCalls   atomic.Int32
	rejectFirst bool
}

func newWorkloadVaultic(t *testing.T, dataPath string, data any) *workloadVaultic {
	t.Helper()
	wv := &workloadVaultic{}
	wv.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/workload":
			var body struct{ Provider, Token, Workspace string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Provider != "home-k3s" || body.Workspace != "acme" || body.Token != "k8s:default:vaultic-reader:vaultic" {
				t.Errorf("unexpected exchange body %+v", body)
			}
			n := wv.exchanges.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":            fmt.Sprintf("vaultic-%d", n),
				"expiresAt":        time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339),
				"expiresInSeconds": 900,
				"workspaceSlug":    "acme",
				"rule":             map[string]any{"id": "r", "name": "r", "access": "read"},
				"claims":           map[string]string{},
			})
		case dataPath:
			wv.dataCalls.Add(1)
			if wv.rejectFirst && r.Header.Get("authorization") == "Bearer vaultic-1" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "token expired"})
				return
			}
			if r.Header.Get("authorization") == "" {
				t.Errorf("missing authorization header")
			}
			_ = json.NewEncoder(w).Encode(data)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(wv.Close)
	return wv
}

func readerSA(annotated bool) *corev1.ServiceAccount {
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "vaultic-reader"}}
	if annotated {
		sa.Annotations = map[string]string{auth.AllowedAnnotation: auth.AllowedAnnotationValue}
	}
	return sa
}

func workloadResolver(c client.Client, httpClient *http.Client, req auth.ServiceAccountTokenRequester) *auth.Resolver {
	return auth.NewResolver(auth.Options{
		Secrets:                c,
		ServiceAccounts:        c,
		TokenRequester:         req,
		HTTPClient:             httpClient,
		AllowInsecureServerURL: true, // httptest serves http://
	})
}

func workloadSecretCR(serverURL string) *vaulticv1.VaulticSecret {
	return &vaulticv1.VaulticSecret{
		ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: "default", Generation: 1},
		Spec: vaulticv1.VaulticSecretSpec{
			ServerURL:   serverURL,
			Workspace:   "acme",
			Project:     "demo",
			Environment: "production",
			WorkloadIdentity: &vaulticv1.WorkloadIdentityAuth{
				Provider:           "home-k3s",
				ServiceAccountName: "vaultic-reader",
			},
			RefreshIntervalSeconds: 60,
		},
	}
}

const secretExportPath = "/workspaces/acme/projects/demo/environments/production/export"

func TestVaulticSecretReconciler_WorkloadIdentity_Success(t *testing.T) {
	wv := newWorkloadVaultic(t, secretExportPath, map[string]string{"API_KEY": "v"})
	scheme := newTestScheme(t)
	vs := workloadSecretCR(wv.URL)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vaulticv1.VaulticSecret{}).
		WithObjects(vs, readerSA(true)).Build()
	requester := &stubTokenRequester{}
	r := &VaulticSecretReconciler{Client: c, Scheme: scheme, HTTPClient: wv.Client(), Tokens: workloadResolver(c, wv.Client(), requester)}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "backend"}}
	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}

	var target corev1.Secret
	if err := c.Get(ctx, req.NamespacedName, &target); err != nil {
		t.Fatalf("target Secret: %v", err)
	}
	if string(target.Data["API_KEY"]) != "v" {
		t.Fatalf("unexpected data %v", target.Data)
	}
	if wv.exchanges.Load() != 1 || requester.calls.Load() != 1 {
		t.Fatalf("expected the token to be cached across reconciles; exchanges=%d tokenRequests=%d",
			wv.exchanges.Load(), requester.calls.Load())
	}
}

func TestVaulticSecretReconciler_WorkloadIdentity_RetriesOnceOn401(t *testing.T) {
	wv := newWorkloadVaultic(t, secretExportPath, map[string]string{"API_KEY": "v"})
	wv.rejectFirst = true
	scheme := newTestScheme(t)
	vs := workloadSecretCR(wv.URL)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vaulticv1.VaulticSecret{}).
		WithObjects(vs, readerSA(true)).Build()
	r := &VaulticSecretReconciler{Client: c, Scheme: scheme, HTTPClient: wv.Client(), Tokens: workloadResolver(c, wv.Client(), &stubTokenRequester{})}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "backend"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if wv.exchanges.Load() != 2 || wv.dataCalls.Load() != 2 {
		t.Fatalf("expected one retry with a fresh token; exchanges=%d dataCalls=%d", wv.exchanges.Load(), wv.dataCalls.Load())
	}
}

func TestVaulticSecretReconciler_WorkloadIdentity_UnannotatedServiceAccount(t *testing.T) {
	wv := newWorkloadVaultic(t, secretExportPath, map[string]string{})
	scheme := newTestScheme(t)
	vs := workloadSecretCR(wv.URL)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vaulticv1.VaulticSecret{}).
		WithObjects(vs, readerSA(false)).Build()
	r := &VaulticSecretReconciler{Client: c, Scheme: scheme, HTTPClient: wv.Client(), Tokens: workloadResolver(c, wv.Client(), &stubTokenRequester{})}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "backend"}}
	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Fatal("expected an error")
	}
	var updated vaulticv1.VaulticSecret
	_ = c.Get(ctx, req.NamespacedName, &updated)
	cond := findCondition(updated.Status.Conditions, "Ready")
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != auth.ReasonTokenRequestFailed {
		t.Fatalf("expected TokenRequestFailed, got %+v", cond)
	}
	if wv.exchanges.Load() != 0 {
		t.Fatal("no exchange expected")
	}
}

func TestVaulticSecretReconciler_WorkloadIdentity_ExchangeFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "no rule", "code": "workload_no_matching_rule"})
	}))
	defer server.Close()
	scheme := newTestScheme(t)
	vs := workloadSecretCR(server.URL)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vaulticv1.VaulticSecret{}).
		WithObjects(vs, readerSA(true)).Build()
	r := &VaulticSecretReconciler{Client: c, Scheme: scheme, HTTPClient: server.Client(), Tokens: workloadResolver(c, server.Client(), &stubTokenRequester{})}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "backend"}}
	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Fatal("expected an error")
	}
	var updated vaulticv1.VaulticSecret
	_ = c.Get(ctx, req.NamespacedName, &updated)
	cond := findCondition(updated.Status.Conditions, "Ready")
	if cond == nil || cond.Reason != auth.ReasonWorkloadExchangeFailed {
		t.Fatalf("expected WorkloadExchangeFailed, got %+v", cond)
	}
	if !strings.Contains(cond.Message, "workload_no_matching_rule") {
		t.Fatalf("expected server error code in message, got %q", cond.Message)
	}
}

func TestVaulticCertificateReconciler_WorkloadIdentity_Success(t *testing.T) {
	path := "/workspaces/acme/certificate-manager/applications/backend/certificates/api.internal/fetch"
	wv := newWorkloadVaultic(t, path, map[string]any{
		"commonName": "api.internal", "version": 2,
		"certificatePem": "CERT", "chainPem": "CHAIN", "privateKeyPem": "KEY",
	})
	scheme := newTestScheme(t)
	vc := &vaulticv1.VaulticCertificate{
		ObjectMeta: metav1.ObjectMeta{Name: "backend-tls", Namespace: "default"},
		Spec: vaulticv1.VaulticCertificateSpec{
			ServerURL:   wv.URL,
			Workspace:   "acme",
			Application: "backend",
			CommonName:  "api.internal",
			WorkloadIdentity: &vaulticv1.WorkloadIdentityAuth{
				Provider:           "home-k3s",
				ServiceAccountName: "vaultic-reader",
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vaulticv1.VaulticCertificate{}).
		WithObjects(vc, readerSA(true)).Build()
	r := &VaulticCertificateReconciler{Client: c, Scheme: scheme, HTTPClient: wv.Client(), Tokens: workloadResolver(c, wv.Client(), &stubTokenRequester{})}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "backend-tls"}}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var target corev1.Secret
	if err := c.Get(ctx, req.NamespacedName, &target); err != nil {
		t.Fatalf("target Secret: %v", err)
	}
	if string(target.Data[corev1.TLSPrivateKeyKey]) != "KEY" {
		t.Fatalf("unexpected key data %q", target.Data[corev1.TLSPrivateKeyKey])
	}
}

func TestVaulticSecretReconciler_StaticToken_401RetriesOnce(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid service token"})
	}))
	defer server.Close()
	scheme := newTestScheme(t)
	tokenSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "vaultic-token", Namespace: "default"},
		Data:       map[string][]byte{"token": []byte("bad")},
	}
	vs := &vaulticv1.VaulticSecret{
		ObjectMeta: metav1.ObjectMeta{Name: "static", Namespace: "default"},
		Spec: vaulticv1.VaulticSecretSpec{
			ServerURL: server.URL, Workspace: "acme", Project: "p", Environment: "e",
			TokenSecretRef: &vaulticv1.SecretKeyRef{Name: "vaultic-token"},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&vaulticv1.VaulticSecret{}).
		WithObjects(tokenSecret, vs).Build()
	r := &VaulticSecretReconciler{Client: c, Scheme: scheme, HTTPClient: server.Client()}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "static"}}); err == nil {
		t.Fatal("expected an error")
	}
	if calls.Load() != 2 {
		t.Fatalf("expected exactly one retry after 401, got %d calls", calls.Load())
	}
}
