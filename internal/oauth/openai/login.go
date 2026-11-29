package openai

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/taigrr/crush/internal/oauth"
)

// LoginSession is an in-progress browser authorization-code + PKCE flow
// against OpenAI's Sign in with ChatGPT endpoints. Start it with
// [StartLogin], send the user to AuthURL, then call [LoginSession.Wait]
// to block until the loopback redirect delivers the code and it is
// exchanged for a token.
type LoginSession struct {
	// AuthURL is the authorization URL the user must open in a browser.
	AuthURL string

	redirectURI  string
	codeVerifier string
	state        string
	nonce        string
	// clientID is DynamicClientID on a first registration. Wait replaces
	// it with the issued ID the callback returns before the exchange.
	clientID string
	listener net.Listener
}

// StartLogin binds a loopback callback server on 127.0.0.1 and builds
// the authorization URL. The returned session owns the listener until
// [LoginSession.Wait] or [LoginSession.Close] is called.
//
// issuedClientID is empty for a first registration and the previously
// issued client ID when reauthorizing an existing account.
func StartLogin(ctx context.Context, hostID, issuedClientID string) (*LoginSession, error) {
	if hostID == "" {
		return nil, fmt.Errorf("openai: a host id is required")
	}
	clientID := issuedClientID
	if clientID == "" {
		clientID = DynamicClientID
	}
	return newLoginSession(ctx, hostID, clientID)
}

func newLoginSession(ctx context.Context, hostID, clientID string) (*LoginSession, error) {
	// OpenAI requires the literal host 127.0.0.1. The port may vary
	// between attempts; the path may not.
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("openai: could not start callback server: %w", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d%s", port, callbackPath)

	key, err := newPKCE()
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	state, err := randomToken(32)
	if err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("openai: could not generate state: %w", err)
	}
	nonce, err := randomToken(32)
	if err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("openai: could not generate nonce: %w", err)
	}

	return &LoginSession{
		AuthURL:      authorizeURL(redirectURI, clientID, hostID, state, nonce, key),
		redirectURI:  redirectURI,
		codeVerifier: key.verifier,
		state:        state,
		nonce:        nonce,
		clientID:     clientID,
		listener:     listener,
	}, nil
}

// Close releases the callback listener without waiting. Safe to call
// after Wait (which closes it too).
func (s *LoginSession) Close() {
	if s.listener != nil {
		_ = s.listener.Close()
	}
}

// callbackResult carries the outcome of the loopback redirect from the
// HTTP handler goroutine back to Wait.
type callbackResult struct {
	code     string
	state    string
	clientID string
	err      error
}

// Wait serves the loopback callback until OpenAI redirects with an
// authorization code (or ctx is cancelled), validates the state, and
// exchanges the code for a token. The callback listener is always closed
// before returning.
func (s *LoginSession) Wait(ctx context.Context) (*oauth.Token, error) {
	defer s.Close()

	resultCh := make(chan callbackResult, 1)
	mux := http.NewServeMux()
	mux.HandleFunc(callbackPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		errStr := q.Get("error")
		code := q.Get("code")
		// Ignore stray requests (favicon probes, browser prefetch) that
		// carry neither a code nor an error, so they cannot latch the
		// single-slot result channel ahead of the genuine redirect.
		if errStr == "" && code == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if errStr != "" {
			desc := q.Get("error_description")
			writeCallbackPage(w, false)
			select {
			case resultCh <- callbackResult{err: fmt.Errorf("openai: authorization failed: %s %s", errStr, desc)}:
			default:
			}
			return
		}
		writeCallbackPage(w, true)
		select {
		case resultCh <- callbackResult{code: code, state: q.Get("state"), clientID: q.Get("client_id")}:
		default:
		}
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(s.listener) }()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-resultCh:
		if res.err != nil {
			return nil, res.err
		}
		if res.state != s.state {
			return nil, fmt.Errorf("openai: state mismatch (possible CSRF)")
		}
		if res.code == "" {
			return nil, fmt.Errorf("openai: callback missing authorization code")
		}
		clientID, err := issuedClientID(s.clientID, res.clientID)
		if err != nil {
			return nil, err
		}
		return exchangeCode(ctx, res.code, s.redirectURI, clientID, s.codeVerifier, s.nonce)
	}
}

// issuedClientID resolves the client ID to send to the token endpoint.
// A first registration must receive a fresh issued ID. A reauthorization
// keeps the ID it started with, and a callback that returns a different
// one is rejected rather than silently rebinding the account.
func issuedClientID(started, returned string) (string, error) {
	if started == DynamicClientID {
		if returned == "" || returned == DynamicClientID {
			return "", fmt.Errorf("openai: registration did not return an issued client ID")
		}
		return returned, nil
	}
	if returned != "" && returned != started {
		return "", fmt.Errorf("openai: callback client ID does not match the registered client")
	}
	return started, nil
}

// writeCallbackPage renders a minimal browser response the user sees
// after the redirect completes.
func writeCallbackPage(w http.ResponseWriter, ok bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if ok {
		_, _ = io.WriteString(w, "<html><body><h2>Authentication complete.</h2><p>You can close this window and return to Crush.</p></body></html>")
		return
	}
	w.WriteHeader(http.StatusBadRequest)
	_, _ = io.WriteString(w, "<html><body><h2>Authentication failed.</h2><p>Return to Crush for details.</p></body></html>")
}
