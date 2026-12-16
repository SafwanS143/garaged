package kvs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestEncodeMessage(t *testing.T) {
	b, err := EncodeMessage("SDP_ANSWER", "viewer-1", map[string]string{"type": "answer", "sdp": "v=0"})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["action"] != "SDP_ANSWER" || m["recipientClientId"] != "viewer-1" {
		t.Fatalf("envelope: %v", m)
	}
	inner, _ := base64.StdEncoding.DecodeString(m["messagePayload"])
	if string(inner) != `{"sdp":"v=0","type":"answer"}` {
		t.Fatalf("payload: %s", inner)
	}
	// A viewer has no recipient: the field is left out.
	b, _ = EncodeMessage("SDP_OFFER", "", map[string]string{})
	if strings.Contains(string(b), "recipientClientId") {
		t.Fatalf("viewer message has a recipient: %s", b)
	}
}

func TestDecodeMessage(t *testing.T) {
	payload := base64.StdEncoding.EncodeToString([]byte(`{"type":"offer","sdp":"v=0"}`))
	m, ok := DecodeMessage([]byte(`{"senderClientId":"v-1","messageType":"SDP_OFFER","messagePayload":"` + payload + `"}`))
	if !ok || m.Type != SDPOffer || m.SenderID != "v-1" || string(m.Payload) != `{"type":"offer","sdp":"v=0"}` {
		t.Fatalf("got %+v %v", m, ok)
	}
	m, ok = DecodeMessage([]byte(`{"messageType":"STATUS_RESPONSE","statusResponse":{"statusCode":"400"}}`))
	if !ok || m.Type != StatusResponse || !strings.Contains(m.Status, "400") {
		t.Fatalf("status: %+v %v", m, ok)
	}
	for _, raw := range []string{"", "not json", `{"foo":1}`, `{"messageType":"SDP_OFFER","messagePayload":"!!"}`} {
		if _, ok := DecodeMessage([]byte(raw)); ok {
			t.Errorf("%q decoded", raw)
		}
	}
}

func TestSignedURL(t *testing.T) {
	ch := &Channel{
		Region: "ca-central-1",
		ARN:    "arn:aws:kinesisvideo:ca-central-1:123456789012:channel/garage-door-1/1700000000000",
		WSS:    "wss://v-abc.kinesisvideo.ca-central-1.amazonaws.com",
	}
	creds := aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret", SessionToken: "tok"}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	raw, err := SignedURL(context.Background(), creds, ch, "viewer-1", time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	want := map[string]string{
		"X-Amz-ChannelARN":     ch.ARN,
		"X-Amz-ClientId":       "viewer-1",
		"X-Amz-Expires":        "60",
		"X-Amz-Algorithm":      "AWS4-HMAC-SHA256",
		"X-Amz-Date":           "20261216T120000Z",
		"X-Amz-SignedHeaders":  "host",
		"X-Amz-Security-Token": "tok",
		"X-Amz-Credential":     "AKIDEXAMPLE/20261216/ca-central-1/kinesisvideo/aws4_request",
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}
	if u.Scheme != "wss" || u.Host != "v-abc.kinesisvideo.ca-central-1.amazonaws.com" || len(q.Get("X-Amz-Signature")) != 64 {
		t.Errorf("url %s", raw)
	}
	// The master has no client id.
	raw, _ = SignedURL(context.Background(), creds, ch, "", time.Minute, now)
	if strings.Contains(raw, "X-Amz-ClientId") {
		t.Errorf("master URL has a client id: %s", raw)
	}
}
