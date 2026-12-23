package garaged

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// answer serves one reply (or nothing, for "") to every connection.
func answer(t *testing.T, reply string) (*Client, *string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "g") // t.TempDir's path can be too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "s")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close(); os.RemoveAll(dir) })
	got := new(string)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			*got, _ = bufio.NewReader(c).ReadString('\n')
			if reply != "hang" {
				_, _ = c.Write([]byte(reply))
				c.Close()
			}
		}
	}()
	return &Client{Path: path, Timeout: 300 * time.Millisecond}, got
}

func TestCommandAnswers(t *testing.T) {
	cmd := Command{ID: "h-12345678", Intent: "open", Person: "sub-mom", Key: "a2V5"}
	c, got := answer(t, `{"ok":false,"code":"moving","message":"m","state":"PARTIAL"}`+"\n")
	r, err := c.Command(context.Background(), cmd)
	if err != nil || r.OK || r.Code != "moving" || r.State != "PARTIAL" {
		t.Errorf("a door refusal is a result: %+v, %v", r, err)
	}
	if strings.Contains(*got, "confirm_motion") || !strings.Contains(*got, `"op":"command"`) {
		t.Errorf("sent %s", *got)
	}
	cmd.ConfirmMotion = true
	if _, _ = c.Command(context.Background(), cmd); !strings.Contains(*got, `"confirm_motion":true`) {
		t.Errorf("sent %s", *got)
	}
	for _, code := range []string{"error", "forbidden", "stale", "unknown_person"} {
		c, _ := answer(t, `{"ok":false,"code":"`+code+`","message":"no"}`+"\n")
		var refused *ErrRefused
		if _, err := c.Command(context.Background(), cmd); !errors.As(err, &refused) || refused.Code != code {
			t.Errorf("%s: %v", code, err)
		}
	}
}

// Whatever goes wrong, it's an error: never a result that reads as pressed.
func TestBadAnswersAreErrors(t *testing.T) {
	for name, reply := range map[string]string{
		"nothing": "", "cut off": `{"ok":true,"code":"pre`, "junk": "hello\n", "no ok": `{"code":"pressed"}` + "\n", "silence": "hang",
	} {
		c, _ := answer(t, reply)
		if r, err := c.Command(context.Background(), Command{ID: "h-12345678", Intent: "open"}); err == nil {
			t.Errorf("%s: got %+v", name, r)
		}
	}
	if _, err := (&Client{Path: filepath.Join(t.TempDir(), "none")}).Status(context.Background()); err == nil {
		t.Error("no socket: no error")
	}
}

// The other end for real: garaged's Python LAN socket on a simulated door.
func TestAgainstGaraged(t *testing.T) {
	python := os.Getenv("GARAGED_PYTHON")
	if runtime.GOOS == "windows" || python == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("CI must run this: set GARAGED_PYTHON")
		}
		t.Skip("needs Linux and GARAGED_PYTHON (a Python with device/ installed)")
	}
	dir, err := os.MkdirTemp("", "g")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "lan.sock")
	cmd := exec.Command(python, "../../../tests/lan_socket.py", path)
	cmd.Stderr = os.Stderr
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); _ = cmd.Wait() }()
	if line, _ := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
		t.Fatalf("garaged said %q", line)
	}

	c, ctx := &Client{Path: path}, context.Background()
	s, err := c.Status(ctx)
	if err != nil || s.State != "CLOSED" || !s.ACL.Present || !s.ACL.Fresh || s.ACL.MaxAgeS != 7*86400 || s.StateSince == 0 {
		t.Fatalf("status %+v, %v", s, err)
	}
	open := Command{ID: "h-12345678", Intent: "open", Person: "sub-mom", Key: "a2V5"}
	r, err := c.Command(ctx, open)
	if err != nil || !r.OK || r.Code != "pressed" || r.State != "OPENING" {
		t.Fatalf("open %+v, %v", r, err)
	}
	stranger := open
	stranger.ID, stranger.Person = "h-23456789", "sub-x"
	for name, cmd := range map[string]Command{"error": open, "forbidden": stranger} { // open: a replay
		var refused *ErrRefused
		if _, err := c.Command(ctx, cmd); !errors.As(err, &refused) || refused.Code != name {
			t.Errorf("want %s, got %v", name, err)
		}
	}
	if s, _ := c.Status(ctx); s.State != "OPENING" || s.Source != "app (Mom, at home)" {
		t.Errorf("after: %+v", s)
	}
}
