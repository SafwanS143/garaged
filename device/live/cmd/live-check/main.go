// Command live-check tests live video from a laptop, with no phone and no
// Cognito sign-in. It uses a normal AWS profile.
//
//	live-check view [-seconds 20] [-relay] [-out clip.h264]
//	    Connect to the channel as a viewer, like the app does, and report how
//	    long each step took, the frame rate, the bitrate and the network
//	    route (direct or TURN relay). Start the stream first:
//	    ssh garage garagectl live start
//
//	live-check sign
//	    Print what POST /doors/1/live returns to the app (a signed viewer
//	    URL, valid 60 s, and the TURN servers), to test a browser by hand.
//
//	live-check feed -in clip.h264 [-fps 15]
//	    Write an Annex B .h264 file (one slice per frame) to stdout in
//	    garaged's frame format, looping, to drive garaged-live without a
//	    camera: live-check feed -in clip.h264 | garaged-live -profile garaged
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/pion/interceptor"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
	"github.com/pion/webrtc/v4/pkg/media/h264writer"

	"github.com/SafwanS143/garaged/device/live/internal/kvs"
	"github.com/SafwanS143/garaged/device/live/internal/stream"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: live-check view|feed [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "view":
		err = view(os.Args[2:])
	case "feed":
		err = feed(os.Args[2:])
	case "sign":
		err = sign(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "live-check:", err)
		os.Exit(1)
	}
}

func view(args []string) error {
	fs := flag.NewFlagSet("view", flag.ExitOnError)
	profile := fs.String("profile", "garaged", "AWS profile")
	region := fs.String("region", "ca-central-1", "AWS region")
	channel := fs.String("channel", "garage-door-1", "signalling channel")
	seconds := fs.Int("seconds", 20, "how long to watch after the first frame")
	relay := fs.Bool("relay", false, "force the TURN relay (tests the path phones on cellular often take)")
	out := fs.String("out", "", "save the received video to this .h264 file")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*seconds+60)*time.Second)
	defer cancel()
	t0 := time.Now()
	mark := func(what string) { fmt.Printf("%7.0f ms  %s\n", float64(time.Since(t0).Microseconds())/1000, what) }

	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(*region), config.WithSharedConfigProfile(*profile))
	if err != nil {
		return err
	}
	ch, err := kvs.Resolve(ctx, cfg, *channel, kvs.Viewer)
	if err != nil {
		return err
	}
	id := clientID()
	servers, _, err := kvs.ICEServers(ctx, cfg, ch, id)
	if err != nil {
		return err
	}
	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return err
	}
	url, err := kvs.SignedURL(ctx, creds, ch, id, time.Minute, time.Now())
	if err != nil {
		return err
	}
	mark("channel, TURN servers and signed URL ready")
	conn, err := kvs.Dial(ctx, url, kvs.Dial4)
	if err != nil {
		return err
	}
	defer conn.Close()
	mark("signalling connected")

	me := &webrtc.MediaEngine{}
	if err := me.RegisterDefaultCodecs(); err != nil {
		return err
	}
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(me, ir); err != nil {
		return err
	}
	se := webrtc.SettingEngine{}
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeTCP4})
	api := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(ir), webrtc.WithSettingEngine(se))
	pcfg := webrtc.Configuration{}
	for _, s := range servers {
		pcfg.ICEServers = append(pcfg.ICEServers, webrtc.ICEServer{URLs: s.URLs, Username: s.Username, Credential: s.Credential})
	}
	if *relay {
		pcfg.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	pc, err := api.NewPeerConnection(pcfg)
	if err != nil {
		return err
	}
	defer pc.Close()
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		return err
	}

	var writer *h264writer.H264Writer
	if *out != "" {
		writer, err = h264writer.New(*out)
		if err != nil {
			return err
		}
		defer writer.Close()
	}

	var (
		frames, bytes atomic.Int64
		firstFrame    = make(chan struct{})
		firstOnce     sync.Once
		connected     = make(chan struct{})
		connOnce      sync.Once
		failed        = make(chan struct{})
		failOnce      sync.Once
	)
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		mark("video track: " + tr.Codec().MimeType + " " + tr.Codec().SDPFmtpLine)
		for {
			pkt, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			bytes.Add(int64(len(pkt.Payload)))
			if writer != nil {
				_ = writer.WriteRTP(pkt)
			}
			if pkt.Marker {
				frames.Add(1)
				firstOnce.Do(func() { mark("first frame"); close(firstFrame) })
			}
		}
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		switch s {
		case webrtc.PeerConnectionStateConnected:
			connOnce.Do(func() { mark("peer connected"); close(connected) })
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			failOnce.Do(func() { close(failed) })
		}
	})
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			_ = conn.Send("ICE_CANDIDATE", "", c.ToJSON())
		}
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		return err
	}

	answered := make(chan struct{})
	go func() {
		var once sync.Once
		for {
			msg, err := conn.Receive()
			if err != nil {
				return
			}
			switch msg.Type {
			case kvs.SDPAnswer:
				once.Do(func() {
					var a webrtc.SessionDescription
					if json.Unmarshal(msg.Payload, &a) == nil {
						if err := pc.SetRemoteDescription(a); err != nil {
							fmt.Println("bad answer:", err)
						}
						mark("answer from the Pi")
						close(answered)
					}
				})
			case kvs.ICECandidate:
				var c webrtc.ICECandidateInit
				if json.Unmarshal(msg.Payload, &c) == nil {
					_ = pc.AddICECandidate(c)
				}
			case kvs.StatusResponse:
				fmt.Println("signalling error:", msg.Status)
			}
		}
	}()
	// The Pi may still be starting: re-send the offer until it answers, as the app does.
	send := func() { _ = conn.Send("SDP_OFFER", "", offer) } // the same offer each time
	send()
	mark("offer sent")
	retry := time.NewTicker(500 * time.Millisecond) // as the app does
	defer retry.Stop()
	giveUp := time.After(20 * time.Second)
wait:
	for {
		select {
		case <-answered:
			break wait
		case <-retry.C:
			send()
			mark("offer re-sent (no answer yet)")
		case <-giveUp:
			return errors.New("no answer from the Pi in 20 s; is the stream started? (garagectl live start)")
		}
	}
	select {
	case <-connected:
	case <-failed:
		return errors.New("peer connection failed")
	case <-time.After(20 * time.Second):
		return errors.New("peer never connected")
	}
	if pair, err := pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair(); err == nil && pair != nil {
		fmt.Printf("           route: local %s (%s) <-> remote %s\n", pair.Local.Typ, pair.Local.Protocol, pair.Remote.Typ)
	}
	select {
	case <-firstFrame:
	case <-time.After(10 * time.Second):
		return errors.New("connected but no video arrived")
	}
	conn.Close() // like the app: signalling is only needed to connect

	f0, b0, w0 := frames.Load(), bytes.Load(), time.Now()
	for i := 1; i <= *seconds; i++ {
		select {
		case <-failed:
			return errors.New("connection dropped while watching")
		case <-time.After(time.Second):
		}
		if i%5 == 0 || i == *seconds {
			el := time.Since(w0).Seconds()
			fmt.Printf("           %2ds: %.1f fps, %.0f kbit/s\n", i,
				float64(frames.Load()-f0)/el, float64(bytes.Load()-b0)*8/el/1000)
		}
	}
	return nil
}

func sign(args []string) error {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	profile := fs.String("profile", "garaged", "AWS profile")
	region := fs.String("region", "ca-central-1", "AWS region")
	channel := fs.String("channel", "garage-door-1", "signalling channel")
	_ = fs.Parse(args)
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(*region), config.WithSharedConfigProfile(*profile))
	if err != nil {
		return err
	}
	ch, err := kvs.Resolve(ctx, cfg, *channel, kvs.Viewer)
	if err != nil {
		return err
	}
	id := clientID()
	servers, _, err := kvs.ICEServers(ctx, cfg, ch, id)
	if err != nil {
		return err
	}
	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return err
	}
	url, err := kvs.SignedURL(ctx, creds, ch, id, time.Minute, time.Now())
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"id": id, "client_id": id, "signaling_url": url, "ice_servers": servers,
		"renew_every_s": 25, "idle_s": 60, "max_s": 600,
	})
}

func feed(args []string) error {
	fs := flag.NewFlagSet("feed", flag.ExitOnError)
	in := fs.String("in", "", "Annex B .h264 file")
	fps := fs.Int("fps", 15, "frames per second")
	_ = fs.Parse(args)
	if *in == "" {
		return errors.New("-in is required")
	}
	aus, err := readAccessUnits(*in)
	if err != nil {
		return err
	}
	if len(aus) == 0 {
		return errors.New("no frames in the file")
	}
	w := bufio.NewWriter(os.Stdout)
	tick := time.NewTicker(time.Second / time.Duration(*fps))
	defer tick.Stop()
	start := time.Now()
	for i := 0; ; i++ {
		au := aus[i%len(aus)]
		hdr := stream.AppendHeader(nil, len(au), time.Since(start), stream.HasIDR(au))
		if _, err := w.Write(append(hdr, au...)); err != nil {
			return nil // the helper exited
		}
		if err := w.Flush(); err != nil {
			return nil
		}
		<-tick.C
	}
}

// readAccessUnits splits an Annex B file into frames: the non-slice NALs
// (SPS, PPS, SEI, AUD) go with the slice that follows them.
func readAccessUnits(path string) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r, err := h264reader.NewReader(f)
	if err != nil {
		return nil, err
	}
	var aus [][]byte
	var cur []byte
	for {
		nal, err := r.NextNAL()
		if errors.Is(err, io.EOF) {
			return aus, nil
		}
		if err != nil {
			return nil, err
		}
		cur = append(cur, 0, 0, 0, 1)
		cur = append(cur, nal.Data...)
		if t := nal.Data[0] & 0x1f; t == 1 || t == 5 {
			aus = append(aus, cur)
			cur = nil
		}
	}
}

func clientID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "check-" + hex.EncodeToString(b[:])
}
