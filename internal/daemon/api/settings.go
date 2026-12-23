package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strings"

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
// Services copy their settings at startup, so a saved change takes effect on
// the next daemon start; the X-Mctest-Restart-Required header says so. Fields
// the running daemon can never adopt are rejected instead (see restartOnly).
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
		fail(w, "VALIDATION: "+err.Error())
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
	// The response body stays the settings document (clients re-render it),
	// so the restart hint rides on a header rather than a fake setting.
	w.Header().Set("X-Mctest-Restart-Required", "true")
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

// restartOnly names settings the running daemon can never adopt: the listen
// port and data root are bound at startup (saving them would strand the CLI on
// a port/root the daemon no longer serves) and daemon_exe is desktop-only. They
// are rejected so a "saved" PATCH can never silently disconnect the client.
var restartOnly = map[string]bool{
	"daemon_port": true,
	"data_root":   true,
	"daemon_exe":  true,
}

// applySettings copies the keys present in raw onto c. Keys are matched by the
// JSON tag (the wire vocabulary), never by the Go field name; unknown,
// unexported and non-settable fields are rejected: a typo or a field the
// daemon cannot adopt must never look like a success.
func applySettings(c *config.Config, raw map[string]json.RawMessage) error {
	v := reflect.ValueOf(c).Elem()
	t := v.Type()
	for key, data := range raw {
		if restartOnly[key] {
			return fmt.Errorf("%s cannot change while the daemon is running: edit config.toml and restart", key)
		}
		field, ok := fieldByJSONName(t, key)
		if !ok {
			return fmt.Errorf("unknown setting %q", key)
		}
		if field.PkgPath != "" {
			return fmt.Errorf("setting %q is unexported and cannot be set", key)
		}
		dst := v.FieldByIndex(field.Index)
		if !dst.CanSet() {
			return fmt.Errorf("setting %q is not settable", key)
		}
		tmp := reflect.New(dst.Type())
		if err := json.Unmarshal(data, tmp.Interface()); err != nil {
			return fmt.Errorf("setting %s: %w", key, err)
		}
		dst.Set(tmp.Elem())
	}
	return nil
}

// fieldByJSONName resolves one struct field by its JSON tag (falling back to
// the Go name for an untagged field), so the wire name is the only identity.
func fieldByJSONName(t reflect.Type, key string) (reflect.StructField, bool) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		if name == "" || name == "-" {
			name = f.Name
		}
		if name == key {
			return f, true
		}
	}
	return reflect.StructField{}, false
}
