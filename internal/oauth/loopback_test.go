package oauth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const testCallbackPath = "/auth/callback"

func TestListenLoopback(t *testing.T) {
	t.Parallel()

	first, err := ListenLoopback(t.Context(), testCallbackPath)
	require.NoError(t, err)
	defer first.Close()
	require.True(t, strings.HasPrefix(first.RedirectURI, "http://127.0.0.1:"))
	require.True(t, strings.HasSuffix(first.RedirectURI, testCallbackPath))
	require.NotEmpty(t, first.State)

	second, err := ListenLoopback(t.Context(), testCallbackPath)
	require.NoError(t, err)
	defer second.Close()
	require.NotEqual(t, first.State, second.State)
	require.NotEqual(t, first.RedirectURI, second.RedirectURI)
}

func TestLoopbackWait(t *testing.T) {
	t.Parallel()

	callback, err := ListenLoopback(t.Context(), testCallbackPath)
	require.NoError(t, err)
	wait := startWait(t, callback, func(_ context.Context, query url.Values) (*Token, error) {
		return &Token{AccessToken: query.Get("code") + "/" + query.Get("client_id")}, nil
	})

	status, body := redirect(t, callback, url.Values{
		"code": {"the-code"}, "state": {callback.State}, "client_id": {"issued"},
	})
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, body, "Authentication complete")

	got := <-wait
	require.NoError(t, got.err)
	require.Equal(t, "the-code/issued", got.token.AccessToken, "the exchange sees the whole redirect query")
}

func TestLoopbackWaitIgnoresForeignRequests(t *testing.T) {
	t.Parallel()

	callback, err := ListenLoopback(t.Context(), testCallbackPath)
	require.NoError(t, err)
	codes := make(chan string, 8)
	wait := startWait(t, callback, func(_ context.Context, query url.Values) (*Token, error) {
		codes <- query.Get("code")
		return &Token{AccessToken: "acc"}, nil
	})

	for _, q := range []url.Values{
		{},
		{"error": {"access_denied"}},
		{"error": {"access_denied"}, "state": {"WRONG"}},
		{"code": {"stolen"}, "state": {"WRONG"}},
		{"code": {"stolen"}},
	} {
		status, body := redirect(t, callback, q)
		require.Equal(t, http.StatusBadRequest, status, "query %v", q)
		require.NotContains(t, body, "Authentication complete")
	}
	select {
	case got := <-wait:
		t.Fatalf("sign-in ended on a foreign request: %v", got.err)
	case code := <-codes:
		t.Fatalf("a foreign request reached the exchange with code %q", code)
	default:
	}

	status, _ := redirect(t, callback, url.Values{"code": {"real"}, "state": {callback.State}})
	require.Equal(t, http.StatusOK, status)
	got := <-wait
	require.NoError(t, got.err)
	require.Equal(t, "acc", got.token.AccessToken)
	require.Equal(t, "real", <-codes)
}

func TestLoopbackWaitReportsFailureToBrowser(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		query   url.Values
		wantErr string
	}{
		{
			name:    "authorization denied",
			query:   url.Values{"error": {"access_denied"}, "error_description": {"user said no"}},
			wantErr: "authorization failed: access_denied user said no",
		},
		{
			name:    "authorization denied without description",
			query:   url.Values{"error": {"access_denied"}},
			wantErr: "authorization failed: access_denied",
		},
		{
			name:    "no code",
			query:   url.Values{},
			wantErr: "missing authorization code",
		},
		{
			name:    "exchange failed",
			query:   url.Values{"code": {"c"}},
			wantErr: "exchange refused",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			callback, err := ListenLoopback(t.Context(), testCallbackPath)
			require.NoError(t, err)
			wait := startWait(t, callback, func(context.Context, url.Values) (*Token, error) {
				return nil, errors.New("exchange refused")
			})

			tt.query.Set("state", callback.State)
			status, body := redirect(t, callback, tt.query)
			require.Equal(t, http.StatusBadRequest, status)
			require.Contains(t, body, "Authentication failed")
			require.ErrorContains(t, (<-wait).err, tt.wantErr)
		})
	}
}

func TestLoopbackWaitHonorsRedirectOnce(t *testing.T) {
	t.Parallel()

	callback, err := ListenLoopback(t.Context(), testCallbackPath)
	require.NoError(t, err)
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	wait := startWait(t, callback, func(context.Context, url.Values) (*Token, error) {
		entered <- struct{}{}
		<-release
		return &Token{AccessToken: "acc"}, nil
	})

	query := url.Values{"code": {"c"}, "state": {callback.State}}
	first := make(chan int, 1)
	go func() {
		status, _, _ := follow(callback, query)
		first <- status
	}()
	<-entered
	status, _ := redirect(t, callback, query)
	require.Equal(t, http.StatusBadRequest, status)

	close(release)
	require.Equal(t, http.StatusOK, <-first)
	require.NoError(t, (<-wait).err)
	require.Empty(t, entered)
}

func TestLoopbackWaitStopsWithContext(t *testing.T) {
	t.Parallel()

	callback, err := ListenLoopback(t.Context(), testCallbackPath)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = callback.Wait(ctx, func(context.Context, url.Values) (*Token, error) {
		return nil, errors.New("unreachable")
	})
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = follow(callback, url.Values{"code": {"c"}, "state": {callback.State}})
	require.Error(t, err)
}

type waitResult struct {
	token *Token
	err   error
}

func startWait(t *testing.T, callback *Loopback, exchange func(context.Context, url.Values) (*Token, error)) <-chan waitResult {
	t.Helper()
	ch := make(chan waitResult, 1)
	go func() {
		token, err := callback.Wait(t.Context(), exchange)
		ch <- waitResult{token, err}
	}()
	return ch
}

func redirect(t *testing.T, callback *Loopback, q url.Values) (int, string) {
	t.Helper()
	status, body, err := follow(callback, q)
	require.NoError(t, err)
	return status, body
}

func follow(callback *Loopback, q url.Values) (int, string, error) {
	resp, err := http.Get(callback.RedirectURI + "?" + q.Encode())
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), err
}
