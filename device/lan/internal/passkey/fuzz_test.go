package passkey

import (
	"bytes"
	"testing"
)

// FuzzVerify: only the exact bytes the phone signed are accepted.
func FuzzVerify(f *testing.F) {
	phone := newPhone(nil)
	pub, err := ParseKey(phone.spki(nil))
	if err != nil {
		f.Fatal(err)
	}
	challenge := BindChallenge(make([]byte, 32), "pi", "phone")
	want := Expect{RPID: rpID, Origin: "https://" + rpID, Challenge: challenge}
	good := phone.sign(nil, challenge, nil)
	if err := Verify(pub, good, want); err != nil {
		f.Fatal(err)
	}
	f.Add(good.AuthenticatorData, good.ClientDataJSON, good.Signature)
	f.Add(good.AuthenticatorData[:36], good.ClientDataJSON, good.Signature)
	f.Add(good.AuthenticatorData, bytes.ReplaceAll(good.ClientDataJSON, []byte("get"), []byte("create")), good.Signature)
	f.Add([]byte{}, []byte("null"), []byte{})
	f.Add(good.AuthenticatorData, append(good.ClientDataJSON[:len(good.ClientDataJSON):len(good.ClientDataJSON)], ' '), good.Signature)
	f.Fuzz(func(t *testing.T, ad, cd, sig []byte) {
		if Verify(pub, Assertion{CredentialID: []byte("id"), AuthenticatorData: ad, ClientDataJSON: cd, Signature: sig}, want) != nil {
			return
		}
		if !bytes.Equal(ad, good.AuthenticatorData) || !bytes.Equal(cd, good.ClientDataJSON) {
			t.Fatalf("accepted an assertion the phone never signed: %x %s %x", ad, cd, sig)
		}
	})
}

// FuzzParseKey: keys come from the allow-list, which came from a phone.
func FuzzParseKey(f *testing.F) {
	f.Add(newPhone(nil).spki(nil))
	f.Add([]byte{})
	f.Add([]byte{0x30, 0x82, 0xff, 0xff})
	f.Fuzz(func(_ *testing.T, spki []byte) {
		if k, err := ParseKey(spki); err == nil {
			_ = Verify(k, Assertion{Signature: spki}, Expect{}) // no panic
		}
	})
}
