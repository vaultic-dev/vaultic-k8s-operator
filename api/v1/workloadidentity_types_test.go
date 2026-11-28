package v1

import "testing"

func TestWorkloadIdentityAuth_AudienceOrDefault(t *testing.T) {
	if got := (&WorkloadIdentityAuth{}).AudienceOrDefault(); got != "vaultic" {
		t.Fatalf("expected default %q, got %q", "vaultic", got)
	}
	if got := (&WorkloadIdentityAuth{Audience: "custom"}).AudienceOrDefault(); got != "custom" {
		t.Fatalf("expected %q, got %q", "custom", got)
	}
}

func TestWorkloadIdentityAuth_ExpirationSecondsOrDefault(t *testing.T) {
	tests := []struct {
		name     string
		in       int64
		expected int64
	}{
		{name: "default 600 when unset", in: 0, expected: 600},
		{name: "clamped to 600 when below minimum", in: 120, expected: 600},
		{name: "keeps 600", in: 600, expected: 600},
		{name: "keeps larger value", in: 3600, expected: 3600},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := (&WorkloadIdentityAuth{ExpirationSeconds: tc.in}).ExpirationSecondsOrDefault()
			if got != tc.expected {
				t.Fatalf("expected %d, got %d", tc.expected, got)
			}
		})
	}
}
