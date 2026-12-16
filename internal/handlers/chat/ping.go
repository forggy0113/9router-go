package chat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/models"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy"

	"github.com/samber/lo"
)

// ErrPingNotSent marks a local rejection before transport, not an upstream failure.
var ErrPingNotSent = errors.New("auto-ping failed preflight")

// PingConnection sends one chat request to one provider connection.
//
// This is the auto-ping path (upstream src/shared/services/quotaAutoPing.js):
// a tiny request so the provider's 5h quota window starts on time instead of
// at the first real request. It is the ordinary chat lane with the
// connection pinned, so the credential resolution, the OAuth refresh, the
// proxy-pool binding and the provider executor are the ones real traffic
// uses.
//
// The context must already carry the probe marker (handlerutil.WithProbeContext):
// a ping is not operator traffic, and the probe marker is what keeps it out
// of the usage ledger and the dashboard's request list.
func (h *ChatHandler) PingConnection(ctx context.Context, provider, model, connectionID string, body []byte) error {
	if h == nil {
		return fmt.Errorf("%w: no chat handler", ErrPingNotSent)
	}
	if connectionID == "" {
		return fmt.Errorf("%w: no connection id", ErrPingNotSent)
	}
	if model == "" {
		return fmt.Errorf("%w: no model", ErrPingNotSent)
	}

	ctx, err := h.BindPingTarget(WithStrictOAuthEgress(handlerutil.WithProbeContext(ctx)), provider, connectionID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPingNotSent, err)
	}

	// A discarded writer: the ping reads the upstream's verdict from the
	// error the forwarder returns, not from the body. The writer still has to
	// be a valid ResponseWriter because the forwarder writes to it.
	rec := &pingResponseWriter{}

	ctx = proxy.WithoutReplay(ctx)
	err = h.handleAccountFallback(ctx, rec, provider, model, connectionID, body, false, false, "/v1/chat/completions")
	if err != nil {
		return err
	}
	if !proxy.ModelDispatched(ctx) {
		return ErrPingNotSent
	}
	if rec.status < 200 || rec.status >= 300 {
		return fmt.Errorf("ping %s/%s failed: HTTP %d", provider, connectionID, rec.status)
	}
	return nil
}

// pingResponseWriter swallows the ping's response body and remembers the
// status code.
//
// The upstream's answer to a one-token ping carries nothing an operator needs,
// and the forwarder writes it unconditionally — so the writer drops the bytes
// rather than buffering them.
type pingResponseWriter struct {
	status     int
	dispatched bool
}

// IsCommitted prevents pool walking or account failover after a ping attempt
// has been dispatched.
func (w *pingResponseWriter) IsCommitted() bool { return w.dispatched }

func (w *pingResponseWriter) Header() http.Header {
	// The forwarder sets a Content-Type before it writes; a throwaway map is
	// enough because nothing reads it back.
	return make(http.Header)
}

func (w *pingResponseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(b), nil
}

func (w *pingResponseWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

// PingModels resolves the selected account, never the provider inventory's
// representative account. A pin can narrow the published models per account.
func (h *ChatHandler) PingModels(conn *models.ProviderConnection) []string {
	inventory, err := h.PingInventory()
	if err != nil {
		return nil
	}
	return inventory.Models(conn)
}

// PingInventory loads the shared indexes once for a settings batch. Pins and
// cached live models still belong to the individual connection.
type PingInventory struct {
	h        *ChatHandler
	disabled map[string]map[string]bool
	customs  map[string][]*db.CustomModel
}

func (h *ChatHandler) PingInventory() (*PingInventory, error) {
	disabled, err := h.readDisabledModelIndex()
	if err != nil {
		return nil, fmt.Errorf("read disabled ping models: %w", err)
	}
	return &PingInventory{h: h, disabled: disabled, customs: h.customModelsByProvider()}, nil
}

func (i *PingInventory) Models(conn *models.ProviderConnection) []string {
	if conn == nil || conn.IsActive != 1 || conn.Provider == "gemini-web" || hiddenProvider(conn.Provider) {
		return nil
	}
	key, id, prefix, _ := inventoryProviderKey(conn.Provider)
	group := &inventoryGroup{id: id, prefix: prefix, rep: conn}
	group.pinned, group.live = i.h.inventoryConnectionModels(key, group)
	for alias, customs := range i.customs {
		if k, _, _, _ := inventoryProviderKey(alias); k == key {
			group.customs = append(group.customs, customs...)
		}
	}
	return lo.FilterMap(inventoryModels(key, group, i.disabled), func(m ModelVisibilityEntry, _ int) (string, bool) {
		if m.Disabled || !isLLMModelEntry(prefix, prefix, id, m.ID, m.Custom) {
			return "", false
		}
		if conn.Provider == "codex" {
			// Only catalogued ordinary chat models are known to start the main windows.
			return m.ID, slices.Contains(providers.ProviderModels["codex"], m.ID) && !strings.HasSuffix(m.ID, "-review") && m.ID != "gpt-reserve"
		}
		return m.ID, true
	})
}

// PingClient refuses the interactive lane's direct fallback for a broken
// legacy proxy. Refresh and dispatch must use the same resolved egress.
func (h *ChatHandler) PingClient(data *ConnectionData) (*http.Client, error) {
	client, err := h.getClientForConnection(data)
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, errors.New("auto-ping requires an HTTP client")
	}
	if client == h.Client {
		if data != nil {
			enabled, _ := data.ProviderSpecificData["connectionProxyEnabled"].(bool)
			if data.ProxyPoolID != "" || data.ConnectionProxyEnabled || enabled {
				return nil, proxy.ErrStrictProxyRequired
			}
		}
		return client, nil
	}
	if !proxy.ForbidsDirectReplay(client) {
		client = proxy.ForbidDirectReplay(client)
	}
	return client, nil
}
