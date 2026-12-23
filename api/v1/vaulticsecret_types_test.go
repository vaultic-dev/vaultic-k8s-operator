package v1

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestVaulticSecret_TargetSecretNameOrDefault(t *testing.T) {
	tests := []struct {
		name     string
		vs       VaulticSecret
		expected string
	}{
		{
			name: "uses TargetSecretName when specified",
			vs: VaulticSecret{
				ObjectMeta: metav1.ObjectMeta{Name: "my-cr-name"},
				Spec:       VaulticSecretSpec{TargetSecretName: "custom-secret-name"},
			},
			expected: "custom-secret-name",
		},
		{
			name: "falls back to CR name when TargetSecretName is empty",
			vs: VaulticSecret{
				ObjectMeta: metav1.ObjectMeta{Name: "my-cr-name"},
				Spec:       VaulticSecretSpec{TargetSecretName: ""},
			},
			expected: "my-cr-name",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.vs.TargetSecretNameOrDefault()
			if got != tc.expected {
				t.Fatalf("expected %q, got %q", tc.expected, got)
			}
		})
	}
}

func TestVaulticSecret_RefreshIntervalSecondsOrDefault(t *testing.T) {
	tests := []struct {
		name     string
		interval int32
		expected int32
	}{
		{
			name:     "default 60 when unset (0)",
			interval: 0,
			expected: 60,
		},
		{
			name:     "default 60 when negative",
			interval: -10,
			expected: 60,
		},
		{
			name:     "clamped to minimum 5 when 1",
			interval: 1,
			expected: 5,
		},
		{
			name:     "clamped to minimum 5 when 4",
			interval: 4,
			expected: 5,
		},
		{
			name:     "exact value when 5",
			interval: 5,
			expected: 5,
		},
		{
			name:     "custom value when 120",
			interval: 120,
			expected: 120,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vs := VaulticSecret{
				Spec: VaulticSecretSpec{RefreshIntervalSeconds: tc.interval},
			}
			got := vs.RefreshIntervalSecondsOrDefault()
			if got != tc.expected {
				t.Fatalf("expected %d, got %d", tc.expected, got)
			}
		})
	}
}

func TestVaulticSecret_TargetSecretTypeOrDefault(t *testing.T) {
	if got := (&VaulticSecret{}).TargetSecretTypeOrDefault(); got != corev1.SecretTypeOpaque {
		t.Fatalf("expected Opaque when unset, got %q", got)
	}
	vs := VaulticSecret{Spec: VaulticSecretSpec{TargetSecretType: corev1.SecretTypeDockerConfigJson}}
	if got := vs.TargetSecretTypeOrDefault(); got != corev1.SecretTypeDockerConfigJson {
		t.Fatalf("expected %s, got %q", corev1.SecretTypeDockerConfigJson, got)
	}
}

func TestKeyMapping_ToOrDefault(t *testing.T) {
	if got := (KeyMapping{From: "API_KEY"}).ToOrDefault(); got != "API_KEY" {
		t.Fatalf("expected From when To is unset, got %q", got)
	}
	if got := (KeyMapping{From: "DOCKERCONFIGJSON", To: ".dockerconfigjson"}).ToOrDefault(); got != ".dockerconfigjson" {
		t.Fatalf("expected To, got %q", got)
	}
	if got := (KeyMapping{From: "/db/HOST"}).ToOrDefault(); got != "HOST" {
		t.Fatalf("expected the key without its folder, got %q", got)
	}
}

func TestKeyMapping_Folder(t *testing.T) {
	tests := []struct {
		from, folder, key string
		absolute          bool
	}{
		{"HOST", "", "HOST", false},
		{"/HOST", "/", "HOST", true},
		{"/db/HOST", "/db", "HOST", true},
		{"/services/billing/HOST", "/services/billing", "HOST", true},
	}
	for _, tc := range tests {
		folder, key, absolute := KeyMapping{From: tc.from}.Folder()
		if folder != tc.folder || key != tc.key || absolute != tc.absolute {
			t.Errorf("%s: got (%q, %q, %v)", tc.from, folder, key, absolute)
		}
	}
}
