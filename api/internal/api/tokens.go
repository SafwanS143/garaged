package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"strings"
)

// Voice keys look like "gdt_" + 43 characters of base64url (32 random
// bytes). The admin API and scripts/tokens.py make them the same way.
const (
	tokenPrefix = "gdt_"
	tokenLen    = len(tokenPrefix) + 43
)

// HashToken is the token table's key: the SHA-256 of the whole token, as hex.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// NewToken makes a voice key: the secret (shown once), its hash and its id.
func NewToken() (secret, hash, id string) {
	var b [32]byte
	_, _ = rand.Read(b[:])
	secret = tokenPrefix + base64.RawURLEncoding.EncodeToString(b[:])
	hash = HashToken(secret)
	return secret, hash, "t-" + hash[:10]
}

// bearer pulls the token out of "Authorization: Bearer <token>". API Gateway
// HTTP APIs (payload 2.0) lowercase header names.
func bearer(headers map[string]string) (string, bool) {
	scheme, token, found := strings.Cut(headers["authorization"], " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}

// validKey reports whether a token is a well-formed voice key.
func validKey(token string) bool {
	if len(token) != tokenLen || !strings.HasPrefix(token, tokenPrefix) {
		return false
	}
	for _, c := range token[len(tokenPrefix):] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// A device or person name becomes the command's source, "voice (<name>)" or
// "app (<name>)", which the Pi limits to 64 characters of
// A-Z a-z 0-9 space _ . : ( ) ' -.
var nameRule = regexp.MustCompile(`^[A-Za-z0-9 _.'-]{1,40}$`)

// CleanName trims a name and turns curly apostrophes (what phones type) into
// straight ones. ok is false if it still breaks the rule.
func CleanName(name string) (string, bool) {
	name = strings.TrimSpace(strings.NewReplacer("’", "'", "‘", "'").Replace(name))
	return name, nameRule.MatchString(name)
}
