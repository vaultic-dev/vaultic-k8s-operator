package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vaultic/k8s-operator/internal/auth"
)

// httpStatusError is a non-200 response from Vaultic's API.
type httpStatusError struct {
	StatusCode int
	Message    string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("vaultic returned HTTP %d: %s", e.StatusCode, e.Message)
}

// getVaultic performs an authenticated GET against Vaultic and returns the 200 response body.
func getVaultic(ctx context.Context, httpClient *http.Client, serverURL, url, token string) ([]byte, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("authorization", "Bearer "+token)
	httpReq.Header.Set("x-vaultic-source", "api")

	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	res, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("calling vaultic at %s: %w", serverURL, err)
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		var errBody struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &errBody)
		msg := errBody.Error
		if msg == "" {
			msg = string(body)
		}
		return nil, &httpStatusError{StatusCode: res.StatusCode, Message: msg}
	}
	return body, nil
}

// withTokenRetry calls fn with a token from ts. On HTTP 401 it invalidates the cached token,
// fetches a fresh one and retries exactly once.
func withTokenRetry[T any](ctx context.Context, ts auth.TokenSource, req auth.Request, fn func(token string) (T, error)) (T, error) {
	var zero T
	token, err := ts.Token(ctx, req)
	if err != nil {
		return zero, err
	}
	out, err := fn(token)
	var statusErr *httpStatusError
	if err == nil || !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusUnauthorized {
		return out, err
	}

	ts.Invalidate(req)
	token, err = ts.Token(ctx, req)
	if err != nil {
		return zero, err
	}
	return fn(token)
}

// lazyTokens builds a default Resolver from the reconciler's own client when none was injected
// (unit tests construct reconcilers without one). cmd/main.go always injects a shared Resolver.
type lazyTokens struct {
	once     sync.Once
	resolver auth.TokenSource
}

func (l *lazyTokens) get(injected auth.TokenSource, c client.Client, httpClient *http.Client) auth.TokenSource {
	if injected != nil {
		return injected
	}
	l.once.Do(func() {
		l.resolver = auth.NewResolver(auth.Options{
			Secrets:         c,
			ServiceAccounts: c,
			TokenRequester:  auth.ClientTokenRequester{Client: c},
			HTTPClient:      httpClient,
		})
	})
	return l.resolver
}
