// Package passkey checks WebAuthn assertions (passkey sign-ins) with the
// standard library only, for the LAN path: no network, no clock.
//
// A LAN session's challenge binds the Pi's random nonce to both DTLS
// certificate fingerprints, so an assertion made for one session is useless
// in any other, and a relay in the middle (which must present its own
// certificate to one side) breaks it.
package passkey

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
)

// Assertion is what navigator.credentials.get returns, decoded.
type Assertion struct {
	CredentialID      []byte
	AuthenticatorData []byte
	ClientDataJSON    []byte
	Signature         []byte
}

// Expect is what the assertion must match.
type Expect struct {
	RPID      string // the app's host name
	Origin    string // "https://" + RPID
	Challenge []byte
}

// Errors, for tests and logs. None of them tells the phone more than "no".
var (
	ErrClientData = errors.New("client data does not match")
	ErrAuthData   = errors.New("authenticator data does not match")
	ErrNoUser     = errors.New("user not verified")
	ErrSignature  = errors.New("bad signature")
	ErrKey        = errors.New("unsupported key")
)

// BindChallenge is the challenge a LAN session signs.
func BindChallenge(nonce []byte, piFingerprint, phoneFingerprint string) []byte {
	h := sha256.New()
	h.Write([]byte("garaged-lan-v1\x00"))
	h.Write(nonce)
	h.Write([]byte("\x00" + piFingerprint + "\x00" + phoneFingerprint))
	return h.Sum(nil)
}

// ParseKey reads a public key in the SPKI (DER) form that the browser's
// getPublicKey() returns.
func ParseKey(spki []byte) (crypto.PublicKey, error) {
	k, err := x509.ParsePKIXPublicKey(spki)
	if err != nil {
		return nil, err
	}
	switch kk := k.(type) {
	case *ecdsa.PublicKey, ed25519.PublicKey:
		return k, nil
	case *rsa.PublicKey:
		if kk.N.BitLen() < 2048 {
			return nil, ErrKey
		}
		return k, nil
	}
	return nil, ErrKey
}

type clientData struct {
	Type        string `json:"type"`
	Challenge   string `json:"challenge"`
	Origin      string `json:"origin"`
	CrossOrigin bool   `json:"crossOrigin"`
}

const (
	flagUP = 0x01 // user present
	flagUV = 0x04 // user verified (Face ID, fingerprint, PIN)
)

// Verify checks one assertion against a stored public key.
func Verify(pub crypto.PublicKey, a Assertion, e Expect) error {
	var cd clientData
	if err := json.Unmarshal(a.ClientDataJSON, &cd); err != nil {
		return ErrClientData
	}
	want := base64.RawURLEncoding.EncodeToString(e.Challenge)
	if cd.Type != "webauthn.get" || cd.Origin != e.Origin || cd.CrossOrigin ||
		subtle.ConstantTimeCompare([]byte(cd.Challenge), []byte(want)) != 1 {
		return ErrClientData
	}
	ad := a.AuthenticatorData
	if len(ad) < 37 {
		return ErrAuthData
	}
	rp := sha256.Sum256([]byte(e.RPID))
	if !bytes.Equal(ad[:32], rp[:]) {
		return ErrAuthData
	}
	if ad[32]&flagUP == 0 || ad[32]&flagUV == 0 {
		return ErrNoUser
	}
	cdHash := sha256.Sum256(a.ClientDataJSON)
	signed := append(append([]byte{}, ad...), cdHash[:]...)
	digest := sha256.Sum256(signed)
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		if !ecdsa.VerifyASN1(k, digest[:], a.Signature) {
			return ErrSignature
		}
	case *rsa.PublicKey:
		if rsa.VerifyPKCS1v15(k, crypto.SHA256, digest[:], a.Signature) != nil {
			return ErrSignature
		}
	case ed25519.PublicKey:
		if !ed25519.Verify(k, signed, a.Signature) {
			return ErrSignature
		}
	default:
		return fmt.Errorf("%w: %T", ErrKey, pub)
	}
	return nil
}
