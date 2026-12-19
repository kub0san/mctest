// Package auth owns credentials, the Principal contract and the HTTP
// middleware that turns a bearer token into a Principal.
//
//go:build !windows

package auth

// SetOwnerOnly is a no-op on non-Windows: the 0o600/0o700 permission bits
// enforced by os.WriteFile/MkdirAll already restrict access to the owner.
func SetOwnerOnly(path string) error { return nil }
