package v1

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SecretKeyRef points at a single key inside an existing Kubernetes Secret, e.g. for the
// Vaultic service token — the token itself is never stored inline in the CR spec.
type SecretKeyRef struct {
	// Name of the Secret in the same namespace as the VaulticSecret.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Key within that Secret's data. Defaults to "token".
	// +kubebuilder:default=token
	Key string `json:"key,omitempty"`
}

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
	// +optional
	Audience string `json:"audience,omitempty"`

	// ExpirationSeconds for the Kubernetes token (Kubernetes minimum is 600).
	// +kubebuilder:default=600
	// +kubebuilder:validation:Minimum=600
	// +optional
	ExpirationSeconds int64 `json:"expirationSeconds,omitempty"`
}

// AudienceOrDefault returns Audience, defaulting to "vaultic".
func (w *WorkloadIdentityAuth) AudienceOrDefault() string {
	if w.Audience != "" {
		return w.Audience
	}
	return "vaultic"
}

// ExpirationSecondsOrDefault returns ExpirationSeconds, defaulting to 600 (the Kubernetes minimum).
func (w *WorkloadIdentityAuth) ExpirationSecondsOrDefault() int64 {
	if w.ExpirationSeconds >= 600 {
		return w.ExpirationSeconds
	}
	return 600
}

// KeyMapping copies one Vaultic key into the target Secret, optionally under another name.
type KeyMapping struct {
	// From is the Vaultic key name, e.g. "DOCKERCONFIGJSON". A name starting with "/" is a key in
	// a folder of the environment, e.g. "/db/HOST", whatever Path is.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	From string `json:"from"`
	// To is the key in the target Secret's data, e.g. ".dockerconfigjson". Defaults to From
	// without its folder.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	// +optional
	To string `json:"to,omitempty"`
}

// ToOrDefault returns To, falling back to From without its folder ("/db/HOST" gives "HOST").
func (k KeyMapping) ToOrDefault() string {
	if k.To != "" {
		return k.To
	}
	return k.From[strings.LastIndex(k.From, "/")+1:]
}

// Folder returns the folder of an absolute From ("/db" for "/db/HOST", "/" for "/HOST") and the
// bare key. ok is false when From is a bare key, which is looked up in the synced set instead.
func (k KeyMapping) Folder() (folder, key string, ok bool) {
	if !strings.HasPrefix(k.From, "/") {
		return "", k.From, false
	}
	i := strings.LastIndex(k.From, "/")
	if i == 0 {
		return "/", k.From[1:], true
	}
	return k.From[:i], k.From[i+1:], true
}

// VaulticSecretSpec describes which Vaultic environment to sync and where to materialize it.
// +kubebuilder:validation:XValidation:rule="has(self.tokenSecretRef) != has(self.workloadIdentity)",message="set exactly one of tokenSecretRef or workloadIdentity"
type VaulticSecretSpec struct {
	// ServerURL is the Vaultic API base URL, e.g. "https://vaultic.example.com".
	// +kubebuilder:validation:Pattern=`^https?://\S+$`
	ServerURL string `json:"serverURL"`

	// Workspace slug.
	// +kubebuilder:validation:MinLength=1
	Workspace string `json:"workspace"`
	// Project slug.
	// +kubebuilder:validation:MinLength=1
	Project string `json:"project"`
	// Environment slug.
	// +kubebuilder:validation:MinLength=1
	Environment string `json:"environment"`

	// Path is the folder of the environment to sync, e.g. "/db". Defaults to the root folder.
	// Secrets in other folders are not synced unless Recursive is set. Needs a Vaultic server
	// with folder support.
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:Pattern=`^/([^/\s]+(/[^/\s]+)*)?$`
	// +optional
	Path string `json:"path,omitempty"`

	// Recursive also syncs every folder below Path. The same key in two folders fails the sync
	// unless Flatten is "prefix".
	// +optional
	Recursive bool `json:"recursive,omitempty"`

	// Flatten "prefix" puts the folder in the key name: HOST in /db becomes DB__HOST.
	// +kubebuilder:validation:Enum=prefix
	// +optional
	Flatten string `json:"flatten,omitempty"`

	// TokenSecretRef points at the Kubernetes Secret holding a Vaultic service token
	// (read scope is sufficient) — never put the token directly in the spec.
	// Exactly one of TokenSecretRef or WorkloadIdentity must be set.
	// +optional
	TokenSecretRef *SecretKeyRef `json:"tokenSecretRef,omitempty"`

	// WorkloadIdentity exchanges a ServiceAccount token from this namespace for a short-lived
	// Vaultic token. Exactly one of TokenSecretRef or WorkloadIdentity must be set.
	// +optional
	WorkloadIdentity *WorkloadIdentityAuth `json:"workloadIdentity,omitempty"`

	// TargetSecretName is the name of the native v1.Secret this controller creates/updates
	// with the resolved key/value pairs. Defaults to the VaulticSecret's own name.
	TargetSecretName string `json:"targetSecretName,omitempty"`

	// TargetSecretType is the type of the target Secret. Defaults to "Opaque". With
	// "kubernetes.io/dockerconfigjson" the synced data must contain a ".dockerconfigjson" key
	// holding valid JSON (map a Vaultic key to it with Keys). Changing the type of an existing
	// target Secret deletes and recreates it, since Kubernetes does not allow changing a type.
	// +kubebuilder:validation:Enum=Opaque;kubernetes.io/dockerconfigjson
	// +kubebuilder:default=Opaque
	// +optional
	TargetSecretType corev1.SecretType `json:"targetSecretType,omitempty"`

	// Keys, when set, syncs only the listed Vaultic keys, each written under its "to" name.
	// When unset, every key of Path is synced under its own name.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.exists_one(b, (has(b.to) ? b.to : b.from) == (has(a.to) ? a.to : a.from)))",message="each target key (to, or from when to is unset) must be unique"
	// +listType=atomic
	// +optional
	Keys []KeyMapping `json:"keys,omitempty"`

	// RefreshIntervalSeconds controls how often the controller re-polls Vaultic and refreshes
	// the target Secret, even with no incoming Kubernetes events. Defaults to 60.
	// +kubebuilder:default=60
	// +kubebuilder:validation:Minimum=5
	RefreshIntervalSeconds int32 `json:"refreshIntervalSeconds,omitempty"`
}

// VaulticSecretStatus reports the outcome of the most recent sync.
type VaulticSecretStatus struct {
	// LastSyncTime is when the target Secret was last successfully refreshed.
	// +optional
	LastSyncTime *metav1.Time `json:"lastSyncTime,omitempty"`
	// SyncedKeyCount is how many keys were written into the target Secret at last sync.
	// +optional
	SyncedKeyCount int32 `json:"syncedKeyCount,omitempty"`
	// Conditions follow the standard Kubernetes condition convention; this controller sets a
	// single "Ready" condition.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Workspace",type=string,JSONPath=`.spec.workspace`
// +kubebuilder:printcolumn:name="Project",type=string,JSONPath=`.spec.project`
// +kubebuilder:printcolumn:name="Environment",type=string,JSONPath=`.spec.environment`
// +kubebuilder:printcolumn:name="Keys",type=integer,JSONPath=`.status.syncedKeyCount`
// +kubebuilder:printcolumn:name="Last Sync",type=date,JSONPath=`.status.lastSyncTime`

// VaulticSecret materializes a Vaultic environment's resolved secrets as a native Kubernetes
// Secret, refreshed on an interval.
type VaulticSecret struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   VaulticSecretSpec   `json:"spec,omitempty"`
	Status VaulticSecretStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VaulticSecretList contains a list of VaulticSecret.
type VaulticSecretList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VaulticSecret `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VaulticSecret{}, &VaulticSecretList{})
}

// TargetSecretNameOrDefault returns spec.TargetSecretName, falling back to the CR's own name.
func (v *VaulticSecret) TargetSecretNameOrDefault() string {
	if v.Spec.TargetSecretName != "" {
		return v.Spec.TargetSecretName
	}
	return v.Name
}

// TargetSecretTypeOrDefault returns spec.TargetSecretType, defaulting to Opaque.
func (v *VaulticSecret) TargetSecretTypeOrDefault() corev1.SecretType {
	if v.Spec.TargetSecretType != "" {
		return v.Spec.TargetSecretType
	}
	return corev1.SecretTypeOpaque
}

// RefreshIntervalSecondsOrDefault returns spec.RefreshIntervalSeconds, defaulting to 60 (minimum 5).
func (v *VaulticSecret) RefreshIntervalSecondsOrDefault() int32 {
	if v.Spec.RefreshIntervalSeconds >= 5 {
		return v.Spec.RefreshIntervalSeconds
	}
	if v.Spec.RefreshIntervalSeconds > 0 {
		return 5
	}
	return 60
}
