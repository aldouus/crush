package openai

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/oauth"
)

func TestNewPKCE(t *testing.T) {
	t.Parallel()

	key, err := newPKCE()
	require.NoError(t, err)
	require.NotEmpty(t, key.verifier)
	require.NotEmpty(t, key.challenge)

	sum := sha256.Sum256([]byte(key.verifier))
	require.Equal(t, base64.RawURLEncoding.EncodeToString(sum[:]), key.challenge)

	other, err := newPKCE()
	require.NoError(t, err)
	require.NotEqual(t, key.verifier, other.verifier)
}

func TestAuthorizeURLFirstRegistration(t *testing.T) {
	t.Parallel()

	key := pkce{verifier: "v", challenge: "c"}
	raw := authorizeURL("http://127.0.0.1:1455/auth/callback", DynamicClientID, "urn:uuid:host", "state", "nonce", key)
	u, err := url.Parse(raw)
	require.NoError(t, err)
	require.Equal(t, AuthorizeURL, u.Scheme+"://"+u.Host+u.Path)

	q := u.Query()
	require.Equal(t, "code", q.Get("response_type"))
	require.Equal(t, DynamicClientID, q.Get("client_id"))
	require.Equal(t, AgentName, q.Get("agent_name_hint"))
	require.Equal(t, "urn:uuid:host", q.Get("ext_agent_host_id"))
	require.Equal(t, Scope, q.Get("scope"))
	require.Equal(t, Resource, q.Get("resource"))
	require.Equal(t, "S256", q.Get("code_challenge_method"))
	require.Equal(t, "c", q.Get("code_challenge"))
	require.Equal(t, "http://127.0.0.1:1455/auth/callback", q.Get("redirect_uri"))
	require.True(t, strings.Contains(q.Get("redirect_uri"), "127.0.0.1"))
	require.NotContains(t, q.Get("redirect_uri"), "localhost")
}

func TestAuthorizeURLReauthorizationOmitsNameHint(t *testing.T) {
	t.Parallel()

	raw := authorizeURL("http://127.0.0.1:9/auth/callback", "oaiapp_issued", "urn:uuid:host", "s", "n", pkce{challenge: "c"})
	q := mustQuery(t, raw)
	require.Equal(t, "oaiapp_issued", q.Get("client_id"))
	require.Empty(t, q.Get("agent_name_hint"))
}

func TestStartLoginBuildsLoopbackURL(t *testing.T) {
	t.Parallel()

	session, err := newLoginSession(t.Context(), "urn:uuid:host", DynamicClientID)
	require.NoError(t, err)
	defer session.Close()

	q := mustQuery(t, session.AuthURL)
	require.True(t, strings.HasPrefix(q.Get("redirect_uri"), "http://127.0.0.1:"))
	require.True(t, strings.HasSuffix(q.Get("redirect_uri"), callbackPath))
	require.NotEmpty(t, q.Get("state"))
	require.NotEmpty(t, q.Get("nonce"))
}

func TestStartLoginRequiresHostID(t *testing.T) {
	t.Parallel()

	_, err := StartLogin(t.Context(), "", "")
	require.ErrorContains(t, err, "host id")
}

func TestExchangeCode(t *testing.T) {
	idToken := serveJWKS(t, map[string]any{
		"iss": Issuer, "sub": "user", "aud": "oaiapp_issued", "nonce": "nonce-1",
		"exp": time.Now().Add(time.Hour).Unix(),
	})

	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		got = r.Form
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":"acc","refresh_token":"ref","id_token":%q,"expires_in":3600,"scope":"openid chatgpt.tokens.use.direct"}`, idToken)
	}))
	defer srv.Close()

	orig := tokenEndpoint
	tokenEndpoint = srv.URL
	t.Cleanup(func() { tokenEndpoint = orig })

	token, err := exchangeCode(t.Context(), "auth-code", "http://127.0.0.1:1455/auth/callback", "oaiapp_issued", "verifier", "nonce-1")
	require.NoError(t, err)
	require.Equal(t, "acc", token.AccessToken)
	require.Equal(t, "ref", token.RefreshToken)
	require.Equal(t, "oaiapp_issued", token.Client.ClientID)
	require.Equal(t, srv.URL, token.Client.TokenURL)
	require.Greater(t, token.ExpiresAt, int64(0))

	require.Equal(t, "authorization_code", got.Get("grant_type"))
	require.Equal(t, "auth-code", got.Get("code"))
	require.Equal(t, "oaiapp_issued", got.Get("client_id"))
	require.Equal(t, "verifier", got.Get("code_verifier"))
	require.Equal(t, Resource, got.Get("resource"))
	require.Equal(t, "http://127.0.0.1:1455/auth/callback", got.Get("redirect_uri"))
}

func TestExchangeCodeRejectsMissingPlanScope(t *testing.T) {
	endpointMu.Lock()
	t.Cleanup(endpointMu.Unlock)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"acc","expires_in":3600,"scope":"openid profile email"}`)
	}))
	defer srv.Close()

	orig := tokenEndpoint
	tokenEndpoint = srv.URL
	t.Cleanup(func() { tokenEndpoint = orig })

	_, err := exchangeCode(t.Context(), "code", "http://127.0.0.1:1/auth/callback", "oaiapp_issued", "v", "")
	require.ErrorContains(t, err, PlanScope)
}

func TestRefreshToken(t *testing.T) {
	endpointMu.Lock()
	t.Cleanup(endpointMu.Unlock)

	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		got = r.Form
		_, _ = io.WriteString(w, `{"access_token":"new","refresh_token":"rotated","expires_in":3600}`)
	}))
	defer srv.Close()

	tok := &oauth.Token{
		RefreshToken: "old",
		Client:       &oauth.OAuthClient{ClientID: "oaiapp_issued", TokenURL: srv.URL},
	}
	refreshed, err := RefreshToken(t.Context(), tok)
	require.NoError(t, err)
	require.Equal(t, "new", refreshed.AccessToken)
	require.Equal(t, "rotated", refreshed.RefreshToken)
	require.Equal(t, "oaiapp_issued", refreshed.Client.ClientID)
	require.Equal(t, "refresh_token", got.Get("grant_type"))
	require.Equal(t, "old", got.Get("refresh_token"))
	require.Empty(t, got.Get("resource"))
}

func TestRefreshTokenKeepsRefreshWhenOmitted(t *testing.T) {
	endpointMu.Lock()
	t.Cleanup(endpointMu.Unlock)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"new","expires_in":3600}`)
	}))
	defer srv.Close()

	tok := &oauth.Token{
		RefreshToken: "keep-me",
		Client:       &oauth.OAuthClient{ClientID: "oaiapp_issued", TokenURL: srv.URL},
	}
	refreshed, err := RefreshToken(t.Context(), tok)
	require.NoError(t, err)
	require.Equal(t, "keep-me", refreshed.RefreshToken)
}

func TestRefreshTokenRejectsDynamicClient(t *testing.T) {
	t.Parallel()

	tok := &oauth.Token{
		RefreshToken: "r",
		Client:       &oauth.OAuthClient{ClientID: DynamicClientID},
	}
	_, err := RefreshToken(t.Context(), tok)
	require.ErrorContains(t, err, "issued client ID")
}

func TestLoginSessionWaitRejectsStateMismatch(t *testing.T) {
	t.Parallel()

	session, err := newLoginSession(t.Context(), "urn:uuid:host", DynamicClientID)
	require.NoError(t, err)

	redirectURI := mustQuery(t, session.AuthURL).Get("redirect_uri")
	errCh := make(chan error, 1)
	go func() {
		_, waitErr := session.Wait(t.Context())
		errCh <- waitErr
	}()

	require.Eventually(t, func() bool {
		resp, getErr := http.Get(redirectURI + "?code=abc&state=WRONG&client_id=oaiapp_x")
		if getErr != nil {
			return false
		}
		_ = resp.Body.Close()
		return true
	}, 2e9, 2e7)

	require.ErrorContains(t, <-errCh, "state mismatch")
}

func TestLoginSessionWaitExchangesIssuedClient(t *testing.T) {
	var gotClientID string
	var idToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		gotClientID = r.Form.Get("client_id")
		fmt.Fprintf(w, `{"access_token":"acc","refresh_token":"ref","id_token":%q,"expires_in":3600,"scope":"chatgpt.tokens.use.direct"}`, idToken)
	}))
	defer srv.Close()

	orig := tokenEndpoint
	tokenEndpoint = srv.URL
	t.Cleanup(func() { tokenEndpoint = orig })

	session, err := newLoginSession(t.Context(), "urn:uuid:host", DynamicClientID)
	require.NoError(t, err)
	idToken = serveJWKS(t, map[string]any{
		"iss": Issuer, "sub": "user", "aud": "oaiapp_fresh", "nonce": session.nonce,
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	redirectURI := mustQuery(t, session.AuthURL).Get("redirect_uri")
	state := mustQuery(t, session.AuthURL).Get("state")

	type result struct {
		token *oauth.Token
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		token, waitErr := session.Wait(t.Context())
		ch <- result{token, waitErr}
	}()

	require.Eventually(t, func() bool {
		resp, getErr := http.Get(redirectURI + "?code=the-code&state=" + url.QueryEscape(state) + "&client_id=oaiapp_fresh")
		if getErr != nil {
			return false
		}
		_ = resp.Body.Close()
		return true
	}, 2e9, 2e7)

	got := <-ch
	require.NoError(t, got.err)
	require.Equal(t, "acc", got.token.AccessToken)
	require.Equal(t, "oaiapp_fresh", got.token.Client.ClientID)
	require.Equal(t, "oaiapp_fresh", gotClientID)
}

func TestIssuedClientID(t *testing.T) {
	t.Parallel()

	id, err := issuedClientID(DynamicClientID, "oaiapp_new")
	require.NoError(t, err)
	require.Equal(t, "oaiapp_new", id)

	_, err = issuedClientID(DynamicClientID, "")
	require.ErrorContains(t, err, "issued client ID")

	_, err = issuedClientID(DynamicClientID, DynamicClientID)
	require.Error(t, err)

	id, err = issuedClientID("oaiapp_kept", "")
	require.NoError(t, err)
	require.Equal(t, "oaiapp_kept", id)

	_, err = issuedClientID("oaiapp_kept", "oaiapp_other")
	require.ErrorContains(t, err, "does not match")
}

func TestScopeGranted(t *testing.T) {
	t.Parallel()

	require.True(t, scopeGranted("", PlanScope))
	require.True(t, scopeGranted("openid "+PlanScope+" email", PlanScope))
	require.False(t, scopeGranted("openid email", PlanScope))
}

func mustQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u.Query()
}
