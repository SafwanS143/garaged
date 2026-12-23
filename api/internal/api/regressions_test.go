package api

// Bugs found by the review of Dec 23, 2026, each as the person met it.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// flakyPeople fails the first ListPeople calls.
type flakyPeople struct {
	*fakeStore
	fails int
}

func (f *flakyPeople) ListPeople(ctx context.Context) ([]Person, error) {
	if f.fails > 0 {
		f.fails--
		return nil, errors.New("dynamodb: timeout")
	}
	return f.fakeStore.ListPeople(ctx)
}

// The alert was claimed before the phones were looked up, so if that lookup
// failed nobody was told, and the next run thought everybody had been.
func TestAlertIsSentByTheNextRunIfThePhonesCouldNotBeRead(t *testing.T) {
	a, store, push, now := alerter(t, "OPEN", 2*time.Hour)
	a.Store = &flakyPeople{store, 1}
	if _, err := a.Check(t.Context()); err == nil {
		t.Fatal("the failed run must be an error (it's alarmed on)")
	}
	*now = now.Add(5 * time.Minute)
	res, err := a.Check(t.Context())
	if err != nil || res.Action != "alert" || res.Sent != 3 || len(push.sent) != 3 {
		t.Fatalf("got %+v, %v, %d pushes", res, err, len(push.sent))
	}
}

func TestOfflinePushIsSentByTheNextRunIfThePhonesCouldNotBeRead(t *testing.T) {
	a, store, push, _, _ := linkAlerter(t, time.Hour)
	a.Store = &flakyPeople{store, 1}
	if _, err := a.CheckLink(t.Context()); err == nil {
		t.Fatal("the failed run must be an error")
	}
	res, err := a.CheckLink(t.Context())
	if err != nil || res.Action != "offline" || len(push.sent) == 0 {
		t.Fatalf("got %+v, %v, %d pushes", res, err, len(push.sent))
	}
}

// "Remove" says they can't sign in "until you add them back", but adding them
// back answered "someone with that email already has an account", for good.
func TestARemovedPersonCanBeInvitedAgain(t *testing.T) {
	h, store, _, dir := peopleHandler()
	store.people["sub-old"] = &Person{Sub: "sub-old", Name: "Dad", Email: "taken@example.com", Role: RoleFamily, Status: StatusRemoved}
	status, body, _ := call(t, h, request("POST", "/admin/people", "jwt-admin:sub-me", `{"name":"Dad","email":"Taken@example.com"}`))
	if status != 201 || len(dir.replaced) != 1 {
		t.Fatalf("got %d %v, replaced %v", status, body, dir.replaced)
	}
	if store.people["sub-old"].Status != StatusRemoved {
		t.Error("the old account (and its phones) must stay removed")
	}
	if p := store.people["sub-new"]; p == nil || p.Status != StatusActive {
		t.Errorf("new record %+v", p)
	}
}

// Saving the person failed after Cognito had made the account: the app said
// "try again", and trying again said the email was taken.
func TestAHalfFinishedInviteCanBeTriedAgain(t *testing.T) {
	h, _, _, dir := peopleHandler() // Cognito knows taken@example.com; the people table doesn't
	status, body, _ := call(t, h, request("POST", "/admin/people", "jwt-admin:sub-me", `{"name":"Dad","email":"taken@example.com"}`))
	if status != 201 || len(dir.replaced) != 1 {
		t.Fatalf("got %d %v", status, body)
	}
}

func TestSomeoneWithAccessIsNeverReplacedByAnInvite(t *testing.T) {
	for _, st := range []string{StatusActive, StatusRestricted} {
		h, store, _, dir := peopleHandler()
		store.people["sub-old"] = &Person{Sub: "sub-old", Name: "Dad", Email: "Taken@Example.com", Status: StatusRemoved}
		store.people["sub-dad"] = &Person{Sub: "sub-dad", Name: "Dad", Email: "Taken@Example.com", Status: st}
		status, _, _ := call(t, h, request("POST", "/admin/people", "jwt-admin:sub-me", `{"name":"X","email":"taken@example.com"}`))
		if status != 409 || len(dir.replaced) != 0 {
			t.Errorf("%s: got %d, replaced %v", st, status, dir.replaced)
		}
	}
}

// If the table can't say who has the email, don't touch the account.
func TestNobodyIsReplacedWhenThePeopleCannotBeRead(t *testing.T) {
	h, store, _, dir := peopleHandler()
	h.Store = &flakyPeople{store, 1}
	status, _, _ := call(t, h, request("POST", "/admin/people", "jwt-admin:sub-me", `{"name":"X","email":"taken@example.com"}`))
	if status != 502 || len(dir.replaced) != 0 {
		t.Errorf("got %d, replaced %v", status, dir.replaced)
	}
}

// The Pi refuses everything for a few seconds after it starts. Nobody had
// "just pressed" the button.
func TestARestartIsNotSpokenAsAPress(t *testing.T) {
	for _, state := range []string{"CLOSED", "OPEN"} {
		// The Pi's words (device/garaged/cloud.py).
		say := commandSpeech("open", &Ack{Code: "refused", State: state, Message: "the garage just restarted; try again in a few seconds"})
		if !strings.Contains(say, "restarted") || strings.Contains(say, "pressed") {
			t.Errorf("%s: %q", state, say)
		}
	}
	if say := commandSpeech("open", &Ack{Code: "refused", State: "CLOSED", Message: "pressed moments ago; try again in 2.1 s"}); !strings.Contains(say, "just pressed") {
		t.Errorf("cooldown: %q", say)
	}
}

func TestStrictBodies(t *testing.T) {
	h, _, _, _ := peopleHandler()
	for body, ok := range map[string]bool{
		`{"open_alert_min":60}`:                        true,
		` {"open_alert_min":60} ` + "\n":               true,
		`{"open_alert_min":60}}`:                       false,
		`{"open_alert_min":60}]`:                       false,
		`{"open_alert_min":60}{"open_reminder_min":0}`: false,
	} {
		status, _, _ := call(t, h, request("PUT", "/doors/{door}/settings", "jwt-admin:sub-me", body))
		if (status == 200) != ok {
			t.Errorf("%q: got %d", body, status)
		}
	}
	// The PIN sheet showed "a JSON object of whole minutes".
	_, body, _ := call(t, h, request("PUT", "/me/google-pin", "jwt:sub-mom", `{"pin":4826}`))
	if msg, _ := body["message"].(string); strings.Contains(msg, "minutes") {
		t.Errorf("a bad PIN body says %q", msg)
	}
}
