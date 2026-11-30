package oauth

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// Loopback receives the redirect that ends a browser authorization-code
// flow. Build the authorization URL from RedirectURI and State, then call
// Wait.
type Loopback struct {
	RedirectURI string
	State       string

	path     string
	listener net.Listener
}

// ListenLoopback binds an OS-chosen port on the literal 127.0.0.1, which
// authorization servers that match loopback redirects require in place of
// localhost.
func ListenLoopback(ctx context.Context, path string) (*Loopback, error) {
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("oauth: could not start callback server: %w", err)
	}
	return &Loopback{
		RedirectURI: "http://" + listener.Addr().String() + path,
		State:       rand.Text(),
		path:        path,
		listener:    listener,
	}, nil
}

func (l *Loopback) Close() {
	_ = l.listener.Close()
}

// Wait blocks until the authorization server redirects back or ctx is
// cancelled, then hands the redirect's query to exchange to trade its
// code for a token. It closes the listener before returning.
func (l *Loopback) Wait(ctx context.Context, exchange func(ctx context.Context, query url.Values) (*Token, error)) (*Token, error) {
	defer l.Close()

	type outcome struct {
		token *Token
		err   error
	}
	done := make(chan outcome, 1)
	var handled atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc(l.path, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		// Any local process can reach this port. Only the redirect that
		// carries this sign-in's state may end it, and only once.
		if query.Get("state") != l.State || !handled.CompareAndSwap(false, true) {
			http.Error(w, "This sign-in link is not valid.", http.StatusBadRequest)
			return
		}
		// The exchange runs before the page is written so the browser
		// never reports a sign-in complete that then failed.
		token, err := granted(ctx, query, exchange)
		writeCallbackPage(w, err == nil)
		done <- outcome{token, err}
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l.listener) }()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-done:
		return res.token, res.err
	}
}

func granted(ctx context.Context, query url.Values, exchange func(context.Context, url.Values) (*Token, error)) (*Token, error) {
	if code := query.Get("error"); code != "" {
		detail := strings.TrimSpace(code + " " + query.Get("error_description"))
		return nil, fmt.Errorf("oauth: authorization failed: %s", detail)
	}
	if query.Get("code") == "" {
		return nil, fmt.Errorf("oauth: callback missing authorization code")
	}
	return exchange(ctx, query)
}

func writeCallbackPage(w http.ResponseWriter, ok bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if ok {
		_, _ = io.WriteString(w, "<html><body><h2>Authentication complete.</h2><p>You can close this window and return to Crush.</p></body></html>")
		return
	}
	w.WriteHeader(http.StatusBadRequest)
	_, _ = io.WriteString(w, "<html><body><h2>Authentication failed.</h2><p>Return to Crush for details.</p></body></html>")
}
