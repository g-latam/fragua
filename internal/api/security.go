package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/g-latam/fragua/internal/state"
)

const (
	// MinBearerTokenLength enforces a strong local API bearer token (never anonymous local access).
	MinBearerTokenLength = 24

	// ActorHeader carries the explicit human operator identity for mutating local API requests.
	ActorHeader = "X-Fragua-Actor"

	// ActorTypeHeader optionally declares the caller actor class; non-human values are rejected fail-closed.
	ActorTypeHeader = "X-Fragua-Actor-Type"

	maxActorHeaderLength = 128
)

// Sentinel errors returned by local API security validation and middleware.
var (
	ErrNonLoopbackAddress    = errors.New("api: non-loopback bind address forbidden")
	ErrInvalidAuthConfig     = errors.New("api: invalid authentication configuration")
	ErrUnauthorized          = errors.New("api: unauthorized")
	ErrForbiddenHost         = errors.New("api: forbidden host header")
	ErrForbiddenOrigin       = errors.New("api: forbidden cross-origin request")
	ErrUnsupportedMediaType  = errors.New("api: content-type must be application/json")
	ErrMissingActor          = errors.New("api: missing or invalid X-Fragua-Actor header")
	ErrSelfApprovalForbidden = errors.New("api: non-human actor cannot issue approvals")
)

type actorContextKey struct{}

// ActorFromContext returns the validated X-Fragua-Actor identity attached by SecurityMiddleware.
func ActorFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(actorContextKey{}).(string)
	return v
}

// AuthConfig configures mandatory bearer token authentication for the local API.
type AuthConfig struct {
	BearerToken string
}

// Validate enforces a strong, non-empty, whitespace-free bearer token of at least MinBearerTokenLength bytes.
func (c AuthConfig) Validate() error {
	if len(c.BearerToken) < MinBearerTokenLength {
		return fmt.Errorf("%w: bearer token must be at least %d characters", ErrInvalidAuthConfig, MinBearerTokenLength)
	}
	for i := 0; i < len(c.BearerToken); i++ {
		b := c.BearerToken[i]
		if b <= 0x20 || b == 0x7f {
			return fmt.Errorf("%w: bearer token must not contain whitespace or control characters", ErrInvalidAuthConfig)
		}
	}
	return nil
}

// ValidateLoopbackAddr strictly permits ONLY loopback bind addresses:
// 127.0.0.1:<port>, [::1]:<port>, or localhost:<port>.
// It fails closed on wildcards (0.0.0.0, [::], empty host ":8080"), LAN IPs, external hostnames,
// IPv4-mapped IPv6 addresses, zone IDs, schemes, whitespace, or invalid ports.
func ValidateLoopbackAddr(addr string) error {
	if addr == "" || strings.TrimSpace(addr) != addr {
		return fmt.Errorf("%w: address %q must be a non-empty trimmed host:port", ErrNonLoopbackAddress, addr)
	}
	if strings.Contains(addr, "://") {
		return fmt.Errorf("%w: address %q must not include a URL scheme", ErrNonLoopbackAddress, addr)
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%w: invalid host:port %q: %v", ErrNonLoopbackAddress, addr, err)
	}
	if host == "" {
		return fmt.Errorf("%w: empty bind host in %q is forbidden", ErrNonLoopbackAddress, addr)
	}
	if !isValidPort(portStr) {
		return fmt.Errorf("%w: invalid port %q in %q", ErrNonLoopbackAddress, portStr, addr)
	}
	if !isAllowedLoopbackHostOnly(host) {
		return fmt.Errorf("%w: host %q is not an allowed loopback address", ErrNonLoopbackAddress, host)
	}
	return nil
}

// ValidateHumanActor enforces the anti-self-approval invariant: ONLY state.ActorHuman may issue approvals.
func ValidateHumanActor(actorType state.ActorType) error {
	if actorType != state.ActorHuman {
		return fmt.Errorf("%w: actor_type %q is forbidden from issuing approvals", ErrSelfApprovalForbidden, actorType)
	}
	return nil
}

// constantTimeBearerMatch compares an Authorization header against expectedToken in constant time.
func constantTimeBearerMatch(authHeader, expectedToken string) bool {
	if expectedToken == "" {
		return false
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(authHeader, prefix) {
		return false
	}
	provided := authHeader[len(prefix):]
	if provided == "" {
		return false
	}
	// Compare fixed-size SHA-256 digests first so timing does not leak expectedToken length,
	// then confirm exact byte equality with subtle.ConstantTimeCompare.
	providedDigest := sha256.Sum256([]byte(provided))
	expectedDigest := sha256.Sum256([]byte(expectedToken))
	digestMatch := subtle.ConstantTimeCompare(providedDigest[:], expectedDigest[:]) == 1
	rawMatch := subtle.ConstantTimeCompare([]byte(provided), []byte(expectedToken)) == 1
	return digestMatch && rawMatch
}

// SecurityMiddleware enforces fail-closed local API security invariants on all endpoints:
//   - Security response headers (nosniff, DENY framing, no-store, no CORS)
//   - Strict loopback Host header allowlist (defeats DNS rebinding)
//   - Constant-time Bearer token authentication on ALL endpoints (no anonymous access)
//   - Loopback-only Origin & Sec-Fetch-Site anti-CSRF/cross-origin checks
//   - Application/json Content-Type and non-empty X-Fragua-Actor on mutating methods
func SecurityMiddleware(auth AuthConfig) (func(http.Handler) http.Handler, error) {
	if err := auth.Validate(); err != nil {
		return nil, err
	}
	expectedToken := auth.BearerToken

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			setSecurityHeaders(w)

			// 1. Strict Host header allowlist (DNS rebinding defense).
			if !isAllowedLoopbackHost(r.Host) {
				writeJSONError(w, http.StatusForbidden, "forbidden_host", "host header is not an allowed loopback address")
				return
			}

			// 2. Mandatory constant-time Bearer token auth on ALL endpoints.
			if !constantTimeBearerMatch(r.Header.Get("Authorization"), expectedToken) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="fragua-local"`)
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "valid bearer token required")
				return
			}

			// 3. Cross-origin / anti-CSRF Origin and Sec-Fetch-Site checks.
			if origin := r.Header.Get("Origin"); origin != "" {
				if !isAllowedLoopbackOrigin(origin) {
					writeJSONError(w, http.StatusForbidden, "forbidden_origin", "cross-origin requests are forbidden")
					return
				}
			}
			if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" {
				if !isAllowedSecFetchSite(sfs) {
					writeJSONError(w, http.StatusForbidden, "forbidden_cross_site", "cross-site requests are forbidden")
					return
				}
			}

			// 4. Mutating method protections (POST, PUT, PATCH, DELETE).
			if isMutatingMethod(r.Method) {
				if !isJSONContentType(r.Header.Get("Content-Type")) {
					writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
					return
				}
				actor, err := parseActorHeader(r.Header.Get(ActorHeader))
				if err != nil {
					writeJSONError(w, http.StatusBadRequest, "missing_actor", err.Error())
					return
				}
				if rawType := strings.TrimSpace(r.Header.Get(ActorTypeHeader)); rawType != "" {
					if err := ValidateHumanActor(state.ActorType(rawType)); err != nil {
						writeJSONError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
						return
					}
				}
				r = r.WithContext(context.WithValue(r.Context(), actorContextKey{}, actor))
			}

			next.ServeHTTP(w, r)
		})
	}, nil
}

func setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func isJSONContentType(ct string) bool {
	if strings.TrimSpace(ct) == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	return strings.EqualFold(mediaType, "application/json")
}

func parseActorHeader(raw string) (string, error) {
	actor := strings.TrimSpace(raw)
	if actor == "" {
		return "", fmt.Errorf("%w: %s header is required", ErrMissingActor, ActorHeader)
	}
	if len(actor) > maxActorHeaderLength {
		return "", fmt.Errorf("%w: %s exceeds maximum length %d", ErrMissingActor, ActorHeader, maxActorHeaderLength)
	}
	for i := 0; i < len(actor); i++ {
		if actor[i] < 0x20 || actor[i] == 0x7f {
			return "", fmt.Errorf("%w: %s contains control character", ErrMissingActor, ActorHeader)
		}
	}
	return actor, nil
}

func isValidPort(portStr string) bool {
	if portStr == "" {
		return false
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return false
		}
	}
	p, err := strconv.Atoi(portStr)
	if err != nil {
		return false
	}
	return p >= 0 && p <= 65535
}

func isAllowedLoopbackHostOnly(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	if ip.Zone() != "" || ip.Is4In6() {
		return false
	}
	return ip == netip.AddrFrom4([4]byte{127, 0, 0, 1}) || ip == netip.IPv6Loopback()
}

func isAllowedLoopbackHost(hostHeader string) bool {
	if hostHeader == "" || strings.TrimSpace(hostHeader) != hostHeader {
		return false
	}
	for i := 0; i < len(hostHeader); i++ {
		b := hostHeader[i]
		if b <= 0x20 || b == 0x7f || b == '/' || b == '@' || b == '\\' {
			return false
		}
	}

	// Bracketed IPv6 literal with or without port: "[::1]" or "[::1]:8080".
	if strings.HasPrefix(hostHeader, "[") {
		if strings.HasSuffix(hostHeader, "]") {
			inner := hostHeader[1 : len(hostHeader)-1]
			return isAllowedLoopbackHostOnly(inner) && strings.Contains(inner, ":")
		}
		host, portStr, err := net.SplitHostPort(hostHeader)
		if err != nil || !isValidPort(portStr) {
			return false
		}
		return isAllowedLoopbackHostOnly(host) && strings.Contains(host, ":")
	}

	// Host with port: "127.0.0.1:8080" or "localhost:8080".
	if strings.Contains(hostHeader, ":") {
		host, portStr, err := net.SplitHostPort(hostHeader)
		if err != nil || !isValidPort(portStr) {
			return false
		}
		return isAllowedLoopbackHostOnly(host)
	}

	// Bare host without port: "127.0.0.1" or "localhost".
	return isAllowedLoopbackHostOnly(hostHeader)
}

func isAllowedLoopbackOrigin(originHeader string) bool {
	if originHeader == "" || strings.TrimSpace(originHeader) != originHeader {
		return false
	}
	u, err := url.Parse(originHeader)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Host == "" {
		return false
	}
	return isAllowedLoopbackHost(u.Host)
}

func isAllowedSecFetchSite(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "same-origin", "same-site", "none":
		return true
	default:
		return false
	}
}

type apiErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, apiErrorResponse{
		Error:   code,
		Message: message,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
