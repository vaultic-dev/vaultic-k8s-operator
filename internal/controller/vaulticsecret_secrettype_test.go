package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	vaulticv1 "github.com/vaultic/k8s-operator/api/v1"
)

const testDockerConfigJSON = `{"auths":{"ghcr.io":{"auth":"dXNlcjp0b2tlbg=="}}}`

// secretTypeFixture runs one reconcile of a VaulticSecret named "app" in "default" against a fake
// Vaultic server returning values, with extra objects preloaded into the fake client.
type secretTypeFixture struct {
	t      *testing.T
	client client.Client
	vs     *vaulticv1.VaulticSecret
	res    ctrl.Result
	err    error
}

func runSecretTypeReconcile(t *testing.T, values map[string]string, spec func(*vaulticv1.VaulticSecretSpec), extra ...func(*vaulticv1.VaulticSecret) client.Object) *secretTypeFixture {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(values)
	}))
	t.Cleanup(server.Close)

	scheme := newTestScheme(t)
	vs := &vaulticv1.VaulticSecret{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default", UID: "vs-uid", Generation: 1},
		Spec: vaulticv1.VaulticSecretSpec{
			ServerURL:              server.URL,
			Workspace:              "acme",
			Project:                "platform",
			Environment:            "ghcr",
			TokenSecretRef:         &vaulticv1.SecretKeyRef{Name: "vaultic-token", Key: "token"},
			RefreshIntervalSeconds: 60,
		},
	}
	spec(&vs.Spec)

	objs := []client.Object{
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "vaultic-token", Namespace: "default"},
			Data:       map[string][]byte{"token": []byte("mock-token")},
		},
		vs,
	}
	for _, e := range extra {
		objs = append(objs, e(vs))
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&vaulticv1.VaulticSecret{}).
		WithObjects(objs...).
		Build()
	r := &VaulticSecretReconciler{Client: c, Scheme: scheme, HTTPClient: server.Client()}

	f := &secretTypeFixture{t: t, client: c, vs: vs}
	f.res, f.err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "app"}})
	return f
}

func (f *secretTypeFixture) target(name string) *corev1.Secret {
	f.t.Helper()
	var s corev1.Secret
	if err := f.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &s); err != nil {
		f.t.Fatalf("failed to get Secret %q: %v", name, err)
	}
	return &s
}

func (f *secretTypeFixture) ready() (*metav1.Condition, int32) {
	f.t.Helper()
	var vs vaulticv1.VaulticSecret
	if err := f.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "app"}, &vs); err != nil {
		f.t.Fatalf("failed to get VaulticSecret: %v", err)
	}
	cond := findCondition(vs.Status.Conditions, "Ready")
	if cond == nil {
		f.t.Fatal("expected Ready condition")
	}
	return cond, vs.Status.SyncedKeyCount
}

// expectNotReady checks a data/spec problem: Ready=False with reason, no error (so no backoff
// retries) and a requeue at the refresh interval to pick up a fix on the Vaultic side.
func (f *secretTypeFixture) expectNotReady(reason string) *metav1.Condition {
	f.t.Helper()
	if f.err != nil {
		f.t.Fatalf("expected no error, got %v", f.err)
	}
	if f.res.RequeueAfter != 60*time.Second {
		f.t.Errorf("expected RequeueAfter 60s, got %v", f.res.RequeueAfter)
	}
	cond, _ := f.ready()
	if cond.Status != metav1.ConditionFalse || cond.Reason != reason {
		f.t.Errorf("expected Ready=False reason %s, got %s %s (%s)", reason, cond.Status, cond.Reason, cond.Message)
	}
	return cond
}

func TestVaulticSecretReconciler_DockerConfigJSON(t *testing.T) {
	f := runSecretTypeReconcile(t,
		map[string]string{"DOCKERCONFIGJSON": testDockerConfigJSON, "OTHER": "not-synced"},
		func(s *vaulticv1.VaulticSecretSpec) {
			s.TargetSecretName = "ghcr-pull"
			s.TargetSecretType = corev1.SecretTypeDockerConfigJson
			s.Keys = []vaulticv1.KeyMapping{{From: "DOCKERCONFIGJSON", To: ".dockerconfigjson"}}
		})
	if f.err != nil {
		t.Fatalf("unexpected error: %v", f.err)
	}

	s := f.target("ghcr-pull")
	if s.Type != corev1.SecretTypeDockerConfigJson {
		t.Errorf("expected type %s, got %q", corev1.SecretTypeDockerConfigJson, s.Type)
	}
	if len(s.Data) != 1 || string(s.Data[".dockerconfigjson"]) != testDockerConfigJSON {
		t.Errorf("expected only .dockerconfigjson, got %v", s.Data)
	}
	if !metav1.IsControlledBy(s, f.vs) {
		t.Error("expected the Secret to be controlled by the VaulticSecret")
	}
	cond, count := f.ready()
	if cond.Status != metav1.ConditionTrue || cond.Reason != "Synced" {
		t.Errorf("expected Ready=True Synced, got %s %s", cond.Status, cond.Reason)
	}
	if count != 1 {
		t.Errorf("expected SyncedKeyCount 1, got %d", count)
	}
}

func TestVaulticSecretReconciler_KeysMappingOpaque(t *testing.T) {
	f := runSecretTypeReconcile(t,
		map[string]string{"DATABASE_URL": "postgres://db", "API_KEY": "k", "UNLISTED": "x"},
		func(s *vaulticv1.VaulticSecretSpec) {
			s.Keys = []vaulticv1.KeyMapping{
				{From: "DATABASE_URL"},             // to defaults to from
				{From: "API_KEY", To: "api-key"},   // renamed
				{From: "API_KEY", To: "API_KEY_2"}, // same Vaultic key twice
			}
		})
	if f.err != nil {
		t.Fatalf("unexpected error: %v", f.err)
	}

	s := f.target("app")
	if s.Type != corev1.SecretTypeOpaque {
		t.Errorf("expected type Opaque, got %q", s.Type)
	}
	want := map[string]string{"DATABASE_URL": "postgres://db", "api-key": "k", "API_KEY_2": "k"}
	if len(s.Data) != len(want) {
		t.Errorf("expected %d keys, got %v", len(want), s.Data)
	}
	for k, v := range want {
		if string(s.Data[k]) != v {
			t.Errorf("key %s: expected %q, got %q", k, v, string(s.Data[k]))
		}
	}
	if _, count := f.ready(); count != 3 {
		t.Errorf("expected SyncedKeyCount 3, got %d", count)
	}
}

func TestVaulticSecretReconciler_KeysMappingMissingKey(t *testing.T) {
	// An existing synced Secret must be left untouched when the mapping cannot be satisfied.
	f := runSecretTypeReconcile(t,
		map[string]string{"PRESENT": "v"},
		func(s *vaulticv1.VaulticSecretSpec) {
			s.Keys = []vaulticv1.KeyMapping{{From: "PRESENT"}, {From: "ABSENT"}}
		},
		func(vs *vaulticv1.VaulticSecret) client.Object {
			return ownedSecret(t, vs, corev1.SecretTypeOpaque, map[string][]byte{"PRESENT": []byte("old")})
		})
	cond := f.expectNotReady("KeyNotFound")
	if want := "key(s) ABSENT listed in spec.keys not found in Vaultic environment platform/ghcr"; cond.Message != want {
		t.Errorf("message: expected %q, got %q", want, cond.Message)
	}
	if s := f.target("app"); string(s.Data["PRESENT"]) != "old" {
		t.Errorf("expected target Secret untouched, got %v", s.Data)
	}
}

func TestVaulticSecretReconciler_DuplicateTargetKey(t *testing.T) {
	f := runSecretTypeReconcile(t,
		map[string]string{"A": "1", "B": "2"},
		func(s *vaulticv1.VaulticSecretSpec) {
			s.Keys = []vaulticv1.KeyMapping{{From: "A", To: "X"}, {From: "B", To: "X"}}
		})
	f.expectNotReady("InvalidKeyMapping")
}

func TestVaulticSecretReconciler_DockerConfigJSONMissingKey(t *testing.T) {
	// Without a mapping, env-style Vaultic keys never produce ".dockerconfigjson".
	f := runSecretTypeReconcile(t,
		map[string]string{"DOCKERCONFIGJSON": testDockerConfigJSON},
		func(s *vaulticv1.VaulticSecretSpec) {
			s.TargetSecretType = corev1.SecretTypeDockerConfigJson
		})
	f.expectNotReady("MissingDockerConfigJSON")
	var s corev1.Secret
	if err := f.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "app"}, &s); err == nil {
		t.Error("expected no target Secret to be created")
	}
}

func TestVaulticSecretReconciler_DockerConfigJSONInvalidJSON(t *testing.T) {
	f := runSecretTypeReconcile(t,
		map[string]string{"DOCKERCONFIGJSON": "not json"},
		func(s *vaulticv1.VaulticSecretSpec) {
			s.TargetSecretType = corev1.SecretTypeDockerConfigJson
			s.Keys = []vaulticv1.KeyMapping{{From: "DOCKERCONFIGJSON", To: ".dockerconfigjson"}}
		})
	cond := f.expectNotReady("InvalidDockerConfigJSON")
	if cond.Message == "" || strings.Contains(cond.Message, "not json") {
		t.Errorf("message must explain the problem without echoing the secret value, got %q", cond.Message)
	}
}

func TestVaulticSecretReconciler_TypeChangeRecreatesOwnedSecret(t *testing.T) {
	f := runSecretTypeReconcile(t,
		map[string]string{"DOCKERCONFIGJSON": testDockerConfigJSON},
		func(s *vaulticv1.VaulticSecretSpec) {
			s.TargetSecretType = corev1.SecretTypeDockerConfigJson
			s.Keys = []vaulticv1.KeyMapping{{From: "DOCKERCONFIGJSON", To: ".dockerconfigjson"}}
		},
		func(vs *vaulticv1.VaulticSecret) client.Object {
			s := ownedSecret(t, vs, corev1.SecretTypeOpaque, map[string][]byte{"DOCKERCONFIGJSON": []byte(testDockerConfigJSON)})
			s.UID = "old-secret-uid"
			return s
		})
	if f.err != nil {
		t.Fatalf("unexpected error: %v", f.err)
	}

	s := f.target("app")
	if s.Type != corev1.SecretTypeDockerConfigJson {
		t.Errorf("expected recreated Secret with type %s, got %q", corev1.SecretTypeDockerConfigJson, s.Type)
	}
	if s.UID == "old-secret-uid" {
		t.Error("expected a new Secret, got the old one")
	}
	if len(s.Data) != 1 || string(s.Data[".dockerconfigjson"]) != testDockerConfigJSON {
		t.Errorf("expected only .dockerconfigjson, got %v", s.Data)
	}
	if !metav1.IsControlledBy(s, f.vs) {
		t.Error("expected the recreated Secret to be controlled by the VaulticSecret")
	}
	if cond, _ := f.ready(); cond.Status != metav1.ConditionTrue {
		t.Errorf("expected Ready=True, got %s %s", cond.Status, cond.Reason)
	}
}

func TestVaulticSecretReconciler_TypeChangeBackToOpaque(t *testing.T) {
	f := runSecretTypeReconcile(t,
		map[string]string{"K": "V"},
		func(s *vaulticv1.VaulticSecretSpec) {},
		func(vs *vaulticv1.VaulticSecret) client.Object {
			return ownedSecret(t, vs, corev1.SecretTypeDockerConfigJson, map[string][]byte{".dockerconfigjson": []byte(testDockerConfigJSON)})
		})
	if f.err != nil {
		t.Fatalf("unexpected error: %v", f.err)
	}
	s := f.target("app")
	if s.Type != corev1.SecretTypeOpaque || len(s.Data) != 1 || string(s.Data["K"]) != "V" {
		t.Errorf("expected Opaque Secret with K=V, got %q %v", s.Type, s.Data)
	}
}

func TestVaulticSecretReconciler_TypeChangeUnownedSecretNotDeleted(t *testing.T) {
	f := runSecretTypeReconcile(t,
		map[string]string{"DOCKERCONFIGJSON": testDockerConfigJSON},
		func(s *vaulticv1.VaulticSecretSpec) {
			s.TargetSecretType = corev1.SecretTypeDockerConfigJson
			s.Keys = []vaulticv1.KeyMapping{{From: "DOCKERCONFIGJSON", To: ".dockerconfigjson"}}
		},
		func(vs *vaulticv1.VaulticSecret) client.Object {
			return &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default", UID: "foreign-uid"},
				Type:       corev1.SecretTypeOpaque,
				Data:       map[string][]byte{"SOMEONE_ELSES": []byte("data")},
			}
		})
	if f.err == nil {
		t.Fatal("expected an error")
	}
	cond, _ := f.ready()
	if cond.Status != metav1.ConditionFalse || cond.Reason != "SecretTypeMismatch" {
		t.Errorf("expected Ready=False SecretTypeMismatch, got %s %s (%s)", cond.Status, cond.Reason, cond.Message)
	}
	s := f.target("app")
	if s.UID != "foreign-uid" || s.Type != corev1.SecretTypeOpaque || string(s.Data["SOMEONE_ELSES"]) != "data" {
		t.Errorf("expected the unowned Secret untouched, got %q %q %v", s.UID, s.Type, s.Data)
	}
}

func ownedSecret(t *testing.T, vs *vaulticv1.VaulticSecret, typ corev1.SecretType, data map[string][]byte) *corev1.Secret {
	t.Helper()
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: vs.TargetSecretNameOrDefault(), Namespace: vs.Namespace},
		Type:       typ,
		Data:       data,
	}
	if err := controllerutil.SetControllerReference(vs, s, newTestScheme(t)); err != nil {
		t.Fatalf("SetControllerReference: %v", err)
	}
	return s
}
