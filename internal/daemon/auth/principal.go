package auth

import (
	"context"
	"errors"
	"fmt"
)

// Principal is the authenticated identity of one request. It is derived from a
// credential by the middleware and travels through context.Context into the
// daemon service layer, which enforces authorization. Identity is NEVER read
// from request bodies or client-set headers.
type Principal struct {
	CredentialID string
	Class        string // "admin" or "agent"
	AllowBuild   bool
	SessionID    string // agent sessions only
	Internal     bool   // daemon's own operations
	Reason       string // why an internal principal exists
}

type principalKey struct{}

// WithPrincipal is the single trusted setter. Callers outside the middleware
// and internal-operation code must not use it.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom is the single getter. ok=false means unauthenticated.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// WithInternalPrincipal marks the daemon's own operations. It is the ONLY
// constructor of Internal:true, and it records why - it never fabricates an
// admin Credential.
func WithInternalPrincipal(ctx context.Context, reason string) context.Context {
	return WithPrincipal(ctx, Principal{Class: "admin", Internal: true, Reason: reason})
}

// AuthorizeAdmin gates admin-only service operations.
func AuthorizeAdmin(p Principal) error {
	if p.Internal {
		return nil
	}
	if p.Class != "admin" {
		return Coded("FORBIDDEN_SCOPE", "admin credential required")
	}
	return nil
}

// CodedError carries one of the API error codes (FORBIDDEN_SCOPE, ...).
type CodedError struct {
	Code    string
	Message string
}

func (e *CodedError) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

// Coded builds a CodedError.
func Coded(code, format string, args ...any) error {
	return &CodedError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// CodeOf returns the API error code of err ("" when it has none).
func CodeOf(err error) string {
	var ce *CodedError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}
