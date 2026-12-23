package passkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

const rpID = "d2kcrt1ymeqae1.cloudfront.net"

type fakePhone struct{ key *ecdsa.PrivateKey }

func newPhone(t *testing.T) *fakePhone {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &fakePhone{k}
}

func (p *fakePhone) spki(t *testing.T) []byte {
	der, err := x509.MarshalPKIXPublicKey(&p.key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// sign makes an assertion the way a phone would; tweak lets a test spoil it.
func (p *fakePhone) sign(t *testing.T, challenge []byte, tweak func(cd map[string]any, ad []byte) []byte) Assertion {
	cd := map[string]any{
		"type":      "webauthn.get",
		"challenge": base64.RawURLEncoding.EncodeToString(challenge),
		"origin":    "https://" + rpID,
	}
	rp := sha256.Sum256([]byte(rpID))
	ad := append(rp[:], flagUP|flagUV, 0, 0, 0, 0)
	if tweak != nil {
		ad = tweak(cd, ad)
	}
	cdJSON, _ := json.Marshal(cd)
	h := sha256.Sum256(cdJSON)
	digest := sha256.Sum256(append(append([]byte{}, ad...), h[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, p.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return Assertion{CredentialID: []byte("id"), AuthenticatorData: ad, ClientDataJSON: cdJSON, Signature: sig}
}

func TestVerify(t *testing.T) {
	phone := newPhone(t)
	pub, err := ParseKey(phone.spki(t))
	if err != nil {
		t.Fatal(err)
	}
	challenge := BindChallenge([]byte("nonce-nonce-nonce-nonce-nonce-32"), "AA:BB", "CC:DD")
	expect := Expect{RPID: rpID, Origin: "https://" + rpID, Challenge: challenge}

	if err := Verify(pub, phone.sign(t, challenge, nil), expect); err != nil {
		t.Fatalf("good assertion refused: %v", err)
	}

	cases := []struct {
		name  string
		tweak func(cd map[string]any, ad []byte) []byte
		want  error
	}{
		{"made for registration", func(cd map[string]any, ad []byte) []byte { cd["type"] = "webauthn.create"; return ad }, ErrClientData},
		{"another origin", func(cd map[string]any, ad []byte) []byte { cd["origin"] = "https://evil.example"; return ad }, ErrClientData},
		{"cross-origin iframe", func(cd map[string]any, ad []byte) []byte { cd["crossOrigin"] = true; return ad }, ErrClientData},
		{"another challenge", func(cd map[string]any, ad []byte) []byte {
			cd["challenge"] = base64.RawURLEncoding.EncodeToString(BindChallenge([]byte("other"), "AA:BB", "CC:DD"))
			return ad
		}, ErrClientData},
		{"another relying party", func(cd map[string]any, ad []byte) []byte {
			rp := sha256.Sum256([]byte("evil.example"))
			return append(rp[:], ad[32:]...)
		}, ErrAuthData},
		{"no Face ID", func(cd map[string]any, ad []byte) []byte { ad[32] = flagUP; return ad }, ErrNoUser},
		{"not present", func(cd map[string]any, ad []byte) []byte { ad[32] = flagUV; return ad }, ErrNoUser},
		{"short authenticator data", func(cd map[string]any, ad []byte) []byte { return ad[:20] }, ErrAuthData},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Verify(pub, phone.sign(t, challenge, c.tweak), expect)
			if !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}

	t.Run("signed by another key", func(t *testing.T) {
		if err := Verify(pub, newPhone(t).sign(t, challenge, nil), expect); !errors.Is(err, ErrSignature) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("tampered signature", func(t *testing.T) {
		a := phone.sign(t, challenge, nil)
		a.Signature[len(a.Signature)-1] ^= 1
		if err := Verify(pub, a, expect); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("garbage client data", func(t *testing.T) {
		a := phone.sign(t, challenge, nil)
		a.ClientDataJSON = []byte("{")
		if err := Verify(pub, a, expect); !errors.Is(err, ErrClientData) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestBindChallengeDependsOnEveryPart(t *testing.T) {
	base := BindChallenge([]byte("n"), "PI", "PHONE")
	for _, other := range [][]byte{
		BindChallenge([]byte("m"), "PI", "PHONE"),
		BindChallenge([]byte("n"), "PJ", "PHONE"),
		BindChallenge([]byte("n"), "PI", "PHONF"),
		// the separators stop parts sliding into each other
		BindChallenge([]byte("n"), "PIP", "HONE"),
	} {
		if string(other) == string(base) {
			t.Fatal("challenge collision")
		}
	}
}

func TestParseKeyRefusesJunk(t *testing.T) {
	if _, err := ParseKey([]byte("not a key")); err == nil {
		t.Fatal("accepted junk")
	}
}

// The app computes the same challenge (web/src/lan/passkey.test.ts).
func TestBindChallengeVector(t *testing.T) {
	got := fmt.Sprintf("%x", BindChallenge([]byte("0123456789abcdef0123456789abcdef"), "AA:BB", "CC:DD"))
	if got != "460e4bca5816339ab8af6e492ffafe5c6537879c807af974373f038c777680f2" {
		t.Fatalf("got %s", got)
	}
}
