// garaged-lan lets the app open and close the garage over home Wi-Fi when
// the internet (or AWS) is down. It's a WebRTC Direct responder on one UDP
// port (docs/lan.md): no signalling server, no DNS, no certificate
// authority. A phone proves who it is with a LAN passkey, bound to this one
// DTLS session; then its taps go to garaged's LAN socket, where every door
// rule applies as for the cloud path.
//
// It runs as its own user with no GPIO, no camera and no cloud credentials,
// and systemd lets it reach only private addresses (garaged-lan.service).
//
//	garaged-lan -port 4443 -state /var/lib/garaged-lan \
//	    -acl /var/lib/garaged/lan/acl.json -socket /run/garaged/lan.sock
//	garaged-lan -print-fingerprint -state DIR
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/SafwanS143/garaged/device/lan/internal/acl"
	"github.com/SafwanS143/garaged/device/lan/internal/direct"
	"github.com/SafwanS143/garaged/device/lan/internal/garaged"
	"github.com/SafwanS143/garaged/device/lan/internal/gate"
)

// Version is reported in identity.json.
const Version = "0.9.0"

func main() {
	port := flag.Int("port", 4443, "UDP port")
	listen := flag.String("listen", "", "IPv4 address to listen on (default all)")
	state := flag.String("state", "/var/lib/garaged-lan", "folder for the DTLS identity")
	aclPath := flag.String("acl", "/var/lib/garaged/lan/acl.json", "the allow-list garaged saves")
	sock := flag.String("socket", "/run/garaged/lan.sock", "garaged's LAN socket")
	anySource := flag.Bool("any-source", false, "accept phones from any address (tests only; default: private addresses on the Pi's own subnets)")
	printFP := flag.Bool("print-fingerprint", false, "make the identity if needed, print its fingerprint, and exit")
	trace := flag.Bool("trace", false, "log every packet")
	flag.Parse()
	log.SetFlags(0) // the journal adds timestamps

	if err := os.MkdirAll(*state, 0o755); err != nil { // systemd makes it on the Pi
		log.Fatalf("garaged-lan: %v", err)
	}
	id, err := direct.LoadOrCreateIdentity(filepath.Join(*state, "identity.pem"))
	if err != nil {
		log.Fatalf("garaged-lan: identity: %v", err)
	}
	if *printFP {
		fmt.Println(id.Fingerprint)
		return
	}
	// The public half, for garaged to put in the shadow: that's how the app
	// learns where to connect and which certificate to expect.
	if err := writePublic(filepath.Join(*state, "identity.json"), id.Fingerprint, *port); err != nil {
		log.Fatalf("garaged-lan: %v", err)
	}

	g := &gate.Gate{
		PiFingerprint: id.Fingerprint,
		ACL:           &acl.File{Path: *aclPath},
		Door:          &garaged.Client{Path: *sock},
		Limits:        &gate.Limiter{},
		Logf:          log.Printf,
	}
	allow := homeSubnet
	if *anySource {
		allow = nil
	}
	srv, err := direct.Listen(direct.Config{
		IP:          net.ParseIP(*listen),
		Port:        *port,
		Identity:    id,
		AllowSource: allow,
		OpenTimeout: 5 * time.Second,
		OnSession: func(s *direct.Session) {
			log.Printf("lan: [%s] channel open in %d ms", s.Label(), s.Opened.Sub(s.Started).Milliseconds())
			g.Serve(s)
		},
		Logf:  log.Printf,
		Trace: *trace,
	})
	if err != nil {
		log.Fatalf("garaged-lan: %v", err)
	}
	log.Printf("garaged-lan %s on udp/%d, fingerprint %s", Version, *port, id.Fingerprint)
	notify("READY=1")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Printf("garaged-lan: stopping")
	_ = srv.Close()
}

// homeSubnet admits a phone only from a private IPv4 address on one of the
// Pi's own subnets. The firewall and systemd's IPAddressAllow say the same;
// this is the third lock on that door.
func homeSubnet(a netip.Addr) bool {
	if !a.Is4() || !a.IsPrivate() {
		return a.IsLoopback()
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, x := range addrs {
		n, ok := x.(*net.IPNet)
		if !ok {
			continue
		}
		p, err := netip.ParsePrefix(n.String())
		if err == nil && p.Addr().Is4() && p.Masked().Contains(a) {
			return true
		}
	}
	return false
}

func writePublic(path, fp string, port int) error {
	b, _ := json.Marshal(map[string]any{"fingerprint": fp, "port": port, "version": Version})
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// notify tells systemd (Type=notify) that we're listening.
func notify(state string) {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return
	}
	if addr[0] == '@' {
		addr = "\x00" + addr[1:]
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		return
	}
	defer c.Close()
	_, _ = c.Write([]byte(state))
}
