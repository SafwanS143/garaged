package api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"
)

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := unb64u(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// RFC 8291 Appendix A: the worked example, byte for byte.
func TestEncryptPushMatchesRFC8291(t *testing.T) {
	as, err := ecdh.P256().NewPrivateKey(mustB64(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	sub := PushSubscription{
		Endpoint: "https://push.example.net/push/JzLQ3raZJfFBR0aqvOMsLrt54w4rJUsV",
		P256dh:   "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4",
		Auth:     "BTBZMqHH6r4Tts7J_aSIgg",
	}
	got, err := encryptPush([]byte("When I grow up, I want to be a watermelon"), sub, as, mustB64(t, "DGv6ra1nlYgDCS1FRnbzlw"))
	if err != nil {
		t.Fatal(err)
	}
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if b64u(got) != want {
		t.Fatalf("encrypted body differs from RFC 8291 Appendix A\n got %s\nwant %s", b64u(got), want)
	}
}

// browser is a test receiver: a key pair and auth secret, like a phone's.
type browser struct {
	priv *ecdh.PrivateKey
	auth []byte
}

func newBrowser(t *testing.T) *browser {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return &browser{priv: priv, auth: auth}
}

func (b *browser) sub(endpoint string) PushSubscription {
	return PushSubscription{Endpoint: endpoint, P256dh: b64u(b.priv.PublicKey().Bytes()), Auth: b64u(b.auth)}
}

// decrypt is what the browser does with a push body (RFC 8291, receiver side).
func (b *browser) decrypt(t *testing.T, body []byte) []byte {
	t.Helper()
	if len(body) < 86 || binary.BigEndian.Uint32(body[16:20]) != 4096 || body[20] != 65 {
		t.Fatalf("bad header %x", body[:min(len(body), 86)])
	}
	salt, asPublic, ct := body[:16], body[21:86], body[86:]
	as, err := ecdh.P256().NewPublicKey(asPublic)
	if err != nil {
		t.Fatal(err)
	}
	shared, _ := b.priv.ECDH(as)
	ua := b.priv.PublicKey().Bytes()
	info := append(append([]byte("WebPush: info\x00"), ua...), asPublic...)
	ikm, _ := hkdf.Key(sha256.New, shared, b.auth, string(info), 32)
	cek, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	plain = bytes.TrimRight(plain, "\x00")
	if len(plain) == 0 || plain[len(plain)-1] != 2 {
		t.Fatal("missing last-record delimiter")
	}
	return plain[:len(plain)-1]
}

func TestEncryptPushRoundTripAndFreshKeys(t *testing.T) {
	b := newBrowser(t)
	s := b.sub("https://fcm.googleapis.com/fcm/send/x")
	one, err := EncryptPush([]byte(`{"title":"hi"}`), s)
	if err != nil {
		t.Fatal(err)
	}
	two, _ := EncryptPush([]byte(`{"title":"hi"}`), s)
	if got := b.decrypt(t, one); string(got) != `{"title":"hi"}` {
		t.Fatalf("got %q", got)
	}
	if bytes.Equal(one[:86], two[:86]) {
		t.Fatal("salt and server key must be fresh for every message")
	}
	if _, err := EncryptPush(make([]byte, maxPushPayload+1), s); err == nil {
		t.Fatal("oversized payload accepted")
	}
}

func TestSubscriptionKeysAreChecked(t *testing.T) {
	good := newBrowser(t).sub("https://fcm.googleapis.com/x")
	cases := map[string]PushSubscription{
		"short auth":      {P256dh: good.P256dh, Auth: "AAAA"},
		"not base64":      {P256dh: "!!!", Auth: good.Auth},
		"compressed key":  {P256dh: b64u(append([]byte{2}, make([]byte, 32)...)), Auth: good.Auth},
		"not on curve":    {P256dh: b64u(append([]byte{4}, make([]byte, 64)...)), Auth: good.Auth},
		"missing p256dh":  {Auth: good.Auth},
		"padded is fine?": {P256dh: good.P256dh + "=", Auth: good.Auth + "=="},
	}
	for name, s := range cases {
		_, _, err := subscriptionKeys(s)
		if (err == nil) != (name == "padded is fine?") {
			t.Errorf("%s: err %v", name, err)
		}
	}
}

func TestVAPIDKeyParsesWhatItMakes(t *testing.T) {
	k, private, err := NewVAPIDKey()
	if err != nil {
		t.Fatal(err)
	}
	again, err := ParseVAPIDKey(private)
	if err != nil || again.PublicKey() != k.PublicKey() {
		t.Fatalf("round trip: %v", err)
	}
	if pub := mustB64(t, k.PublicKey()); len(pub) != 65 || pub[0] != 4 {
		t.Fatalf("public key should be a 65-byte uncompressed point, got %d bytes", len(pub))
	}
	for _, bad := range []string{"", "abc", b64u(make([]byte, 31)), b64u(make([]byte, 32))} {
		if _, err := ParseVAPIDKey(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// checkVAPID verifies an Authorization header the way a push service does.
func checkVAPID(t *testing.T, header, endpoint string, now time.Time) map[string]any {
	t.Helper()
	rest, ok := strings.CutPrefix(header, "vapid t=")
	if !ok {
		t.Fatalf("header %q", header)
	}
	jwt, k, ok := strings.Cut(rest, ", k=")
	if !ok {
		t.Fatalf("header %q", header)
	}
	pubBytes := mustB64(t, k)
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pubBytes)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt %q", jwt)
	}
	var hdr map[string]string
	_ = json.Unmarshal(mustB64(t, parts[0]), &hdr)
	if hdr["alg"] != "ES256" || hdr["typ"] != "JWT" {
		t.Fatalf("jwt header %v", hdr)
	}
	sig := mustB64(t, parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	if len(sig) != 64 || !ecdsa.Verify(pub, digest[:], r, s) {
		t.Fatal("VAPID signature doesn't verify")
	}
	var claims map[string]any
	_ = json.Unmarshal(mustB64(t, parts[1]), &claims)
	origin, _ := pushOrigin(endpoint)
	exp := int64(claims["exp"].(float64))
	if claims["aud"] != origin || exp <= now.Unix() || exp > now.Add(24*time.Hour).Unix() {
		t.Fatalf("claims %v", claims)
	}
	if sub, _ := claims["sub"].(string); !strings.HasPrefix(sub, "https://") && !strings.HasPrefix(sub, "mailto:") {
		t.Fatalf("sub %q must be an https: or mailto: URL (Apple refuses anything else)", sub)
	}
	return claims
}

// roundTrip lets a test answer for a push service without a network.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func answer(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func TestWebPushSend(t *testing.T) {
	key, _, _ := NewVAPIDKey()
	b := newBrowser(t)
	endpoint := "https://web.push.apple.com/QGuQyavXutnMSbyRxCNKSv"
	var got *http.Request
	var body []byte
	status := 201
	w := &WebPush{
		HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			got = r
			body, _ = io.ReadAll(r.Body)
			return answer(status, `{"reason":"BadDeviceToken"}`), nil
		})},
		Subject: "https://github.com/SafwanS143/garaged",
		Key:     func(context.Context) (*VAPIDKey, error) { return key, nil },
		Now:     func() time.Time { return t0 },
	}
	o := PushOptions{TTL: 15 * time.Minute, Urgency: "high", Topic: "door-1-open"}
	if err := w.Send(context.Background(), b.sub(endpoint), []byte(`{"title":"Garage"}`), o); err != nil {
		t.Fatal(err)
	}
	if got.Method != "POST" || got.URL.String() != endpoint {
		t.Fatalf("sent %s %s", got.Method, got.URL)
	}
	for h, want := range map[string]string{
		"Content-Encoding": "aes128gcm", "Content-Type": "application/octet-stream",
		"TTL": "900", "Urgency": "high", "Topic": "door-1-open",
	} {
		if got.Header.Get(h) != want {
			t.Errorf("%s = %q, want %q", h, got.Header.Get(h), want)
		}
	}
	checkVAPID(t, got.Header.Get("Authorization"), endpoint, t0)
	if plain := b.decrypt(t, body); string(plain) != `{"title":"Garage"}` {
		t.Fatalf("browser decrypted %q", plain)
	}

	status = 410
	err := w.Send(context.Background(), b.sub(endpoint), []byte(`{}`), o)
	var pe *PushError
	if !errors.As(err, &pe) || !pe.Gone() || !strings.Contains(pe.Body, "BadDeviceToken") {
		t.Fatalf("410: %v", err)
	}
	status = 403
	if err := w.Send(context.Background(), b.sub(endpoint), []byte(`{}`), o); !errors.As(err, &pe) || pe.Gone() {
		t.Fatalf("403 must be an error but not 'gone': %v", err)
	}
}

func TestWebPushNeverSendsOffTheAllowList(t *testing.T) {
	key, _, _ := NewVAPIDKey()
	w := &WebPush{
		HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			t.Fatalf("sent to %s", r.URL)
			return nil, nil
		})},
		Subject: "https://github.com/SafwanS143/garaged",
		Key:     func(context.Context) (*VAPIDKey, error) { return key, nil },
	}
	b := newBrowser(t)
	for _, e := range []string{
		"http://fcm.googleapis.com/fcm/send/x",       // not https
		"https://169.254.169.254/latest/meta-data",   // instance metadata
		"https://fcm.googleapis.com.evil.example/x",  // suffix trick
		"https://evilfcm.googleapis.com.example.com", // ditto
		"https://user@fcm.googleapis.com/x",          // userinfo
		"https://fcm.googleapis.com:8443/x",          // port
		"https://localhost/x",
	} {
		if err := w.Send(context.Background(), b.sub(e), []byte(`{}`), PushOptions{}); err == nil {
			t.Errorf("%s: sent", e)
		}
	}
}

func TestPushEndpointAllowList(t *testing.T) {
	for _, e := range []string{
		"https://web.push.apple.com/QGuQyavXutnMSbyRxCNKSv",
		"https://fcm.googleapis.com/fcm/send/dpH5lCsTSSM:APA91b",
		"https://updates.push.services.mozilla.com/wpush/v2/gAAAA",
		"https://wns2-par02p.notify.windows.com/w/?token=BQYAAA",
	} {
		if err := checkPushEndpoint(e); err != nil {
			t.Errorf("%s: %v", e, err)
		}
	}
}

// The PWA computes the same id (web/src/push.test.ts has this vector).
func TestSubscriptionID(t *testing.T) {
	// printf %s https://web.push.apple.com/abc | sha256sum | cut -c1-32
	if got := SubscriptionID("https://web.push.apple.com/abc"); got != "3333140aac13e319742cc23ced811fe2" {
		t.Fatalf("id %q", got)
	}
}
