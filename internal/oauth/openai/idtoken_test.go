package openai

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCheckIDToken(t *testing.T) {
	t.Parallel()

	base := map[string]any{
		"iss": issuer, "sub": "user-1", "aud": "oaiapp_issued", "nonce": "nonce-1",
		"exp": time.Now().Add(time.Hour).Unix(),
	}
	with := func(key string, value any) map[string]any {
		claims := maps.Clone(base)
		claims[key] = value
		return claims
	}

	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "valid", raw: idToken(t, base)},
		{name: "audience list", raw: idToken(t, with("aud", []string{"other", "oaiapp_issued"}))},
		{name: "fractional expiry", raw: idToken(t, with("exp", float64(time.Now().Add(time.Hour).Unix())+0.5))},
		{name: "expiry within leeway", raw: idToken(t, with("exp", time.Now().Add(-time.Minute).Unix()))},
		{name: "not yet valid by local clock", raw: idToken(t, with("nbf", time.Now().Add(time.Minute).Unix()))},
		{name: "missing", raw: "", wantErr: "missing id_token"},
		{name: "malformed", raw: "only.two", wantErr: "malformed"},
		{name: "bad payload", raw: "a.!!!.c", wantErr: "payload"},
		{name: "wrong issuer", raw: idToken(t, with("iss", "https://evil.example")), wantErr: "issuer"},
		{name: "wrong audience", raw: idToken(t, with("aud", "oaiapp_other")), wantErr: "audience"},
		{name: "wrong audience list", raw: idToken(t, with("aud", []string{"a", "b"})), wantErr: "audience"},
		{name: "wrong nonce", raw: idToken(t, with("nonce", "other")), wantErr: "nonce"},
		{name: "expired", raw: idToken(t, with("exp", time.Now().Add(-time.Hour).Unix())), wantErr: "expired"},
		{name: "no expiry", raw: idToken(t, with("exp", nil)), wantErr: "expired"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkIDToken(tt.raw, "oaiapp_issued", "nonce-1")
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func idToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	b64 := base64.RawURLEncoding.EncodeToString
	return b64([]byte(`{"alg":"RS256","kid":"test"}`)) + "." + b64(payload) + "." + b64([]byte("sig"))
}
