package api

import (
	"net/http"

	"mctest/internal/instance"
)

// ProvisioningAPI groups the create-flow inspection endpoints (plugins and
// players). It registers only the sources that are wired.
type ProvisioningAPI struct {
	Plugins *instance.PluginSource
	Players *instance.PlayerSource
}

// RegisterRoutes mounts the provisioning inspection endpoints.
func (h *ProvisioningAPI) RegisterRoutes(mux *http.ServeMux) {
	if h.Plugins != nil {
		(&PluginsAPI{Plugins: h.Plugins}).RegisterRoutes(mux)
	}
	if h.Players != nil {
		(&PlayersAPI{Players: h.Players}).RegisterRoutes(mux)
	}
}
