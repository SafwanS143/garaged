package api

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Cognito access tokens are RS256 JWTs signed with one of the user pool's
// keys, published at <issuer>/.well-known/jwks.json. Checking one needs only
// the standard library: the signature against that key, then the claims.

// Claims are the access-token claims the API uses.
type Claims struct {
	Sub      string   `json:"sub"`
	Issuer   string   `json:"iss"`
	TokenUse string   `json:"token_use"`
	ClientID string   `json:"client_id"`
	Expires  int64    `json:"exp"`
	Groups   []string `json:"cognito:groups"`
}

// AdminGroup is the Cognito group whose members may use the admin routes.
const AdminGroup = "garage-admins"

// InGroup reports whether the token's user is in group.
func (c *Claims) InGroup(group string) bool {
	for _, g := range c.Groups {
		if g == group {
			return true
		}
	}
	return false
}

// ErrBadJWT means the token is malformed, forged, expired or not for us. Any
// other error from Verify means the keys couldn't be fetched (try again).
var ErrBadJWT = errors.New("invalid access token")

// JWTVerifier checks Cognito access tokens for one user pool and app client.
type JWTVerifier struct {
	Issuer   string // https://cognito-idp.<region>.amazonaws.com/<pool id>
	ClientID string
	HTTP     *http.Client
	Now      func() time.Time

	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	fetched time.Time
}

// Verify returns the token's claims if it is a valid, unexpired access token
// from this pool for this app client.
func (v *JWTVerifier) Verify(ctx context.Context, raw string) (*Claims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, ErrBadJWT
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeSegment(parts[0], &hdr); err != nil || hdr.Alg != "RS256" || hdr.Kid == "" {
		return nil, ErrBadJWT
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, ErrBadJWT
	}
	key, err := v.key(ctx, hdr.Kid)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil {
		return nil, ErrBadJWT
	}
	var c Claims
	if err := decodeSegment(parts[1], &c); err != nil {
		return nil, ErrBadJWT
	}
	switch {
	case c.Expires <= v.now().Unix(),
		c.Issuer != v.Issuer,
		c.TokenUse != "access",
		c.ClientID != v.ClientID,
		c.Sub == "":
		return nil, ErrBadJWT
	}
	return &c, nil
}

// key returns the signing key with this id, fetching the pool's keys the
// first time and again (at most once a minute) when an unknown id turns up,
// which is how a key rotation shows itself.
func (v *JWTVerifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if k := v.keys[kid]; k != nil {
		return k, nil
	}
	if !v.fetched.IsZero() && v.now().Sub(v.fetched) < time.Minute {
		return nil, ErrBadJWT
	}
	keys, err := v.fetch(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching the user pool's keys: %w", err)
	}
	v.keys, v.fetched = keys, v.now()
	if k := keys[kid]; k != nil {
		return k, nil
	}
	return nil, ErrBadJWT
}

func (v *JWTVerifier) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.Issuer+"/.well-known/jwks.json", nil)
	if err != nil {
		return nil, err
	}
	client := v.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		nb, err1 := base64.RawURLEncoding.DecodeString(k.N)
		eb, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(eb) > 4 {
			continue
		}
		e := 0
		for _, b := range eb {
			e = e<<8 | int(b)
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: e}
	}
	if len(keys) == 0 {
		return nil, errors.New("no RSA keys in the key set")
	}
	return keys, nil
}

func (v *JWTVerifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func decodeSegment(seg string, into any) error {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}
