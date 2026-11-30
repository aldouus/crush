package grok

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/taigrr/crush/internal/oauth"
	"golang.org/x/oauth2"
)

const (
	// defaultIssuer is the xAI OIDC issuer used when the auth file does
	// not record one.
	defaultIssuer = "https://auth.x.ai"
	// defaultAuthURL is the OIDC authorization endpoint used when
	// discovery fails or has not run yet.
	defaultAuthURL = defaultIssuer + "/oauth2/auth"
	// defaultTokenURL is the OIDC token endpoint used when discovery
	// fails or has not run yet.
	defaultTokenURL = defaultIssuer + "/oauth2/token"
	// scope requested on the browser flow and refresh, matching the
	// frozen scope set the Grok CLI uses (grok-build config.rs
	// default_oauth2_scopes).
	scope = "openid profile email offline_access grok-cli:access api:access conversations:read conversations:write workspaces:read workspaces:write"

	// oauthClientID is the public OIDC client the Grok CLI registers for
	// the loopback authorization-code + PKCE flow (grok-build config.rs).
	oauthClientID = "b1a00492-073a-47ea-816f-4c329264a828"

	// clientVersion is reported to the chat proxy via x-grok-client-version.
	// The proxy rejects requests without a sufficiently recent version.
	clientVersion    = "1.0.70"
	clientIdentifier = "grok-shell"
	clientMode       = "cli"
	userAgent        = "xai-grok-cli/" + clientVersion

	// defaultAccessTokenTTL is the lifetime assumed for a refreshed
	// access token when the IdP omits expires_in, so the token is not
	// treated as immediately expired.
	defaultAccessTokenTTL = 3600
)

// Headers returns the client-identifying headers the Grok subscription
// proxy requires on every request.
func Headers() map[string]string {
	return map[string]string{
		"User-Agent":               userAgent,
		"x-grok-client-version":    clientVersion,
		"x-grok-client-identifier": clientIdentifier,
		"x-grok-client-mode":       clientMode,
	}
}

// TokenFromCredentials builds an oauth.Token from disk credentials,
// stashing the client ID and token endpoint so a later refresh can run
// without re-reading the Grok CLI auth file.
func TokenFromCredentials(ctx context.Context, creds *Credentials) *oauth.Token {
	tokenURL := discoverTokenURL(ctx, creds.Issuer)
	tok := &oauth.Token{
		AccessToken:  creds.AccessToken,
		RefreshToken: creds.RefreshToken,
		Client: &oauth.OAuthClient{
			ClientID: creds.ClientID,
			TokenURL: tokenURL,
		},
	}
	if !creds.ExpiresAt.IsZero() {
		tok.ExpiresAt = creds.ExpiresAt.Unix()
		tok.SetExpiresIn()
	} else {
		tok.SetExpiresAt()
	}
	return tok
}

// The xAI authorization server expects the Grok CLI's identifying
// headers on token requests.
var tokenClient = oauth.NewTokenClient(map[string]string{
	"User-Agent":            userAgent,
	"x-grok-client-version": clientVersion,
})

func newConfig(clientID, authURL, tokenURL string) *oauth2.Config {
	return &oauth2.Config{
		ClientID: clientID,
		Endpoint: oauth2.Endpoint{
			AuthURL:   authURL,
			TokenURL:  tokenURL,
			AuthStyle: oauth2.AuthStyleInParams,
		},
	}
}

// RefreshToken exchanges the token's refresh token for a fresh access
// token using the xAI OIDC token endpoint. The returned token preserves
// the client metadata needed for future refreshes.
func RefreshToken(ctx context.Context, token *oauth.Token) (*oauth.Token, error) {
	if token == nil || token.RefreshToken == "" {
		return nil, fmt.Errorf("grok: no refresh token available")
	}
	var clientID, tokenURL string
	if token.Client != nil {
		clientID, tokenURL = token.Client.ClientID, token.Client.TokenURL
	}
	if clientID == "" {
		return nil, fmt.Errorf("grok: missing OIDC client ID for refresh")
	}

	// The config carries no scopes and a refresh sends none: RFC 6749 §6
	// defaults to the originally-granted scope, and sending Crush's
	// superset with the grok CLI's client_id (which may have been granted
	// a narrower set) would trigger invalid_scope and break the
	// disk-import flow.
	conf := newConfig(clientID, "", cmp.Or(tokenURL, defaultTokenURL))
	// With no access token the source refreshes immediately, and keeps
	// the old refresh token when the response does not rotate it.
	source := conf.TokenSource(oauth.WithTokenClient(ctx, tokenClient), &oauth2.Token{RefreshToken: token.RefreshToken})
	tok, err := source.Token()
	if err != nil {
		return nil, fmt.Errorf("grok: token refresh failed: %w", err)
	}
	return oauth.FromOAuth2(tok, conf, defaultAccessTokenTTL), nil
}

// discoverTokenURL fetches the OIDC discovery document to resolve the
// token endpoint, falling back to the well-known default on any failure.
func discoverTokenURL(ctx context.Context, issuer string) string {
	_, tokenURL := discoverEndpoints(ctx, issuer)
	return tokenURL
}

// discoverEndpoints fetches the OIDC discovery document to resolve the
// authorization and token endpoints, falling back to the well-known
// defaults on any failure.
func discoverEndpoints(ctx context.Context, issuer string) (authURL, tokenURL string) {
	if issuer == "" {
		issuer = defaultIssuer
	}
	authURL, tokenURL = defaultAuthURL, defaultTokenURL
	discoveryURL := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discoveryURL, nil)
	if err != nil {
		return authURL, tokenURL
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return authURL, tokenURL
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return authURL, tokenURL
	}
	var doc struct {
		AuthorizationEndpoint string `json:"authorization_endpoint"`
		TokenEndpoint         string `json:"token_endpoint"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return authURL, tokenURL
	}
	if doc.AuthorizationEndpoint != "" {
		authURL = doc.AuthorizationEndpoint
	}
	if doc.TokenEndpoint != "" {
		tokenURL = doc.TokenEndpoint
	}
	return authURL, tokenURL
}
