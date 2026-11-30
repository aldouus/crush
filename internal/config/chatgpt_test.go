package config

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/catwalk/pkg/catwalk"
	"github.com/taigrr/crush/internal/csync"
	"github.com/taigrr/crush/internal/env"
	"github.com/taigrr/crush/internal/oauth"
	openaip "github.com/taigrr/crush/internal/oauth/openai"
	"github.com/tidwall/gjson"
)

func chatGPTToken(accessToken string) *oauth.Token {
	return &oauth.Token{
		AccessToken:  accessToken,
		RefreshToken: "refresh-1",
		ExpiresIn:    3600,
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		Client:       &oauth.OAuthClient{ClientID: "oaiapp_issued"},
	}
}

func loadOpenAI(t *testing.T, user ProviderConfig, environ map[string]string) (ProviderConfig, bool) {
	t.Helper()
	knownProviders := []catwalk.Provider{{
		ID:          catwalk.InferenceProviderOpenAI,
		Type:        catwalk.TypeOpenAI,
		APIKey:      "$OPENAI_API_KEY",
		APIEndpoint: "$OPENAI_API_ENDPOINT",
		Models:      []catwalk.Model{{ID: "gpt-test"}},
	}}
	cfg := &Config{
		Providers: csync.NewMapFrom(map[string]ProviderConfig{"openai": user}),
	}
	cfg.setDefaults(t.TempDir(), "")

	vars := map[string]string{"PATH": os.Getenv("PATH")}
	maps.Copy(vars, environ)
	testEnv := env.NewFromMap(vars)
	require.NoError(t, cfg.configureProviders(testStore(cfg), testEnv, NewShellVariableResolver(testEnv), knownProviders))
	return cfg.Providers.Get("openai")
}

func TestConfigureProviders_ChatGPTSignIn(t *testing.T) {
	t.Parallel()

	t.Run("works without any api key", func(t *testing.T) {
		t.Parallel()
		got, ok := loadOpenAI(t, ProviderConfig{OAuthToken: chatGPTToken("plan-token")}, nil)
		require.True(t, ok, "a signed-in provider must not be skipped for lacking an API key")
		require.Equal(t, "plan-token", got.APIKey)
		require.Equal(t, openaip.Resource, got.BaseURL)
		require.True(t, got.FlatRate)
	})

	t.Run("token is not sent to a configured base url", func(t *testing.T) {
		t.Parallel()
		for name, tc := range map[string]struct {
			user    ProviderConfig
			environ map[string]string
		}{
			"provider base_url": {
				user: ProviderConfig{BaseURL: "https://proxy.example/v1", OAuthToken: chatGPTToken("plan-token")},
			},
			"OPENAI_API_ENDPOINT": {
				user:    ProviderConfig{OAuthToken: chatGPTToken("plan-token")},
				environ: map[string]string{"OPENAI_API_ENDPOINT": "https://gateway.example/v1"},
			},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				got, ok := loadOpenAI(t, tc.user, tc.environ)
				require.True(t, ok)
				require.Equal(t, "plan-token", got.APIKey)
				require.Equal(t, openaip.Resource, got.BaseURL)
			})
		}
	})

	t.Run("takes over from a configured api key", func(t *testing.T) {
		t.Parallel()
		got, ok := loadOpenAI(t,
			ProviderConfig{APIKey: "sk-user", OAuthToken: chatGPTToken("plan-token")},
			map[string]string{"OPENAI_API_KEY": "sk-env"},
		)
		require.True(t, ok)
		require.Equal(t, "plan-token", got.APIKey)
		require.Equal(t, "plan-token", got.APIKeyTemplate)
		require.True(t, got.FlatRate)
	})

	t.Run("api key alone is metered and keeps its base url", func(t *testing.T) {
		t.Parallel()
		got, ok := loadOpenAI(t, ProviderConfig{APIKey: "sk-user", BaseURL: "https://proxy.example/v1"}, nil)
		require.True(t, ok)
		require.Equal(t, "sk-user", got.APIKey)
		require.Equal(t, "https://proxy.example/v1", got.BaseURL)
		require.False(t, got.FlatRate)
		require.Nil(t, got.OAuthToken)
	})
}

func chatGPTStore(t *testing.T, disk string, provider ProviderConfig) (*ConfigStore, func() gjson.Result) {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "crush.json")
	require.NoError(t, os.WriteFile(configPath, []byte(disk), 0o600))

	provider.ID = "openai"
	providers := csync.NewMap[string, ProviderConfig]()
	providers.Set("openai", provider)
	store := withConfig(&ConfigStore{globalDataPath: configPath}, &Config{Providers: providers})

	onDisk := func() gjson.Result {
		data, err := os.ReadFile(configPath)
		require.NoError(t, err)
		return gjson.GetBytes(data, "providers.openai")
	}
	return store, onDisk
}

func TestSetProviderAPIKey_ChatGPTSignInKeepsAPIKey(t *testing.T) {
	t.Parallel()

	store, onDisk := chatGPTStore(t,
		`{"providers":{"openai":{"api_key":"sk-user"}}}`,
		ProviderConfig{APIKey: "sk-user", BaseURL: "https://proxy.example/v1"},
	)

	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "openai", chatGPTToken("plan-token")))

	require.Equal(t, "sk-user", onDisk().Get("api_key").String(), "signing in must not overwrite the user's API key")
	require.Equal(t, "plan-token", onDisk().Get("oauth.access_token").String())

	got, _ := store.Config().Providers.Get("openai")
	require.Equal(t, "plan-token", got.APIKey)
	require.Equal(t, openaip.Resource, got.BaseURL)
	require.True(t, got.FlatRate)
}

func TestSetProviderAPIKey_APIKeyReplacesChatGPTSignIn(t *testing.T) {
	t.Parallel()

	token := chatGPTToken("plan-token")
	store, onDisk := chatGPTStore(t,
		`{"providers":{"openai":{"oauth":{"access_token":"plan-token","refresh_token":"refresh-1"}}}}`,
		ProviderConfig{APIKey: token.AccessToken, OAuthToken: token, FlatRate: true},
	)

	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "openai", "sk-new"))

	require.Equal(t, "sk-new", onDisk().Get("api_key").String())
	require.False(t, onDisk().Get("oauth").Exists(), "a lingering sign-in would override the key and refresh over it")

	got, _ := store.Config().Providers.Get("openai")
	require.Equal(t, "sk-new", got.APIKey)
	require.Nil(t, got.OAuthToken)
	require.False(t, got.FlatRate, "API key usage is metered")
}

func TestSetProviderAPIKey_OtherProvidersMirrorToken(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "crush.json")
	providers := csync.NewMap[string, ProviderConfig]()
	providers.Set("grok", ProviderConfig{ID: "grok"})
	store := withConfig(&ConfigStore{globalDataPath: configPath}, &Config{Providers: providers})

	require.NoError(t, store.SetProviderAPIKey(ScopeGlobal, "grok", chatGPTToken("grok-token")))

	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Equal(t, "grok-token", gjson.GetBytes(data, "providers.grok.api_key").String())
	require.Equal(t, "grok-token", gjson.GetBytes(data, "providers.grok.oauth.access_token").String())
}

func TestRefreshOAuthToken_ChatGPTKeepsAPIKey(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"plan-token-2","refresh_token":"refresh-2","expires_in":3600}`)
	}))
	t.Cleanup(srv.Close)

	token := chatGPTToken("plan-token-1")
	token.ExpiresAt = time.Now().Add(-time.Minute).Unix()
	token.Client.TokenURL = srv.URL
	store, onDisk := chatGPTStore(t,
		`{"providers":{"openai":{"api_key":"sk-user","oauth":{"access_token":"plan-token-1","refresh_token":"refresh-1"}}}}`,
		ProviderConfig{APIKey: token.AccessToken, OAuthToken: token, BaseURL: openaip.Resource, FlatRate: true},
	)

	require.NoError(t, store.RefreshOAuthToken(t.Context(), ScopeGlobal, "openai"))

	require.Equal(t, "sk-user", onDisk().Get("api_key").String(), "a refresh must not overwrite the user's API key")
	require.Equal(t, "plan-token-2", onDisk().Get("oauth.access_token").String())
	require.Equal(t, "refresh-2", onDisk().Get("oauth.refresh_token").String())
	require.Equal(t, "oaiapp_issued", onDisk().Get("oauth.client.client_id").String())

	got, _ := store.Config().Providers.Get("openai")
	require.Equal(t, "plan-token-2", got.APIKey)
	require.Equal(t, "refresh-2", got.OAuthToken.RefreshToken)
	require.Equal(t, openaip.Resource, got.BaseURL)
	require.True(t, got.FlatRate)
}
