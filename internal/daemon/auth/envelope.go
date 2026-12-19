package auth

import (
	"encoding/json"
	"errors"
	"net/http"
)

// Envelope is the single error contract from design §6.2: {code, message,
// retryable, diagnostics}. Every daemon HTTP error body is JSON with these
// fields; handlers never write bare text.
type Envelope struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	Retryable   bool   `json:"retryable"`
	Diagnostics string `json:"diagnostics"`
}

// StatusForCode maps a spec code onto an HTTP status. Unknown codes are 500.
// Agent ownership failures (FORBIDDEN_OWNER) answer 404 exactly like
// NOT_FOUND so instance existence never leaks.
func StatusForCode(code string) int {
	switch code {
	case "UNAUTHORIZED":
		return http.StatusUnauthorized
	case "FORBIDDEN", "FORBIDDEN_SCOPE", "FORBIDDEN_PATH", "EULA_NOT_ACCEPTED":
		return http.StatusForbidden
	case "FORBIDDEN_OWNER", "NOT_FOUND", "PROV_NOT_FOUND":
		return http.StatusNotFound
	case "INVALID_STATE", "PORT_UNAVAILABLE", "AMBIGUOUS_INSTANCE", "CONFLICT",
		"SERVER_RUNNING", "RECOVERY_UNCONFIRMED", "SHUTDOWN_IN_PROGRESS":
		return http.StatusConflict
	case "QUOTA_EXCEEDED":
		return http.StatusTooManyRequests
	case "TOO_LARGE", "REQUEST_TOO_LARGE":
		return http.StatusRequestEntityTooLarge
	case "INVALID_REQUEST", "VALIDATION", "PATH_ESCAPE", "UNRESOLVABLE_IDENTITY",
		"CORRUPT_USERCACHE":
		return http.StatusBadRequest
	case "AMBIGUOUS_BUILD_OUTPUT", "BYTECODE_INCOMPATIBLE", "INCOMPATIBLE_PLUGIN",
		"CHECKSUM_MISMATCH":
		return http.StatusUnprocessableEntity
	case "JAVA_MISSING":
		return http.StatusServiceUnavailable
	case "BUILD_FAILED":
		return http.StatusInternalServerError
	case "PROVISIONING_FAILED", "DAEMON_UNREACHABLE":
		return http.StatusBadGateway
	case "TIMEOUT":
		return http.StatusGatewayTimeout
	case "SHUTDOWN_UNAVAILABLE":
		return http.StatusNotImplemented
	case "SHUTTING_DOWN":
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// RetryableForCode reports whether retrying the same request might succeed:
// port contention, timeouts and an unreachable daemon are transient.
func RetryableForCode(code string) bool {
	switch code {
	case "PORT_UNAVAILABLE", "TIMEOUT", "DAEMON_UNREACHABLE":
		return true
	}
	return false
}

// WriteError writes err as the §6.2 JSON envelope with the mapped status. A
// coded error contributes its code and clean message; a bare Go error (os,
// sql, json) is reported as INTERNAL without echoing its text, so absolute
// data-root paths in os error strings never reach clients or agents.
func WriteError(w http.ResponseWriter, err error) {
	code, message := "INTERNAL", "internal server error"
	var ce *CodedError
	if errors.As(err, &ce) {
		code, message = ce.Code, ce.Message
		if code == "INTERNAL" {
			message = "internal server error"
		}
	}
	env := Envelope{Code: code, Message: message, Retryable: RetryableForCode(code)}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(StatusForCode(code))
	_ = json.NewEncoder(w).Encode(env)
}
