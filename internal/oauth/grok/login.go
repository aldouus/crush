package grok

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"strings"

	"github.com/taigrr/crush/internal/oauth"
	"golang.org/x/oauth2"
)

// The Grok CLI's client registers http://127.0.0.1:<port>/callback.
const callbackPath = "/callback"

// LoginSession is an in-progress browser sign-in. Send the user to
// AuthURL, then call Wait.
type LoginSession struct {
	AuthURL string

	conf     *oauth2.Config
	verifier string
	callback *oauth.Loopback
}

func StartLogin(ctx context.Context) (*LoginSession, error) {
	authEndpoint, tokenEndpoint := discoverEndpoints(ctx, defaultIssuer)
	return newLoginSession(ctx, authEndpoint, tokenEndpoint)
}

func newLoginSession(ctx context.Context, authEndpoint, tokenEndpoint string) (*LoginSession, error) {
	callback, err := oauth.ListenLoopback(ctx, callbackPath)
	if err != nil {
		return nil, err
	}
	conf := newConfig(oauthClientID, authEndpoint, tokenEndpoint)
	conf.RedirectURL = callback.RedirectURI
	conf.Scopes = strings.Fields(scope)

	verifier := oauth2.GenerateVerifier()
	return &LoginSession{
		AuthURL: conf.AuthCodeURL(callback.State,
			oauth2.S256ChallengeOption(verifier),
			oauth2.SetAuthURLParam("nonce", rand.Text()),
		),
		conf:     conf,
		verifier: verifier,
		callback: callback,
	}, nil
}

func (s *LoginSession) Close() {
	s.callback.Close()
}

func (s *LoginSession) Wait(ctx context.Context) (*oauth.Token, error) {
	return s.callback.Wait(ctx, func(ctx context.Context, query url.Values) (*oauth.Token, error) {
		tok, err := s.conf.Exchange(oauth.WithTokenClient(ctx, tokenClient), query.Get("code"),
			oauth2.VerifierOption(s.verifier),
		)
		if err != nil {
			return nil, fmt.Errorf("grok: code exchange: %w", err)
		}
		return oauth.FromOAuth2(tok, s.conf, defaultAccessTokenTTL), nil
	})
}
