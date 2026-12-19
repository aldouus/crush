package openai

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/taigrr/crush/internal/home"
)

const (
	hostFileName = "chatgpt-host.json"
	// OpenAI rejects a thumbprint URI without the RFC 9278 hash name.
	thumbprintURNPrefix = "urn:ietf:params:oauth:jwk-thumbprint:sha-256:"
	p256CoordLen        = 32
)

type hostFile struct {
	D string `json:"d"`
	X string `json:"x"`
	Y string `json:"y"`
}

// HostID returns this installation's ext_agent_host_id: the JWK
// thumbprint (RFC 7638) of a key pair created on first use. OpenAI
// requires the same value on every sign-in.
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
	d, err := key.Bytes()
	if err != nil {
		return "", fmt.Errorf("openai: encode host key: %w", err)
	}
	// Uncompressed point: 0x04 || X || Y.
	point, err := key.PublicKey.Bytes()
	if err != nil {
		return "", fmt.Errorf("openai: encode host key: %w", err)
	}
	stored := hostFile{
		D: base64.RawURLEncoding.EncodeToString(d),
		X: base64.RawURLEncoding.EncodeToString(point[1 : 1+p256CoordLen]),
		Y: base64.RawURLEncoding.EncodeToString(point[1+p256CoordLen:]),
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
	return jwkThumbprint(stored.X, stored.Y), nil
}

func hostPath() (string, error) {
	dir := home.Config()
	if dir == "" {
		return "", fmt.Errorf("openai: no config directory for the host key")
	}
	return filepath.Join(dir, "crush", hostFileName), nil
}

// thumbprintFrom reports ok=false for a key file that does not hold a
// valid P-256 point, so the caller regenerates it.
func thumbprintFrom(data []byte) (string, bool) {
	var stored hostFile
	if err := json.Unmarshal(data, &stored); err != nil {
		return "", false
	}
	x, errX := base64.RawURLEncoding.DecodeString(stored.X)
	y, errY := base64.RawURLEncoding.DecodeString(stored.Y)
	if errX != nil || errY != nil || len(x) != p256CoordLen || len(y) != p256CoordLen {
		return "", false
	}
	point := slices.Concat([]byte{4}, x, y)
	if _, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point); err != nil {
		return "", false
	}
	return jwkThumbprint(stored.X, stored.Y), true
}

// jwkThumbprint hashes the required JWK members in lexicographic order
// with no whitespace, as RFC 7638 specifies.
func jwkThumbprint(x, y string) string {
	canonical := fmt.Sprintf(`{"crv":"P-256","kty":"EC","x":%q,"y":%q}`, x, y)
	sum := sha256.Sum256([]byte(canonical))
	return thumbprintURNPrefix + base64.RawURLEncoding.EncodeToString(sum[:])
}
