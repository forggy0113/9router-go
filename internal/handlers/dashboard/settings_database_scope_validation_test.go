package dashboard

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"9router/proxy/internal/auth"
)

func TestExportDatabase_RejectsInvalidScope(t *testing.T) {
	repo, cleanup := setupSettingsTestDB(t)
	defer cleanup()
	router := setupTestRouter(repo)
	for _, query := range []string{"scope=", "scope=providers,", "provider=%20", "scope=providers&provider=", "scope=providers&scope=typo", "provider=%zz"} {
		t.Run(query, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/settings/database?"+query, nil)
			req.Header.Set(cliTokenHeader, auth.CLIToken())
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", rec.Code)
			}
		})
	}
}

func TestDatabase_ProviderOnlyScope(t *testing.T) {
	repo, cleanup := setupSettingsTestDB(t)
	defer cleanup()
	seedScopedBackup(t, repo)
	want := exportDatabaseRequest(t, repo, "?scope=providers&provider=openai")
	if got := exportDatabaseRequest(t, repo, "?provider=openai"); !reflect.DeepEqual(got, want) {
		t.Error("provider-only export differs from a providers-section export")
	}

	// Older provider-only downloads also carried unrelated sections. They
	// must not roll back live changes when importing the selected provider.
	legacy := exportDatabaseRequest(t, repo, "")
	legacy["scope"] = map[string]any{"providers": []string{"openai"}}
	legacy["providerConnections"] = want["providerConnections"]
	if _, err := repo.RawDB().Exec(`UPDATE combos SET name='live'; UPDATE providerConnections SET name='changed'`); err != nil {
		t.Fatal(err)
	}
	rec := importDatabasePayload(t, repo, legacy)
	if rec.Code != http.StatusOK {
		t.Fatalf("import failed: %d %s", rec.Code, rec.Body.String())
	}
	var matched int
	if err := repo.RawDB().QueryRow(`SELECT (SELECT count(*) FROM combos WHERE name='live') +
		(SELECT count(*) FROM providerConnections WHERE (id='conn-openai' AND name='OpenAI') OR (id='conn-anthropic' AND name='changed'))`).Scan(&matched); err != nil {
		t.Fatal(err)
	}
	if matched != 3 {
		t.Errorf("matched %d/3: wanted restored OpenAI, untouched Anthropic and live combo", matched)
	}
}

func TestImportDatabase_RejectsOutOfScopeProviders(t *testing.T) {
	for _, tc := range []struct {
		name, key string
		row       any
	}{
		{"foreign connection", "providerConnections", map[string]any{"id": "new", "provider": "anthropic"}},
		{"foreign node", "providerNodes", map[string]any{"id": "anthropic"}},
		{"foreign connection ID", "providerConnections", map[string]any{"id": "conn-anthropic", "provider": "openai"}},
		{"missing ID", "providerConnections", map[string]any{"provider": "openai"}},
		{"malformed node", "providerNodes", "not a row"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, cleanup := setupSettingsTestDB(t)
			defer cleanup()
			seedScopedBackup(t, repo)
			before := exportDatabaseRequest(t, repo, "")
			payload := exportDatabaseRequest(t, repo, "?scope=providers&provider=openai")
			payload[tc.key] = append(payload[tc.key].([]any), tc.row)
			rec := importDatabasePayload(t, repo, payload)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", rec.Code)
			}
			if !reflect.DeepEqual(before, exportDatabaseRequest(t, repo, "")) {
				t.Error("out-of-scope restore changed live data")
			}
		})
	}
}

func TestImportDatabase_RequiresSelectedPayloads(t *testing.T) {
	for _, tc := range []struct{ query, key string }{
		{"provider=openai", "providerConnections"}, {"provider=openai", "providerNodes"},
		{"scope=providers", "providerConnections"}, {"scope=apiKeys,combos", "apiKeys"},
		{"scope=combos", "combos"}, {"scope=proxyPools", "proxyPools"},
		{"scope=settings", "settings"}, {"scope=settings", "customModels"}, {"scope=settings", "pricing"},
	} {
		t.Run(tc.query+"/"+tc.key, func(t *testing.T) {
			repo, cleanup := setupSettingsTestDB(t)
			defer cleanup()
			seedScopedBackup(t, repo)
			before := exportDatabaseRequest(t, repo, "")
			payload := exportDatabaseRequest(t, repo, "?"+tc.query)
			if tc.query == "provider=openai" {
				payload["scope"] = map[string]any{"providers": []string{"openai"}}
			}
			for _, kind := range []string{"missing", "null", "wrong type"} {
				switch kind {
				case "missing":
					delete(payload, tc.key)
				case "null":
					payload[tc.key] = nil
				default:
					payload[tc.key] = "wrong"
				}
				rec := importDatabasePayload(t, repo, payload)
				if rec.Code != http.StatusBadRequest || !reflect.DeepEqual(before, exportDatabaseRequest(t, repo, "")) {
					t.Errorf("%s: status %d, remaining connections: %v; want 400 and no changes", kind, rec.Code, connectionIDs(t, repo))
				}
			}
		})
	}
}

func TestImportDatabase_ExplicitEmptyScopeData(t *testing.T) {
	repo, cleanup := setupSettingsTestDB(t)
	defer cleanup()
	providers := exportDatabaseRequest(t, repo, "?provider=openai")
	settings := exportDatabaseRequest(t, repo, "?scope=settings")
	seedScopedBackup(t, repo)
	if err := repo.UpdateSettingsRaw(map[string]any{"password": "synthetic", "theme": "dark"}); err != nil {
		t.Fatal(err)
	}
	for _, payload := range []map[string]any{providers, settings} {
		if rec := importDatabasePayload(t, repo, payload); rec.Code != http.StatusOK {
			t.Fatalf("empty export rejected: %d %s", rec.Code, rec.Body.String())
		}
	}
	if ids := connectionIDs(t, repo); len(ids) != 1 || ids[0] != "conn-anthropic" {
		t.Errorf("remaining connections: %v; want only Anthropic", ids)
	}
	live, err := repo.GetSettingsRaw()
	if err != nil || live["password"] != "synthetic" || live["theme"] != nil {
		t.Errorf("empty settings restore should clear theme but preserve live password: %v", err)
	}
}

func TestImportDatabase_RejectsInvalidScope(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope any
	}{
		{"null", nil},
		{"not an object", "apiKeys"},
		{"empty", map[string]any{}},
		{"unknown field", map[string]any{"sections": []string{"providers"}, "provider": []string{"openai"}}},
		{"unknown section", map[string]any{"sections": []string{"connections"}}},
		{"mixed sections", map[string]any{"sections": []string{"providers", "typo"}}},
		{"empty sections", map[string]any{"sections": []string{}}},
		{"not a list", map[string]any{"sections": "providers"}},
		{"null providers", map[string]any{"sections": []string{"providers"}, "providers": nil}},
		{"empty providers", map[string]any{"sections": []string{"providers"}, "providers": []string{}}},
		{"blank provider", map[string]any{"providers": []string{" "}}},
		{"mixed types", map[string]any{"providers": []any{"openai", 123}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, cleanup := setupSettingsTestDB(t)
			defer cleanup()
			seedScopedBackup(t, repo)
			before := exportDatabaseRequest(t, repo, "")
			rec := importDatabasePayload(t, repo, map[string]any{"scope": tc.scope, "providerConnections": []any{}})
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", rec.Code)
			}
			if !reflect.DeepEqual(before, exportDatabaseRequest(t, repo, "")) {
				t.Errorf("invalid scope changed live data; remaining connections: %v", connectionIDs(t, repo))
			}
		})
	}
}
