// Package openai implements Sign in with ChatGPT through the
// dynamic-registration flow OpenAI publishes for third-party tools, not
// the Codex CLI's client. The first sign-in registers Crush under its own
// name and the callback returns an issued client ID bound to the user's
// account, which later sign-ins and refreshes reuse.
package openai

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/taigrr/crush/internal/oauth"
	"golang.org/x/oauth2"
)

const (
	issuer          = "https://auth.openai.com"
	authURL         = issuer + "/api/accounts/authorize"
	defaultTokenURL = issuer + "/api/accounts/oauth/token"

	// Resource is the only API the issued token may be sent to.
	Resource = "https://api.openai.com/v1"

	// dynamicClientID starts a first registration. It is never sent to
	// the token endpoint; the callback returns the client ID to use.
	dynamicClientID = "dynamic_agent_client"

	// OpenAI requires the app's own name on the consent screen.
	agentName = "Crush"

	scope     = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
	planScope = "chatgpt.tokens.use.direct"

	callbackPath          = "/auth/callback"
	defaultAccessTokenTTL = 3600
)

var tokenClient = oauth.NewTokenClient(nil)

func newConfig(clientID, redirectURI, tokenURL string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:    clientID,
		RedirectURL: redirectURI,
		Scopes:      strings.Fields(scope),
		Endpoint: oauth2.Endpoint{
			AuthURL:   authURL,
			TokenURL:  cmp.Or(tokenURL, defaultTokenURL),
			AuthStyle: oauth2.AuthStyleInParams,
		},
	}
}

func authorizeURL(conf *oauth2.Config, hostID, state, nonce, verifier string) string {
	opts := []oauth2.AuthCodeOption{
		oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("resource", Resource),
		oauth2.SetAuthURLParam("nonce", nonce),
		oauth2.SetAuthURLParam("ext_agent_host_id", hostID),
	}
	if conf.ClientID == dynamicClientID {
		opts = append(opts, oauth2.SetAuthURLParam("agent_name_hint", agentName))
	}
	return conf.AuthCodeURL(state, opts...)
}

func exchangeCode(ctx context.Context, conf *oauth2.Config, code, verifier, nonce string) (*oauth.Token, error) {
	tok, err := conf.Exchange(oauth.WithTokenClient(ctx, tokenClient), code,
		oauth2.VerifierOption(verifier),
		oauth2.SetAuthURLParam("resource", Resource),
	)
	if err != nil {
		return nil, fmt.Errorf("openai: code exchange: %w", err)
	}
	token, err := planToken(tok, conf)
	if err != nil {
		return nil, err
	}
	idToken, _ := tok.Extra("id_token").(string)
	if err := checkIDToken(idToken, conf.ClientID, nonce); err != nil {
		return nil, err
	}
	return token, nil
}

// RefreshToken ignores any ID token in the response: the server has
// already rotated the refresh token by then, so failing on an optional
// check would strand the user without a usable pair.
func RefreshToken(ctx context.Context, token *oauth.Token) (*oauth.Token, error) {
	if token == nil || token.RefreshToken == "" {
		return nil, fmt.Errorf("openai: no refresh token available")
	}
	var clientID, tokenURL string
	if token.Client != nil {
		clientID, tokenURL = token.Client.ClientID, token.Client.TokenURL
	}
	if clientID == "" || clientID == dynamicClientID {
		return nil, fmt.Errorf("openai: missing issued client ID for refresh")
	}

	conf := newConfig(clientID, "", tokenURL)
	// With no access token the source refreshes immediately, and keeps
	// the old refresh token when the response does not rotate it.
	source := conf.TokenSource(oauth.WithTokenClient(ctx, tokenClient), &oauth2.Token{RefreshToken: token.RefreshToken})
	tok, err := source.Token()
	if err != nil {
		return nil, fmt.Errorf("openai: refresh token: %w", err)
	}
	return planToken(tok, conf)
}

func planToken(tok *oauth2.Token, conf *oauth2.Config) (*oauth.Token, error) {
	if granted, _ := tok.Extra("scope").(string); !scopeGranted(granted, planScope) {
		return nil, fmt.Errorf("openai: ChatGPT plan usage was not granted (missing %s); enable it for Crush in ChatGPT settings and sign in again", planScope)
	}
	return oauth.FromOAuth2(tok, conf, defaultAccessTokenTTL), nil
}

// An omitted scope means the requested set was granted (RFC 6749 §5.1).
func scopeGranted(scopes, want string) bool {
	return scopes == "" || slices.Contains(strings.Fields(scopes), want)
}
