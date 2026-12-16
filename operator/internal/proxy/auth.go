package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authenticationv1client "k8s.io/client-go/kubernetes/typed/authentication/v1"
)

const (
	// DefaultTokenCacheTTL is the default positive authentication cache TTL.
	DefaultTokenCacheTTL = 15 * time.Second

	bearerProtocolPrefix = "base64url.bearer.authorization.k8s.io."
	maxTokenCacheEntries = 4096
)

var wsProtocolHeader = textproto.CanonicalMIMEHeaderKey("Sec-WebSocket-Protocol")

// UserInfo holds the authenticated Kubernetes identity returned by TokenReview.
type UserInfo struct {
	Username string
	UID      string
	Groups   []string
}

func (u *UserInfo) clone() *UserInfo {
	if u == nil {
		return nil
	}
	return &UserInfo{
		Username: u.Username,
		UID:      u.UID,
		Groups:   slices.Clone(u.Groups),
	}
}

// TokenReviewer validates a raw bearer token against Kubernetes authentication.
type TokenReviewer interface {
	Review(ctx context.Context, token string) (*UserInfo, bool, error)
}

// KubeTokenReviewer calls Kubernetes authentication.k8s.io/v1 TokenReview.
type KubeTokenReviewer struct {
	Client authenticationv1client.TokenReviewInterface
}

// Review validates token via Kubernetes TokenReview.
func (k *KubeTokenReviewer) Review(ctx context.Context, token string) (*UserInfo, bool, error) {
	res, err := k.Client.Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{
			Token: token,
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return nil, false, err
	}
	if !res.Status.Authenticated || res.Status.User.Username == "" {
		return nil, false, nil
	}
	return &UserInfo{
		Username: res.Status.User.Username,
		UID:      res.Status.User.UID,
		Groups:   slices.Clone(res.Status.User.Groups),
	}, true, nil
}

type cachedUser struct {
	user      UserInfo
	expiresAt time.Time
}

// Authenticator extracts bearer tokens from HTTP and WebSocket requests,
// validates them via TokenReviewer, and caches positive results by SHA-256 hash
// of the token for a short TTL. Failed or unauthenticated tokens are never
// cached.
type Authenticator struct {
	reviewer TokenReviewer
	ttl      time.Duration
	now      func() time.Time

	mu    sync.RWMutex
	cache map[[32]byte]cachedUser
}

// NewAuthenticator creates an Authenticator with the given TokenReviewer and
// positive cache TTL. A non-positive TTL disables caching.
func NewAuthenticator(reviewer TokenReviewer, ttl time.Duration) *Authenticator {
	if ttl < 0 {
		ttl = 0
	}
	return &Authenticator{
		reviewer: reviewer,
		ttl:      ttl,
		now:      time.Now,
		cache:    make(map[[32]byte]cachedUser),
	}
}

// AuthenticateRequest extracts and validates the bearer token from r.
// Returns (user, true, nil) on success, (nil, false, nil) if unauthenticated or
// missing/malformed credentials, and (nil, false, err) if the upstream
// TokenReview call itself failed.
func (a *Authenticator) AuthenticateRequest(r *http.Request) (*UserInfo, bool, error) {
	token, ok := extractBearerToken(r)
	if !ok || token == "" {
		return nil, false, nil
	}

	key := sha256.Sum256([]byte(token))
	if a.ttl > 0 {
		now := a.now()
		a.mu.RLock()
		entry, found := a.cache[key]
		a.mu.RUnlock()
		if found && now.Before(entry.expiresAt) {
			return entry.user.clone(), true, nil
		}
	}

	user, authenticated, err := a.reviewer.Review(r.Context(), token)
	if err != nil {
		return nil, false, err
	}
	if !authenticated || user == nil || user.Username == "" {
		return nil, false, nil
	}

	cloned := user.clone()
	if a.ttl > 0 {
		now := a.now()
		a.mu.Lock()
		if len(a.cache) >= maxTokenCacheEntries {
			for k, v := range a.cache {
				if !now.Before(v.expiresAt) {
					delete(a.cache, k)
				}
			}
			if len(a.cache) >= maxTokenCacheEntries {
				clear(a.cache)
			}
		}
		a.cache[key] = cachedUser{
			user:      *cloned.clone(),
			expiresAt: now.Add(a.ttl),
		}
		a.mu.Unlock()
	}

	return cloned, true, nil
}

// extractBearerToken retrieves a bearer token from either the Authorization
// header or the Kubernetes WebSocket bearer subprotocol
// ("base64url.bearer.authorization.k8s.io.<b64url>").
func extractBearerToken(r *http.Request) (string, bool) {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		if token := strings.TrimSpace(auth[7:]); token != "" {
			return token, true
		}
		return "", false
	}
	if isWebSocketRequest(r) {
		token, err := extractWebSocketBearerToken(r.Header)
		if err != nil || token == "" {
			return "", false
		}
		return token, true
	}
	return "", false
}

func isWebSocketRequest(r *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, conn := range r.Header.Values("Connection") {
		for _, part := range strings.Split(conn, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "upgrade") {
				return true
			}
		}
	}
	return false
}

func extractWebSocketBearerToken(h http.Header) (string, error) {
	var token string
	sawToken := false
	otherProtocols := 0

	for _, hdr := range h[wsProtocolHeader] {
		for _, proto := range strings.Split(hdr, ",") {
			proto = strings.TrimSpace(proto)
			if proto == "" {
				continue
			}
			if !strings.HasPrefix(proto, bearerProtocolPrefix) {
				otherProtocols++
				continue
			}
			if sawToken {
				return "", errors.New("multiple websocket bearer tokens")
			}
			sawToken = true
			encoded := strings.TrimPrefix(proto, bearerProtocolPrefix)
			if encoded == "" {
				return "", errors.New("empty websocket bearer token")
			}
			decoded, err := base64.RawURLEncoding.DecodeString(encoded)
			if err != nil {
				return "", errors.New("invalid base64url websocket bearer token")
			}
			if !utf8.Valid(decoded) {
				return "", errors.New("non-utf8 websocket bearer token")
			}
			token = string(decoded)
		}
	}
	if !sawToken {
		return "", nil
	}
	// Kubernetes requires at least one non-auth subprotocol so the server can
	// negotiate a valid WebSocket subprotocol without echoing the bearer token.
	if otherProtocols == 0 {
		return "", errors.New("missing additional websocket subprotocol")
	}
	return token, nil
}

// stripWebSocketBearerProtocols removes any Kubernetes bearer-token
// subprotocols from Sec-WebSocket-Protocol so upstream kube-apiserver never
// authenticates a proxied connection with the client's bearer token.
func stripWebSocketBearerProtocols(h http.Header) {
	vals, ok := h[wsProtocolHeader]
	if !ok {
		return
	}
	var kept []string
	changed := false
	for _, hdr := range vals {
		for _, proto := range strings.Split(hdr, ",") {
			proto = strings.TrimSpace(proto)
			if proto == "" {
				continue
			}
			if strings.HasPrefix(proto, bearerProtocolPrefix) {
				changed = true
				continue
			}
			kept = append(kept, proto)
		}
	}
	if !changed {
		return
	}
	if len(kept) == 0 {
		delete(h, wsProtocolHeader)
		return
	}
	h.Set(wsProtocolHeader, strings.Join(kept, ","))
}
