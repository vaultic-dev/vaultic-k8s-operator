// Package auth resolves the bearer token the operator sends to Vaultic for a CR: either a static
// service token read from a Secret, or a short-lived token obtained by exchanging a Kubernetes
// ServiceAccount token at Vaultic's POST /auth/workload endpoint.
package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	vaulticv1 "github.com/vaultic/k8s-operator/api/v1"
)

// Condition reasons for failures that happen before Vaultic's own API is called.
const (
	ReasonTokenRequestFailed     = "TokenRequestFailed"
	ReasonWorkloadExchangeFailed = "WorkloadExchangeFailed"
)

// AllowedAnnotation must be set to AllowedAnnotationValue on a ServiceAccount before the operator
// will request a token for it. It stops a CR from borrowing an unrelated ServiceAccount.
const (
	AllowedAnnotation      = "vaultic.dev/workload-identity"
	AllowedAnnotationValue = "allowed"
)

// TokenSource returns the bearer token for one CR's auth spec.
type TokenSource interface {
	// Token returns a bearer token for this CR's auth spec.
	Token(ctx context.Context, req Request) (string, error)
	// Invalidate drops a cached token after a 401 from Vaultic.
	Invalidate(req Request)
}

// Request describes which credential a CR uses. Exactly one of SecretRef or Workload is set.
type Request struct {
	Namespace string
	ServerURL string
	Workspace string
	SecretRef *vaulticv1.SecretKeyRef
	Workload  *vaulticv1.WorkloadIdentityAuth
}

// TokenRequestError means the Kubernetes ServiceAccount token could not be obtained
// (ServiceAccount missing, not opted in, or RBAC).
type TokenRequestError struct{ Err error }

func (e *TokenRequestError) Error() string { return e.Err.Error() }
func (e *TokenRequestError) Unwrap() error { return e.Err }

// ExchangeError means Vaultic refused or could not complete the workload token exchange.
// Code holds the server error code, for example "workload_no_matching_rule".
type ExchangeError struct {
	StatusCode int
	Code       string
	Message    string
	Err        error
}

func (e *ExchangeError) Error() string {
	switch {
	case e.Err != nil:
		return fmt.Sprintf("workload token exchange failed: %v", e.Err)
	case e.Code != "":
		return fmt.Sprintf("workload token exchange failed (HTTP %d, %s): %s", e.StatusCode, e.Code, e.Message)
	default:
		return fmt.Sprintf("workload token exchange failed (HTTP %d): %s", e.StatusCode, e.Message)
	}
}

func (e *ExchangeError) Unwrap() error { return e.Err }

// Reason maps an error from a TokenSource to a Ready condition reason, or returns fallback.
func Reason(err error, fallback string) string {
	var tr *TokenRequestError
	if errors.As(err, &tr) {
		return ReasonTokenRequestFailed
	}
	var ex *ExchangeError
	if errors.As(err, &ex) {
		return ReasonWorkloadExchangeFailed
	}
	return fallback
}

// Resolver is the TokenSource shared by all controllers. It dispatches to the static or
// workload source depending on the Request.
type Resolver struct {
	static   *StaticSource
	workload *WorkloadSource
}

// Options configures a Resolver.
type Options struct {
	// Secrets reads the Secrets named by tokenSecretRef.
	Secrets client.Reader
	// ServiceAccounts reads ServiceAccounts to check the opt-in annotation. Use an uncached
	// reader (manager.GetAPIReader()) so the operator only needs "get" on ServiceAccounts.
	ServiceAccounts client.Reader
	// TokenRequester calls the Kubernetes TokenRequest API.
	TokenRequester ServiceAccountTokenRequester
	// HTTPClient calls Vaultic. Defaults to http.DefaultClient.
	HTTPClient *http.Client
	// AllowInsecureServerURL permits http:// server URLs with workload identity (local dev only).
	AllowInsecureServerURL bool
	// Now is the clock, for tests. Defaults to time.Now.
	Now func() time.Time
}

// NewResolver builds a Resolver from opts.
func NewResolver(opts Options) *Resolver {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Resolver{
		static: &StaticSource{Reader: opts.Secrets},
		workload: &WorkloadSource{
			ServiceAccounts:        opts.ServiceAccounts,
			TokenRequester:         opts.TokenRequester,
			HTTPClient:             httpClient,
			AllowInsecureServerURL: opts.AllowInsecureServerURL,
			now:                    now,
			cache:                  map[string]cachedToken{},
			keyLocks:               map[string]*sync.Mutex{},
		},
	}
}

// Token implements TokenSource.
func (r *Resolver) Token(ctx context.Context, req Request) (string, error) {
	switch {
	case req.Workload != nil && req.SecretRef != nil:
		return "", errors.New("set exactly one of tokenSecretRef or workloadIdentity")
	case req.Workload != nil:
		return r.workload.Token(ctx, req)
	case req.SecretRef != nil:
		return r.static.Token(ctx, req)
	default:
		return "", errors.New("no authentication configured: set tokenSecretRef or workloadIdentity")
	}
}

// Invalidate implements TokenSource.
func (r *Resolver) Invalidate(req Request) {
	if req.Workload != nil {
		r.workload.Invalidate(req)
	}
}
