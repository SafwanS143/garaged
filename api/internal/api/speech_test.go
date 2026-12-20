package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCommandSpeech(t *testing.T) {
	cases := []struct {
		intent string
		ack    *Ack
		want   string
	}{
		{"open", &Ack{Code: "pressed", State: "OPENING"}, "Opening the garage."},
		{"close", &Ack{Code: "pressed", State: "CLOSING"}, "Closing the garage."},
		{"stop", &Ack{Code: "pressed", State: "OPENING"}, "Sending the garage door back up."}, // reversed mid-close
		{"stop", &Ack{Code: "pressed", State: "PARTIAL"}, "Stopping the garage door."},
		{"press", &Ack{Code: "pressed", State: "OPENING"}, "Pressed the garage button."},
		{"close", &Ack{Code: "noop", State: "CLOSED"}, "The garage is already closed."},
		{"open", &Ack{Code: "noop", State: "OPENING"}, "The garage is already opening."},
		{"stop", &Ack{Code: "noop", State: "CLOSED"}, "The garage door isn't moving."},
		{"open", &Ack{Code: "refused", State: "CLOSING"}, "The garage door is moving. Try again when it stops."},
		{"close", &Ack{Code: "refused", State: "PARTIAL"}, "The garage door is part-way open. Check the camera in the app before you move it."},
		{"open", &Ack{Code: "refused", State: "UNKNOWN"}, "The garage just restarted and doesn't know where the door is yet. Try again in a moment."},
		{"open", &Ack{Code: "refused", State: "CLOSED"}, "The garage button was just pressed. Try again in a few seconds."}, // the Pi's cooldown
		{"open", &Ack{Code: "expired"}, "The garage got that too late, so it ignored it. Try again."},
		{"press", &Ack{Code: "moving", State: "PARTIAL"}, "The door looks like it's moving, so I didn't press the button."},
		{"press", &Ack{Code: "no_camera", State: "PARTIAL"}, "I can't see the door right now, so I didn't press the button. Use the app or the wall button."},
		{"open", nil, "I sent it, but the garage didn't answer. Check the app to see if the door moved."},
	}
	for _, tc := range cases {
		if got := commandSpeech(tc.intent, tc.ack); got != tc.want {
			t.Errorf("%s %+v: %q, want %q", tc.intent, tc.ack, got, tc.want)
		}
	}
}

func TestStatusSpeech(t *testing.T) {
	cases := []struct {
		state  string
		forS   float64
		online bool
		ageS   float64
		want   string
	}{
		{"CLOSED", 3 * 3600, true, 20, "The garage is closed."},
		{"OPEN", 25 * 60, true, 20, "The garage is open, and has been for 25 minutes."},
		{"OPEN", 30, true, 20, "The garage is open."},
		{"PARTIAL", 90 * 60, true, 20, "The garage is part-way open, and has been for 1 hour and 30 minutes."},
		{"CLOSING", 5, true, 1, "The garage is closing."},
		{"CLOSED", 3600, false, 14 * 60, "I can't reach the garage right now. Its last report, 14 minutes ago, said it was closed."},
	}
	for _, tc := range cases {
		if got := statusSpeech(tc.state, tc.forS, tc.online, tc.ageS); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.state, got, tc.want)
		}
	}
	for d, want := range map[time.Duration]string{
		30 * time.Second: "less than a minute", time.Minute: "1 minute", time.Hour: "1 hour",
		2 * time.Hour: "2 hours", 61 * time.Minute: "1 hour and 1 minute", 72 * time.Hour: "3 days",
	} {
		if got := spokenDuration(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

// The Pi's ack shows up on the third look.
func TestVoiceCommandWaitsForTheAck(t *testing.T) {
	h, store, door := newHandler()
	looks := 0
	h.Sleep = func(context.Context, time.Duration) error {
		looks++
		if looks == 3 {
			for id := range store.audit {
				store.acks[id] = &Ack{OK: true, Code: "noop", State: "CLOSED"}
			}
		}
		return nil
	}
	status, body, _ := call(t, h, postCommand(goodToken, `{"intent":"close"}`))
	if status != 202 || body["speech"] != "The garage is already closed." || body["ack"] == nil {
		t.Fatalf("got %d %v", status, body)
	}
	if looks != 3 || len(door.sent) != 1 {
		t.Fatalf("looked %d times, sent %d", looks, len(door.sent))
	}
}

func TestVoiceCommandWithNoAckGivesUpAfterTheWait(t *testing.T) {
	h, _, door := newHandler()
	waited := time.Duration(0)
	h.Sleep = func(_ context.Context, d time.Duration) error { waited += d; return nil }
	_, body, _ := call(t, h, postCommand(goodToken, `{"intent":"open"}`))
	if waited < h.Cfg.VoiceAckWait || waited >= h.Cfg.VoiceAckWait+h.Cfg.AckPoll || !strings.Contains(body["speech"].(string), "didn't answer") || body["ack"] != nil {
		t.Fatalf("waited %v: %v", waited, body)
	}
	if len(door.sent) != 1 {
		t.Fatal("the command must be sent before the wait")
	}
}

func TestAppCommandsDontWait(t *testing.T) {
	h, _, _, _ := peopleHandler()
	h.Sleep = func(context.Context, time.Duration) error {
		t.Fatal("the app polls; the Lambda mustn't wait")
		return nil
	}
	_, body, _ := call(t, h, postCommand("jwt:sub-mom", `{"intent":"open"}`))
	if _, ok := body["speech"]; ok {
		t.Fatalf("app command got speech: %v", body)
	}
}

func TestEveryRefusalIsSpoken(t *testing.T) {
	h, store, _, _ := peopleHandler()
	closeOnly := "gdt_CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
	store.tokens[HashToken(closeOnly)] = &Token{ID: "t-2", Name: "Dad's iPhone", Scope: "close-only"}
	cases := []struct {
		name string
		req  func() (int, map[string]any)
		want string
	}{
		{"close-only opens", func() (int, map[string]any) {
			s, b, _ := call(t, h, postCommand(closeOnly, `{"intent":"open"}`))
			return s, b
		}, "This phone can only close the garage."},
		{"no key", func() (int, map[string]any) {
			s, b, _ := call(t, h, postCommand("", `{"intent":"open"}`))
			return s, b
		}, "This shortcut's garage key doesn't work anymore. Ask an admin for a new one."},
		{"rate limited", func() (int, map[string]any) {
			store.limitErr = &LimitError{Rule: "cooldown", RetryAfter: 2 * time.Second}
			defer func() { store.limitErr = nil }()
			s, b, _ := call(t, h, postCommand(goodToken, `{"intent":"open"}`))
			return s, b
		}, "The garage was just used. Try again in a few seconds."},
		{"hourly", func() (int, map[string]any) {
			store.limitErr = &LimitError{Rule: "hourly", RetryAfter: time.Minute}
			defer func() { store.limitErr = nil }()
			s, b, _ := call(t, h, postCommand(goodToken, `{"intent":"open"}`))
			return s, b
		}, "The garage has been used a lot this hour. Try again later."},
	}
	for _, tc := range cases {
		status, body := tc.req()
		if status < 400 || body["speech"] != tc.want {
			t.Errorf("%s: %d %v", tc.name, status, body)
		}
	}
	// Restricted: the key is paused.
	store.tokens[HashToken(goodToken)].Restricted = true
	if _, body, _ := call(t, h, postCommand(goodToken, `{"intent":"close"}`)); !strings.Contains(body["speech"].(string), "paused") {
		t.Errorf("restricted: %v", body)
	}
}

func TestStatusHasSpeech(t *testing.T) {
	h, _, door := newHandler()
	since := unixSeconds(t0.Add(-25 * time.Minute))
	door.shadow, _ = json.Marshal(map[string]any{"state": map[string]any{"reported": map[string]any{
		"state": "OPEN", "state_since": since, "reported_at": unixSeconds(t0.Add(-time.Minute)), "source": "local",
	}}})
	_, body, _ := call(t, h, request("GET", "/doors/{door}/status", goodToken, ""))
	if body["speech"] != "The garage is open, and has been for 25 minutes." {
		t.Fatalf("%v", body)
	}
}

func TestConfirmMotionOnlyFromPeoplePressing(t *testing.T) {
	cases := []struct {
		name, token, body string
		want              bool
	}{
		{"person press", "jwt:sub-mom", `{"intent":"press","confirm_motion":true}`, true},
		{"person open", "jwt:sub-mom", `{"intent":"open","confirm_motion":true}`, false},
		{"voice key", goodToken, `{"intent":"press","confirm_motion":true}`, false},
		{"not asked", "jwt:sub-mom", `{"intent":"press"}`, false},
	}
	for _, tc := range cases {
		h, _, door, _ := peopleHandler()
		h.Sleep = func(context.Context, time.Duration) error { return nil }
		status, body, _ := call(t, h, postCommand(tc.token, tc.body))
		if status != 202 || len(door.sent) != 1 {
			t.Fatalf("%s: got %d %v", tc.name, status, body)
		}
		var msg map[string]any
		if err := json.Unmarshal(door.sent[0].payload, &msg); err != nil {
			t.Fatal(err)
		}
		if got := msg["confirm_motion"] == true; got != tc.want {
			t.Errorf("%s: confirm_motion sent = %v, want %v (%v)", tc.name, got, tc.want, msg)
		}
	}
}
