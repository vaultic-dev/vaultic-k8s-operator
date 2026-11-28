package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// StaticSource reads a Vaultic service token from a Secret in the CR's namespace.
type StaticSource struct {
	Reader client.Reader
}

// Token implements TokenSource.
func (s *StaticSource) Token(ctx context.Context, req Request) (string, error) {
	ref := req.SecretRef
	if ref == nil {
		return "", errors.New("tokenSecretRef is not set")
	}
	key := ref.Key
	if key == "" {
		key = "token"
	}
	secret := &corev1.Secret{}
	if err := s.Reader.Get(ctx, types.NamespacedName{Namespace: req.Namespace, Name: ref.Name}, secret); err != nil {
		return "", fmt.Errorf("reading tokenSecretRef %s/%s: %w", req.Namespace, ref.Name, err)
	}
	raw, ok := secret.Data[key]
	if !ok {
		return "", fmt.Errorf("secret %s/%s has no key %q", req.Namespace, ref.Name, key)
	}
	// Secrets created with --from-file or from `echo token > file` carry a trailing newline,
	// which would make the Authorization header invalid.
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("secret %s/%s key %q is empty", req.Namespace, ref.Name, key)
	}
	return token, nil
}

// Invalidate implements TokenSource. Static tokens are re-read on every call, so nothing is cached.
func (s *StaticSource) Invalidate(Request) {}
