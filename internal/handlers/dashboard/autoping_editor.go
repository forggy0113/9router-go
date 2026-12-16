package dashboard

import (
	"net/http"

	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/schedule"
)

// HandleGetAutoPing is local-only: opening the editor must not refresh quota,
// redeem credits or query every other provider's model inventory.
func (h *DashboardHandler) HandleGetAutoPing(w http.ResponseWriter, r *http.Request) {
	id := getURLParam(r, "connectionId")
	conn, err := h.Repo.GetProviderConnectionByID(id)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, "cannot read account")
		return
	}
	if conn == nil {
		handlerutil.WriteJSONError(w, http.StatusNotFound, "account not found")
		return
	}
	var stored schedule.Config
	if raw, err := h.Repo.GetSettingsRaw(); err == nil {
		stored = schedule.ParseConfig(raw[schedule.SettingsKey(conn.Provider)])
	}
	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"models":        h.ChatH.PingModels(conn),
		"windows":       h.allowedPingWindows(conn.Provider, id, stored),
		"defaultModel":  schedule.PingModel(conn.Provider),
		"defaultWindow": schedule.DefaultReactiveWindow(conn.Provider),
	})
}
