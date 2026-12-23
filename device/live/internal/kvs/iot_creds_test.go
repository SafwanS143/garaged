package kvs

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The IoT credentials provider, played by a TLS server that insists on the
// device's certificate as AWS does.
func TestIoTCredentials(t *testing.T) {
	dir := t.TempDir()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "door"}, NotAfter: time.Now().Add(time.Hour)}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	write := func(name, kind string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: b}), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	status, body := 200, ""
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/role-aliases/alias/credentials" || r.Header.Get("x-amzn-iot-thingname") != "door-1" || r.TLS.PeerCertificates[0].Subject.CommonName != "door" {
			t.Errorf("got %s %v", r.URL, r.Header)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	srv.StartTLS()
	defer srv.Close()
	crt, k, ca := write("c", "CERTIFICATE", der), write("k", "PRIVATE KEY", keyDER), write("ca", "CERTIFICATE", srv.Certificate().Raw)
	p, err := NewIoTCredentials(strings.TrimPrefix(srv.URL, "https://"), "alias", "door-1", crt, k, ca)
	if err != nil {
		t.Fatal(err)
	}

	body = `{"credentials":{"accessKeyId":"A","secretAccessKey":"S","sessionToken":"T","expiration":"2026-12-16T13:00:00Z"}}`
	c, err := p.Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "A" || c.SessionToken != "T" || !c.CanExpire || c.Expires.Hour() != 13 {
		t.Errorf("got %+v, %v", c, err)
	}
	for _, bad := range []struct {
		status int
		body   string
	}{{403, "no role"}, {200, "junk"}, {200, `{"credentials":{}}`}} {
		status, body = bad.status, bad.body
		if c, err := p.Retrieve(context.Background()); err == nil {
			t.Errorf("%v: got %+v", bad, c)
		}
	}
	if _, err := NewIoTCredentials("x", "a", "t", filepath.Join(dir, "none"), k, ca); err == nil {
		t.Error("no certificate: no error")
	}
}
