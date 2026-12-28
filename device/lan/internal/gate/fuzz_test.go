package gate

import (
	"encoding/json"
	"testing"
	"time"
)

// FuzzStranger: whatever a device on the Wi-Fi sends without a passkey, in
// two messages, nothing reaches garaged, and the session ends. `go test` runs
// the seeds; to search for more:
//
//	go test ./internal/gate -run '^$' -fuzz FuzzStranger -fuzztime 60s
func FuzzStranger(f *testing.F) {
	mom, dad := newPhone(nil, "bW9tLWtleQ"), newPhone(nil, "ZGFkLWtleQ")
	nonce := make([]byte, 32)
	good, _ := json.Marshal(mom.auth(nil, nonce, true, nil)) // for another session: useless here
	paused, _ := json.Marshal(dad.auth(nil, nonce, true, nil))
	f.Add(good, []byte(`{"t":"cmd","id":"h-0123456789","intent":"open"}`))
	f.Add(paused, []byte(`{"t":"cmd","id":"h-0123456789","intent":"open"}`))
	f.Add([]byte(`{"t":"cmd","id":"h-0123456789","intent":"open"}`), []byte(`{"t":"status"}`))
	f.Add([]byte(`{"t":"auth","id":"bW9tLWtleQ"}`), good)
	f.Add([]byte(`{"t":"auth","id":"bW9tLWtleQ","ad":"","cd":"bnVsbA","sig":"","pn":"!"}`), []byte(`{}`))
	f.Add([]byte(`{"t":["auth"]}`), []byte("\xff"))
	f.Add([]byte("null"), []byte("[[[[[[[["))
	f.Add([]byte(""), []byte(`{"t":"auth","id":null}`))

	f.Fuzz(func(t *testing.T, first, second []byte) {
		r := newRig(t)
		// The list knows the seeds' phones, so an assertion gets as far as it can.
		r.acl.list.People[0].Keys[0], r.acl.list.People[1].Keys[0] = mom.aclKey(t), dad.aclKey(t)
		r.g.AuthTimeout, r.g.Linger, r.g.Logf = 20*time.Millisecond, time.Millisecond, nil
		c := newConn()
		// Not the phone these assertions were made for.
		c.fp = "99:99:99"
		c.in <- first
		c.in <- second
		done := make(chan struct{})
		go func() { r.g.Serve(c); close(done) }()
		waitDone(t, done)
		if r.door.count() != 0 || c.authed {
			t.Fatalf("got in without a passkey: %q %q", first, second)
		}
		for _, m := range c.out {
			if m["t"] == "status" || m["status"] != nil || m["ok"] == true {
				t.Fatalf("told a stranger %v", m)
			}
		}
	})
}
