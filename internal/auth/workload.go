package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ServiceAccountTokenRequester mints a Kubernetes ServiceAccount token through the TokenRequest API.
type ServiceAccountTokenRequester interface {
	RequestToken(ctx context.Context, namespace, serviceAccount, audience string, expirationSeconds int64) (string, error)
}

// ClientTokenRequester calls serviceaccounts/<name>/token through a controller-runtime client.
type ClientTokenRequester struct {
	Client client.Client
}

// RequestToken implements ServiceAccountTokenRequester.
func (c ClientTokenRequester) RequestToken(ctx context.Context, namespace, serviceAccount, audience string, expirationSeconds int64) (string, error) {
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: serviceAccount}}
	exp := expirationSeconds
	tr := &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			Audiences:         []string{audience},
			ExpirationSeconds: &exp,
		},
	}
	if err := c.Client.SubResource("token").Create(ctx, sa, tr); err != nil {
		return "", err
	}
	if tr.Status.Token == "" {
		return "", errors.New("TokenRequest returned an empty token")
	}
	return tr.Status.Token, nil
}

// minRefreshMargin is the smallest time before expiry at which a cached Vaultic token is renewed.
const minRefreshMargin = 60 * time.Second

type cachedToken struct {
	token     string
	refreshAt time.Time
}

// WorkloadSource exchanges a ServiceAccount token for a short-lived Vaultic token and caches it.
// Neither token is ever logged.
type WorkloadSource struct {
	ServiceAccounts        client.Reader
	TokenRequester         ServiceAccountTokenRequester
	HTTPClient             *http.Client
	AllowInsecureServerURL bool

	now func() time.Time

	mu       sync.Mutex
	cache    map[string]cachedToken
	keyLocks map[string]*sync.Mutex
}

func cacheKey(req Request) string {
	w := req.Workload
	return strings.Join([]string{
		strings.TrimRight(req.ServerURL, "/"), req.Workspace, w.Provider,
		req.Namespace, w.ServiceAccountName, w.AudienceOrDefault(),
	}, "|")
}

// lockFor returns the per-key mutex, so parallel reconciles for the same identity do one exchange.
func (s *WorkloadSource) lockFor(key string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.keyLocks[key]
	if !ok {
		l = &sync.Mutex{}
		s.keyLocks[key] = l
	}
	return l
}

func (s *WorkloadSource) cached(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.cache[key]
	if !ok || !s.now().Before(c.refreshAt) {
		return "", false
	}
	return c.token, true
}

// Token implements TokenSource.
func (s *WorkloadSource) Token(ctx context.Context, req Request) (string, error) {
	if req.Workload == nil {
		return "", errors.New("workloadIdentity is not set")
	}
	if err := s.checkServerURL(req.ServerURL); err != nil {
		return "", &ExchangeError{Err: err}
	}

	key := cacheKey(req)
	if token, ok := s.cached(key); ok {
		tokenCacheHits.Inc()
		return token, nil
	}

	l := s.lockFor(key)
	l.Lock()
	defer l.Unlock()
	// Another reconcile may have exchanged while this one waited for the lock.
	if token, ok := s.cached(key); ok {
		tokenCacheHits.Inc()
		return token, nil
	}

	token, refreshAt, err := s.exchange(ctx, req)
	if err != nil {
		tokenExchanges.WithLabelValues("error").Inc()
		return "", err
	}
	tokenExchanges.WithLabelValues("success").Inc()

	s.mu.Lock()
	s.cache[key] = cachedToken{token: token, refreshAt: refreshAt}
	s.mu.Unlock()
	return token, nil
}

// Invalidate implements TokenSource.
func (s *WorkloadSource) Invalidate(req Request) {
	if req.Workload == nil {
		return
	}
	s.mu.Lock()
	delete(s.cache, cacheKey(req))
	s.mu.Unlock()
}

func (s *WorkloadSource) checkServerURL(serverURL string) error {
	u, err := url.Parse(serverURL)
	if err != nil {
		return fmt.Errorf("invalid serverURL %q: %w", serverURL, err)
	}
	if u.Scheme == "https" || (u.Scheme == "http" && s.AllowInsecureServerURL) {
		return nil
	}
	if u.Scheme == "http" {
		return fmt.Errorf("workloadIdentity requires an https:// serverURL (run the operator with --allow-insecure-server-url for local development)")
	}
	return fmt.Errorf("unsupported serverURL scheme %q", u.Scheme)
}

func (s *WorkloadSource) checkServiceAccount(ctx context.Context, namespace, name string) error {
	if s.ServiceAccounts == nil {
		return errors.New("no ServiceAccount reader configured")
	}
	sa := &corev1.ServiceAccount{}
	if err := s.ServiceAccounts.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, sa); err != nil {
		return fmt.Errorf("reading ServiceAccount %s/%s: %w", namespace, name, err)
	}
	if sa.Annotations[AllowedAnnotation] != AllowedAnnotationValue {
		return fmt.Errorf("ServiceAccount %s/%s is not annotated %s=%q", namespace, name, AllowedAnnotation, AllowedAnnotationValue)
	}
	return nil
}

type exchangeRequest struct {
	Provider  string `json:"provider"`
	Token     string `json:"token"`
	Workspace string `json:"workspace,omitempty"`
}

type exchangeResponse struct {
	Token            string `json:"token"`
	ExpiresAt        string `json:"expiresAt"`
	ExpiresInSeconds int64  `json:"expiresInSeconds"`
}

type errorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// exchange returns the Vaultic token and the time it should be refreshed.
func (s *WorkloadSource) exchange(ctx context.Context, req Request) (string, time.Time, error) {
	w := req.Workload

	if err := s.checkServiceAccount(ctx, req.Namespace, w.ServiceAccountName); err != nil {
		return "", time.Time{}, &TokenRequestError{Err: err}
	}
	if s.TokenRequester == nil {
		return "", time.Time{}, &TokenRequestError{Err: errors.New("no TokenRequest client configured")}
	}
	saToken, err := s.TokenRequester.RequestToken(ctx, req.Namespace, w.ServiceAccountName, w.AudienceOrDefault(), w.ExpirationSecondsOrDefault())
	if err != nil {
		return "", time.Time{}, &TokenRequestError{
			Err: fmt.Errorf("requesting token for ServiceAccount %s/%s: %w", req.Namespace, w.ServiceAccountName, err),
		}
	}

	body, err := json.Marshal(exchangeRequest{Provider: w.Provider, Token: saToken, Workspace: req.Workspace})
	if err != nil {
		return "", time.Time{}, &ExchangeError{Err: err}
	}
	endpoint := strings.TrimRight(req.ServerURL, "/") + "/auth/workload"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", time.Time{}, &ExchangeError{Err: err}
	}
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("x-vaultic-source", "api")

	res, err := s.HTTPClient.Do(httpReq)
	if err != nil {
		return "", time.Time{}, &ExchangeError{Err: fmt.Errorf("calling vaultic at %s: %w", req.ServerURL, err)}
	}
	defer res.Body.Close()
	resBody, err := io.ReadAll(res.Body)
	if err != nil {
		return "", time.Time{}, &ExchangeError{Err: err}
	}

	if res.StatusCode != http.StatusOK {
		var e errorResponse
		_ = json.Unmarshal(resBody, &e)
		msg := e.Error
		if msg == "" {
			msg = strings.TrimSpace(string(resBody))
		}
		return "", time.Time{}, &ExchangeError{StatusCode: res.StatusCode, Code: e.Code, Message: msg}
	}

	var out exchangeResponse
	if err := json.Unmarshal(resBody, &out); err != nil {
		return "", time.Time{}, &ExchangeError{Err: fmt.Errorf("decoding exchange response: %w", err)}
	}
	if out.Token == "" {
		return "", time.Time{}, &ExchangeError{Err: errors.New("exchange response has no token")}
	}

	return out.Token, s.refreshAt(out), nil
}

// refreshAt is expiresAt minus the larger of 60 s or 20% of the TTL. A missing or unparseable
// expiry yields "now", so the token is used once and not cached.
func (s *WorkloadSource) refreshAt(out exchangeResponse) time.Time {
	now := s.now()
	var expiresAt time.Time
	if out.ExpiresAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, out.ExpiresAt); err == nil {
			expiresAt = t
		}
	}
	if expiresAt.IsZero() && out.ExpiresInSeconds > 0 {
		expiresAt = now.Add(time.Duration(out.ExpiresInSeconds) * time.Second)
	}
	if expiresAt.IsZero() {
		return now
	}

	ttl := time.Duration(out.ExpiresInSeconds) * time.Second
	if ttl <= 0 {
		ttl = expiresAt.Sub(now)
	}
	margin := ttl / 5
	if margin < minRefreshMargin {
		margin = minRefreshMargin
	}
	return expiresAt.Add(-margin)
}
