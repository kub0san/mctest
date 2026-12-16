package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"

	"mctest/internal/config"
	"mctest/internal/daemon/ws"
)

// SettingsAPI serves config.toml, the sole settings source. Reads and writes
// are admin-only; secrets (none exist in the current schema) would be
// write-only and never echoed.
type SettingsAPI struct{ S *Server }

// RegisterRoutes mounts the settings endpoints.
func (h *SettingsAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/settings", h.get)
	mux.HandleFunc("PATCH /api/v1/settings", h.patch)
}

func (h *SettingsAPI) get(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}
	cfg, err := config.Load(h.S.ConfigPath)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

// patch applies a partial JSON object keyed by the same field names GET
// returns, then validates and persists atomically under the config file lock.
func (h *SettingsAPI) patch(w http.ResponseWriter, r *http.Request) {
	p, ok := requireAdmin(w, r)
	if !ok {
		return
	}
	var raw map[string]json.RawMessage
	if !decodeJSON(w, r, &raw) {
		return
	}
	var updated config.Config
	err := config.Patch(h.S.ConfigPath, func(c *config.Config) error {
		if err := applySettings(c, raw); err != nil {
			return err
		}
		updated = *c
		return nil
	})
	if err != nil {
		http.Error(w, "VALIDATION: "+err.Error(), http.StatusBadRequest)
		return
	}
	if h.S.Events != nil {
		_, _ = h.S.Events.Publish(ws.Event{
			Type: "activity", Owner: p.CredentialID, Action: "settings.patch", Result: "ok",
		})
	}
	writeJSON(w, http.StatusOK, updated)
}

// applySettings copies only the keys present in raw onto c. Unknown keys are
// rejected: a typo must never be silently ignored.
func applySettings(c *config.Config, raw map[string]json.RawMessage) error {
	v := reflect.ValueOf(c).Elem()
	t := v.Type()
	for key, data := range raw {
		field, ok := t.FieldByName(key)
		if !ok {
			return fmt.Errorf("unknown setting %q", key)
		}
		dst := reflect.New(field.Type)
		if err := json.Unmarshal(data, dst.Interface()); err != nil {
			return fmt.Errorf("setting %s: %w", key, err)
		}
		v.FieldByIndex(field.Index).Set(dst.Elem())
	}
	return nil
}
