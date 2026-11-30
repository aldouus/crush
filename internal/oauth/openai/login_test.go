package openai

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/oauth"
	"golang.org/x/oauth2"
)

const testRedirectURI = "http://127.0.0.1:1455/auth/callback"

func TestAuthorizeURLFirstRegistration(t *testing.T) {
	t.Parallel()

	conf := newConfig(dynamicClientID, testRedirectURI, "")
	u, err := url.Parse(authorizeURL(conf, "urn:uuid:host", "state", "nonce", "verifier"))
	require.NoError(t, err)
	require.Equal(t, authURL, u.Scheme+"://"+u.Host+u.Path)

	q := u.Query()
	require.Equal(t, "code", q.Get("response_type"))
	require.Equal(t, dynamicClientID, q.Get("client_id"))
	require.Equal(t, agentName, q.Get("agent_name_hint"))
	require.Equal(t, "urn:uuid:host", q.Get("ext_agent_host_id"))
	require.Equal(t, scope, q.Get("scope"))
	require.Equal(t, Resource, q.Get("resource"))
	require.Equal(t, "state", q.Get("state"))
	require.Equal(t, "nonce", q.Get("nonce"))
	require.Equal(t, "S256", q.Get("code_challenge_method"))
	require.Equal(t, oauth2.S256ChallengeFromVerifier("verifier"), q.Get("code_challenge"))
	require.Equal(t, testRedirectURI, q.Get("redirect_uri"))
}

func TestAuthorizeURLReauthorizationOmitsNameHint(t *testing.T) {
	t.Parallel()

	conf := newConfig("oaiapp_issued", testRedirectURI, "")
	q := mustQuery(t, authorizeURL(conf, "urn:uuid:host", "s", "n", "v"))
	require.Equal(t, "oaiapp_issued", q.Get("client_id"))
	require.Empty(t, q.Get("agent_name_hint"))
}

func TestStartLogin(t *testing.T) {
	t.Parallel()

	first, err := StartLogin(t.Context(), "urn:uuid:host", "")
	require.NoError(t, err)
	defer first.Close()

	q := mustQuery(t, first.AuthURL)
	require.True(t, strings.HasPrefix(q.Get("redirect_uri"), "http://127.0.0.1:"))
	require.True(t, strings.HasSuffix(q.Get("redirect_uri"), callbackPath))
	require.Equal(t, dynamicClientID, q.Get("client_id"))
	require.NotEmpty(t, q.Get("state"))
	require.NotEmpty(t, q.Get("nonce"))
	require.NotEqual(t, q.Get("state"), q.Get("nonce"))

	again, err := StartLogin(t.Context(), "urn:uuid:host", "oaiapp_issued")
	require.NoError(t, err)
	defer again.Close()
	require.Equal(t, "oaiapp_issued", mustQuery(t, again.AuthURL).Get("client_id"))
	require.NotEqual(t, first.callback.State, again.callback.State)
	require.NotEqual(t, first.verifier, again.verifier)
}

func TestStartLoginRequiresHostID(t *testing.T) {
	t.Parallel()

	_, err := StartLogin(t.Context(), "", "")
	require.ErrorContains(t, err, "host id")
}

func TestExchangeCode(t *testing.T) {
	t.Parallel()

	tokenURL, forms := tokenStub(t, func(url.Values) (int, string) {
		return http.StatusOK, tokenJSON(t, map[string]any{
			"access_token":  "acc",
			"refresh_token": "ref",
			"id_token":      idToken(t, signInClaims("oaiapp_issued", "nonce-1")),
			"expires_in":    3600,
			"scope":         "openid " + planScope,
		})
	})

	conf := newConfig("oaiapp_issued", testRedirectURI, tokenURL)
	token, err := exchangeCode(t.Context(), conf, "auth-code", "verifier", "nonce-1")
	require.NoError(t, err)
	require.Equal(t, "acc", token.AccessToken)
	require.Equal(t, "ref", token.RefreshToken)
	require.Equal(t, 3600, token.ExpiresIn)
	require.Greater(t, token.ExpiresAt, time.Now().Unix())
	require.Equal(t, "oaiapp_issued", token.Client.ClientID)
	require.Equal(t, tokenURL, token.Client.TokenURL)

	got := <-forms
	require.Equal(t, "authorization_code", got.Get("grant_type"))
	require.Equal(t, "auth-code", got.Get("code"))
	require.Equal(t, "oaiapp_issued", got.Get("client_id"))
	require.Equal(t, "verifier", got.Get("code_verifier"))
	require.Equal(t, Resource, got.Get("resource"))
	require.Equal(t, testRedirectURI, got.Get("redirect_uri"))
}

func TestExchangeCodeRejects(t *testing.T) {
	t.Parallel()

	valid := idToken(t, signInClaims("oaiapp_issued", "nonce-1"))
	tests := []struct {
		name    string
		reply   map[string]any
		wantErr string
	}{
		{
			name:    "missing plan scope",
			reply:   map[string]any{"access_token": "acc", "id_token": valid, "scope": "openid profile email"},
			wantErr: planScope,
		},
		{
			name:    "missing id token",
			reply:   map[string]any{"access_token": "acc"},
			wantErr: "missing id_token",
		},
		{
			name:    "id token for another sign-in",
			reply:   map[string]any{"access_token": "acc", "id_token": idToken(t, signInClaims("oaiapp_issued", "other"))},
			wantErr: "nonce",
		},
		{
			name:    "id token for another client",
			reply:   map[string]any{"access_token": "acc", "id_token": idToken(t, signInClaims("oaiapp_other", "nonce-1"))},
			wantErr: "audience",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tokenURL, _ := tokenStub(t, func(url.Values) (int, string) {
				return http.StatusOK, tokenJSON(t, tt.reply)
			})
			conf := newConfig("oaiapp_issued", testRedirectURI, tokenURL)
			_, err := exchangeCode(t.Context(), conf, "code", "v", "nonce-1")
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestRefreshToken(t *testing.T) {
	t.Parallel()

	tokenURL, forms := tokenStub(t, func(url.Values) (int, string) {
		return http.StatusOK, `{"access_token":"new","refresh_token":"rotated","expires_in":1800}`
	})

	refreshed, err := RefreshToken(t.Context(), storedToken("old", tokenURL))
	require.NoError(t, err)
	require.Equal(t, "new", refreshed.AccessToken)
	require.Equal(t, "rotated", refreshed.RefreshToken)
	require.Equal(t, 1800, refreshed.ExpiresIn)
	require.Equal(t, "oaiapp_issued", refreshed.Client.ClientID)
	require.Equal(t, tokenURL, refreshed.Client.TokenURL)

	got := <-forms
	require.Equal(t, "refresh_token", got.Get("grant_type"))
	require.Equal(t, "old", got.Get("refresh_token"))
	require.Equal(t, "oaiapp_issued", got.Get("client_id"))
	require.Empty(t, got.Get("resource"))
}

func TestRefreshTokenIgnoresIDToken(t *testing.T) {
	t.Parallel()

	for name, raw := range map[string]string{
		"malformed":         "not-a-jwt",
		"other client":      idToken(t, signInClaims("oaiapp_other", "")),
		"expired":           idToken(t, map[string]any{"iss": issuer, "aud": "oaiapp_issued", "exp": 1}),
		"untrusted issuer":  idToken(t, map[string]any{"iss": "https://evil.example", "aud": "oaiapp_issued"}),
		"not yet valid nbf": idToken(t, map[string]any{"iss": issuer, "nbf": time.Now().Add(time.Hour).Unix()}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tokenURL, _ := tokenStub(t, func(url.Values) (int, string) {
				return http.StatusOK, tokenJSON(t, map[string]any{
					"access_token": "new", "refresh_token": "rotated", "id_token": raw, "expires_in": 3600,
				})
			})
			refreshed, err := RefreshToken(t.Context(), storedToken("old", tokenURL))
			require.NoError(t, err)
			require.Equal(t, "rotated", refreshed.RefreshToken)
		})
	}
}

func TestRefreshTokenKeepsRefreshWhenOmitted(t *testing.T) {
	t.Parallel()

	tokenURL, _ := tokenStub(t, func(url.Values) (int, string) {
		return http.StatusOK, `{"access_token":"new"}`
	})

	refreshed, err := RefreshToken(t.Context(), storedToken("keep-me", tokenURL))
	require.NoError(t, err)
	require.Equal(t, "keep-me", refreshed.RefreshToken)
	require.Equal(t, defaultAccessTokenTTL, refreshed.ExpiresIn)
	require.False(t, refreshed.IsExpired())
}

func TestRefreshTokenSurfacesServerError(t *testing.T) {
	t.Parallel()

	tokenURL, _ := tokenStub(t, func(url.Values) (int, string) {
		return http.StatusBadRequest, `{"error":"invalid_grant","error_description":"refresh token already used"}`
	})

	_, err := RefreshToken(t.Context(), storedToken("spent", tokenURL))
	require.ErrorContains(t, err, "invalid_grant")
	var retrieveErr *oauth2.RetrieveError
	require.True(t, errors.As(err, &retrieveErr))
	require.Equal(t, "invalid_grant", retrieveErr.ErrorCode)
}

func TestRefreshTokenRejectsMissingPlanScope(t *testing.T) {
	t.Parallel()

	tokenURL, _ := tokenStub(t, func(url.Values) (int, string) {
		return http.StatusOK, `{"access_token":"new","scope":"openid email"}`
	})

	_, err := RefreshToken(t.Context(), storedToken("old", tokenURL))
	require.ErrorContains(t, err, planScope)
}

func TestRefreshTokenRequiresIssuedClient(t *testing.T) {
	t.Parallel()

	for name, token := range map[string]*oauth.Token{
		"nil token":        nil,
		"no refresh token": {Client: &oauth.OAuthClient{ClientID: "oaiapp_issued"}},
		"no client":        {RefreshToken: "r"},
		"dynamic client":   {RefreshToken: "r", Client: &oauth.OAuthClient{ClientID: dynamicClientID}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := RefreshToken(t.Context(), token)
			require.Error(t, err)
		})
	}
}

func TestLoginSessionWait(t *testing.T) {
	t.Parallel()

	session, err := StartLogin(t.Context(), "urn:uuid:host", "")
	require.NoError(t, err)
	tokenURL, forms := tokenStub(t, func(url.Values) (int, string) {
		return http.StatusOK, tokenJSON(t, map[string]any{
			"access_token":  "acc",
			"refresh_token": "ref",
			"id_token":      idToken(t, signInClaims("oaiapp_fresh", session.nonce)),
			"expires_in":    3600,
			"scope":         planScope,
		})
	})
	session.conf.Endpoint.TokenURL = tokenURL
	wait := startWait(t, session)

	status, body := redirect(t, session, url.Values{
		"code": {"the-code"}, "state": {session.callback.State}, "client_id": {"oaiapp_fresh"},
	})
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, body, "Authentication complete")

	got := <-wait
	require.NoError(t, got.err)
	require.Equal(t, "acc", got.token.AccessToken)
	require.Equal(t, "oaiapp_fresh", got.token.Client.ClientID)
	form := <-forms
	require.Equal(t, "oaiapp_fresh", form.Get("client_id"))
	require.Equal(t, session.verifier, form.Get("code_verifier"))
}

func TestLoginSessionWaitRejects(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		clientID string
		reply    func(s *LoginSession) (int, string)
		query    func(s *LoginSession) url.Values
		wantErr  string
	}{
		{
			name:    "registration without issued client",
			query:   func(s *LoginSession) url.Values { return url.Values{"code": {"c"}, "state": {s.callback.State}} },
			wantErr: "issued client ID",
		},
		{
			name:     "callback rebinds the client",
			clientID: "oaiapp_issued",
			query: func(s *LoginSession) url.Values {
				return url.Values{"code": {"c"}, "state": {s.callback.State}, "client_id": {"oaiapp_other"}}
			},
			wantErr: "does not match",
		},
		{
			name:     "exchange refused",
			clientID: "oaiapp_issued",
			reply: func(*LoginSession) (int, string) {
				return http.StatusBadRequest, `{"error":"invalid_grant"}`
			},
			query:   func(s *LoginSession) url.Values { return url.Values{"code": {"c"}, "state": {s.callback.State}} },
			wantErr: "invalid_grant",
		},
		{
			name:     "plan usage not granted",
			clientID: "oaiapp_issued",
			reply: func(s *LoginSession) (int, string) {
				return http.StatusOK, tokenJSON(t, map[string]any{
					"access_token": "acc",
					"id_token":     idToken(t, signInClaims("oaiapp_issued", s.nonce)),
					"scope":        "openid",
				})
			},
			query:   func(s *LoginSession) url.Values { return url.Values{"code": {"c"}, "state": {s.callback.State}} },
			wantErr: planScope,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			session, err := StartLogin(t.Context(), "urn:uuid:host", tt.clientID)
			require.NoError(t, err)
			if tt.reply != nil {
				session.conf.Endpoint.TokenURL, _ = tokenStub(t, func(url.Values) (int, string) {
					return tt.reply(session)
				})
			}
			wait := startWait(t, session)

			status, body := redirect(t, session, tt.query(session))
			require.Equal(t, http.StatusBadRequest, status)
			require.Contains(t, body, "Authentication failed")
			require.ErrorContains(t, (<-wait).err, tt.wantErr)
		})
	}
}

func TestIssuedClientID(t *testing.T) {
	t.Parallel()

	id, err := issuedClientID(dynamicClientID, "oaiapp_new")
	require.NoError(t, err)
	require.Equal(t, "oaiapp_new", id)

	_, err = issuedClientID(dynamicClientID, "")
	require.ErrorContains(t, err, "issued client ID")

	_, err = issuedClientID(dynamicClientID, dynamicClientID)
	require.Error(t, err)

	id, err = issuedClientID("oaiapp_kept", "")
	require.NoError(t, err)
	require.Equal(t, "oaiapp_kept", id)

	_, err = issuedClientID("oaiapp_kept", "oaiapp_other")
	require.ErrorContains(t, err, "does not match")
}

func TestScopeGranted(t *testing.T) {
	t.Parallel()

	require.True(t, scopeGranted("", planScope))
	require.True(t, scopeGranted("openid "+planScope+" email", planScope))
	require.False(t, scopeGranted("openid email", planScope))
	require.False(t, scopeGranted(planScope+".extra", planScope))
}

func tokenStub(t *testing.T, respond func(url.Values) (int, string)) (string, <-chan url.Values) {
	t.Helper()
	forms := make(chan url.Values, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		forms <- r.PostForm
		status, body := respond(r.PostForm)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, forms
}

func tokenJSON(t *testing.T, fields map[string]any) string {
	t.Helper()
	body, err := json.Marshal(fields)
	require.NoError(t, err)
	return string(body)
}

func signInClaims(clientID, nonce string) map[string]any {
	return map[string]any{
		"iss": issuer, "sub": "user", "aud": clientID, "nonce": nonce,
		"exp": time.Now().Add(time.Hour).Unix(),
	}
}

func storedToken(refreshToken, tokenURL string) *oauth.Token {
	return &oauth.Token{
		AccessToken:  "old-access",
		RefreshToken: refreshToken,
		Client:       &oauth.OAuthClient{ClientID: "oaiapp_issued", TokenURL: tokenURL},
	}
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

func mustQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u.Query()
}
