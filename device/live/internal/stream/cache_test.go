package stream

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/SafwanS143/garaged/device/live/internal/kvs"
)

func TestSameSession(t *testing.T) {
	first := "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=ice-ufrag:abcd\r\na=ice-pwd:x\r\n"
	grown := first + "a=candidate:1 1 udp 2122260223 192.168.12.40 54321 typ host\r\n"
	other := strings.Replace(first, "abcd", "wxyz", 1)
	if !SameSession(first, grown) {
		t.Error("a re-sent offer with more candidates is the same session")
	}
	if SameSession(first, other) {
		t.Error("a new ufrag is a new session")
	}
}

func TestUsableInterface(t *testing.T) {
	for name, want := range map[string]bool{"wlan0": true, "eth0": true, "tailscale0": false, "docker0": false, "lo": false, "veth12ab": false} {
		if UsableInterface(name) != want {
			t.Errorf("%s: want %v", name, want)
		}
	}
}

func TestChannelCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live-channel.json")
	if loadChannel(path, "garage-door-1", "ca-central-1") != nil {
		t.Fatal("empty cache returned a channel")
	}
	ch := &kvs.Channel{Region: "ca-central-1", Name: "garage-door-1", ARN: "arn:x", WSS: "wss://v", HTTPS: "https://r"}
	saveChannel(path, ch)
	if got := loadChannel(path, "garage-door-1", "ca-central-1"); got == nil || *got != *ch {
		t.Fatalf("got %+v", got)
	}
	// Another channel or region: not used.
	if loadChannel(path, "garage-door-2", "ca-central-1") != nil || loadChannel(path, "garage-door-1", "us-east-1") != nil {
		t.Fatal("cache used for the wrong channel")
	}
	if loadChannel("", "garage-door-1", "ca-central-1") != nil {
		t.Fatal("no path should mean no cache")
	}
}
