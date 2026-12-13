package api

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

func postSnapshot(token string) events.APIGatewayV2HTTPRequest {
	return request("POST", "/doors/{door}/snapshots", token, "")
}

func getSnapshot(token, id string) events.APIGatewayV2HTTPRequest {
	req := request("GET", "/doors/{door}/snapshots/{id}", token, "")
	req.PathParameters["id"] = id
	return req
}

func TestSnapshotRequestReachesThePi(t *testing.T) {
	h, store, door := newHandler()
	status, body, _ := call(t, h, postSnapshot(goodToken))
	if status != 202 || body["id"] != "s-test-1" || body["status"] != "pending" {
		t.Fatalf("got %d %v", status, body)
	}
	if len(door.sent) != 1 || door.sent[0].topic != "garage/door-1/snapshots" {
		t.Fatalf("sent %v", door.sent)
	}
	var msg map[string]any
	if err := json.Unmarshal(door.sent[0].payload, &msg); err != nil {
		t.Fatal(err)
	}
	// The Pi's rules: id format, issued_at in seconds, ttl, an https URL on AWS.
	url, _ := msg["upload_url"].(string)
	if !piIDRule.MatchString(msg["id"].(string)) || msg["ttl"] != float64(10) ||
		msg["issued_at"] != unixSeconds(t0) || msg["intent"] != nil ||
		!strings.HasPrefix(url, "https://bucket.s3.ca-central-1.amazonaws.com/door-1/s-test-1.jpg?") ||
		!strings.Contains(url, "X-Amz-Expires=60") {
		t.Fatalf("message %v", msg)
	}
	rec := store.audit["s-test-1"]
	if rec == nil || rec.Intent != "snapshot" || rec.Outcome != OutcomeSent || rec.Actor != "Safwan's iPhone" {
		t.Fatalf("audit %+v", rec)
	}
	if len(store.limits) != 0 {
		t.Fatal("a snapshot must not take a door rate-limit slot")
	}
}

func TestSnapshotDoesntBlockADoorCommand(t *testing.T) {
	h, _, _ := newHandler()
	call(t, h, postSnapshot(goodToken))
	if status, _, _ := call(t, h, postCommand(goodToken, `{"intent":"open"}`)); status != 202 {
		t.Fatalf("open after a snapshot: %d", status)
	}
}

func TestSnapshotNeedsAToken(t *testing.T) {
	h, _, door := newHandler()
	if status, _, _ := call(t, h, postSnapshot("")); status != 401 {
		t.Fatalf("got %d", status)
	}
	if status, _, _ := call(t, h, getSnapshot("", "s-test-1")); status != 401 {
		t.Fatalf("got %d", status)
	}
	if len(door.sent) != 0 {
		t.Fatal("sent without a token")
	}
}

func TestSnapshotNeedsStatusScope(t *testing.T) {
	h, store, door := newHandler()
	const tok = "gdt_BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	store.tokens[HashToken(tok)] = &Token{ID: "t-2", Name: "x", Scope: "odd"}
	if status, _, _ := call(t, h, postSnapshot(tok)); status != 403 {
		t.Fatalf("got %d", status)
	}
	if len(door.sent) != 0 {
		t.Fatal("sent without permission")
	}
}

func TestSnapshotPendingThenReady(t *testing.T) {
	h, store, _ := newHandler()
	call(t, h, postSnapshot(goodToken))

	_, body, _ := call(t, h, getSnapshot(goodToken, "s-test-1"))
	if body["status"] != "pending" || body["url"] != nil {
		t.Fatalf("before the ack: %v", body)
	}

	piGot := unixSeconds(t0.Add(80 * time.Millisecond))
	store.acks["s-test-1"] = &Ack{OK: true, Code: "uploaded", ReceivedAt: piGot, DoneAt: piGot + 2.1,
		Bytes: 250_000, CaptureMS: 1700, UploadMS: 400}
	status, body, _ := call(t, h, getSnapshot(goodToken, "s-test-1"))
	url, _ := body["url"].(string)
	if status != 200 || body["status"] != "ready" || body["expires_in"] != float64(60) ||
		!strings.Contains(url, "/door-1/s-test-1.jpg?get") {
		t.Fatalf("got %d %v", status, body)
	}
	timings := body["timings"].(map[string]any)
	if timings["api_to_pi_ms"] != float64(120) || timings["capture_ms"] != float64(1700) {
		t.Fatalf("timings %v", timings)
	}
}

func TestSnapshotFailureFromThePi(t *testing.T) {
	h, store, _ := newHandler()
	call(t, h, postSnapshot(goodToken))
	store.acks["s-test-1"] = &Ack{OK: false, Code: "camera_error", Message: "camera: no camera found"}
	_, body, _ := call(t, h, getSnapshot(goodToken, "s-test-1"))
	if body["status"] != "failed" || body["code"] != "camera_error" || body["url"] != nil {
		t.Fatalf("got %v", body)
	}
}

func TestSnapshotWithNoReplyGivesUp(t *testing.T) {
	h, _, _ := newHandler()
	call(t, h, postSnapshot(goodToken))
	h.Now = func() time.Time { return t0.Add(31 * time.Second) }
	_, body, _ := call(t, h, getSnapshot(goodToken, "s-test-1"))
	if body["status"] != "failed" || body["code"] != "no_reply" {
		t.Fatalf("got %v", body)
	}
}

func TestSnapshotPresignFailureSendsNothing(t *testing.T) {
	h, store, door := newHandler()
	h.Photos = &fakePhotos{err: errors.New("no credentials")}
	if status, _, _ := call(t, h, postSnapshot(goodToken)); status != 502 {
		t.Fatalf("got %d", status)
	}
	if len(door.sent) != 0 || len(store.audit) != 0 {
		t.Fatal("sent or audited after a failed presign")
	}
}

func TestSnapshotPublishFailure(t *testing.T) {
	h, store, door := newHandler()
	door.publishErr = errors.New("throttled")
	if status, _, _ := call(t, h, postSnapshot(goodToken)); status != 502 {
		t.Fatalf("got %d", status)
	}
	if store.audit["s-test-1"].Outcome != OutcomePublishFailed {
		t.Fatalf("audit %+v", store.audit["s-test-1"])
	}
	_, body, _ := call(t, h, getSnapshot(goodToken, "s-test-1"))
	if body["code"] != "publish_failed" {
		t.Fatalf("got %v", body)
	}
}

func TestCommandsAndSnapshotsDontMix(t *testing.T) {
	h, _, _ := newHandler()
	call(t, h, postCommand(goodToken, `{"intent":"open"}`)) // c-test-1
	call(t, h, postSnapshot(goodToken))                     // s-test-2
	if status, _, _ := call(t, h, getSnapshot(goodToken, "c-test-1")); status != 404 {
		t.Fatalf("command read as a snapshot: %d", status)
	}
	req := request("GET", "/doors/{door}/commands/{id}", goodToken, "")
	req.PathParameters["id"] = "s-test-2"
	if status, _, _ := call(t, h, req); status != 404 {
		t.Fatalf("snapshot read as a command: %d", status)
	}
}

func TestSnapshotKey(t *testing.T) {
	if k := SnapshotKey("1", "s-1765-ab"); k != "door-1/s-1765-ab.jpg" {
		t.Fatal(k)
	}
}
