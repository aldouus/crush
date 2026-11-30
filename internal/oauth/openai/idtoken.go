package openai

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

const idTokenLeeway = 5 * time.Minute

// audience is the aud claim, which may be a single string or a list.
type audience []string

func (a *audience) UnmarshalJSON(data []byte) error {
	var one string
	if err := json.Unmarshal(data, &one); err == nil {
		*a = audience{one}
		return nil
	}
	return json.Unmarshal(data, (*[]string)(a))
}

// checkIDToken validates the claims but not the signature. The token
// arrives straight from the token endpoint over TLS, which OpenID Connect
// Core §3.1.3.7 accepts in place of a signature check.
func checkIDToken(raw, clientID, nonce string) error {
	if raw == "" {
		return fmt.Errorf("openai: token response missing id_token")
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return fmt.Errorf("openai: id token is malformed")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return fmt.Errorf("openai: id token payload: %w", err)
	}
	var claims struct {
		Issuer   string   `json:"iss"`
		Audience audience `json:"aud"`
		Nonce    string   `json:"nonce"`
		Expiry   float64  `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return fmt.Errorf("openai: id token claims: %w", err)
	}

	switch {
	case claims.Issuer != issuer:
		return fmt.Errorf("openai: id token issuer %q is not %s", claims.Issuer, issuer)
	case !slices.Contains(claims.Audience, clientID):
		return fmt.Errorf("openai: id token audience does not match the issued client")
	case claims.Nonce != nonce:
		return fmt.Errorf("openai: id token nonce does not match this sign-in")
	case time.Now().After(time.Unix(int64(claims.Expiry), 0).Add(idTokenLeeway)):
		return fmt.Errorf("openai: id token is expired")
	}
	return nil
}
