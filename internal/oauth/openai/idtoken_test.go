package openai

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// endpointMu guards the package-level endpoints and JWKS cache. Tests
// that retarget them cannot run in parallel with each other.
var endpointMu sync.Mutex

func TestVerifyIDToken(t *testing.T) {
	claims := map[string]any{
		"iss":   Issuer,
		"sub":   "user-1",
		"aud":   "oaiapp_issued",
		"nonce": "nonce-1",
		"exp":   time.Now().Add(time.Hour).Unix(),
	}
	raw := serveJWKS(t, claims)

	got, err := verifyIDToken(t.Context(), raw, idTokenCheck{clientID: "oaiapp_issued", nonce: "nonce-1"})
	require.NoError(t, err)
	require.Equal(t, "user-1", got.Subject)
}

func TestVerifyIDTokenRejects(t *testing.T) {
	base := map[string]any{
		"iss": Issuer, "sub": "user-1", "aud": "oaiapp_issued", "nonce": "nonce-1",
		"exp": time.Now().Add(time.Hour).Unix(),
	}
	check := idTokenCheck{clientID: "oaiapp_issued", nonce: "nonce-1"}

	t.Run("bad signature", func(t *testing.T) {
		raw := serveJWKS(t, base)
		raw = raw[:len(raw)-2] + "aa"
		_, err := verifyIDToken(t.Context(), raw, check)
		require.ErrorContains(t, err, "signature")
	})

	t.Run("wrong issuer", func(t *testing.T) {
		claims := cloneClaims(base)
		claims["iss"] = "https://evil.example"
		_, err := verifyIDToken(t.Context(), serveJWKS(t, claims), check)
		require.ErrorContains(t, err, "issuer")
	})

	t.Run("wrong audience", func(t *testing.T) {
		claims := cloneClaims(base)
		claims["aud"] = "oaiapp_other"
		_, err := verifyIDToken(t.Context(), serveJWKS(t, claims), check)
		require.ErrorContains(t, err, "audience")
	})

	t.Run("audience array", func(t *testing.T) {
		claims := cloneClaims(base)
		claims["aud"] = []string{"something", "oaiapp_issued"}
		_, err := verifyIDToken(t.Context(), serveJWKS(t, claims), check)
		require.NoError(t, err)
	})

	t.Run("wrong nonce", func(t *testing.T) {
		_, err := verifyIDToken(t.Context(), serveJWKS(t, base), idTokenCheck{clientID: "oaiapp_issued", nonce: "other"})
		require.ErrorContains(t, err, "nonce")
	})

	t.Run("expired", func(t *testing.T) {
		claims := cloneClaims(base)
		claims["exp"] = time.Now().Add(-time.Hour).Unix()
		_, err := verifyIDToken(t.Context(), serveJWKS(t, claims), check)
		require.ErrorContains(t, err, "expired")
	})

	t.Run("none algorithm", func(t *testing.T) {
		raw := unsignedJWT(base)
		_, err := verifyIDToken(t.Context(), raw, check)
		require.ErrorContains(t, err, "algorithm")
	})

	t.Run("unknown kid refreshes", func(t *testing.T) {
		raw := serveJWKS(t, base)
		jwksCache.Lock()
		jwksCache.keys = []jwk{{Kid: "stale"}}
		jwksCache.Unlock()
		_, err := verifyIDToken(t.Context(), raw, check)
		require.NoError(t, err)
	})
}

func TestVerifyIDTokenECDSA(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serveKey(t, ecJWK(key))

	claims := map[string]any{
		"iss": Issuer, "sub": "user-1", "aud": "oaiapp_issued", "nonce": "n",
		"exp": time.Now().Add(time.Hour).Unix(),
	}
	raw := signES256(claims, key)
	_, err = verifyIDToken(t.Context(), raw, idTokenCheck{clientID: "oaiapp_issued", nonce: "n"})
	require.NoError(t, err)
}

// serveJWKS signs claims with a fresh RSA key and serves that key as the
// JWKS this process verifies against.
func serveJWKS(t *testing.T, claims map[string]any) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	serveKey(t, rsaJWK(key))
	return signRS256(claims, key)
}

func serveKey(t *testing.T, key jwk) {
	t.Helper()
	endpointMu.Lock()
	t.Cleanup(endpointMu.Unlock)

	body, err := json.Marshal(jwksDoc{Keys: []jwk{key}})
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	jwksCache.Lock()
	jwksCache.keys = nil
	jwksCache.Unlock()
	t.Cleanup(func() {
		jwksCache.Lock()
		jwksCache.keys = nil
		jwksCache.Unlock()
	})

	prev := jwksEndpoint
	jwksEndpoint = srv.URL
	t.Cleanup(func() { jwksEndpoint = prev })
}

func rsaJWK(key *rsa.PrivateKey) jwk {
	return jwk{
		Kty: "RSA",
		Kid: "test-rsa",
		Alg: "RS256",
		N:   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}
}

func signRS256(claims map[string]any, key *rsa.PrivateKey) string {
	header, _ := json.Marshal(jwtHeader{Alg: "RS256", Kid: "test-rsa"})
	payload, _ := json.Marshal(claims)
	signingInput := b64(header) + "." + b64(payload)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func ecJWK(key *ecdsa.PrivateKey) jwk {
	return jwk{
		Kty: "EC",
		Kid: "test-ec",
		Alg: "ES256",
		Crv: "P-256",
		X:   base64.RawURLEncoding.EncodeToString(key.X.FillBytes(make([]byte, 32))),
		Y:   base64.RawURLEncoding.EncodeToString(key.Y.FillBytes(make([]byte, 32))),
	}
}

func signES256(claims map[string]any, key *ecdsa.PrivateKey) string {
	header, _ := json.Marshal(jwtHeader{Alg: "ES256", Kid: "test-ec"})
	payload, _ := json.Marshal(claims)
	signingInput := b64(header) + "." + b64(payload)
	sum := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		panic(err)
	}
	sig := append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func unsignedJWT(claims map[string]any) string {
	header, _ := json.Marshal(jwtHeader{Alg: "none", Kid: "test-rsa"})
	payload, _ := json.Marshal(claims)
	return b64(header) + "." + b64(payload) + ".aa"
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func cloneClaims(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
