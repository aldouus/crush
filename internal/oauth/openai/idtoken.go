package openai

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// clockSkew is the leeway applied to exp and nbf, matching the small
// tolerance OpenAI's own verification example allows.
const clockSkew = 5 * time.Second

// jwksEndpoint is the key set actually fetched. Tests point it at a stub.
var jwksEndpoint = JWKSURL

// now is the clock ID token checks use. Tests pin it.
var now = time.Now

// idClaims is the subset of an ID token this client acts on.
type idClaims struct {
	Issuer    string `json:"iss"`
	Subject   string `json:"sub"`
	Audience  any    `json:"aud"`
	Nonce     string `json:"nonce"`
	Expiry    int64  `json:"exp"`
	IssuedAt  int64  `json:"iat"`
	NotBefore int64  `json:"nbf"`
}

// audienceMatches reports whether aud, which the spec allows as either
// a string or an array of strings, names clientID.
func (c idClaims) audienceMatches(clientID string) bool {
	switch v := c.Audience.(type) {
	case string:
		return v == clientID
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == clientID {
				return true
			}
		}
	}
	return false
}

// verifyIDToken checks the ID token's signature against OpenAI's JWKS
// and then its issuer, audience, lifetime, and nonce. The returned
// claims are only safe to use after a nil error.
func verifyIDToken(ctx context.Context, raw string, check idTokenCheck) (*idClaims, error) {
	header, payload, signingInput, sig, err := splitJWT(raw)
	if err != nil {
		return nil, fmt.Errorf("openai: id token: %w", err)
	}
	if header.Alg == "" || header.Alg == "none" {
		return nil, fmt.Errorf("openai: id token has no signing algorithm")
	}
	if header.Kid == "" {
		return nil, fmt.Errorf("openai: id token has no key id")
	}

	key, err := lookupKey(ctx, header.Kid)
	if err != nil {
		return nil, err
	}
	if err := verifySignature(header.Alg, key, []byte(signingInput), sig); err != nil {
		return nil, fmt.Errorf("openai: id token signature: %w", err)
	}

	claims, err := decodeClaims(payload)
	if err != nil {
		return nil, fmt.Errorf("openai: id token claims: %w", err)
	}
	if claims.Issuer != Issuer {
		return nil, fmt.Errorf("openai: id token issuer %q is not %s", claims.Issuer, Issuer)
	}
	if check.clientID != "" && !claims.audienceMatches(check.clientID) {
		return nil, fmt.Errorf("openai: id token audience does not match the issued client")
	}
	if claims.Subject == "" {
		return nil, fmt.Errorf("openai: id token has no subject")
	}
	if check.nonce != "" && claims.Nonce != check.nonce {
		return nil, fmt.Errorf("openai: id token nonce does not match this sign-in")
	}
	current := now()
	if claims.Expiry == 0 || current.After(time.Unix(claims.Expiry, 0).Add(clockSkew)) {
		return nil, fmt.Errorf("openai: id token is expired")
	}
	if claims.NotBefore != 0 && current.Before(time.Unix(claims.NotBefore, 0).Add(-clockSkew)) {
		return nil, fmt.Errorf("openai: id token is not valid yet")
	}
	return claims, nil
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

func splitJWT(raw string) (jwtHeader, []byte, string, []byte, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return jwtHeader{}, nil, "", nil, fmt.Errorf("malformed")
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return jwtHeader{}, nil, "", nil, fmt.Errorf("header: %w", err)
	}
	var header jwtHeader
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return jwtHeader{}, nil, "", nil, fmt.Errorf("header: %w", err)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return jwtHeader{}, nil, "", nil, fmt.Errorf("payload: %w", err)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return jwtHeader{}, nil, "", nil, fmt.Errorf("signature: %w", err)
	}
	return header, payload, parts[0] + "." + parts[1], sig, nil
}

func decodeClaims(payload []byte) (*idClaims, error) {
	var claims idClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, err
	}
	return &claims, nil
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type jwksDoc struct {
	Keys []jwk `json:"keys"`
}

// jwksCache remembers the last fetched key set so a sign-in does not
// refetch, and so an unfamiliar kid can trigger exactly one refresh.
var jwksCache struct {
	sync.Mutex
	keys []jwk
}

func lookupKey(ctx context.Context, kid string) (jwk, error) {
	jwksCache.Lock()
	cached := jwksCache.keys
	jwksCache.Unlock()

	if key, ok := findKey(cached, kid); ok {
		return key, nil
	}
	keys, err := fetchJWKS(ctx)
	if err != nil {
		return jwk{}, err
	}
	jwksCache.Lock()
	// A failed fetch must not have replaced a usable set, and a
	// succeeded one replaces it wholesale so a retired kid cannot
	// verify a token signed after rotation.
	jwksCache.keys = keys
	jwksCache.Unlock()
	if key, ok := findKey(keys, kid); ok {
		return key, nil
	}
	return jwk{}, fmt.Errorf("openai: no JWKS key with id %q", kid)
}

func findKey(keys []jwk, kid string) (jwk, bool) {
	for _, key := range keys {
		if key.Kid == kid {
			return key, true
		}
	}
	return jwk{}, false
}

func fetchJWKS(ctx context.Context) ([]jwk, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksEndpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("openai: fetch JWKS: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("openai: read JWKS: %w", err)
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("openai: fetch JWKS: status %d", resp.StatusCode)
	}
	var doc jwksDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		// Leave the cached set in place: a bad response is not a
		// reason to forget keys that already verified tokens.
		return nil, fmt.Errorf("openai: decode JWKS: %w", err)
	}
	if len(doc.Keys) == 0 {
		return nil, fmt.Errorf("openai: JWKS contained no keys")
	}
	return doc.Keys, nil
}

func verifySignature(alg string, key jwk, signingInput, sig []byte) error {
	switch alg {
	case "RS256", "RS384", "RS512":
		return verifyRSA(alg, key, signingInput, sig)
	case "ES256", "ES384", "ES512":
		return verifyECDSA(alg, key, signingInput, sig)
	default:
		return fmt.Errorf("unsupported algorithm %q", alg)
	}
}

func verifyRSA(alg string, key jwk, signingInput, sig []byte) error {
	if key.Kty != "RSA" {
		return fmt.Errorf("algorithm %s requires an RSA key", alg)
	}
	pub, err := rsaPublic(key)
	if err != nil {
		return err
	}
	sum, hash := rsaDigest(alg, signingInput)
	if err := rsa.VerifyPKCS1v15(pub, hash, sum, sig); err != nil {
		return fmt.Errorf("invalid")
	}
	return nil
}

func rsaPublic(key jwk) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(key.N)
	if err != nil {
		return nil, fmt.Errorf("modulus: %w", err)
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(key.E)
	if err != nil {
		return nil, fmt.Errorf("exponent: %w", err)
	}
	e := 0
	for _, b := range eBytes {
		e = e<<8 | int(b)
	}
	if e == 0 {
		return nil, fmt.Errorf("exponent is zero")
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: e}, nil
}

func rsaDigest(alg string, in []byte) ([]byte, crypto.Hash) {
	switch alg {
	case "RS384":
		sum := sha512.Sum384(in)
		return sum[:], crypto.SHA384
	case "RS512":
		sum := sha512.Sum512(in)
		return sum[:], crypto.SHA512
	default:
		sum := sha256.Sum256(in)
		return sum[:], crypto.SHA256
	}
}

func verifyECDSA(alg string, key jwk, signingInput, sig []byte) error {
	if key.Kty != "EC" {
		return fmt.Errorf("algorithm %s requires an EC key", alg)
	}
	pub, err := ecdsaPublic(key)
	if err != nil {
		return err
	}
	r, s, err := ecdsaRS(sig, ecdsaCoordLen(alg))
	if err != nil {
		return err
	}
	sum := ecdsaDigest(alg, signingInput)
	if !ecdsa.Verify(pub, sum, r, s) {
		return fmt.Errorf("invalid")
	}
	return nil
}

func ecdsaPublic(key jwk) (*ecdsa.PublicKey, error) {
	curve, err := ecdsaCurve(key.Crv)
	if err != nil {
		return nil, err
	}
	x, err := base64.RawURLEncoding.DecodeString(key.X)
	if err != nil {
		return nil, fmt.Errorf("x: %w", err)
	}
	y, err := base64.RawURLEncoding.DecodeString(key.Y)
	if err != nil {
		return nil, fmt.Errorf("y: %w", err)
	}
	pub := &ecdsa.PublicKey{Curve: curve, X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
	if !curve.IsOnCurve(pub.X, pub.Y) {
		return nil, fmt.Errorf("ec point is not on the curve")
	}
	return pub, nil
}

func ecdsaCurve(crv string) (elliptic.Curve, error) {
	switch crv {
	case "P-256":
		return elliptic.P256(), nil
	case "P-384":
		return elliptic.P384(), nil
	case "P-521":
		return elliptic.P521(), nil
	default:
		return nil, fmt.Errorf("unsupported curve %q", crv)
	}
}

func ecdsaCoordLen(alg string) int {
	switch alg {
	case "ES384":
		return 48
	case "ES512":
		return 66
	default:
		return 32
	}
}

// ecdsaRS splits a JWS ES* signature (raw R||S, each fixed width) into
// the integers Verify expects.
func ecdsaRS(sig []byte, coordLen int) (*big.Int, *big.Int, error) {
	if len(sig) != coordLen*2 {
		return nil, nil, fmt.Errorf("ec signature length %d, want %d", len(sig), coordLen*2)
	}
	return new(big.Int).SetBytes(sig[:coordLen]), new(big.Int).SetBytes(sig[coordLen:]), nil
}

func ecdsaDigest(alg string, in []byte) []byte {
	switch alg {
	case "ES384":
		sum := sha512.Sum384(in)
		return sum[:]
	case "ES512":
		sum := sha512.Sum512(in)
		return sum[:]
	default:
		sum := sha256.Sum256(in)
		return sum[:]
	}
}
