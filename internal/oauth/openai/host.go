package openai

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"

	"github.com/taigrr/crush/internal/home"
)

const (
	hostFileName = "chatgpt-host.json"
	// RFC 9278 puts the hash algorithm between the URN and the digest.
	// OpenAI rejects a thumbprint URI that omits it.
	thumbprintURNPrefix = "urn:ietf:params:oauth:jwk-thumbprint:sha-256:"
)

// hostFile is the persisted key pair behind this installation's
// ext_agent_host_id. Only the public coordinates travel; the private
// scalar never leaves the machine. OpenAI does not check possession of
// it today, but the thumbprint is defined over the public key, so the
// key has to exist to be stable.
type hostFile struct {
	D string `json:"d"`
	X string `json:"x"`
	Y string `json:"y"`
}

// HostID returns this installation's stable ext_agent_host_id, creating
// and persisting one on first use.
//
// OpenAI prefers a JWK thumbprint URI (RFC 7638, carried in the URN
// form of RFC 9278) derived from a key pair that lives with the host,
// and requires the same value on every sign-in. A fresh ID per launch
// looks like account rotation.
func HostID() (string, error) {
	path, err := hostPath()
	if err != nil {
		return "", err
	}
	if data, err := os.ReadFile(path); err == nil {
		if id, ok := thumbprintFrom(data); ok {
			return id, nil
		}
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", fmt.Errorf("openai: generate host key: %w", err)
	}
	stored := hostFile{
		D: base64.RawURLEncoding.EncodeToString(key.D.Bytes()),
		X: coord(key.X),
		Y: coord(key.Y),
	}
	encoded, err := json.Marshal(stored)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("openai: create host id directory: %w", err)
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		return "", fmt.Errorf("openai: save host key: %w", err)
	}
	id, _ := thumbprintFrom(encoded)
	return id, nil
}

// hostPath is the key file, next to the global config rather than the
// data file: it is an installation identity, not session data.
func hostPath() (string, error) {
	dir := home.Config()
	if dir == "" {
		return "", fmt.Errorf("openai: no config directory for the host key")
	}
	return filepath.Join(dir, "crush", hostFileName), nil
}

// thumbprintFrom rebuilds the host ID from a stored key file. A file
// that does not decode, or whose point is not on the curve, reports
// ok=false so the caller regenerates it.
func thumbprintFrom(data []byte) (string, bool) {
	var stored hostFile
	if err := json.Unmarshal(data, &stored); err != nil || stored.X == "" || stored.Y == "" {
		return "", false
	}
	x, errX := base64.RawURLEncoding.DecodeString(stored.X)
	y, errY := base64.RawURLEncoding.DecodeString(stored.Y)
	if errX != nil || errY != nil {
		return "", false
	}
	curve := elliptic.P256()
	if !curve.IsOnCurve(new(big.Int).SetBytes(x), new(big.Int).SetBytes(y)) {
		return "", false
	}
	return jwkThumbprint("P-256", stored.X, stored.Y), true
}

// jwkThumbprint is the RFC 7638 thumbprint of an EC key: base64url
// SHA-256 of the required members in lexicographic order, with no
// whitespace, wrapped in the RFC 9278 URI OpenAI requires.
func jwkThumbprint(crv, x, y string) string {
	canonical := fmt.Sprintf(`{"crv":%q,"kty":"EC","x":%q,"y":%q}`, crv, x, y)
	sum := sha256.Sum256([]byte(canonical))
	return thumbprintURNPrefix + base64.RawURLEncoding.EncodeToString(sum[:])
}

// coord encodes an elliptic coordinate at its fixed width. P-256
// coordinates are 32 bytes; a shorter big.Int must be padded or the
// thumbprint changes.
func coord(n *big.Int) string {
	return base64.RawURLEncoding.EncodeToString(n.FillBytes(make([]byte, 32)))
}
