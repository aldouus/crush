package oauth

import (
	"context"
	"maps"
	"net/http"
	"time"

	"golang.org/x/oauth2"
)

// NewTokenClient returns an HTTP client for token requests that asks for
// JSON and adds headers to every request.
func NewTokenClient(headers map[string]string) *http.Client {
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: headerTransport(maps.Clone(headers)),
	}
}

// WithTokenClient makes the oauth2 package send token requests through
// client.
func WithTokenClient(ctx context.Context, client *http.Client) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, client)
}

type headerTransport map[string]string

func (h headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Accept", "application/json")
	for k, v := range h {
		req.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(req)
}

// FromOAuth2 converts an oauth2 token response into the stored form.
// defaultTTL, in seconds, applies when the response omits the optional
// expires_in; without it the token would read as expired and refresh on
// every request.
func FromOAuth2(tok *oauth2.Token, conf *oauth2.Config, defaultTTL int) *Token {
	expiresIn := int(tok.ExpiresIn)
	if expiresIn <= 0 {
		expiresIn = defaultTTL
	}
	token := &Token{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		ExpiresIn:    expiresIn,
		Client: &OAuthClient{
			ClientID: conf.ClientID,
			TokenURL: conf.Endpoint.TokenURL,
		},
	}
	token.SetExpiresAt()
	return token
}
