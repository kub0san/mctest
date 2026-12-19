package api

import (
	"net/http"
	"strings"

	"mctest/internal/daemon/auth"
)

// fail writes a "CODE: message" string (or a bare code) as the §6.2 JSON
// envelope, taking the status from the code's spec mapping. It replaces
// http.Error so no handler can emit a bare text body again. Callers pass
// err.Error() directly: a leading "CODE: " segment is split out as the code.
func fail(w http.ResponseWriter, codeAndMessage string) {
	code, message := codeAndMessage, ""
	if i := strings.Index(codeAndMessage, ": "); i >= 0 && isCodeToken(codeAndMessage[:i]) {
		code, message = codeAndMessage[:i], codeAndMessage[i+2:]
	}
	if !isCodeToken(code) {
		code = "INTERNAL"
	}
	if message == "" {
		message = strings.ReplaceAll(code, "_", " ")
	}
	auth.WriteError(w, auth.Coded(code, "%s", message))
}

// isCodeToken reports whether s is an UPPER_SNAKE error code token.
func isCodeToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') && c != '_' {
			return false
		}
	}
	return true
}
