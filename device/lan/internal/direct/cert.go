package direct

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/pion/webrtc/v4"
)

// Identity is the Pi's long-lived DTLS certificate. Phones pin it by its
// SHA-256 fingerprint, which they learn over the authenticated cloud path, so
// it must not change between runs: it lives in a file, made once.
type Identity struct {
	Cert        webrtc.Certificate
	Fingerprint string // "AB:CD:...", as in SDP's a=fingerprint
}

// LoadOrCreateIdentity reads the key and certificate from path (one PEM file),
// making them on first use. The file is written 0400.
func LoadOrCreateIdentity(path string) (*Identity, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		raw, err = newIdentityPEM()
		if err != nil {
			return nil, err
		}
		if err := writeExclusive(path, raw); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return parseIdentity(raw)
}

func newIdentityPEM() ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	now := time.Now().Add(-24 * time.Hour) // the Pi's clock may be behind
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "garaged-lan"},
		NotBefore:    now,
		// Browsers check only the fingerprint, never the dates; a long life
		// keeps the pinned fingerprint valid.
		NotAfter: now.AddDate(30, 0, 0),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	out := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	return out, nil
}

func parseIdentity(raw []byte) (*Identity, error) {
	var keyDER, certDER []byte
	for {
		var b *pem.Block
		b, raw = pem.Decode(raw)
		if b == nil {
			break
		}
		switch b.Type {
		case "PRIVATE KEY":
			keyDER = b.Bytes
		case "CERTIFICATE":
			certDER = b.Bytes
		}
	}
	if keyDER == nil || certDER == nil {
		return nil, errors.New("identity file needs a PRIVATE KEY and a CERTIFICATE")
	}
	k, err := x509.ParsePKCS8PrivateKey(keyDER)
	if err != nil {
		return nil, err
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("identity key is not ECDSA")
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, err
	}
	return &Identity{
		Cert:        webrtc.CertificateFromX509(key, cert),
		Fingerprint: Fingerprint(certDER),
	}, nil
}

// Fingerprint is the SDP form of a certificate's SHA-256: upper-case hex
// pairs joined by colons.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}

func writeExclusive(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
}
