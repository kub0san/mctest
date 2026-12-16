package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"regexp"

	"mctest/internal/config"
	"mctest/internal/daemon/ws"
)

// SettingsAPI serves config.toml, the sole settings source. Reads and writes
// are admin-only; secret-named values are redacted on the way out and are
// write-only in the UI.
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
	body, err := redactedJSON(cfg)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, body)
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
	body, err := redactedJSON(updated)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// secretKey marks config keys whose values are write-only. Over-matching is
// safe (a setting is merely unreadable); under-matching leaks, so the pattern
// is deliberately broad: token, password, secret, credential or key anywhere
// in the name, in any case.
var secretKey = regexp.MustCompile(`(?i)(secret|token|password|passwd|credential|key)`)

// redactedJSON marshals v to its JSON shape, then replaces every secret-named
// value with "REDACTED".
func redactedJSON(v any) (any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var body any
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, err
	}
	return redactSecrets(body), nil
}

// redactSecrets walks objects and arrays, so a nested secret is redacted too.
func redactSecrets(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for key, inner := range x {
			if secretKey.MatchString(key) {
				x[key] = "REDACTED"
				continue
			}
			x[key] = redactSecrets(inner)
		}
		return x
	case []any:
		for i, inner := range x {
			x[i] = redactSecrets(inner)
		}
		return x
	default:
		return v
	}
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
