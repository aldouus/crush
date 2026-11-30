package openai

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"net/url"

	"github.com/taigrr/crush/internal/oauth"
	"golang.org/x/oauth2"
)

// LoginSession is an in-progress browser sign-in. Send the user to
// AuthURL, then call Wait.
type LoginSession struct {
	AuthURL string

	conf     *oauth2.Config
	verifier string
	nonce    string
	callback *oauth.Loopback
}

// StartLogin takes an empty issuedClientID for a first registration and
// the previously issued one to reauthorize an existing account.
func StartLogin(ctx context.Context, hostID, issuedClientID string) (*LoginSession, error) {
	if hostID == "" {
		return nil, fmt.Errorf("openai: a host id is required")
	}
	callback, err := oauth.ListenLoopback(ctx, callbackPath)
	if err != nil {
		return nil, err
	}
	s := &LoginSession{
		conf:     newConfig(cmp.Or(issuedClientID, dynamicClientID), callback.RedirectURI, ""),
		verifier: oauth2.GenerateVerifier(),
		nonce:    rand.Text(),
		callback: callback,
	}
	s.AuthURL = authorizeURL(s.conf, hostID, callback.State, s.nonce, s.verifier)
	return s, nil
}

func (s *LoginSession) Close() {
	s.callback.Close()
}

func (s *LoginSession) Wait(ctx context.Context) (*oauth.Token, error) {
	return s.callback.Wait(ctx, func(ctx context.Context, query url.Values) (*oauth.Token, error) {
		clientID, err := issuedClientID(s.conf.ClientID, query.Get("client_id"))
		if err != nil {
			return nil, err
		}
		conf := *s.conf
		conf.ClientID = clientID
		return exchangeCode(ctx, &conf, query.Get("code"), s.verifier, s.nonce)
	})
}

// issuedClientID resolves the client ID for the token exchange. A first
// registration must be issued one; a reauthorization keeps its own, and a
// callback naming a different one is refused rather than rebinding the
// account.
func issuedClientID(started, returned string) (string, error) {
	if started == dynamicClientID {
		if returned == "" || returned == dynamicClientID {
			return "", fmt.Errorf("openai: registration did not return an issued client ID")
		}
		return returned, nil
	}
	if returned != "" && returned != started {
		return "", fmt.Errorf("openai: callback client ID does not match the registered client")
	}
	return started, nil
}
