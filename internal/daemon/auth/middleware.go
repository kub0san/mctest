package auth

import (
	"net/http"
	"strings"
)

// Protect enforces the loopback Host and Origin policy without requiring a
// credential. /health and ticket-authenticated WebSocket upgrades use it; the
// WS ticket itself is presented in the first frame, never in a header or URL.
// It also answers CORS preflights, so OPTIONS never reaches the auth check.
func Protect(port int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !allowedHost(r.Host) {
				http.Error(w, "FORBIDDEN_HOST", http.StatusForbidden)
				return
			}
			origin := r.Header.Get("Origin")
			if !AllowedOrigin(origin, port) {
				http.Error(w, "FORBIDDEN_ORIGIN", http.StatusForbidden)
				return
			}
			if origin != "" {
				h := w.Header()
				h.Set("Access-Control-Allow-Origin", origin)
				h.Add("Vary", "Origin")
				h.Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
				h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Mctest-Session")
			}
			if r.Method == http.MethodOptions && origin != "" {
				w.Header().Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// Middleware authenticates every request: loopback Host, sane Origin, bearer
// token -> Principal in the request context. It never reads identity from
// client-supplied headers; such headers are simply ignored.
func Middleware(a *Authenticator, port int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return Protect(port)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || token == "" {
				http.Error(w, "UNAUTHORIZED: bearer token required", http.StatusUnauthorized)
				return
			}
			cred, err := a.Verify(token)
			if err != nil {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
			p := Principal{CredentialID: cred.ID, Class: cred.Class, AllowBuild: cred.AllowBuild}
			next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
		}))
	}
}

// allowedHost accepts only loopback names (any port): the daemon binds
// 127.0.0.1 and must never be reachable under a foreign Host header.
func allowedHost(host string) bool {
	h := host
	if i := strings.LastIndex(host, ":"); i >= 0 {
		h = host[:i]
	}
	return h == "127.0.0.1" || h == "localhost" || h == "[::1]"
}

// AllowedOrigin is the single origin policy for HTTP and WS. An absent Origin
// (CLI/MCP) is allowed; loopback on the daemon port is the browser fallback;
// the Wails runtime origins are allowed for the desktop app.
func AllowedOrigin(origin string, port int) bool {
	switch origin {
	case "":
		return true // non-browser clients send no Origin
	case "http://127.0.0.1:" + itoa(port), "http://localhost:" + itoa(port):
		return true // local browser fallback
	case "http://localhost:34115":
		return true // Wails v3 dev-server origin
	case "http://127.0.0.1:9245", "http://localhost:9245":
		return true // Vite dev server (app/frontend/vite.config.ts)
	case "wails://wails", "http://wails.localhost":
		return true // VERIFY-AT-P3: Wails v3 production runtime origin
	}
	return false
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
