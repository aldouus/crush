// Package openai implements Sign in with ChatGPT for open-source,
// locally hosted clients.
//
// It is the dynamic-registration flow OpenAI publishes for third-party
// tools, not the Codex CLI's client. The first sign-in registers Crush
// under its own name (client_id=dynamic_agent_client) and the callback
// returns an issued client ID bound to the user's account. Later
// refreshes and sign-ins reuse that issued ID. Requests then go to the
// public Responses API with the resulting bearer token.
package openai

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/taigrr/crush/internal/oauth"
)

const (
	// Issuer is OpenAI's authorization server.
	Issuer = "https://auth.openai.com"

	// AuthorizeURL is the browser endpoint for the open-source
	// dynamic-registration flow.
	AuthorizeURL = Issuer + "/api/accounts/authorize"

	// TokenURL is the token endpoint for both the authorization-code
	// exchange and refresh.
	TokenURL = Issuer + "/api/accounts/oauth/token"

	// JWKSURL is the production key set used to verify ID tokens.
	JWKSURL = Issuer + "/.well-known/jwks.json"

	// Resource is the Responses API the issued token is good for.
	Resource = "https://api.openai.com/v1"

	// DynamicClientID is the first-time registration entrypoint. It is
	// not a client ID to store or send on the token exchange; the
	// callback returns the real one.
	DynamicClientID = "dynamic_agent_client"

	// AgentName is the name shown on the consent screen. OpenAI requires
	// the app's own name, used consistently, rather than another
	// product's identity.
	AgentName = "Crush"

	// Scope requests identity, a refresh token, and permission to spend
	// the user's ChatGPT plan on Responses API calls.
	Scope = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"

	// PlanScope is the grant that authorizes ChatGPT plan usage. A
	// sign-in that returns an ID token without it authenticated the
	// user but did not authorize inference.
	PlanScope = "chatgpt.tokens.use.direct"

	callbackPath = "/auth/callback"

	// defaultAccessTokenTTL is the lifetime assumed when the token
	// endpoint omits expires_in. OpenAI's documented lifetime is one
	// hour.
	defaultAccessTokenTTL = 3600
)

// HTTPClient is the client used for token requests. Tests replace it.
var HTTPClient = &http.Client{Timeout: 30 * time.Second}

// tokenEndpoint is the token URL actually called. Tests point it at a
// stub server.
var tokenEndpoint = TokenURL

// pkce holds the proof key for one authorization attempt.
type pkce struct {
	verifier  string
	challenge string
}

func newPKCE() (pkce, error) {
	verifier, err := randomToken(64)
	if err != nil {
		return pkce{}, fmt.Errorf("openai: could not generate PKCE verifier: %w", err)
	}
	sum := sha256.Sum256([]byte(verifier))
	return pkce{
		verifier:  verifier,
		challenge: base64.RawURLEncoding.EncodeToString(sum[:]),
	}, nil
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// authorizeURL builds the browser URL. registrationClientID is
// DynamicClientID for a first sign-in and the previously issued client
// ID for a reauthorization. hostID is the stable per-install identifier.
func authorizeURL(redirectURI, registrationClientID, hostID, state, nonce string, key pkce) string {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", registrationClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", Scope)
	q.Set("resource", Resource)
	q.Set("code_challenge", key.challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("ext_agent_host_id", hostID)
	if registrationClientID == DynamicClientID {
		q.Set("agent_name_hint", AgentName)
	}
	return AuthorizeURL + "?" + q.Encode()
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

// idTokenCheck is what an ID token must satisfy before its claims are
// trusted. Zero values skip that check, which is how a refresh (no
// nonce, no fresh registration) reuses the same verifier.
type idTokenCheck struct {
	clientID string
	nonce    string
}

// exchangeCode trades the authorization code for a token pair. clientID
// must be the issued client ID from the callback, never
// DynamicClientID. nonce is the value sent on the authorize request;
// the ID token is rejected unless it carries the same one.
func exchangeCode(ctx context.Context, code, redirectURI, clientID, verifier, nonce string) (*oauth.Token, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("code_verifier", verifier)
	form.Set("resource", Resource)
	return requestToken(ctx, form, "", idTokenCheck{clientID: clientID, nonce: nonce})
}

// RefreshToken exchanges a refresh token for a fresh pair. The
// authorization server rotates refresh tokens, so the previous one is
// kept only when the response omits a replacement. The issued client ID
// travels with the token so the next refresh needs nothing else.
func RefreshToken(ctx context.Context, token *oauth.Token) (*oauth.Token, error) {
	if token == nil || token.RefreshToken == "" {
		return nil, fmt.Errorf("openai: no refresh token available")
	}
	clientID := ""
	endpoint := tokenEndpoint
	if token.Client != nil {
		clientID = token.Client.ClientID
		if token.Client.TokenURL != "" {
			endpoint = token.Client.TokenURL
		}
	}
	if clientID == "" || clientID == DynamicClientID {
		return nil, fmt.Errorf("openai: missing issued client ID for refresh")
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", token.RefreshToken)
	form.Set("client_id", clientID)
	refreshed, err := requestToken(ctx, form, endpoint, idTokenCheck{clientID: clientID})
	if err != nil {
		return nil, fmt.Errorf("openai: refresh token: %w", err)
	}
	if refreshed.RefreshToken == "" {
		refreshed.RefreshToken = token.RefreshToken
	}
	return refreshed, nil
}

func requestToken(ctx context.Context, form url.Values, endpoint string, check idTokenCheck) (*oauth.Token, error) {
	if endpoint == "" {
		endpoint = tokenEndpoint
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("openai: read token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("openai: token request failed: status %d body %q", resp.StatusCode, string(body))
	}

	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, fmt.Errorf("openai: decode token response: %w", err)
	}
	if tr.AccessToken == "" {
		return nil, fmt.Errorf("openai: token response missing access_token")
	}
	if !scopeGranted(tr.Scope, PlanScope) {
		return nil, fmt.Errorf("openai: ChatGPT plan usage was not granted (missing %s); enable it for Crush in ChatGPT settings and sign in again", PlanScope)
	}
	// An ID token is required on the authorization-code exchange, where
	// a nonce was sent. A refresh may omit one; when present it is
	// checked the same way, without a nonce.
	if tr.IDToken == "" {
		if check.nonce != "" {
			return nil, fmt.Errorf("openai: token response missing id_token")
		}
	} else if _, err := verifyIDToken(ctx, tr.IDToken, check); err != nil {
		return nil, err
	}
	if tr.ExpiresIn <= 0 {
		tr.ExpiresIn = defaultAccessTokenTTL
	}

	token := &oauth.Token{
		AccessToken:  tr.AccessToken,
		RefreshToken: tr.RefreshToken,
		ExpiresIn:    tr.ExpiresIn,
		Client: &oauth.OAuthClient{
			ClientID: form.Get("client_id"),
			TokenURL: endpoint,
		},
	}
	token.SetExpiresAt()
	return token, nil
}

// scopeGranted reports whether a space-separated scope list contains
// want.
func scopeGranted(scopes, want string) bool {
	if scopes == "" {
		// A token endpoint that omits scope granted the requested set
		// (RFC 6749 §5.1). Reject only an explicit denial.
		return true
	}
	for scope := range strings.FieldsSeq(scopes) {
		if scope == want {
			return true
		}
	}
	return false
}
