package api

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Device tokens look like "gdt_" + 43 characters of base64url (32 random
// bytes). scripts/tokens.py makes them; the same format check lives there.
const (
	tokenPrefix = "gdt_"
	tokenLen    = len(tokenPrefix) + 43
)

// HashToken is the token table's key: the SHA-256 of the whole token, as hex.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// bearerToken pulls a well-formed device token out of the request headers.
// API Gateway HTTP APIs (payload 2.0) lowercase header names.
func bearerToken(headers map[string]string) (string, bool) {
	auth := headers["authorization"]
	scheme, token, found := strings.Cut(auth, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	if len(token) != tokenLen || !strings.HasPrefix(token, tokenPrefix) {
		return "", false
	}
	for _, c := range token[len(tokenPrefix):] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return "", false
		}
	}
	return token, true
}
