package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

type fakeLive struct {
	err     error
	clients []string
}

func (l *fakeLive) Viewer(_ context.Context, clientID string) (*ViewerInfo, error) {
	if l.err != nil {
		return nil, l.err
	}
	l.clients = append(l.clients, clientID)
	return &ViewerInfo{
		ChannelARN: "arn:aws:kinesisvideo:ca-central-1:1:channel/garage-door-1/1",
		ClientID:   clientID,
		URL:        "wss://v-1.kinesisvideo.ca-central-1.amazonaws.com/?X-Amz-ClientId=" + clientID,
		ICEServers: []ICEServer{{URLs: []string{"stun:stun.kinesisvideo.ca-central-1.amazonaws.com:443"}}},
	}, nil
}

func liveHandler() (*Handler, *fakeStore, *fakeDoor, *fakeLive) {
	h, store, door, _ := peopleHandler()
	live := &fakeLive{}
	h.Live = live
	return h, store, door, live
}

func TestLiveStartAuditsSignalsAndSigns(t *testing.T) {
	h, store, door, live := liveHandler()
	status, body, _ := call(t, h, request("POST", "/doors/{door}/live", "jwt:sub-mom", ""))
	if status != 200 {
		t.Fatalf("status %d: %v", status, body)
	}
	id := body["id"].(string)
	if body["signaling_url"] == "" || body["client_id"] != id || len(live.clients) != 1 {
		t.Fatalf("viewer info: %v", body)
	}
	if body["renew_every_s"] != float64(25) || body["max_s"] != float64(600) {
		t.Fatalf("timing: %v", body)
	}
	// Audited once, as a viewing by Mom.
	rec := store.audit[id]
	if rec == nil || rec.Intent != intentLive || rec.Actor != "Mom" || rec.Outcome != OutcomeSent || rec.PublishedAt.IsZero() {
		t.Fatalf("audit: %+v", rec)
	}
	// The Pi got a start that passes its own checks.
	if len(door.sent) != 1 || door.sent[0].topic != "garage/door-1/live" {
		t.Fatalf("sent: %+v", door.sent)
	}
	var msg map[string]any
	_ = json.Unmarshal(door.sent[0].payload, &msg)
	if msg["action"] != "start" || msg["source"] != "app (Mom)" || msg["ttl"] != float64(10) ||
		!piIDRule.MatchString(msg["id"].(string)) || !piSourceRule.MatchString(msg["source"].(string)) {
		t.Fatalf("message: %v", msg)
	}
}

func TestLiveRenewOnlyTellsThePi(t *testing.T) {
	h, store, door, live := liveHandler()
	status, body, _ := call(t, h, request("POST", "/doors/{door}/live", "jwt:sub-mom", `{"renew": true}`))
	if status != 200 || body["status"] != "renewed" {
		t.Fatalf("status %d: %v", status, body)
	}
	if len(store.audit) != 0 || len(live.clients) != 0 {
		t.Fatal("a renewal was audited or signed a new URL")
	}
	var msg map[string]any
	_ = json.Unmarshal(door.sent[0].payload, &msg)
	if msg["action"] != "renew" {
		t.Fatalf("message: %v", msg)
	}
}

func TestLiveRefusals(t *testing.T) {
	h, store, door, _ := liveHandler()
	// A voice key, even with full scope, can't watch.
	status, body, _ := call(t, h, request("POST", "/doors/{door}/live", goodToken, ""))
	if status != 403 {
		t.Fatalf("voice key: %d %v", status, body)
	}
	// A restricted person can't either.
	store.people["sub-mom"].Status = StatusRestricted
	if status, _, _ := call(t, h, request("POST", "/doors/{door}/live", "jwt:sub-mom", "")); status != 403 {
		t.Fatalf("restricted: %d", status)
	}
	store.people["sub-mom"].Status = StatusActive
	if status, _, _ := call(t, h, request("POST", "/doors/{door}/live", "jwt:sub-mom", "nope")); status != 400 {
		t.Fatalf("bad body: %d", status)
	}
	h.Live = nil
	if status, _, _ := call(t, h, request("POST", "/doors/{door}/live", "jwt:sub-mom", "")); status != 503 {
		t.Fatalf("not set up: %d", status)
	}
	if len(door.sent) != 0 {
		t.Fatalf("refusals sent messages: %+v", door.sent)
	}
}

func TestLiveFailures(t *testing.T) {
	h, store, door, live := liveHandler()
	door.publishErr = errors.New("iot down")
	status, _, _ := call(t, h, request("POST", "/doors/{door}/live", "jwt:sub-mom", ""))
	if status != 502 {
		t.Fatalf("publish failure: %d", status)
	}
	for _, rec := range store.audit {
		if rec.Outcome != OutcomePublishFailed {
			t.Fatalf("outcome: %+v", rec)
		}
	}
	door.publishErr = nil
	live.err = errors.New("kvs down")
	status, body, _ := call(t, h, request("POST", "/doors/{door}/live", "jwt:sub-mom", ""))
	if status != 502 || body["error"] != "live_unavailable" {
		t.Fatalf("kvs failure: %d %v", status, body)
	}
}

func TestLiveIDIsNotACommand(t *testing.T) {
	h, _, _, _ := liveHandler()
	_, body, _ := call(t, h, request("POST", "/doors/{door}/live", "jwt:sub-mom", ""))
	req := request("GET", "/doors/{door}/commands/{id}", "jwt:sub-mom", "")
	req.PathParameters["id"] = body["id"].(string)
	if status, _, _ := call(t, h, req); status != 404 {
		t.Fatalf("live id as a command: %d", status)
	}
}

func TestSignViewerURL(t *testing.T) {
	creds := aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret", SessionToken: "tok"}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	arn := "arn:aws:kinesisvideo:ca-central-1:123456789012:channel/garage-door-1/1700000000000"
	raw, err := SignViewerURL(context.Background(), creds, "ca-central-1", "wss://v-abc.kinesisvideo.ca-central-1.amazonaws.com", arn, "l-1-ab", time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(raw)
	q := u.Query()
	if q.Get("X-Amz-ChannelARN") != arn || q.Get("X-Amz-ClientId") != "l-1-ab" || q.Get("X-Amz-Expires") != "60" ||
		q.Get("X-Amz-Credential") != "AKIDEXAMPLE/20261216/ca-central-1/kinesisvideo/aws4_request" ||
		q.Get("X-Amz-Security-Token") != "tok" || len(q.Get("X-Amz-Signature")) != 64 {
		t.Fatalf("url %s", raw)
	}
}
