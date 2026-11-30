package oauth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestNewTokenClient(t *testing.T) {
	t.Parallel()

	got := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header
	}))
	t.Cleanup(srv.Close)

	headers := map[string]string{"X-Client-Version": "1.2.3"}
	client := NewTokenClient(headers)
	headers["X-Client-Version"] = "changed"

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	sent := <-got
	require.Equal(t, "application/json", sent.Get("Accept"))
	require.Equal(t, "1.2.3", sent.Get("X-Client-Version"))
	require.Empty(t, req.Header.Get("Accept"), "the caller's request is not modified")
}

func TestFromOAuth2(t *testing.T) {
	t.Parallel()

	conf := &oauth2.Config{
		ClientID: "client-1",
		Endpoint: oauth2.Endpoint{TokenURL: "https://auth.example/token"},
	}

	t.Run("carries the response and its client", func(t *testing.T) {
		t.Parallel()
		token := FromOAuth2(&oauth2.Token{AccessToken: "acc", RefreshToken: "ref", ExpiresIn: 1800}, conf, 3600)
		require.Equal(t, "acc", token.AccessToken)
		require.Equal(t, "ref", token.RefreshToken)
		require.Equal(t, 1800, token.ExpiresIn)
		require.InDelta(t, time.Now().Add(30*time.Minute).Unix(), token.ExpiresAt, 5)
		require.Equal(t, "client-1", token.Client.ClientID)
		require.Equal(t, "https://auth.example/token", token.Client.TokenURL)
	})

	t.Run("assumes the default lifetime when none is given", func(t *testing.T) {
		t.Parallel()
		for _, expiresIn := range []int64{0, -1} {
			token := FromOAuth2(&oauth2.Token{AccessToken: "acc", ExpiresIn: expiresIn}, conf, 3600)
			require.Equal(t, 3600, token.ExpiresIn)
			require.False(t, token.IsExpired())
		}
	})
}
