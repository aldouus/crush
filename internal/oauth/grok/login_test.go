package grok

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/oauth"
)

func TestStartLoginBuildsAuthURL(t *testing.T) {
	t.Parallel()

	session, err := newLoginSession(t.Context(), defaultAuthURL, defaultTokenURL)
	require.NoError(t, err)
	defer session.Close()

	u, err := url.Parse(session.AuthURL)
	require.NoError(t, err)
	require.Equal(t, defaultAuthURL, u.Scheme+"://"+u.Host+u.Path)
	q := u.Query()
	require.Equal(t, "code", q.Get("response_type"))
	require.Equal(t, oauthClientID, q.Get("client_id"))
	require.Equal(t, "S256", q.Get("code_challenge_method"))
	require.NotEmpty(t, q.Get("code_challenge"))
	require.Equal(t, session.callback.State, q.Get("state"))
	require.NotEmpty(t, q.Get("nonce"))
	require.Equal(t, scope, q.Get("scope"))
	require.True(t, strings.HasPrefix(q.Get("redirect_uri"), "http://127.0.0.1:"))
	require.True(t, strings.HasSuffix(q.Get("redirect_uri"), callbackPath))
}

func TestLoginSessionWait(t *testing.T) {
	t.Parallel()

	tokenURL, requests := tokenStub(t, http.StatusOK, map[string]any{
		"access_token": "acc", "refresh_token": "ref", "expires_in": 3600,
	})
	session, err := newLoginSession(t.Context(), defaultAuthURL, tokenURL)
	require.NoError(t, err)
	wait := startWait(t, session)

	status, body := redirect(t, session, url.Values{"code": {"auth-code-1"}, "state": {session.callback.State}})
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, body, "Authentication complete")

	got := <-wait
	require.NoError(t, got.err)
	require.Equal(t, "acc", got.token.AccessToken)
	require.Equal(t, "ref", got.token.RefreshToken)
	require.Equal(t, oauthClientID, got.token.Client.ClientID)
	require.Equal(t, tokenURL, got.token.Client.TokenURL)
	require.False(t, got.token.IsExpired())

	req := <-requests
	require.Equal(t, "authorization_code", req.form.Get("grant_type"))
	require.Equal(t, "auth-code-1", req.form.Get("code"))
	require.Equal(t, session.callback.RedirectURI, req.form.Get("redirect_uri"))
	require.Equal(t, oauthClientID, req.form.Get("client_id"))
	require.Equal(t, session.verifier, req.form.Get("code_verifier"))
	require.Equal(t, clientVersion, req.header.Get("x-grok-client-version"))
	require.Equal(t, userAgent, req.header.Get("User-Agent"))
}

func TestLoginSessionWaitDefaultsExpiryWhenOmitted(t *testing.T) {
	t.Parallel()

	tokenURL, _ := tokenStub(t, http.StatusOK, map[string]any{"access_token": "acc"})
	session, err := newLoginSession(t.Context(), defaultAuthURL, tokenURL)
	require.NoError(t, err)
	wait := startWait(t, session)

	redirect(t, session, url.Values{"code": {"c"}, "state": {session.callback.State}})
	got := <-wait
	require.NoError(t, got.err)
	require.Equal(t, defaultAccessTokenTTL, got.token.ExpiresIn)
	require.False(t, got.token.IsExpired())
}

func TestLoginSessionWaitIgnoresStateMismatch(t *testing.T) {
	t.Parallel()

	tokenURL, requests := tokenStub(t, http.StatusOK, map[string]any{"access_token": "acc"})
	session, err := newLoginSession(t.Context(), defaultAuthURL, tokenURL)
	require.NoError(t, err)
	wait := startWait(t, session)

	status, _ := redirect(t, session, url.Values{"code": {"abc"}, "state": {"WRONG"}})
	require.Equal(t, http.StatusBadRequest, status)
	select {
	case got := <-wait:
		t.Fatalf("sign-in ended on a foreign request: %v", got.err)
	case <-requests:
		t.Fatal("a foreign request reached the token endpoint")
	default:
	}

	status, _ = redirect(t, session, url.Values{"code": {"real"}, "state": {session.callback.State}})
	require.Equal(t, http.StatusOK, status)
	require.NoError(t, (<-wait).err)
	require.Equal(t, "real", (<-requests).form.Get("code"))
}

func TestLoginSessionWaitReportsExchangeFailure(t *testing.T) {
	t.Parallel()

	tokenURL, _ := tokenStub(t, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	session, err := newLoginSession(t.Context(), defaultAuthURL, tokenURL)
	require.NoError(t, err)
	wait := startWait(t, session)

	status, body := redirect(t, session, url.Values{"code": {"c"}, "state": {session.callback.State}})
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, body, "Authentication failed")
	require.ErrorContains(t, (<-wait).err, "invalid_grant")
}

type tokenRequest struct {
	form   url.Values
	header http.Header
}

func tokenStub(t *testing.T, status int, reply map[string]any) (string, <-chan tokenRequest) {
	t.Helper()
	requests := make(chan tokenRequest, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requests <- tokenRequest{form: r.PostForm, header: r.Header}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, requests
}

type waitResult struct {
	token *oauth.Token
	err   error
}

func startWait(t *testing.T, session *LoginSession) <-chan waitResult {
	t.Helper()
	ch := make(chan waitResult, 1)
	go func() {
		token, err := session.Wait(t.Context())
		ch <- waitResult{token, err}
	}()
	return ch
}

func redirect(t *testing.T, session *LoginSession, q url.Values) (int, string) {
	t.Helper()
	resp, err := http.Get(session.callback.RedirectURI + "?" + q.Encode())
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}
