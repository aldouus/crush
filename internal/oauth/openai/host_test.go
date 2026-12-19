package openai

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHostIDStableThumbprint(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)

	first, err := HostID()
	require.NoError(t, err)
	require.Regexp(t, `^urn:ietf:params:oauth:jwk-thumbprint:sha-256:[A-Za-z0-9_-]{43}$`, first)

	second, err := HostID()
	require.NoError(t, err)
	require.Equal(t, first, second)

	path := filepath.Join(dir, "crush", hostFileName)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	var stored hostFile
	require.NoError(t, json.Unmarshal(data, &stored))
	require.NotEmpty(t, stored.D)
	require.Equal(t, first, jwkThumbprint(stored.X, stored.Y))
}

func TestJWKThumbprintKnownAnswer(t *testing.T) {
	t.Parallel()

	// RFC 7638 §3.1, the canonical member order and encoding applied to
	// an EC key: no whitespace, lexicographic members, base64url SHA-256.
	canonical := `{"crv":"P-256","kty":"EC","x":"abc","y":"def"}`
	sum := sha256.Sum256([]byte(canonical))
	want := thumbprintURNPrefix + base64.RawURLEncoding.EncodeToString(sum[:])
	require.Equal(t, want, jwkThumbprint("abc", "def"))
}

func TestHostIDRegeneratesCorruptFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "crush"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "crush", hostFileName), []byte("{"), 0o600))

	id, err := HostID()
	require.NoError(t, err)
	require.Contains(t, id, thumbprintURNPrefix)

	again, err := HostID()
	require.NoError(t, err)
	require.Equal(t, id, again)
}
