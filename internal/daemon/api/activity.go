package api

import (
	"net/http"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/ws"
)

const (
	activityLimitDefault = 100
	activityLimitMax     = 1000
)

// ActivityAPI serves the audit/activity feed from the event log.
type ActivityAPI struct{ S *Server }

// ActivityPage is GET /activity's body.
type ActivityPage struct {
	Items      []ws.Event `json:"items"`
	NextCursor int64      `json:"next_cursor"`
}

// RegisterRoutes mounts the activity endpoint.
func (h *ActivityAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/activity", h.list)
}

// list pages the feed; admins see every row, agents only their own.
func (h *ActivityAPI) list(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		fail(w, "UNAUTHORIZED")
		return
	}
	prefix := ""
	switch p.Class {
	case "admin":
	case "agent":
		prefix = "agent:" + p.CredentialID + ":"
		if p.SessionID != "" {
			prefix += p.SessionID
		}
	default:
		fail(w, "FORBIDDEN_SCOPE: agent credential required")
		return
	}
	cursor, err := queryInt64(r, "cursor", 0)
	if err != nil {
		fail(w, "INVALID_REQUEST: cursor must be a non-negative integer")
		return
	}
	limit, err := queryInt(r, "limit", activityLimitDefault, activityLimitMax)
	if err != nil {
		fail(w, "INVALID_REQUEST: limit must be a positive integer")
		return
	}
	items, err := h.S.Events.Page(cursor, limit, prefix)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	next := cursor
	if n := len(items); n > 0 {
		next = items[n-1].Seq
	}
	writeJSON(w, http.StatusOK, ActivityPage{Items: items, NextCursor: next})
}
