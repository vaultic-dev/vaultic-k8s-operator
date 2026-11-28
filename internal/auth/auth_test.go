package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vaulticv1 "github.com/vaultic/k8s-operator/api/v1"
)

func newFakeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
}

func allowedSA(namespace, name string) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Namespace:   namespace,
		Name:        name,
		Annotations: map[string]string{AllowedAnnotation: AllowedAnnotationValue},
	}}
}

type fakeRequester struct {
	mu    sync.Mutex
	calls []fakeRequesterCall
	err   error
}

type fakeRequesterCall struct {
	namespace, serviceAccount, audience string
	expirationSeconds                   int64
}

func (f *fakeRequester) RequestToken(_ context.Context, namespace, serviceAccount, audience string, exp int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeRequesterCall{namespace, serviceAccount, audience, exp})
	if f.err != nil {
		return "", f.err
	}
	return "k8s-token-for-" + serviceAccount, nil
}

// exchangeServer serves POST /auth/workload and counts calls. ttl controls expiresInSeconds.
type exchangeServer struct {
	*httptest.Server
	calls    atomic.Int32
	lastBody atomic.Value // exchangeRequest
	ttl      time.Duration
	now      func() time.Time
	status   int
	errBody  map[string]string
	delay    time.Duration
}

func newExchangeServer(t *testing.T, now func() time.Time) *exchangeServer {
	t.Helper()
	es := &exchangeServer{ttl: 900 * time.Second, now: now, status: http.StatusOK}
	es.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/auth/workload" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("x-vaultic-source") != "api" {
			t.Errorf("unexpected x-vaultic-source header %q", r.Header.Get("x-vaultic-source"))
		}
		var body exchangeRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		es.lastBody.Store(body)
		n := es.calls.Add(1)
		if es.delay > 0 {
			time.Sleep(es.delay)
		}
		if es.status != http.StatusOK {
			w.WriteHeader(es.status)
			_ = json.NewEncoder(w).Encode(es.errBody)
			return
		}
		expiresAt := es.now().Add(es.ttl)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":            "vaultic-token-" + string(rune('0'+n)),
			"expiresAt":        expiresAt.UTC().Format(time.RFC3339Nano),
			"expiresInSeconds": int64(es.ttl / time.Second),
			"workspaceSlug":    "acme",
			"rule":             map[string]any{"id": "r1", "name": "rule", "access": "read", "projectSlug": "p", "environmentSlug": "e"},
			"claims":           map[string]string{"sub": "system:serviceaccount:ns:sa"},
		})
	}))
	t.Cleanup(es.Close)
	return es
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func workloadRequest(serverURL string) Request {
	return Request{
		Namespace: "demo-production",
		ServerURL: serverURL,
		Workspace: "acme",
		Workload: &vaulticv1.WorkloadIdentityAuth{
			Provider:           "home-k3s",
			ServiceAccountName: "vaultic-reader",
		},
	}
}

func newTestResolver(t *testing.T, c *clock, req *fakeRequester, srv *exchangeServer, objs ...client.Object) *Resolver {
	t.Helper()
	k := newFakeClient(t, objs...)
	return NewResolver(Options{
		Secrets:                k,
		ServiceAccounts:        k,
		TokenRequester:         req,
		HTTPClient:             srv.Client(),
		AllowInsecureServerURL: true,
		Now:                    c.Now,
	})
}

// ---------- static ----------

func TestStatic_ReadsConfiguredKey(t *testing.T) {
	k := newFakeClient(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "tok"},
		Data:       map[string][]byte{"token": []byte("default-key"), "custom": []byte("custom-key")},
	})
	r := NewResolver(Options{Secrets: k})

	got, err := r.Token(context.Background(), Request{Namespace: "ns", SecretRef: &vaulticv1.SecretKeyRef{Name: "tok", Key: "custom"}})
	if err != nil || got != "custom-key" {
		t.Fatalf("got %q, %v", got, err)
	}
	got, err = r.Token(context.Background(), Request{Namespace: "ns", SecretRef: &vaulticv1.SecretKeyRef{Name: "tok"}})
	if err != nil || got != "default-key" {
		t.Fatalf("default key: got %q, %v", got, err)
	}
}

func TestStatic_TrimsWhitespaceAndRejectsEmpty(t *testing.T) {
	k := newFakeClient(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "tok"},
		Data:       map[string][]byte{"token": []byte("sht_abc\n"), "blank": []byte(" \n")},
	})
	r := NewResolver(Options{Secrets: k})

	got, err := r.Token(context.Background(), Request{Namespace: "ns", SecretRef: &vaulticv1.SecretKeyRef{Name: "tok"}})
	if err != nil || got != "sht_abc" {
		t.Fatalf("expected trimmed token, got %q, %v", got, err)
	}
	if _, err := r.Token(context.Background(), Request{Namespace: "ns", SecretRef: &vaulticv1.SecretKeyRef{Name: "tok", Key: "blank"}}); err == nil {
		t.Fatal("expected error for a blank token")
	}
}

func TestStatic_MissingSecretAndKey(t *testing.T) {
	k := newFakeClient(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "tok"},
		Data:       map[string][]byte{"other": []byte("x")},
	})
	r := NewResolver(Options{Secrets: k})

	if _, err := r.Token(context.Background(), Request{Namespace: "ns", SecretRef: &vaulticv1.SecretKeyRef{Name: "missing"}}); err == nil {
		t.Fatal("expected error for missing Secret")
	}
	_, err := r.Token(context.Background(), Request{Namespace: "ns", SecretRef: &vaulticv1.SecretKeyRef{Name: "tok"}})
	if err == nil || !strings.Contains(err.Error(), `has no key "token"`) {
		t.Fatalf("expected missing key error, got %v", err)
	}
	if Reason(err, "FetchFailed") != "FetchFailed" {
		t.Fatalf("static errors keep the fallback reason")
	}
}

func TestResolver_RequiresExactlyOneMethod(t *testing.T) {
	r := NewResolver(Options{})
	if _, err := r.Token(context.Background(), Request{Namespace: "ns"}); err == nil {
		t.Fatal("expected error with no method")
	}
	both := workloadRequest("https://x")
	both.SecretRef = &vaulticv1.SecretKeyRef{Name: "tok"}
	if _, err := r.Token(context.Background(), both); err == nil {
		t.Fatal("expected error with both methods")
	}
}

// ---------- workload ----------

func TestWorkload_SendsBodyAndAudience(t *testing.T) {
	c := &clock{t: time.Now()}
	srv := newExchangeServer(t, c.Now)
	req := &fakeRequester{}
	r := newTestResolver(t, c, req, srv, allowedSA("demo-production", "vaultic-reader"))

	got, err := r.Token(context.Background(), workloadRequest(srv.URL))
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if got != "vaultic-token-1" {
		t.Fatalf("got %q", got)
	}
	if len(req.calls) != 1 {
		t.Fatalf("expected 1 TokenRequest, got %d", len(req.calls))
	}
	call := req.calls[0]
	if call.namespace != "demo-production" || call.serviceAccount != "vaultic-reader" || call.audience != "vaultic" || call.expirationSeconds != 600 {
		t.Fatalf("unexpected TokenRequest %+v", call)
	}
	body := srv.lastBody.Load().(exchangeRequest)
	if body.Provider != "home-k3s" || body.Workspace != "acme" || body.Token != "k8s-token-for-vaultic-reader" {
		t.Fatalf("unexpected exchange body %+v", body)
	}
}

func TestWorkload_CustomAudienceAndExpiry(t *testing.T) {
	c := &clock{t: time.Now()}
	srv := newExchangeServer(t, c.Now)
	req := &fakeRequester{}
	r := newTestResolver(t, c, req, srv, allowedSA("demo-production", "vaultic-reader"))

	wr := workloadRequest(srv.URL)
	wr.Workload.Audience = "https://vaultic.example"
	wr.Workload.ExpirationSeconds = 1200
	if _, err := r.Token(context.Background(), wr); err != nil {
		t.Fatalf("Token: %v", err)
	}
	if req.calls[0].audience != "https://vaultic.example" || req.calls[0].expirationSeconds != 1200 {
		t.Fatalf("unexpected TokenRequest %+v", req.calls[0])
	}
}

func TestWorkload_CachesUntilMarginThenReExchanges(t *testing.T) {
	c := &clock{t: time.Now()}
	srv := newExchangeServer(t, c.Now) // TTL 900 s → margin 180 s → refresh after 720 s
	r := newTestResolver(t, c, &fakeRequester{}, srv, allowedSA("demo-production", "vaultic-reader"))
	ctx := context.Background()
	wr := workloadRequest(srv.URL)

	first, _ := r.Token(ctx, wr)
	c.Add(719 * time.Second)
	second, _ := r.Token(ctx, wr)
	if first != second || srv.calls.Load() != 1 {
		t.Fatalf("expected cached token before margin; calls=%d", srv.calls.Load())
	}

	c.Add(2 * time.Second)
	third, _ := r.Token(ctx, wr)
	if third == first || srv.calls.Load() != 2 {
		t.Fatalf("expected re-exchange after margin; calls=%d", srv.calls.Load())
	}
}

func TestWorkload_MinimumMarginIs60Seconds(t *testing.T) {
	c := &clock{t: time.Now()}
	srv := newExchangeServer(t, c.Now)
	srv.ttl = 120 * time.Second // 20% = 24 s < 60 s → refresh after 60 s
	r := newTestResolver(t, c, &fakeRequester{}, srv, allowedSA("demo-production", "vaultic-reader"))
	ctx := context.Background()
	wr := workloadRequest(srv.URL)

	_, _ = r.Token(ctx, wr)
	c.Add(59 * time.Second)
	_, _ = r.Token(ctx, wr)
	if srv.calls.Load() != 1 {
		t.Fatalf("expected 1 exchange, got %d", srv.calls.Load())
	}
	c.Add(2 * time.Second)
	_, _ = r.Token(ctx, wr)
	if srv.calls.Load() != 2 {
		t.Fatalf("expected 2 exchanges, got %d", srv.calls.Load())
	}
}

func TestWorkload_InvalidateForcesExchange(t *testing.T) {
	c := &clock{t: time.Now()}
	srv := newExchangeServer(t, c.Now)
	r := newTestResolver(t, c, &fakeRequester{}, srv, allowedSA("demo-production", "vaultic-reader"))
	ctx := context.Background()
	wr := workloadRequest(srv.URL)

	first, _ := r.Token(ctx, wr)
	r.Invalidate(wr)
	second, _ := r.Token(ctx, wr)
	if first == second || srv.calls.Load() != 2 {
		t.Fatalf("expected new exchange after Invalidate; calls=%d", srv.calls.Load())
	}
}

func TestWorkload_ConcurrentCallersShareOneExchange(t *testing.T) {
	c := &clock{t: time.Now()}
	srv := newExchangeServer(t, c.Now)
	srv.delay = 50 * time.Millisecond
	r := newTestResolver(t, c, &fakeRequester{}, srv, allowedSA("demo-production", "vaultic-reader"))
	wr := workloadRequest(srv.URL)

	var wg sync.WaitGroup
	tokens := make([]string, 10)
	errs := make([]error, 10)
	for i := range tokens {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tokens[i], errs[i] = r.Token(context.Background(), wr)
		}(i)
	}
	wg.Wait()
	for i := range tokens {
		if errs[i] != nil || tokens[i] != tokens[0] {
			t.Fatalf("caller %d: %q, %v", i, tokens[i], errs[i])
		}
	}
	if srv.calls.Load() != 1 {
		t.Fatalf("expected 1 exchange, got %d", srv.calls.Load())
	}
}

func TestWorkload_DifferentServiceAccountsAreCachedSeparately(t *testing.T) {
	c := &clock{t: time.Now()}
	srv := newExchangeServer(t, c.Now)
	r := newTestResolver(t, c, &fakeRequester{}, srv,
		allowedSA("demo-production", "vaultic-reader"), allowedSA("demo-staging", "vaultic-reader"))
	ctx := context.Background()

	prod := workloadRequest(srv.URL)
	staging := workloadRequest(srv.URL)
	staging.Namespace = "demo-staging"
	a, _ := r.Token(ctx, prod)
	b, _ := r.Token(ctx, staging)
	if a == b || srv.calls.Load() != 2 {
		t.Fatalf("expected separate exchanges per namespace; calls=%d", srv.calls.Load())
	}
}

func TestWorkload_ServerErrorCodeSurfaces(t *testing.T) {
	c := &clock{t: time.Now()}
	srv := newExchangeServer(t, c.Now)
	srv.status = http.StatusForbidden
	srv.errBody = map[string]string{"error": "no trust rule matches", "code": "workload_no_matching_rule"}
	r := newTestResolver(t, c, &fakeRequester{}, srv, allowedSA("demo-production", "vaultic-reader"))

	_, err := r.Token(context.Background(), workloadRequest(srv.URL))
	if err == nil || !strings.Contains(err.Error(), "workload_no_matching_rule") {
		t.Fatalf("expected server code in error, got %v", err)
	}
	var ex *ExchangeError
	if !errors.As(err, &ex) || ex.StatusCode != http.StatusForbidden {
		t.Fatalf("expected ExchangeError with 403, got %v", err)
	}
	if Reason(err, "FetchFailed") != ReasonWorkloadExchangeFailed {
		t.Fatalf("unexpected reason %q", Reason(err, "FetchFailed"))
	}
	// A failed exchange is not cached.
	_, _ = r.Token(context.Background(), workloadRequest(srv.URL))
	if srv.calls.Load() != 2 {
		t.Fatalf("expected failure not to be cached; calls=%d", srv.calls.Load())
	}
}

func TestWorkload_TokenRequestFailure(t *testing.T) {
	c := &clock{t: time.Now()}
	srv := newExchangeServer(t, c.Now)
	r := newTestResolver(t, c, &fakeRequester{err: errors.New("forbidden")}, srv, allowedSA("demo-production", "vaultic-reader"))

	_, err := r.Token(context.Background(), workloadRequest(srv.URL))
	if Reason(err, "FetchFailed") != ReasonTokenRequestFailed {
		t.Fatalf("expected TokenRequestFailed, got %v", err)
	}
	if srv.calls.Load() != 0 {
		t.Fatal("exchange must not be called when TokenRequest fails")
	}
}

func TestWorkload_ServiceAccountMustBeAnnotated(t *testing.T) {
	c := &clock{t: time.Now()}
	srv := newExchangeServer(t, c.Now)
	req := &fakeRequester{}
	unannotated := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "demo-production", Name: "vaultic-reader"}}
	r := newTestResolver(t, c, req, srv, unannotated)

	_, err := r.Token(context.Background(), workloadRequest(srv.URL))
	if Reason(err, "FetchFailed") != ReasonTokenRequestFailed || !strings.Contains(err.Error(), AllowedAnnotation) {
		t.Fatalf("expected annotation error, got %v", err)
	}
	if len(req.calls) != 0 {
		t.Fatal("TokenRequest must not be called for an unannotated ServiceAccount")
	}
}

func TestWorkload_MissingServiceAccount(t *testing.T) {
	c := &clock{t: time.Now()}
	srv := newExchangeServer(t, c.Now)
	r := newTestResolver(t, c, &fakeRequester{}, srv)

	_, err := r.Token(context.Background(), workloadRequest(srv.URL))
	if Reason(err, "FetchFailed") != ReasonTokenRequestFailed {
		t.Fatalf("expected TokenRequestFailed, got %v", err)
	}
}

func TestWorkload_RejectsHTTPUnlessAllowed(t *testing.T) {
	k := newFakeClient(t, allowedSA("demo-production", "vaultic-reader"))
	req := &fakeRequester{}
	r := NewResolver(Options{Secrets: k, ServiceAccounts: k, TokenRequester: req})

	_, err := r.Token(context.Background(), workloadRequest("http://vaultic.local"))
	if err == nil || !strings.Contains(err.Error(), "https://") {
		t.Fatalf("expected https error, got %v", err)
	}
	if len(req.calls) != 0 {
		t.Fatal("no TokenRequest expected for a rejected server URL")
	}
}
