package auth

import (
	"net/http"
	"strings"
)

// Middleware authenticates every request: loopback Host, sane Origin, bearer
// token -> Principal in the request context. It never reads identity from
// client-supplied headers; such headers are simply ignored.
func Middleware(a *Authenticator, port int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !allowedHost(r.Host) {
				http.Error(w, "FORBIDDEN_HOST", http.StatusForbidden)
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" && !allowedOrigin(origin, port) {
				http.Error(w, "FORBIDDEN_ORIGIN", http.StatusForbidden)
				return
			}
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
		})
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

// allowedOrigin permits the local UI/dev origins plus the Wails app origin.
// Requests without an Origin (CLI, MCP) were already allowed by the check.
func allowedOrigin(origin string, port int) bool {
	switch origin {
	case "wails://wails", "http://wails.localhost":
		return true
	}
	return origin == "http://127.0.0.1:"+itoa(port) || origin == "http://localhost:"+itoa(port)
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
