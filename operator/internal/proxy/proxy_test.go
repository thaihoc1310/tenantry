package proxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authenticationv1client "k8s.io/client-go/kubernetes/typed/authentication/v1"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

type capturedRequest struct {
	Method  string
	Path    string
	Query   url.Values
	Headers http.Header
}

type fakeUpstream struct {
	mu       sync.Mutex
	requests []capturedRequest
	server   *httptest.Server
	custom   func(w http.ResponseWriter, r *http.Request) bool
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, capturedRequest{
			Method:  r.Method,
			Path:    r.URL.Path,
			Query:   r.URL.Query(),
			Headers: r.Header.Clone(),
		})
		custom := f.custom
		f.mu.Unlock()

		if custom != nil && custom(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeUpstream) last() (capturedRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		return capturedRequest{}, false
	}
	return f.requests[len(f.requests)-1], true
}

func (f *fakeUpstream) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeUpstream) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
}

// saAuthTransport simulates rest.TransportFor(cfg): it attaches the proxy SA's
// own Bearer token ONLY when Authorization is not already set (matching
// client-go's bearerAuthRoundTripper).
type saAuthTransport struct {
	base    http.RoundTripper
	saToken string
}

func (t *saAuthTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	if clone.Header.Get("Authorization") == "" {
		clone.Header.Set("Authorization", "Bearer "+t.saToken)
	}
	return t.base.RoundTrip(clone)
}

type fakeReviewer struct {
	mu    sync.Mutex
	users map[string]*UserInfo
	err   error
	calls atomic.Int32
}

func (f *fakeReviewer) Review(_ context.Context, token string) (*UserInfo, bool, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, false, f.err
	}
	u, ok := f.users[token]
	if !ok {
		return nil, false, nil
	}
	return u.clone(), true, nil
}

type testHarness struct {
	upstream *fakeUpstream
	reviewer *fakeReviewer
	index    *Index
	auth     *Authenticator
	handler  *Handler
	proxySrv *httptest.Server
}

func newTestHarness(t *testing.T, ttl time.Duration) *testHarness {
	t.Helper()
	upstream := newFakeUpstream(t)
	reviewer := &fakeReviewer{
		users: map[string]*UserInfo{
			"alice-token": {
				Username: "oidc:alice",
				UID:      "uid-alice",
				Groups:   []string{"oidc:org_a:group_admins", "oidc:tenantry:tenant-users"},
			},
			"joe-token": {
				Username: "oidc:joe",
				UID:      "uid-joe",
				Groups:   []string{"oidc:org_a:group_devs", "oidc:tenantry:tenant-users"},
			},
			"bob-token": {
				Username: "oidc:bob",
				UID:      "uid-bob",
				Groups:   []string{"oidc:org_a:group_viewers", "oidc:tenantry:tenant-users"},
			},
			"nobody-token": {
				Username: "oidc:nobody",
				UID:      "uid-nobody",
				Groups:   []string{"oidc:org_z:group_none"},
			},
			"probe-token": {
				Username: "system:serviceaccount:tenantry-operator:tenantry-proxy-probe",
				UID:      "uid-probe",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:tenantry-operator"},
			},
		},
	}

	idx := NewIndex("system:serviceaccount:tenantry-operator:tenantry-proxy-probe")
	idx.UpsertWorkspace(&v1.PlatformWorkspace{
		ObjectMeta: metav1.ObjectMeta{Name: "acme-solar"},
		Spec: v1.PlatformWorkspaceSpec{
			AccessBindings: []v1.AccessBinding{
				{GroupSubject: "oidc:org_a:group_admins", Role: v1.RoleTenantOwner},
				{GroupSubject: "oidc:org_a:group_devs", Role: v1.RoleDeveloper},
				{GroupSubject: "oidc:org_a:group_viewers", Role: v1.RoleViewer},
			},
		},
	})
	idx.UpsertWorkspace(&v1.PlatformWorkspace{
		ObjectMeta: metav1.ObjectMeta{Name: "acme-wind"},
		Spec: v1.PlatformWorkspaceSpec{
			AccessBindings: []v1.AccessBinding{
				{GroupSubject: "oidc:org_a:group_admins", Role: v1.RoleTenantOwner},
			},
		},
	})
	idx.UpsertNamespace(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "acme-solar-web", Labels: map[string]string{v1.LabelWorkspace: "acme-solar"}},
	})
	idx.UpsertNamespace(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "acme-wind-api", Labels: map[string]string{v1.LabelWorkspace: "acme-wind"}},
	})
	idx.UpsertNamespace(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "kube-system"},
	})
	idx.SetSynced(true)

	auth := NewAuthenticator(reviewer, ttl)
	upstreamURL, err := url.Parse(upstream.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &saAuthTransport{
		base:    upstream.server.Client().Transport,
		saToken: "proxy-sa-secret-token",
	}
	handler := NewHandler(upstreamURL, transport, idx, auth, logr.Discard())
	proxySrv := httptest.NewServer(handler)
	t.Cleanup(proxySrv.Close)

	return &testHarness{
		upstream: upstream,
		reviewer: reviewer,
		index:    idx,
		auth:     auth,
		handler:  handler,
		proxySrv: proxySrv,
	}
}

func (h *testHarness) do(t *testing.T, method, path, token string, extraHeaders map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, h.proxySrv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range extraHeaders {
		req.Header.Add(k, v)
	}
	resp, err := h.proxySrv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func decodeStatus(t *testing.T, body []byte) metav1.Status {
	t.Helper()
	var st metav1.Status
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatalf("failed to decode Status JSON %q: %v", string(body), err)
	}
	return st
}

func TestHealthAndReadinessEndpoints(t *testing.T) {
	h := newTestHarness(t, DefaultTokenCacheTTL)

	// Unauthenticated /healthz -> 200.
	resp, body := h.do(t, http.MethodGet, "/healthz", "", nil)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
		t.Fatalf("/healthz = %d %q, want 200 ok", resp.StatusCode, string(body))
	}

	// /readyz -> 503 before synced, 200 once synced.
	h.index.SetSynced(false)
	resp, _ = h.do(t, http.MethodGet, "/readyz", "", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("/readyz before sync = %d, want 503", resp.StatusCode)
	}
	h.index.SetSynced(true)
	resp, _ = h.do(t, http.MethodGet, "/readyz", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/readyz after sync = %d, want 200", resp.StatusCode)
	}
	if h.upstream.count() != 0 {
		t.Fatalf("health checks hit upstream %d times, want 0", h.upstream.count())
	}
}

func TestAuthenticationAndTokenCache(t *testing.T) {
	h := newTestHarness(t, 15*time.Second)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	h.auth.now = func() time.Time { return now }

	// Missing Authorization -> 401 Status JSON.
	resp, body := h.do(t, http.MethodGet, "/api/v1/namespaces", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing auth = %d, want 401", resp.StatusCode)
	}
	if st := decodeStatus(t, body); st.Kind != "Status" || st.Reason != metav1.StatusReasonUnauthorized || st.Code != 401 {
		t.Fatalf("unexpected 401 status: %+v", st)
	}

	// Invalid token -> 401, NOT cached.
	for i := 0; i < 2; i++ {
		resp, _ = h.do(t, http.MethodGet, "/api/v1/namespaces", "bad-token", nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("bad token = %d, want 401", resp.StatusCode)
		}
	}
	if got := h.reviewer.calls.Load(); got != 2 {
		t.Fatalf("failed token was cached: reviewer calls = %d, want 2", got)
	}

	// Valid token -> cached within TTL, refreshed after TTL.
	resp, _ = h.do(t, http.MethodGet, "/version", "joe-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid token /version = %d, want 200", resp.StatusCode)
	}
	resp, _ = h.do(t, http.MethodGet, "/version", "joe-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cached token /version = %d, want 200", resp.StatusCode)
	}
	if got := h.reviewer.calls.Load(); got != 3 {
		t.Fatalf("cache miss within TTL: reviewer calls = %d, want 3", got)
	}

	// Advance clock past TTL -> triggers fresh TokenReview.
	now = now.Add(16 * time.Second)
	resp, _ = h.do(t, http.MethodGet, "/version", "joe-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post-TTL token /version = %d, want 200", resp.StatusCode)
	}
	if got := h.reviewer.calls.Load(); got != 4 {
		t.Fatalf("expired cache did not re-review: reviewer calls = %d, want 4", got)
	}

	// Upstream TokenReview error -> 503, NOT cached.
	h.reviewer.mu.Lock()
	h.reviewer.err = errors.New("apiserver unreachable")
	h.reviewer.mu.Unlock()
	resp, _ = h.do(t, http.MethodGet, "/version", "bob-token", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("TokenReview error = %d, want 503", resp.StatusCode)
	}
	h.reviewer.mu.Lock()
	h.reviewer.err = nil
	h.reviewer.mu.Unlock()
	resp, _ = h.do(t, http.MethodGet, "/version", "bob-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("after TokenReview recovery = %d, want 200", resp.StatusCode)
	}
}

func TestWebSocketBearerSubprotocolAuthAndStripping(t *testing.T) {
	h := newTestHarness(t, DefaultTokenCacheTTL)

	encoded := base64.RawURLEncoding.EncodeToString([]byte("joe-token"))
	headers := map[string]string{
		"Connection":             "Upgrade",
		"Upgrade":                "websocket",
		"Sec-WebSocket-Protocol": bearerProtocolPrefix + encoded + ", v4.channel.k8s.io",
	}
	resp, _ := h.do(t, http.MethodGet, "/api/v1/namespaces/acme-solar-web/pods/p1/exec", "", headers)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("websocket auth = %d, want 200", resp.StatusCode)
	}
	got, ok := h.upstream.last()
	if !ok {
		t.Fatal("expected upstream request")
	}
	if got.Headers.Get("Impersonate-User") != "oidc:joe" {
		t.Fatalf("Impersonate-User = %q, want oidc:joe", got.Headers.Get("Impersonate-User"))
	}
	if proto := got.Headers.Get("Sec-WebSocket-Protocol"); proto != "v4.channel.k8s.io" {
		t.Fatalf("Sec-WebSocket-Protocol = %q, want v4.channel.k8s.io (bearer subprotocol must be stripped)", proto)
	}
	if auth := got.Headers.Get("Authorization"); auth != "Bearer proxy-sa-secret-token" {
		t.Fatalf("upstream Authorization = %q, want proxy SA token", auth)
	}

	// Missing additional subprotocol -> 401.
	badHeaders := map[string]string{
		"Connection":             "Upgrade",
		"Upgrade":                "websocket",
		"Sec-WebSocket-Protocol": bearerProtocolPrefix + encoded,
	}
	resp, _ = h.do(t, http.MethodGet, "/api/v1/namespaces/acme-solar-web/pods", "", badHeaders)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("websocket without second subprotocol = %d, want 401", resp.StatusCode)
	}
}

func TestImpersonationSpoofingStripped(t *testing.T) {
	h := newTestHarness(t, DefaultTokenCacheTTL)

	spoof := map[string]string{
		"Impersonate-User":       "system:admin",
		"Impersonate-Group":      "system:masters",
		"Impersonate-Uid":        "spoofed-uid",
		"Impersonate-Extra-Role": "cluster-admin",
		"Connection":             "Impersonate-User, Impersonate-Group",
	}

	// 1. Impersonated route (namespaced pods): spoofed headers stripped, verified user set.
	resp, _ := h.do(t, http.MethodGet, "/api/v1/namespaces/acme-solar-web/pods", "joe-token", spoof)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pods GET = %d, want 200", resp.StatusCode)
	}
	got, ok := h.upstream.last()
	if !ok {
		t.Fatal("expected upstream request")
	}
	if got.Headers.Get("Impersonate-User") != "oidc:joe" {
		t.Fatalf("Impersonate-User = %q, want oidc:joe", got.Headers.Get("Impersonate-User"))
	}
	wantGroups := []string{"oidc:org_a:group_devs", "oidc:tenantry:tenant-users"}
	if !slices.Equal(got.Headers.Values("Impersonate-Group"), wantGroups) {
		t.Fatalf("Impersonate-Group = %v, want %v", got.Headers.Values("Impersonate-Group"), wantGroups)
	}
	if got.Headers.Get("Impersonate-Uid") != "" {
		t.Fatalf("Impersonate-Uid leaked: %q", got.Headers.Get("Impersonate-Uid"))
	}
	if got.Headers.Get("Impersonate-Extra-Role") != "" {
		t.Fatalf("Impersonate-Extra-Role leaked: %q", got.Headers.Get("Impersonate-Extra-Role"))
	}
	if got.Headers.Get("Authorization") != "Bearer proxy-sa-secret-token" {
		t.Fatalf("client Authorization not replaced by proxy SA token: %q", got.Headers.Get("Authorization"))
	}

	// 2. Proxy-SA route (GET /api/v1/namespaces): ALL Impersonate-* headers stripped, none added.
	resp, _ = h.do(t, http.MethodGet, "/api/v1/namespaces", "joe-token", spoof)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("namespaces GET = %d, want 200", resp.StatusCode)
	}
	got, _ = h.upstream.last()
	for k := range got.Headers {
		if strings.HasPrefix(strings.ToLower(k), "impersonate-") {
			t.Fatalf("unexpected impersonation header %q on proxy-SA route", k)
		}
	}
}

func TestDiscoveryAndSelfChecks(t *testing.T) {
	h := newTestHarness(t, DefaultTokenCacheTTL)

	discoveryPaths := []string{
		"/version",
		"/livez",
		"/api",
		"/api/v1",
		"/apis",
		"/apis/apps",
		"/apis/apps/v1",
		"/openapi/v2",
		"/openapi/v3",
		"/openapi/v3/apis/apps/v1",
	}
	for _, p := range discoveryPaths {
		resp, _ := h.do(t, http.MethodGet, p, "joe-token", nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", p, resp.StatusCode)
		}
		got, _ := h.upstream.last()
		if got.Headers.Get("Impersonate-User") != "oidc:joe" {
			t.Errorf("GET %s Impersonate-User = %q, want oidc:joe", p, got.Headers.Get("Impersonate-User"))
		}
	}

	selfCheckPaths := []string{
		"/apis/authentication.k8s.io/v1/selfsubjectreviews",
		"/apis/authorization.k8s.io/v1/selfsubjectaccessreviews",
		"/apis/authorization.k8s.io/v1/selfsubjectrulesreviews",
	}
	for _, p := range selfCheckPaths {
		resp, _ := h.do(t, http.MethodPost, p, "joe-token", nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("POST %s = %d, want 200", p, resp.StatusCode)
		}
		got, _ := h.upstream.last()
		if got.Headers.Get("Impersonate-User") != "oidc:joe" {
			t.Errorf("POST %s Impersonate-User = %q, want oidc:joe", p, got.Headers.Get("Impersonate-User"))
		}
		// GET on selfsubjectreviews must be denied.
		resp, _ = h.do(t, http.MethodGet, p, "joe-token", nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", p, resp.StatusCode)
		}
	}
}

func TestNamespaceCollectionFiltering(t *testing.T) {
	h := newTestHarness(t, DefaultTokenCacheTTL)

	// Alice has acme-solar and acme-wind -> sorted labelSelector injected.
	resp, _ := h.do(t, http.MethodGet, "/api/v1/namespaces", "alice-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice list namespaces = %d, want 200", resp.StatusCode)
	}
	got, _ := h.upstream.last()
	wantSel := "tenantry.io/workspace in (acme-solar,acme-wind)"
	if sel := got.Query.Get("labelSelector"); sel != wantSel {
		t.Fatalf("alice labelSelector = %q, want %q", sel, wantSel)
	}
	if got.Headers.Get("Impersonate-User") != "" {
		t.Fatalf("namespaces LIST should not impersonate, got %q", got.Headers.Get("Impersonate-User"))
	}

	// User's existing labelSelector is ANDed with mandatory selector.
	resp, _ = h.do(t, http.MethodGet, "/api/v1/namespaces?labelSelector=env%3Dprod", "joe-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("joe list namespaces with labelSelector = %d, want 200", resp.StatusCode)
	}
	got, _ = h.upstream.last()
	wantMerged := "tenantry.io/workspace in (acme-solar),env=prod"
	if sel := got.Query.Get("labelSelector"); sel != wantMerged {
		t.Fatalf("merged labelSelector = %q, want %q", sel, wantMerged)
	}

	// Invalid labelSelector -> 400.
	resp, _ = h.do(t, http.MethodGet, "/api/v1/namespaces?labelSelector=bad((selector", "joe-token", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid labelSelector = %d, want 400", resp.StatusCode)
	}

	// fieldSelector metadata.name=<own> allowed; <other> -> 403.
	resp, _ = h.do(t, http.MethodGet, "/api/v1/namespaces?fieldSelector=metadata.name%3Dacme-solar-web", "joe-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("own fieldSelector = %d, want 200", resp.StatusCode)
	}
	got, _ = h.upstream.last()
	if fs := got.Query.Get("fieldSelector"); fs != "metadata.name=acme-solar-web" {
		t.Fatalf("own fieldSelector forwarded as %q", fs)
	}

	h.upstream.reset()
	resp, _ = h.do(t, http.MethodGet, "/api/v1/namespaces?fieldSelector=metadata.name%3Dacme-wind-api", "joe-token", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign fieldSelector = %d, want 403", resp.StatusCode)
	}
	resp, _ = h.do(t, http.MethodGet, "/api/v1/namespaces?fieldSelector=metadata.name%3Dkube-system", "joe-token", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("kube-system fieldSelector = %d, want 403", resp.StatusCode)
	}
	if h.upstream.count() != 0 {
		t.Fatalf("forbidden fieldSelector hit upstream %d times", h.upstream.count())
	}

	// Probe user sees all indexed Workspaces.
	resp, _ = h.do(t, http.MethodGet, "/api/v1/namespaces", "probe-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("probe list namespaces = %d, want 200", resp.StatusCode)
	}
	got, _ = h.upstream.last()
	if sel := got.Query.Get("labelSelector"); sel != wantSel {
		t.Fatalf("probe labelSelector = %q, want %q", sel, wantSel)
	}

	// Legacy /api/v1/watch/namespaces also injects mandatory selector.
	resp, _ = h.do(t, http.MethodGet, "/api/v1/watch/namespaces", "joe-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("joe watch namespaces = %d, want 200", resp.StatusCode)
	}
	got, _ = h.upstream.last()
	if sel := got.Query.Get("labelSelector"); sel != "tenantry.io/workspace in (acme-solar)" {
		t.Fatalf("watch labelSelector = %q", sel)
	}

	// User with 0 workspaces gets empty NamespaceList JSON without hitting upstream.
	h.upstream.reset()
	resp, body := h.do(t, http.MethodGet, "/api/v1/namespaces", "nobody-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("0-workspace list = %d, want 200", resp.StatusCode)
	}
	if h.upstream.count() != 0 {
		t.Fatalf("0-workspace list hit upstream %d times, want 0", h.upstream.count())
	}
	if !strings.Contains(string(body), `"items":[]`) {
		t.Fatalf("expected non-null empty items array, got: %s", string(body))
	}
	var nsList corev1.NamespaceList
	if err := json.Unmarshal(body, &nsList); err != nil {
		t.Fatalf("decode NamespaceList: %v", err)
	}
	if nsList.Kind != "NamespaceList" || nsList.APIVersion != "v1" || len(nsList.Items) != 0 {
		t.Fatalf("unexpected NamespaceList: %+v", nsList)
	}

	// Table Accept header for 0-workspace user returns meta.k8s.io/v1 Table.
	resp, body = h.do(t, http.MethodGet, "/api/v1/namespaces", "nobody-token", map[string]string{
		"Accept": "application/json;as=Table;v=v1;g=meta.k8s.io,application/json",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("0-workspace table = %d, want 200", resp.StatusCode)
	}
	var table metav1.Table
	if err := json.Unmarshal(body, &table); err != nil {
		t.Fatalf("decode Table: %v", err)
	}
	if table.Kind != "Table" || table.APIVersion != "meta.k8s.io/v1" || len(table.Rows) != 0 {
		t.Fatalf("unexpected Table: %+v", table)
	}

	// 0-workspace watch returns 200 and closes cleanly on client cancel without hitting upstream.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.proxySrv.URL+"/api/v1/namespaces?watch=true", nil)
	req.Header.Set("Authorization", "Bearer nobody-token")
	wResp, err := h.proxySrv.Client().Do(req)
	if err != nil {
		t.Fatalf("0-workspace watch error: %v", err)
	}
	if wResp.StatusCode != http.StatusOK {
		t.Fatalf("0-workspace watch status = %d, want 200", wResp.StatusCode)
	}
	_, _ = io.ReadAll(wResp.Body)
	_ = wResp.Body.Close()
	if h.upstream.count() != 0 {
		t.Fatalf("0-workspace watch hit upstream %d times, want 0", h.upstream.count())
	}
}

func TestSingleNamespaceAndLifecycle(t *testing.T) {
	h := newTestHarness(t, DefaultTokenCacheTTL)

	// GET own namespace -> 200 via proxy SA (no impersonation).
	resp, _ := h.do(t, http.MethodGet, "/api/v1/namespaces/acme-solar-web", "joe-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET own ns = %d, want 200", resp.StatusCode)
	}
	got, _ := h.upstream.last()
	if got.Headers.Get("Impersonate-User") != "" {
		t.Fatalf("GET single ns should use proxy SA, got Impersonate-User=%q", got.Headers.Get("Impersonate-User"))
	}

	// GET foreign or system namespace -> 403 without hitting upstream.
	h.upstream.reset()
	for _, ns := range []string{"acme-wind-api", "kube-system", "nonexistent"} {
		resp, _ = h.do(t, http.MethodGet, "/api/v1/namespaces/"+ns, "joe-token", nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET foreign ns %s = %d, want 403", ns, resp.StatusCode)
		}
	}
	if h.upstream.count() != 0 {
		t.Fatalf("forbidden namespace GETs hit upstream %d times", h.upstream.count())
	}

	// PUT/PATCH on own namespace -> 403.
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		resp, _ = h.do(t, method, "/api/v1/namespaces/acme-solar-web", "alice-token", nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s own ns = %d, want 403", method, resp.StatusCode)
		}
	}

	// Namespace subresources status/finalize -> 403.
	for _, sub := range []string{"status", "finalize"} {
		resp, _ = h.do(t, http.MethodPut, "/api/v1/namespaces/acme-solar-web/"+sub, "alice-token", nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("PUT ns/%s = %d, want 403", sub, resp.StatusCode)
		}
	}

	// POST /api/v1/namespaces -> forwarded impersonated (webhook enforces TenantOwner + prefix + quota).
	resp, _ = h.do(t, http.MethodPost, "/api/v1/namespaces", "alice-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/namespaces = %d, want 200", resp.StatusCode)
	}
	got, _ = h.upstream.last()
	if got.Headers.Get("Impersonate-User") != "oidc:alice" {
		t.Fatalf("POST /api/v1/namespaces Impersonate-User = %q, want oidc:alice", got.Headers.Get("Impersonate-User"))
	}

	// DELETE foreign namespace -> 403; DELETE own namespace -> forwarded impersonated.
	h.upstream.reset()
	resp, _ = h.do(t, http.MethodDelete, "/api/v1/namespaces/acme-wind-api", "joe-token", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("DELETE foreign ns = %d, want 403", resp.StatusCode)
	}
	if h.upstream.count() != 0 {
		t.Fatalf("DELETE foreign ns hit upstream")
	}

	resp, _ = h.do(t, http.MethodDelete, "/api/v1/namespaces/acme-solar-web", "alice-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE own ns = %d, want 200", resp.StatusCode)
	}
	got, _ = h.upstream.last()
	if got.Headers.Get("Impersonate-User") != "oidc:alice" {
		t.Fatalf("DELETE own ns Impersonate-User = %q, want oidc:alice", got.Headers.Get("Impersonate-User"))
	}
}

func TestNamespacedResourcesAndPathTraversal(t *testing.T) {
	h := newTestHarness(t, DefaultTokenCacheTTL)

	allowedPaths := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/namespaces/acme-solar-web/pods"},
		{http.MethodPost, "/api/v1/namespaces/acme-solar-web/pods"},
		{http.MethodGet, "/api/v1/namespaces/acme-solar-web/pods/web-0/log?follow=true"},
		{http.MethodGet, "/api/v1/watch/namespaces/acme-solar-web/pods"},
		{http.MethodGet, "/apis/apps/v1/namespaces/acme-solar-web/deployments"},
		{http.MethodPatch, "/apis/apps/v1/namespaces/acme-solar-web/deployments/web"},
		{http.MethodGet, "/apis/apps/v1/watch/namespaces/acme-solar-web/deployments"},
		{http.MethodGet, "/apis/metrics.k8s.io/v1beta1/namespaces/acme-solar-web/pods"},
	}
	for _, tc := range allowedPaths {
		resp, _ := h.do(t, tc.method, tc.path, "joe-token", nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s %s = %d, want 200", tc.method, tc.path, resp.StatusCode)
		}
		got, _ := h.upstream.last()
		if got.Headers.Get("Impersonate-User") != "oidc:joe" {
			t.Errorf("%s %s Impersonate-User = %q, want oidc:joe", tc.method, tc.path, got.Headers.Get("Impersonate-User"))
		}
	}

	h.upstream.reset()
	deniedPaths := []string{
		"/api/v1/namespaces/acme-wind-api/pods",
		"/api/v1/namespaces/kube-system/secrets",
		"/apis/apps/v1/namespaces/acme-wind-api/deployments",
		"/api/v1/watch/namespaces/acme-wind-api/pods",
		"/apis/apps/v1/watch/namespaces/acme-wind-api/deployments",
		"/api/v1/namespaces/acme-solar-web/../acme-wind-api/pods",
		"/api/v1/namespaces/acme-solar-web/../../nodes",
		"/api/v1/namespaces/acme-solar-web/%2e%2e/acme-wind-api/pods",
		"/api/v1/namespaces/acme-solar-web%2f..%2fkube-system/secrets",
		"/api/v1/namespaces//acme-solar-web/pods",
	}
	for _, p := range deniedPaths {
		resp, _ := h.do(t, http.MethodGet, p, "joe-token", nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", p, resp.StatusCode)
		}
	}
	if h.upstream.count() != 0 {
		t.Fatalf("denied namespaced/traversal requests hit upstream %d times", h.upstream.count())
	}
}

func TestNodesAndClusterScopedDenyByDefault(t *testing.T) {
	h := newTestHarness(t, DefaultTokenCacheTTL)

	// GET /api/v1/nodes -> 200 empty NodeList without hitting upstream.
	resp, body := h.do(t, http.MethodGet, "/api/v1/nodes", "probe-token", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/nodes = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), `"items":[]`) {
		t.Fatalf("expected non-null empty items in NodeList, got: %s", string(body))
	}
	var nodeList corev1.NodeList
	if err := json.Unmarshal(body, &nodeList); err != nil {
		t.Fatalf("decode NodeList: %v", err)
	}
	if nodeList.Kind != "NodeList" || nodeList.APIVersion != "v1" || len(nodeList.Items) != 0 {
		t.Fatalf("unexpected NodeList: %+v", nodeList)
	}

	// Table Accept header on /api/v1/nodes returns empty Table.
	resp, body = h.do(t, http.MethodGet, "/api/v1/nodes", "joe-token", map[string]string{
		"Accept": "application/json;as=Table;v=v1;g=meta.k8s.io,application/json",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/nodes (Table) = %d, want 200", resp.StatusCode)
	}
	var table metav1.Table
	if err := json.Unmarshal(body, &table); err != nil {
		t.Fatalf("decode Node Table: %v", err)
	}
	if table.Kind != "Table" || len(table.Rows) != 0 {
		t.Fatalf("unexpected Node Table: %+v", table)
	}

	// All other node endpoints and cluster-scoped paths MUST return 403.
	forbiddenPaths := []string{
		"/api/v1/nodes/wk1",
		"/api/v1/nodes/wk1/status",
		"/api/v1/nodes/wk1/proxy/healthz",
		"/api/v1/watch/nodes",
		"/api/v1/nodes?watch=true",
		"/api/v1/nodes?watch=1",
		"/apis/metrics.k8s.io/v1beta1/nodes",
		"/apis/metrics.k8s.io/v1beta1/nodes/wk1",
		"/api/v1/persistentvolumes",
		"/api/v1/pods",
		"/api/v1/secrets",
		"/apis/apps/v1/deployments",
		"/apis/rbac.authorization.k8s.io/v1/clusterroles",
		"/apis/tenantry.io/v1alpha1/platformworkspaces",
		"/apis/storage.k8s.io/v1/storageclasses",
	}
	for _, p := range forbiddenPaths {
		resp, body = h.do(t, http.MethodGet, p, "alice-token", nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", p, resp.StatusCode)
		}
		if st := decodeStatus(t, body); st.Kind != "Status" || st.Reason != metav1.StatusReasonForbidden || st.Code != 403 {
			t.Errorf("GET %s unexpected Status: %+v", p, st)
		}
	}

	if h.upstream.count() != 0 {
		t.Fatalf("node/cluster-scoped requests hit upstream %d times, want 0", h.upstream.count())
	}
}

func TestStreamingFlushInterval(t *testing.T) {
	h := newTestHarness(t, DefaultTokenCacheTTL)

	chunkSent := make(chan struct{})
	release := make(chan struct{})
	h.upstream.mu.Lock()
	h.upstream.custom = func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{\"type\":\"ADDED\"}\n"))
		w.(http.Flusher).Flush()
		close(chunkSent)
		<-release
		return true
	}
	h.upstream.mu.Unlock()

	req, _ := http.NewRequest(http.MethodGet, h.proxySrv.URL+"/api/v1/namespaces/acme-solar-web/pods?watch=true", nil)
	req.Header.Set("Authorization", "Bearer joe-token")
	resp, err := h.proxySrv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		close(release)
		_ = resp.Body.Close()
	}()

	<-chunkSent
	buf := make([]byte, 64)
	done := make(chan string, 1)
	go func() {
		n, _ := resp.Body.Read(buf)
		done <- string(buf[:n])
	}()

	select {
	case got := <-done:
		if !strings.Contains(got, `"ADDED"`) {
			t.Fatalf("unexpected streamed chunk: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for flushed watch chunk before upstream closed")
	}
}

func TestIndexEventHandlersAndConcurrency(t *testing.T) {
	idx := NewIndex("system:serviceaccount:tenantry-operator:tenantry-proxy-probe")
	wsH := idx.WorkspaceEventHandler()
	nsH := idx.NamespaceEventHandler()

	ws := &v1.PlatformWorkspace{
		ObjectMeta: metav1.ObjectMeta{Name: "org-a-ws1"},
		Spec: v1.PlatformWorkspaceSpec{
			AccessBindings: []v1.AccessBinding{
				{GroupSubject: "g1", Role: v1.RoleTenantOwner},
				{GroupSubject: "g2", Role: v1.RoleDeveloper},
			},
		},
	}
	ns1 := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "org-a-ws1-app", Labels: map[string]string{v1.LabelWorkspace: "org-a-ws1"}}}
	ns2 := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "org-a-ws1-db", Labels: map[string]string{v1.LabelWorkspace: "org-a-ws1"}}}

	wsH.OnAdd(ws, false)
	nsH.OnAdd(ns1, false)
	nsH.OnAdd(ns2, false)

	if got := idx.AllowedWorkspaces("u", []string{"g2"}); !slices.Equal(got, []string{"org-a-ws1"}) {
		t.Fatalf("AllowedWorkspaces(g2) = %v", got)
	}
	if got := idx.AllowedNamespaces("u", []string{"g2"}); !slices.Equal(got, []string{"org-a-ws1-app", "org-a-ws1-db"}) {
		t.Fatalf("AllowedNamespaces(g2) = %v", got)
	}
	if w, ok := idx.NamespaceWorkspace("org-a-ws1-app"); !ok || w != "org-a-ws1" {
		t.Fatalf("NamespaceWorkspace = (%q, %v)", w, ok)
	}

	// Update removes g2, adds g3.
	wsUpdated := ws.DeepCopy()
	wsUpdated.Spec.AccessBindings = []v1.AccessBinding{
		{GroupSubject: "g1", Role: v1.RoleTenantOwner},
		{GroupSubject: "g3", Role: v1.RoleViewer},
	}
	wsH.OnUpdate(ws, wsUpdated)
	if idx.CanAccessNamespace("u", []string{"g2"}, "org-a-ws1-app") {
		t.Fatal("g2 should no longer have access after workspace update")
	}
	if !idx.CanAccessNamespace("u", []string{"g3"}, "org-a-ws1-app") {
		t.Fatal("g3 should have access after workspace update")
	}

	// Tombstone deletion of namespace & workspace.
	nsH.OnDelete(toolscache.DeletedFinalStateUnknown{Key: "org-a-ws1-db", Obj: ns2})
	if got := idx.AllowedNamespaces("u", []string{"g3"}); !slices.Equal(got, []string{"org-a-ws1-app"}) {
		t.Fatalf("after ns tombstone delete, AllowedNamespaces = %v", got)
	}
	wsH.OnDelete(toolscache.DeletedFinalStateUnknown{Key: "org-a-ws1", Obj: wsUpdated})
	if idx.CanAccessNamespace("u", []string{"g1"}, "org-a-ws1-app") {
		t.Fatal("access should be revoked after workspace tombstone delete")
	}
	if idx.CanAccessNamespace("system:serviceaccount:tenantry-operator:tenantry-proxy-probe", nil, "org-a-ws1-app") {
		t.Fatal("probe should not access namespace of deleted workspace")
	}

	// Concurrent reads and writes under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				idx.UpsertWorkspace(ws)
				idx.UpsertNamespace(ns1)
				_ = idx.AllowedWorkspaces("u", []string{"g1", "g2"})
				_ = idx.AllowedNamespaces("u", []string{"g1"})
				_ = idx.CanAccessNamespace("u", []string{"g1"}, "org-a-ws1-app")
				_, _ = idx.NamespaceWorkspace("org-a-ws1-app")
			}
		}()
	}
	wg.Wait()
}

func TestKubeTokenReviewer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var tr authenticationv1.TokenReview
		if err := json.NewDecoder(r.Body).Decode(&tr); err != nil {
			t.Errorf("decode TokenReview: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if tr.Spec.Token == "good-oidc-jwt" {
			tr.Status.Authenticated = true
			tr.Status.User = authenticationv1.UserInfo{
				Username: "oidc:sub-123",
				UID:      "u-123",
				Groups:   []string{"oidc:org_a:group_devs"},
			}
		} else {
			tr.Status.Authenticated = false
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tr)
	}))
	defer srv.Close()

	authClient, err := authenticationv1client.NewForConfig(&rest.Config{
		Host:          srv.URL,
		ContentConfig: rest.ContentConfig{ContentType: "application/json"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reviewer := &KubeTokenReviewer{Client: authClient.TokenReviews()}

	user, ok, err := reviewer.Review(context.Background(), "good-oidc-jwt")
	if err != nil || !ok || user == nil {
		t.Fatalf("Review(good) = (%+v, %v, %v), want authenticated", user, ok, err)
	}
	if user.Username != "oidc:sub-123" || user.UID != "u-123" || !slices.Equal(user.Groups, []string{"oidc:org_a:group_devs"}) {
		t.Fatalf("unexpected user: %+v", user)
	}

	user, ok, err = reviewer.Review(context.Background(), "invalid-jwt")
	if err != nil || ok || user != nil {
		t.Fatalf("Review(invalid) = (%+v, %v, %v), want unauthenticated", user, ok, err)
	}
}

func TestNamespaceWatchCanceledOnWorkspaceRevocation(t *testing.T) {
	for _, watchPath := range []string{"/api/v1/namespaces?watch=true", "/api/v1/watch/namespaces"} {
		t.Run(watchPath, func(t *testing.T) {
			h := newTestHarness(t, DefaultTokenCacheTTL)

			streamStarted := make(chan struct{})
			upstreamCanceled := make(chan struct{})
			h.upstream.mu.Lock()
			h.upstream.custom = func(w http.ResponseWriter, r *http.Request) bool {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("{\"type\":\"ADDED\"}\n"))
				w.(http.Flusher).Flush()
				close(streamStarted)
				<-r.Context().Done()
				close(upstreamCanceled)
				return true
			}
			h.upstream.mu.Unlock()

			req, err := http.NewRequest(http.MethodGet, h.proxySrv.URL+watchPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer joe-token")
			resp, err := h.proxySrv.Client().Do(req)
			if err != nil {
				t.Fatalf("start watch: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("watch status = %d, want 200", resp.StatusCode)
			}

			<-streamStarted
			buf := make([]byte, 64)
			n, err := resp.Body.Read(buf)
			if err != nil || !strings.Contains(string(buf[:n]), `"ADDED"`) {
				t.Fatalf("initial watch read = (%q, %v)", string(buf[:n]), err)
			}

			// Unrelated workspace change must NOT terminate joe's watch.
			h.index.UpsertWorkspace(&v1.PlatformWorkspace{
				ObjectMeta: metav1.ObjectMeta{Name: "acme-wind"},
				Spec: v1.PlatformWorkspaceSpec{
					AccessBindings: []v1.AccessBinding{
						{GroupSubject: "oidc:org_a:group_other", Role: v1.RoleViewer},
					},
				},
			})
			select {
			case <-upstreamCanceled:
				t.Fatal("watch was canceled by an unrelated workspace change")
			case <-time.After(50 * time.Millisecond):
			}

			// Start draining the response body; it should terminate promptly once revoked.
			bodyClosed := make(chan struct{})
			go func() {
				_, _ = io.ReadAll(resp.Body)
				close(bodyClosed)
			}()

			// Revoke joe's group from acme-solar -> watch must terminate immediately.
			h.index.UpsertWorkspace(&v1.PlatformWorkspace{
				ObjectMeta: metav1.ObjectMeta{Name: "acme-solar"},
				Spec: v1.PlatformWorkspaceSpec{
					AccessBindings: []v1.AccessBinding{
						{GroupSubject: "oidc:org_a:group_admins", Role: v1.RoleTenantOwner},
					},
				},
			})

			select {
			case <-upstreamCanceled:
			case <-time.After(2 * time.Second):
				t.Fatal("upstream watch context was not canceled after workspace revocation")
			}
			select {
			case <-bodyClosed:
			case <-time.After(2 * time.Second):
				t.Fatal("client watch stream did not close after workspace revocation")
			}
		})
	}

	// Empty watch (0 workspaces) also terminates when the user is granted a Workspace.
	t.Run("empty-watch-closes-on-grant", func(t *testing.T) {
		h := newTestHarness(t, DefaultTokenCacheTTL)

		req, _ := http.NewRequest(http.MethodGet, h.proxySrv.URL+"/api/v1/namespaces?watch=true", nil)
		req.Header.Set("Authorization", "Bearer nobody-token")
		resp, err := h.proxySrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()

		done := make(chan struct{})
		go func() {
			_, _ = io.ReadAll(resp.Body)
			close(done)
		}()

		h.index.UpsertWorkspace(&v1.PlatformWorkspace{
			ObjectMeta: metav1.ObjectMeta{Name: "org-z-new"},
			Spec: v1.PlatformWorkspaceSpec{
				AccessBindings: []v1.AccessBinding{
					{GroupSubject: "oidc:org_z:group_none", Role: v1.RoleViewer},
				},
			},
		})

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("empty watch did not terminate when user gained workspace access")
		}
	})
}
