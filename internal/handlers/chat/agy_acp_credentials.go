package chat

import (
	"context"
	"fmt"
	"strings"
	"time"

	json "encoding/json/v2"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/log"
	"9router/proxy/internal/models"
	"9router/proxy/internal/providers"
)

// ACPSourceConnection keeps quota reads and ACP turns on the same account.
func ACPSourceConnection(data map[string]any) (string, error) {
	psd, _ := data["providerSpecificData"].(map[string]any)
	var source string
	// Only absence means copy mode. Validate both locations, preferring the top level.
	for _, fields := range []map[string]any{psd, data} {
		if value, present := fields["sourceConnection"]; present {
			id, ok := value.(string)
			if !ok || strings.TrimSpace(id) == "" {
				return "", fmt.Errorf("agy-acp: invalid sourceConnection")
			}
			source = id
		}
	}
	return source, nil
}

// CanRefreshInline checks the grant's owner again after waiting for the refresh lock.
func CanRefreshInline(provider string, data map[string]any) bool {
	if provider != "agy-acp" {
		return true
	}
	source, err := ACPSourceConnection(data)
	return err == nil && source == ""
}

// UsesOAuthSnapshotCAS reports whether OAuth refresh persistence and dead-grant
// parking must guard against concurrent edits using snapshot CAS.
func UsesOAuthSnapshotCAS(provider string) bool {
	return provider == "agy-acp" || provider == "antigravity" || provider == "autoclaw"
}

type strictOAuthEgressKey struct{}

// WithStrictOAuthEgress instructs RefreshOAuthForClient to re-resolve strict
// connection egress from the fresh row read inside the refresh lock.
func WithStrictOAuthEgress(ctx context.Context) context.Context {
	return context.WithValue(ctx, strictOAuthEgressKey{}, true)
}

func isStrictOAuthEgress(ctx context.Context) bool {
	strict, _ := ctx.Value(strictOAuthEgressKey{}).(bool)
	return strict
}

// ACPSourceAccount rejects disabled or unrelated connections before any OAuth exchange.
func ACPSourceAccount(repo *db.Repo, source string) (*models.ProviderConnection, error) {
	if repo == nil || repo.RawDB() == nil {
		return nil, fmt.Errorf("agy-acp: no database for referenced connection")
	}
	conn, err := repo.GetProviderConnectionByID(source)
	if err != nil {
		return nil, fmt.Errorf("agy-acp: read source connection %q: %w", source, err)
	}
	if conn == nil || conn.IsActive != 1 || conn.Provider != "antigravity" || db.ConnectionRequiresReauth(conn.Data) {
		return nil, fmt.Errorf("agy-acp: source connection %q is unavailable", source)
	}
	return conn, nil
}

// resolveACPCredentials returns the OAuth token pair an agy-acp turn should
// write into its isolated account dir. Two modes are supported:
//
//   - reference: providerSpecificData.sourceConnection names an existing
//     antigravity connection; the token is read from that connection (and
//     refreshed on expiry) so one account can back many ACP connections.
//   - copy: the agy-acp connection itself carries accessToken/refreshToken.
func (h *ChatHandler) resolveACPCredentials(ctx context.Context, connData map[string]any, connectionID string) (string, string, time.Time, error) {
	source, err := ACPSourceConnection(connData)
	if err != nil {
		return "", "", time.Time{}, err
	}
	if source == "" {
		// No reference: use this connection's own token. The request path
		// only carries the fields ConnectionData parses (no refreshToken),
		// so read the stored row by id — that also picks up tokens a
		// background refresh has since rotated.
		return h.ownACPCredentials(ctx, connData, connectionID)
	}

	conn, err := ACPSourceAccount(h.Repo, source)
	if err != nil {
		return "", "", time.Time{}, err
	}

	var data map[string]any
	if err := json.Unmarshal([]byte(conn.Data), &data); err != nil {
		return "", "", time.Time{}, fmt.Errorf("agy-acp: decode source connection: %w", err)
	}
	oauth := providers.ParseOAuthConnection(data)
	if oauth == nil || oauth.RefreshToken == "" {
		return "", "", time.Time{}, fmt.Errorf("agy-acp: source connection has no refresh token; re-login antigravity")
	}
	return h.refreshACPConnectionOAuth(ctx, conn, "source", data, oauth)
}

// ownACPCredentials resolves the connection's own token pair. It returns an
// unexpired inline copy immediately when present, otherwise reads the stored
// row by id and refreshes expired tokens so rotated grants reach the CLI.
func (h *ChatHandler) ownACPCredentials(ctx context.Context, connData map[string]any, connectionID string) (string, string, time.Time, error) {
	inline := providers.ParseOAuthConnection(connData)
	hasInline := inline != nil && inline.AccessToken != "" && inline.RefreshToken != ""
	if hasInline && (!inline.IsExpired() || connectionID == "" || h.Repo == nil || h.Repo.RawDB() == nil) {
		expiry, _ := time.Parse(time.RFC3339, inline.ExpiresAt)
		return inline.AccessToken, inline.RefreshToken, expiry, nil
	}
	if connectionID == "" || h.Repo == nil || h.Repo.RawDB() == nil {
		return "", "", time.Time{}, fmt.Errorf("%w", errNoACPCredentials)
	}
	conn, err := h.Repo.GetProviderConnectionByID(connectionID)
	if err != nil || conn == nil {
		if hasInline {
			expiry, _ := time.Parse(time.RFC3339, inline.ExpiresAt)
			return inline.AccessToken, inline.RefreshToken, expiry, nil
		}
		return "", "", time.Time{}, fmt.Errorf("%w", errNoACPCredentials)
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(conn.Data), &stored); err != nil {
		return "", "", time.Time{}, fmt.Errorf("agy-acp: decode own connection data: %w", err)
	}
	if !CanRefreshInline(conn.Provider, stored) {
		return "", "", time.Time{}, errNoACPCredentials
	}
	oauth := providers.ParseOAuthConnection(stored)
	if oauth == nil || oauth.RefreshToken == "" {
		return "", "", time.Time{}, fmt.Errorf("%w", errNoACPCredentials)
	}
	access, refresh, expiry, err := h.refreshACPConnectionOAuth(ctx, conn, "own", stored, oauth)
	if err != nil {
		return "", "", time.Time{}, err
	}
	if access == "" {
		return "", "", time.Time{}, fmt.Errorf("%w", errNoACPCredentials)
	}
	return access, refresh, expiry, nil
}

func (h *ChatHandler) refreshACPConnectionOAuth(ctx context.Context, conn *models.ProviderConnection, role string, data map[string]any, oauth *providers.OAuthConnectionData) (string, string, time.Time, error) {
	connID := conn.ID
	access := oauth.AccessToken
	if oauth.IsExpired() || access == "" {
		// The shared refresh helper rotates the single-use grant under the
		// per-connection lock and writes the new token back to the row.
		refreshed, _, rerr := h.refreshACPToken(ctx, conn, access)
		if rerr != nil {
			log.Warn("agy-acp", role+" token refresh failed", "conn", connID, "error", rerr)
			return "", "", time.Time{}, fmt.Errorf("agy-acp: refresh %s token: %w", role, rerr)
		}
		if refreshed != "" {
			access = refreshed
		}
		// Re-read the row so single-use refreshToken rotation and updated
		// expiresAt written by the refresh are returned to the CLI.
		if updated, uerr := h.Repo.GetProviderConnectionByID(connID); uerr == nil && updated != nil {
			var freshData map[string]any
			if jerr := json.Unmarshal([]byte(updated.Data), &freshData); jerr == nil {
				data = freshData
				if freshOAuth := providers.ParseOAuthConnection(freshData); freshOAuth != nil {
					if freshOAuth.RefreshToken != "" {
						oauth.RefreshToken = freshOAuth.RefreshToken
					}
					if freshOAuth.ExpiresAt != "" {
						oauth.ExpiresAt = freshOAuth.ExpiresAt
					}
					if freshOAuth.AccessToken != "" {
						access = freshOAuth.AccessToken
					}
				}
			}
		}
	}
	if handlerutil.IsProbeContext(ctx) && (access == "" || oauth.IsExpired()) {
		return "", "", time.Time{}, errNoACPCredentials
	}
	if access == "" {
		access = handlerutil.GetString(data, "apiKey")
	}
	expiry, _ := time.Parse(time.RFC3339, oauth.ExpiresAt)
	return access, oauth.RefreshToken, expiry, nil
}

func (h *ChatHandler) refreshACPToken(ctx context.Context, conn *models.ProviderConnection, access string) (string, string, error) {
	if !handlerutil.IsProbeContext(ctx) {
		return h.forceRefreshOAuthToken(conn.ID)
	}
	// A referenced account owns its egress, not the ACP caller's.
	cd, err := h.EffectiveConnectionData(ctx, conn.Provider, conn)
	if err != nil {
		return "", "", err
	}
	client, err := h.PingClient(cd)
	if err != nil {
		return "", "", err
	}
	return h.RefreshOAuthForClient(ctx, client, conn.ID, access)
}

var errNoACPCredentials = fmt.Errorf("agy-acp: connection carries no accessToken/refreshToken and no sourceConnection")
