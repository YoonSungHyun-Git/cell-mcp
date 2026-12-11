package membrane

import (
	"crypto/rand"
	"encoding/base64"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// requestGuard applies browser-facing protections to every upstream HTTP endpoint:
//   - Host allowlist (blocks DNS rebinding against loopback-bound gateways)
//   - Origin check (blocks cross-site requests from web pages)
type requestGuard struct {
	allowAnyHost   bool
	allowedHosts   map[string]bool
	allowAnyOrigin bool
	allowedOrigins map[string]bool
}

func newRequestGuard(listenAddr string, allowedHosts, allowedOrigins []string) *requestGuard {
	g := &requestGuard{
		allowedHosts:   make(map[string]bool),
		allowedOrigins: make(map[string]bool),
	}

	switch {
	case len(allowedHosts) == 1 && strings.TrimSpace(allowedHosts[0]) == "*":
		g.allowAnyHost = true
	case len(allowedHosts) > 0:
		for _, h := range allowedHosts {
			if h = normalizeHostName(h); h != "" {
				g.allowedHosts[h] = true
			}
		}
	case IsLoopbackListenAddr(listenAddr):
		for _, h := range []string{"localhost", "127.0.0.1", "::1"} {
			g.allowedHosts[h] = true
		}
	default:
		// Bound to a non-loopback address: clients reach it by arbitrary names/IPs,
		// so rely on bearer auth (required for non-loopback binds) instead of Host pinning.
		g.allowAnyHost = true
	}

	if len(allowedOrigins) == 1 && strings.TrimSpace(allowedOrigins[0]) == "*" {
		g.allowAnyOrigin = true
	} else {
		for _, o := range allowedOrigins {
			if o = strings.TrimRight(strings.ToLower(strings.TrimSpace(o)), "/"); o != "" {
				g.allowedOrigins[o] = true
			}
		}
	}
	return g
}

func (g *requestGuard) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.hostAllowed(r.Host) {
			http.Error(w, "forbidden: host not allowed", http.StatusForbidden)
			return
		}
		if !g.originAllowed(r) {
			http.Error(w, "forbidden: cross-origin request not allowed", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (g *requestGuard) hostAllowed(hostHeader string) bool {
	if g.allowAnyHost {
		return true
	}
	return g.allowedHosts[normalizeHostName(hostHeader)]
}

func (g *requestGuard) originAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" || g.allowAnyOrigin {
		// Non-browser clients (MCP SDKs, curl) and same-origin GETs send no Origin.
		return true
	}
	if g.allowedOrigins[strings.TrimRight(strings.ToLower(origin), "/")] {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false // includes the opaque "null" origin
	}
	return strings.EqualFold(u.Host, r.Host)
}

// requireJSON rejects non-JSON request bodies so cross-site "simple" requests
// (text/plain, form posts) cannot reach state-changing endpoints.
func requireJSON(w http.ResponseWriter, r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		http.Error(w, "unsupported media type: Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	return true
}

func normalizeHostName(hostport string) string {
	h := strings.TrimSpace(strings.ToLower(hostport))
	if h == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.TrimSuffix(strings.Trim(h, "[]"), ".")
}

// IsLoopbackListenAddr reports whether addr (host:port or host) names a loopback interface.
func IsLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		host = strings.TrimSpace(addr)
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// newCSPNonce returns a random base64 nonce for the dashboard's inline script.
func newCSPNonce() string {
	var b [18]byte
	_, _ = rand.Read(b[:])
	return base64.StdEncoding.EncodeToString(b[:])
}
