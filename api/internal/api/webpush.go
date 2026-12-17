package api

// Web Push on the standard library: message encryption (RFC 8291,
// "aes128gcm") and VAPID application-server identification (RFC 8292),
// sent per RFC 8030. One message per phone, so no batching or retries:
// the open-too-long check runs again in 5 minutes anyway.
//
// The private VAPID key lives in SSM Parameter Store (scripts: api/cmd/vapid)
// and is loaded once per Lambda container. The public half goes to the PWA,
// which hands it to the browser when it subscribes; the push service then
// only accepts messages signed with the matching private key.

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
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// PushSubscription is where one browser receives pushes: what
// PushSubscription.toJSON() gives in the PWA.
type PushSubscription struct {
	Endpoint string // the push service URL for this browser
	P256dh   string // the browser's public key: base64url, 65-byte uncompressed P-256 point
	Auth     string // its auth secret: base64url, 16 bytes
}

// PushOptions are the RFC 8030 delivery headers.
type PushOptions struct {
	TTL     time.Duration // how long the push service keeps it for a phone that's off
	Urgency string        // "very-low", "low", "normal" or "high"
	Topic   string        // a newer message with the same topic replaces an undelivered one
}

// maxPushPayload keeps one encrypted record under the 4096 bytes every push
// service accepts: 86 bytes of header, 16 of tag and 1 of padding delimiter.
const maxPushPayload = 3993

// VAPIDKey is the application server's ECDSA P-256 key pair.
type VAPIDKey struct {
	priv *ecdsa.PrivateKey
	pub  string // base64url uncompressed point, as the browser wants it
}

// NewVAPIDKey makes a key pair. It returns the private key encoded the way
// ParseVAPIDKey reads it (base64url of the 32-byte scalar, the format
// web-push libraries use).
func NewVAPIDKey() (*VAPIDKey, string, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", err
	}
	raw, err := priv.Bytes()
	if err != nil {
		return nil, "", err
	}
	k, err := vapidFrom(priv)
	return k, b64u(raw), err
}

// ParseVAPIDKey reads a private key: base64url (padding optional) of the
// 32-byte P-256 scalar.
func ParseVAPIDKey(s string) (*VAPIDKey, error) {
	raw, err := unb64u(strings.TrimSpace(s))
	if err != nil || len(raw) != 32 {
		return nil, errors.New("VAPID key: want base64url of 32 bytes")
	}
	priv, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	if err != nil {
		return nil, fmt.Errorf("VAPID key: %w", err)
	}
	return vapidFrom(priv)
}

func vapidFrom(priv *ecdsa.PrivateKey) (*VAPIDKey, error) {
	pub, err := priv.PublicKey.Bytes()
	if err != nil {
		return nil, err
	}
	return &VAPIDKey{priv: priv, pub: b64u(pub)}, nil
}

// PublicKey is the applicationServerKey for pushManager.subscribe().
func (k *VAPIDKey) PublicKey() string { return k.pub }

// vapidTTL is how long one signed VAPID token is valid. RFC 8292 allows up
// to 24 h; Apple refuses anything over a day, so stay well inside it.
const vapidTTL = time.Hour

// authorization is the RFC 8292 header for one push service: an ES256 JWT
// whose audience is the endpoint's origin, plus the public key.
func (k *VAPIDKey) authorization(endpoint, subject string, now time.Time) (string, error) {
	aud, err := pushOrigin(endpoint)
	if err != nil {
		return "", err
	}
	claims, _ := json.Marshal(map[string]any{"aud": aud, "exp": now.Add(vapidTTL).Unix(), "sub": subject})
	signing := b64u([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + b64u(claims)
	digest := sha256.Sum256([]byte(signing))
	der, err := ecdsa.SignASN1(rand.Reader, k.priv, digest[:])
	if err != nil {
		return "", err
	}
	// JWS wants r || s, 32 bytes each, not ASN.1.
	var rs struct{ R, S *big.Int }
	if _, err := asn1.Unmarshal(der, &rs); err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	rs.R.FillBytes(sig[:32])
	rs.S.FillBytes(sig[32:])
	return "vapid t=" + signing + "." + b64u(sig) + ", k=" + k.pub, nil
}

// EncryptPush encrypts one message for one browser (RFC 8291) with a fresh
// key pair and salt: the whole request body, header included.
func EncryptPush(plaintext []byte, s PushSubscription) ([]byte, error) {
	as, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return encryptPush(plaintext, s, as, salt)
}

func encryptPush(plaintext []byte, s PushSubscription, as *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(plaintext) > maxPushPayload {
		return nil, fmt.Errorf("push payload is %d bytes; at most %d", len(plaintext), maxPushPayload)
	}
	uaPublic, authSecret, err := subscriptionKeys(s)
	if err != nil {
		return nil, err
	}
	ua, err := ecdh.P256().NewPublicKey(uaPublic)
	if err != nil {
		return nil, err
	}
	shared, err := as.ECDH(ua)
	if err != nil {
		return nil, err
	}
	asPublic := as.PublicKey().Bytes()

	// IKM = HKDF(auth_secret, ecdh_secret, "WebPush: info" 0x00 ua_public as_public, 32)
	info := append(append([]byte("WebPush: info\x00"), uaPublic...), asPublic...)
	ikm, err := hkdf.Key(sha256.New, shared, authSecret, string(info), 32)
	if err != nil {
		return nil, err
	}
	// RFC 8188: the content key and nonce, from the random salt.
	cek, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	// Header: salt (16) | record size (4) | key id length (1) | key id (our public key).
	header := make([]byte, 0, 16+4+1+len(asPublic))
	header = append(header, salt...)
	header = binary.BigEndian.AppendUint32(header, 4096)
	header = append(header, byte(len(asPublic)))
	header = append(header, asPublic...)

	// One record, so it's the last: the plaintext, then the 0x02 delimiter.
	record := append(bytes.Clone(plaintext), 0x02)
	return gcm.Seal(header, nonce, record, nil), nil
}

// subscriptionKeys decodes and checks a browser's p256dh and auth.
func subscriptionKeys(s PushSubscription) (uaPublic, auth []byte, err error) {
	uaPublic, err = unb64u(s.P256dh)
	if err != nil || len(uaPublic) != 65 || uaPublic[0] != 4 {
		return nil, nil, errors.New("p256dh must be a base64url uncompressed P-256 point")
	}
	if _, err := ecdh.P256().NewPublicKey(uaPublic); err != nil {
		return nil, nil, errors.New("p256dh isn't a point on P-256")
	}
	auth, err = unb64u(s.Auth)
	if err != nil || len(auth) != 16 {
		return nil, nil, errors.New("auth must be base64url of 16 bytes")
	}
	return uaPublic, auth, nil
}

// WebPush sends pushes to the browser vendors' push services.
type WebPush struct {
	HTTP    *http.Client
	Subject string                                       // VAPID contact: an https: or mailto: URL
	Key     func(ctx context.Context) (*VAPIDKey, error) // the private key (see SSMKey)
	Now     func() time.Time                             // defaults to time.Now
}

// PublicKey is the VAPID public key the PWA subscribes with.
func (w *WebPush) PublicKey(ctx context.Context) (string, error) {
	k, err := w.Key(ctx)
	if err != nil {
		return "", err
	}
	return k.PublicKey(), nil
}

// PushError is a push service's refusal.
type PushError struct {
	Status int
	Body   string // the start of the response, for the log
}

func (e *PushError) Error() string {
	return "push service answered " + strconv.Itoa(e.Status) + ": " + e.Body
}

// Gone reports whether the subscription is dead and should be deleted: the
// browser unsubscribed, or the push service expired it (RFC 8030 §7.3).
func (e *PushError) Gone() bool {
	return e.Status == http.StatusNotFound || e.Status == http.StatusGone
}

// Send encrypts payload for one browser and hands it to its push service.
// A refusal is a *PushError.
func (w *WebPush) Send(ctx context.Context, s PushSubscription, payload []byte, o PushOptions) error {
	if err := checkPushEndpoint(s.Endpoint); err != nil {
		return err // never send anywhere but a known push service
	}
	key, err := w.Key(ctx)
	if err != nil {
		return err
	}
	now := time.Now
	if w.Now != nil {
		now = w.Now
	}
	auth, err := key.authorization(s.Endpoint, w.Subject, now())
	if err != nil {
		return err
	}
	body, err := EncryptPush(payload, s)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", strconv.Itoa(int(o.TTL.Seconds())))
	if o.Urgency != "" {
		req.Header.Set("Urgency", o.Urgency)
	}
	if o.Topic != "" {
		req.Header.Set("Topic", o.Topic)
	}
	resp, err := w.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode/100 != 2 {
		return &PushError{Status: resp.StatusCode, Body: strings.TrimSpace(string(snippet))}
	}
	return nil
}

func b64u(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// unb64u reads base64url with or without padding (browsers vary).
func unb64u(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}
