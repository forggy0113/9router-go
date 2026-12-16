package chat

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"time"

	"9router/proxy/internal/models"
	"9router/proxy/internal/proxy/executor"
	"9router/proxy/internal/proxy/oauth"
)

type acpTargetKey struct{}
type acpTarget struct {
	h          *ChatHandler
	id, source string
}

// BindPingTarget pins the effective account before a quota read. Other providers
// already identify the account by connection ID alone.
func (h *ChatHandler) BindPingTarget(ctx context.Context, provider, id string) (context.Context, error) {
	if provider != "agy-acp" {
		return ctx, nil
	}
	if target, ok := ctx.Value(acpTargetKey{}).(acpTarget); ok {
		if target.id != id {
			return ctx, ErrPingNotSent
		}
		return ctx, nil
	}
	_, source, err := h.acpRow(id)
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, acpTargetKey{}, acpTarget{h, id, source}), nil
}

// PingTargetID is an opaque discriminator within a connection's reset history.
func PingTargetID(ctx context.Context) string {
	target, _ := ctx.Value(acpTargetKey{}).(acpTarget)
	if target.source == "" {
		return target.id
	}
	return target.source
}

// CheckACPSource checks the exact row used for quota or OAuth, even if the
// operator switches back to the original source before the next database read.
func CheckACPSource(ctx context.Context, id, source string) error {
	if target, ok := ctx.Value(acpTargetKey{}).(acpTarget); ok && (target.id != id || target.source != source) {
		return fmt.Errorf("%w: %w", ErrPingNotSent, executor.ErrACPSourceChanged)
	}
	return nil
}

// CheckPingTarget rechecks the binding after slow quota reads or settings reloads.
func CheckPingTarget(ctx context.Context) error {
	return CheckRefreshTarget(ctx, "")
}

// CheckRefreshTarget hands off a source flight only when its ACP owner changed.
// Inline credentials and source failures belong to the whole flight.
func CheckRefreshTarget(ctx context.Context, connectionID string) error {
	target, ok := ctx.Value(acpTargetKey{}).(acpTarget)
	if !ok {
		return nil
	}
	// A failed source must stop every waiter, even if the owner also changed.
	if target.source != "" {
		if _, err := ACPSourceAccount(target.h.Repo, target.source); err != nil {
			return err
		}
	}
	_, source, err := target.h.acpRow(target.id)
	if err == nil {
		err = CheckACPSource(ctx, target.id, source)
	}
	if err != nil {
		if target.source != "" && target.source == connectionID {
			return fmt.Errorf("%w: %w", oauth.ErrRefreshCallerInvalid, err)
		}
		return err
	}
	return nil
}

func (h *ChatHandler) acpRow(id string) (map[string]any, string, error) {
	conn, err := h.Repo.GetProviderConnectionByID(id)
	if err != nil {
		return nil, "", fmt.Errorf("agy-acp: read connection: %w", err)
	}
	return decodeACPRow(conn)
}

func decodeACPRow(conn *models.ProviderConnection) (map[string]any, string, error) {
	if conn == nil || conn.Provider != "agy-acp" || conn.IsActive != 1 {
		return nil, "", errNoACPCredentials
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(conn.Data), &data); err != nil {
		return nil, "", fmt.Errorf("agy-acp: decode connection: %w", err)
	}
	source, err := ACPSourceConnection(data)
	return data, source, err
}

// Use the stored JSON, not the lossy ConnectionData projection: an explicit
// null or empty reference must never become an absent one during forwarding.
func (h *ChatHandler) acpTurnCredentials(ctx context.Context, _ map[string]any, id string) (string, string, time.Time, error) {
	data, source, err := h.acpRow(id)
	if err != nil {
		return "", "", time.Time{}, err
	}
	if err := CheckACPSource(ctx, id, source); err != nil {
		return "", "", time.Time{}, err
	}
	access, refresh, expiry, err := h.resolveACPCredentials(ctx, data, id)
	// A binding edit also takes precedence over a rejected OAuth write.
	if changed := CheckPingTarget(ctx); changed != nil {
		return "", "", time.Time{}, changed
	}
	if err != nil {
		return "", "", time.Time{}, err
	}
	return access, refresh, expiry, nil
}
