package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"

	v1 "github.com/thaihoc1310/tenantry/operator/api/v1alpha1"
)

type directiveContextKey struct{}

type proxyDirective struct {
	impersonate bool
	user        *UserInfo
	path        string
	rawQuery    string
}

// Handler is the deny-by-default Kubernetes API reverse proxy HTTP handler.
type Handler struct {
	index        *Index
	auth         *Authenticator
	reverseProxy *httputil.ReverseProxy
	log          logr.Logger
}

// NewHandler builds a Handler forwarding authorized requests to upstream using
// transport (typically created by rest.TransportFor with the proxy's own
// ServiceAccount credentials).
func NewHandler(upstream *url.URL, transport http.RoundTripper, index *Index, auth *Authenticator, log logr.Logger) *Handler {
	basePath := strings.TrimRight(upstream.Path, "/")
	h := &Handler{
		index: index,
		auth:  auth,
		log:   log,
	}
	h.reverseProxy = &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			// Always sanitize incoming authentication and impersonation headers
			// before attaching proxy-controlled headers.
			stripImpersonationHeaders(pr.Out.Header)
			pr.Out.Header.Del("Authorization")
			stripWebSocketBearerProtocols(pr.Out.Header)

			dir, _ := pr.In.Context().Value(directiveContextKey{}).(proxyDirective)
			if dir.path != "" {
				pr.Out.URL.Path = basePath + dir.path
				pr.Out.URL.RawPath = ""
			}
			pr.Out.URL.RawQuery = dir.rawQuery

			if dir.impersonate && dir.user != nil {
				pr.Out.Header.Set("Impersonate-User", dir.user.Username)
				for _, g := range dir.user.Groups {
					if g != "" {
						pr.Out.Header.Add("Impersonate-Group", g)
					}
				}
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			h.log.Error(err, "upstream proxy error", "method", r.Method, "path", r.URL.Path)
			writeStatus(w, http.StatusBadGateway, metav1.StatusReasonServiceUnavailable, "upstream API server error")
		},
	}
	return h
}

// ServeHTTP authenticates and classifies every request against the strict
// allow-list, rejecting all unmatched paths with 403 Forbidden.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Local health endpoints require no authentication.
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		switch r.URL.Path {
		case "/healthz":
			writePlain(w, r.Method, http.StatusOK, "ok\n")
			return
		case "/readyz":
			if h.index.Synced() {
				writePlain(w, r.Method, http.StatusOK, "ok\n")
			} else {
				writePlain(w, r.Method, http.StatusServiceUnavailable, "informers not synced\n")
			}
			return
		}
	}

	user, ok, err := h.auth.AuthenticateRequest(r)
	if err != nil {
		h.log.Error(err, "TokenReview failed")
		writeStatus(w, http.StatusServiceUnavailable, metav1.StatusReasonServiceUnavailable, "authentication service unavailable")
		return
	}
	if !ok {
		writeStatus(w, http.StatusUnauthorized, metav1.StatusReasonUnauthorized, "Unauthorized")
		return
	}

	cleanPath, segs, valid := normalizePath(r.URL)
	if !valid {
		writeStatus(w, http.StatusForbidden, metav1.StatusReasonForbidden, "forbidden")
		return
	}

	// 1. Discovery & Self-check (impersonated passthrough).
	if isDiscoveryRequest(r.Method, segs) || isSelfCheckRequest(r.Method, segs) {
		h.forward(w, r, proxyDirective{
			impersonate: true,
			user:        user,
			path:        cleanPath,
			rawQuery:    r.URL.RawQuery,
		})
		return
	}

	// 2. Namespace collection: LIST & WATCH.
	if isNamespaceCollection(r.Method, segs) {
		legacyWatch := len(segs) == 4 && segs[2] == "watch"
		h.handleNamespaceCollection(w, r, user, cleanPath, legacyWatch)
		return
	}

	// 3. Namespace CREATE (POST /api/v1/namespaces).
	if r.Method == http.MethodPost && len(segs) == 3 && segs[0] == "api" && segs[1] == "v1" && segs[2] == "namespaces" {
		h.forward(w, r, proxyDirective{
			impersonate: true,
			user:        user,
			path:        cleanPath,
			rawQuery:    r.URL.RawQuery,
		})
		return
	}

	// 4. Single Namespace GET/HEAD (proxy SA read-only) or DELETE (impersonated).
	if len(segs) == 4 && segs[0] == "api" && segs[1] == "v1" && segs[2] == "namespaces" {
		ns := segs[3]
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			if !h.index.CanAccessNamespace(user.Username, user.Groups, ns) {
				writeStatus(w, http.StatusForbidden, metav1.StatusReasonForbidden, fmt.Sprintf("namespaces %q is forbidden", ns))
				return
			}
			h.forward(w, r, proxyDirective{
				impersonate: false,
				path:        cleanPath,
				rawQuery:    r.URL.RawQuery,
			})
			return
		case http.MethodDelete:
			if !h.index.CanAccessNamespace(user.Username, user.Groups, ns) {
				writeStatus(w, http.StatusForbidden, metav1.StatusReasonForbidden, fmt.Sprintf("namespaces %q is forbidden", ns))
				return
			}
			h.forward(w, r, proxyDirective{
				impersonate: true,
				user:        user,
				path:        cleanPath,
				rawQuery:    r.URL.RawQuery,
			})
			return
		default:
			writeStatus(w, http.StatusForbidden, metav1.StatusReasonForbidden, "forbidden")
			return
		}
	}

	// 5. Namespaced resources (core v1 and grouped APIs, including watch endpoints).
	if ns, ok := extractNamespacedResourceTarget(r.Method, segs); ok {
		if !h.index.CanAccessNamespace(user.Username, user.Groups, ns) {
			writeStatus(w, http.StatusForbidden, metav1.StatusReasonForbidden, fmt.Sprintf("access to namespace %q is forbidden", ns))
			return
		}
		h.forward(w, r, proxyDirective{
			impersonate: true,
			user:        user,
			path:        cleanPath,
			rawQuery:    r.URL.RawQuery,
		})
		return
	}

	// 6. Headlamp-safe empty Node list (GET/HEAD /api/v1/nodes, non-watch only).
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		len(segs) == 3 && segs[0] == "api" && segs[1] == "v1" && segs[2] == "nodes" &&
		!isWatchQuery(r.URL.Query()) {
		h.writeEmptyNodeList(w, r)
		return
	}

	// 7. Default deny: every other cluster-scoped or unmatched path is forbidden.
	writeStatus(w, http.StatusForbidden, metav1.StatusReasonForbidden, "forbidden")
}

func (h *Handler) handleNamespaceCollection(w http.ResponseWriter, r *http.Request, user *UserInfo, cleanPath string, legacyWatch bool) {
	q := r.URL.Query()
	isWatch := legacyWatch || isWatchQuery(q)

	if rawFS := strings.TrimSpace(q.Get("fieldSelector")); rawFS != "" {
		sel, err := fields.ParseSelector(rawFS)
		if err != nil {
			writeStatus(w, http.StatusBadRequest, metav1.StatusReasonBadRequest, "invalid fieldSelector")
			return
		}
		var safeTerms []fields.Selector
		for _, req := range sel.Requirements() {
			switch req.Field {
			case "metadata.name":
				if req.Operator == selection.Equals || req.Operator == selection.DoubleEquals {
					if !h.index.CanAccessNamespace(user.Username, user.Groups, req.Value) {
						writeStatus(w, http.StatusForbidden, metav1.StatusReasonForbidden, fmt.Sprintf("namespaces %q is forbidden", req.Value))
						return
					}
					safeTerms = append(safeTerms, fields.OneTermEqualSelector(req.Field, req.Value))
				}
				// Drop non-equality metadata.name selectors so callers cannot
				// probe or attempt to bypass filtering.
			case "status.phase":
				switch req.Operator {
				case selection.Equals, selection.DoubleEquals:
					safeTerms = append(safeTerms, fields.OneTermEqualSelector(req.Field, req.Value))
				case selection.NotEquals:
					safeTerms = append(safeTerms, fields.OneTermNotEqualSelector(req.Field, req.Value))
				}
			}
		}
		if len(safeTerms) == 0 {
			q.Del("fieldSelector")
		} else {
			q.Set("fieldSelector", fields.AndSelectors(safeTerms...).String())
		}
	}

	userLabelSelector := strings.TrimSpace(q.Get("labelSelector"))
	if userLabelSelector != "" {
		if _, err := labels.Parse(userLabelSelector); err != nil {
			writeStatus(w, http.StatusBadRequest, metav1.StatusReasonBadRequest, "invalid labelSelector")
			return
		}
	}

	allowed := h.index.AllowedWorkspaces(user.Username, user.Groups)
	if isWatch {
		watchCtx, cancel := h.watchContext(r.Context(), user, allowed)
		defer cancel()
		r = r.WithContext(watchCtx)
	}
	if len(allowed) == 0 {
		if isWatch {
			serveEmptyWatch(w, r)
			return
		}
		h.writeEmptyNamespaceList(w, r)
		return
	}

	mandatory := fmt.Sprintf("%s in (%s)", v1.LabelWorkspace, strings.Join(allowed, ","))
	if userLabelSelector != "" {
		q.Set("labelSelector", mandatory+","+userLabelSelector)
	} else {
		q.Set("labelSelector", mandatory)
	}

	h.forward(w, r, proxyDirective{
		impersonate: false,
		path:        cleanPath,
		rawQuery:    q.Encode(),
	})
}

// watchContext derives a context that is canceled as soon as the caller's
// AllowedWorkspaces set changes in the index, forcing active namespace watches
// to terminate and re-authorize on reconnect.
func (h *Handler) watchContext(parent context.Context, user *UserInfo, capturedAllowed []string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		defer cancel()
		for {
			ch := h.index.Subscribe()
			if !slices.Equal(h.index.AllowedWorkspaces(user.Username, user.Groups), capturedAllowed) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ch:
			}
		}
	}()
	return ctx, cancel
}

func (h *Handler) forward(w http.ResponseWriter, r *http.Request, dir proxyDirective) {
	ctx := context.WithValue(r.Context(), directiveContextKey{}, dir)
	h.reverseProxy.ServeHTTP(w, r.WithContext(ctx))
}

func (h *Handler) writeEmptyNamespaceList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if wantsTable(r.Header.Get("Accept")) {
		_ = json.NewEncoder(w).Encode(emptyTable())
		return
	}
	_ = json.NewEncoder(w).Encode(corev1.NamespaceList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "NamespaceList",
		},
		ListMeta: metav1.ListMeta{
			ResourceVersion: "0",
		},
		Items: []corev1.Namespace{},
	})
}

func (h *Handler) writeEmptyNodeList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if wantsTable(r.Header.Get("Accept")) {
		_ = json.NewEncoder(w).Encode(emptyTable())
		return
	}
	_ = json.NewEncoder(w).Encode(corev1.NodeList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "NodeList",
		},
		ListMeta: metav1.ListMeta{
			ResourceVersion: "0",
		},
		Items: []corev1.Node{},
	})
}

func emptyTable() metav1.Table {
	return metav1.Table{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "meta.k8s.io/v1",
			Kind:       "Table",
		},
		ListMeta: metav1.ListMeta{
			ResourceVersion: "0",
		},
		ColumnDefinitions: []metav1.TableColumnDefinition{
			{Name: "Name", Type: "string", Format: "name"},
			{Name: "Status", Type: "string"},
			{Name: "Age", Type: "string"},
		},
		Rows: []metav1.TableRow{},
	}
}

func serveEmptyWatch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	<-r.Context().Done()
}

func stripImpersonationHeaders(h http.Header) {
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "impersonate-") {
			delete(h, k)
		}
	}
}

// normalizePath rejects path traversal, encoded slashes/dots, and double
// slashes, returning a clean leading-slash path and its non-empty segments.
func normalizePath(u *url.URL) (string, []string, bool) {
	raw := u.RawPath
	if raw == "" {
		raw = u.EscapedPath()
	}
	lowerRaw := strings.ToLower(raw)
	if strings.Contains(lowerRaw, "%2f") ||
		strings.Contains(lowerRaw, "%5c") ||
		strings.Contains(lowerRaw, "%2e") ||
		strings.Contains(lowerRaw, "%00") {
		return "", nil, false
	}

	p := u.Path
	if !strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsRune(p, 0) || strings.Contains(p, "//") {
		return "", nil, false
	}
	if len(p) > 1 && strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	if p == "/" {
		return "/", nil, true
	}
	segs := strings.Split(p[1:], "/")
	for _, s := range segs {
		if s == "" || s == "." || s == ".." {
			return "", nil, false
		}
	}
	return p, segs, true
}

func isDiscoveryRequest(method string, segs []string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	switch len(segs) {
	case 1:
		return segs[0] == "version" || segs[0] == "api" || segs[0] == "apis" || segs[0] == "livez"
	case 2:
		return (segs[0] == "api" && segs[1] == "v1") ||
			segs[0] == "apis" ||
			(segs[0] == "openapi" && (segs[1] == "v2" || segs[1] == "v3"))
	case 3:
		return segs[0] == "apis" || (segs[0] == "openapi" && segs[1] == "v3")
	default:
		return len(segs) > 3 && segs[0] == "openapi" && segs[1] == "v3"
	}
}

func isSelfCheckRequest(method string, segs []string) bool {
	if method != http.MethodPost || len(segs) != 4 || segs[0] != "apis" || segs[2] != "v1" {
		return false
	}
	switch segs[1] {
	case "authorization.k8s.io":
		return segs[3] == "selfsubjectaccessreviews" || segs[3] == "selfsubjectrulesreviews"
	case "authentication.k8s.io":
		return segs[3] == "selfsubjectreviews"
	default:
		return false
	}
}

func isNamespaceCollection(method string, segs []string) bool {
	if len(segs) == 3 && segs[0] == "api" && segs[1] == "v1" && segs[2] == "namespaces" {
		return method == http.MethodGet || method == http.MethodHead
	}
	if len(segs) == 4 && segs[0] == "api" && segs[1] == "v1" && segs[2] == "watch" && segs[3] == "namespaces" {
		return method == http.MethodGet
	}
	return false
}

// extractNamespacedResourceTarget matches:
//   - /api/v1/namespaces/<ns>/<resource>...            (excluding status/finalize)
//   - /api/v1/watch/namespaces/<ns>/<resource>...      (GET only, excluding status/finalize)
//   - /apis/<group>/<version>/namespaces/<ns>/<res>...
//   - /apis/<group>/<version>/watch/namespaces/<ns>/<res>... (GET only)
func extractNamespacedResourceTarget(method string, segs []string) (string, bool) {
	if len(segs) >= 5 && segs[0] == "api" && segs[1] == "v1" && segs[2] == "namespaces" {
		if segs[4] == "status" || segs[4] == "finalize" {
			return "", false
		}
		return segs[3], true
	}
	if method == http.MethodGet && len(segs) >= 6 && segs[0] == "api" && segs[1] == "v1" && segs[2] == "watch" && segs[3] == "namespaces" {
		if segs[5] == "status" || segs[5] == "finalize" {
			return "", false
		}
		return segs[4], true
	}
	if len(segs) >= 6 && segs[0] == "apis" && segs[3] == "namespaces" {
		return segs[4], true
	}
	if method == http.MethodGet && len(segs) >= 7 && segs[0] == "apis" && segs[3] == "watch" && segs[4] == "namespaces" {
		return segs[5], true
	}
	return "", false
}

func isWatchQuery(q url.Values) bool {
	vals, ok := q["watch"]
	if !ok || len(vals) == 0 {
		return false
	}
	v := strings.TrimSpace(vals[len(vals)-1])
	if v == "" {
		return true
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}

func wantsTable(accept string) bool {
	for _, part := range strings.Split(accept, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		return strings.Contains(part, "as=Table")
	}
	return false
}

func writePlain(w http.ResponseWriter, method string, code int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	if method != http.MethodHead {
		_, _ = w.Write([]byte(body))
	}
}

func writeStatus(w http.ResponseWriter, code int, reason metav1.StatusReason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(metav1.Status{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Status",
		},
		Status:  metav1.StatusFailure,
		Message: message,
		Reason:  reason,
		Code:    int32(code),
	})
}
