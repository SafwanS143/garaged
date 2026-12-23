// Package garaged talks to the door daemon over its LAN socket
// (/run/garaged/lan.sock), which accepts only `status` and `command`.
// garaged applies every door rule itself: the cooldown, never pressing while
// the door moves, the reversal pause, the motion check. It also checks the
// person against its own copy of the allow-list and that the list is fresh.
package garaged

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"
)

// Status is the door, as the LAN socket reports it.
type Status struct {
	State       string  `json:"state"`
	StateSince  float64 `json:"state_since"`
	Source      string  `json:"source"`
	Reason      string  `json:"reason"`
	ClosePaused bool    `json:"close_paused"`
	Cloud       bool    `json:"cloud"` // garaged's MQTT link is up
	ACL         struct {
		Fresh   bool    `json:"fresh"`
		AgeS    float64 `json:"age_s"`
		MaxAgeS float64 `json:"max_age_s"`
		Present bool    `json:"present"`
	} `json:"acl"`
}

// Command is one tap from a phone on the LAN.
type Command struct {
	ID            string `json:"id"`
	Intent        string `json:"intent"`
	Person        string `json:"person"` // sub
	Key           string `json:"key"`    // credential id
	ConfirmMotion bool   `json:"confirm_motion,omitempty"`
}

// Result is garaged's answer to a command (the same codes as a cloud ack).
type Result struct {
	OK      bool    `json:"ok"`
	Code    string  `json:"code"`
	Message string  `json:"message"`
	State   string  `json:"state"`
	RelayMS float64 `json:"relay_ms,omitempty"` // from garaged receiving it to the relay closing
}

// Client is a LAN-socket client. Each call is one connection.
type Client struct {
	Path    string
	Timeout time.Duration // default 15 s: a press holds the relay 0.4 s, a motion check ~0.5 s
}

// Status asks for the door's state.
func (c *Client) Status(ctx context.Context) (Status, error) {
	var s Status
	err := c.call(ctx, map[string]any{"op": "status"}, &s)
	return s, err
}

// Command sends a tap.
func (c *Client) Command(ctx context.Context, cmd Command) (Result, error) {
	var r Result
	req := map[string]any{"op": "command", "id": cmd.ID, "intent": cmd.Intent, "person": cmd.Person, "key": cmd.Key}
	if cmd.ConfirmMotion {
		req["confirm_motion"] = true
	}
	err := c.call(ctx, req, &r)
	return r, err
}

// ErrRefused is garaged saying no to the request itself (not to the door
// command, which comes back as a Result with ok false).
type ErrRefused struct{ Code, Message string }

func (e *ErrRefused) Error() string { return "garaged: " + e.Code + ": " + e.Message }

func (c *Client) call(ctx context.Context, req any, out any) error {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.Path)
	if err != nil {
		return err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	b, _ := json.Marshal(req)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return err
	}
	line, err := bufio.NewReaderSize(conn, 8192).ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("garaged: no answer: %w", err)
	}
	var head struct {
		OK      *bool  `json:"ok"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(line, &head); err != nil {
		return fmt.Errorf("garaged: bad answer: %w", err)
	}
	if head.Code == "error" || head.Code == "forbidden" || head.Code == "stale" || head.Code == "unknown_person" {
		return &ErrRefused{head.Code, head.Message}
	}
	if head.OK == nil {
		return errors.New("garaged: answer without ok")
	}
	return json.Unmarshal(line, out)
}
