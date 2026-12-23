package stream

// The master end to end, without AWS: a stand-in for Kinesis Video Streams (the
// lookup API and the signalling WebSocket) and a real WebRTC viewer on this
// machine. What a phone goes through: offer, answer, candidates, video.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"

	"github.com/SafwanS143/garaged/device/live/internal/kvs"
)

const wait = 15 * time.Second

// fakeKVS is the service: whoever connects with X-Amz-ClientId is a viewer,
// anyone else the master. It passes messages between them.
type fakeKVS struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	master  *websocket.Conn
	viewers map[string]*websocket.Conn
	masters int // connections so far
	lookups int
}

func newFakeKVS(t *testing.T) *fakeKVS {
	f := &fakeKVS{t: t, viewers: map[string]*websocket.Conn{}}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeKVS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if websocket.IsWebSocketUpgrade(r) {
		f.signalling(w, r)
		return
	}
	reply := map[string]any{}
	switch strings.ToLower(r.URL.Path) {
	case "/describesignalingchannel":
		f.mu.Lock()
		f.lookups++
		f.mu.Unlock()
		reply["ChannelInfo"] = map[string]any{"ChannelARN": "arn:aws:kinesisvideo:test-1:1:channel/garage/1", "ChannelName": "garage"}
	case "/getsignalingchannelendpoint":
		reply["ResourceEndpointList"] = []map[string]string{
			{"Protocol": "WSS", "ResourceEndpoint": "ws" + strings.TrimPrefix(f.srv.URL, "http")},
			{"Protocol": "HTTPS", "ResourceEndpoint": f.srv.URL},
		}
	case "/v1/get-ice-server-config":
		reply["IceServerList"] = []any{}
	default:
		f.t.Errorf("unexpected request %s", r.URL.Path)
	}
	_ = json.NewEncoder(w).Encode(reply)
}

func (f *fakeKVS) signalling(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("X-Amz-Signature") == "" {
		http.Error(w, "unsigned", 403)
		return
	}
	ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	id := q.Get("X-Amz-ClientId")
	f.mu.Lock()
	if id == "" {
		f.master = ws
		f.masters++
	} else {
		f.viewers[id] = ws
	}
	f.mu.Unlock()
	for {
		var m struct{ Action, RecipientClientID, MessagePayload string }
		if ws.ReadJSON(&m) != nil {
			return
		}
		f.mu.Lock()
		to := f.master
		if id == "" {
			to = f.viewers[m.RecipientClientID]
		}
		if to != nil {
			_ = to.WriteJSON(map[string]string{"messageType": m.Action, "messagePayload": m.MessagePayload, "senderClientId": id})
		}
		f.mu.Unlock()
	}
}

// tell sends the master a message from the service itself.
func (f *fakeKVS) tell(kind string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = f.master.WriteJSON(map[string]string{"messageType": kind})
}

func (f *fakeKVS) masterConnections() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.masters
}

type event struct {
	name  string
	count int
}

// refusals turns the master's log line about one viewer too many into an
// event: nothing else tells a test that the offer was read and refused.
type refusals chan event

func (r refusals) Write(line []byte) (int, error) {
	if strings.Contains(string(line), "too many viewers") {
		r <- event{name: "refused"}
	}
	return len(line), nil
}

// startMaster runs a Master against f until the test ends.
func startMaster(t *testing.T, f *fakeKVS, cache string) (*Master, chan event) {
	t.Helper()
	events := make(chan event, 200)
	m := &Master{
		AWS: aws.Config{Region: "test-1", BaseEndpoint: &f.srv.URL, RetryMaxAttempts: 1,
			Credentials: credentials.NewStaticCredentialsProvider("id", "secret", "")},
		Channel: "garage", Cache: cache,
		Log: slog.New(slog.NewTextHandler(refusals(events), nil)),
		Event: func(name string, fields map[string]any) {
			n, _ := fields["count"].(int32)
			events <- event{name, int(n)}
		},
	}
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = m.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(wait):
			t.Error("Run didn't stop")
		}
	})
	expect(t, events, event{name: "ready"})
	return m, events
}

func expect(t *testing.T, events chan event, want event) {
	t.Helper()
	timeout := time.After(wait)
	for {
		select {
		case e := <-events:
			if e == want {
				return
			}
		case <-timeout:
			t.Fatalf("no event %+v", want)
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(wait); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

type phone struct {
	pc      *webrtc.PeerConnection
	ws      *websocket.Conn
	mu      sync.Mutex
	offer   []byte
	answers int
	video   chan []byte // RTP payloads
}

// newPhone joins as a viewer and offers to receive video, as web/src/live.ts does.
func newPhone(t *testing.T, f *fakeKVS, id string) *phone {
	t.Helper()
	url := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/?X-Amz-Signature=x&X-Amz-ClientId=" + id
	ws, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	p := &phone{pc: pc, ws: ws, video: make(chan []byte, 100)}
	t.Cleanup(func() { _ = pc.Close(); _ = ws.Close() })
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			p.send("ICE_CANDIDATE", c.ToJSON())
		}
	})
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			pkt, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			select {
			case p.video <- pkt.Payload:
			default:
			}
		}
	})
	go func() {
		var early []webrtc.ICECandidateInit
		for {
			var in struct{ MessageType, MessagePayload string }
			if ws.ReadJSON(&in) != nil {
				return
			}
			raw, _ := base64.StdEncoding.DecodeString(in.MessagePayload)
			switch in.MessageType {
			case kvs.SDPAnswer:
				p.mu.Lock()
				p.answers++
				first := p.answers == 1
				p.mu.Unlock()
				var a webrtc.SessionDescription
				_ = json.Unmarshal(raw, &a)
				if first {
					if err := pc.SetRemoteDescription(a); err != nil {
						t.Errorf("answer: %v", err)
					}
					for _, c := range early {
						_ = pc.AddICECandidate(c)
					}
				}
			case kvs.ICECandidate:
				var c webrtc.ICECandidateInit
				_ = json.Unmarshal(raw, &c)
				if pc.RemoteDescription() == nil {
					early = append(early, c)
				} else {
					_ = pc.AddICECandidate(c)
				}
			}
		}
	}()
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	p.offer, _ = json.Marshal(offer)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *phone) send(action string, payload any) {
	b, _ := kvs.EncodeMessage(action, "", payload)
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.ws.WriteMessage(websocket.TextMessage, b)
}

func (p *phone) sendOffer() { p.send(kvs.SDPOffer, json.RawMessage(p.offer)) }

func (p *phone) answered() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.answers
}

var (
	idr   = []byte("\x00\x00\x00\x01\x65key-frame")
	delta = []byte("\x00\x00\x00\x01\x41delta")
)

func TestAPhoneWatches(t *testing.T) {
	f := newFakeKVS(t)
	m, events := startMaster(t, f, "")
	p := newPhone(t, f, "l-1")
	p.sendOffer()
	p.sendOffer() // the app re-sends every 0.5 s until it's answered
	expect(t, events, event{"peers", 1})
	expect(t, events, event{name: "keyframe"}) // so the picture starts at once

	// Its first picture must be a whole one: nothing before a keyframe.
	m.WriteFrame(Frame{Data: delta}, time.Second/15)
	eventually(t, "a keyframe arrives", func() bool {
		m.WriteFrame(Frame{Data: idr, Key: true}, time.Second/15)
		select {
		case got := <-p.video:
			if !strings.Contains(string(got), "key-frame") {
				t.Fatalf("the first picture is %q", got)
			}
			return true
		case <-time.After(50 * time.Millisecond):
			return false
		}
	})
	if n := p.answered(); n != 1 {
		t.Errorf("the re-sent offer was answered too (%d answers): ICE fails on the phone", n)
	}

	_ = p.pc.Close()
	expect(t, events, event{"peers", 0}) // garaged stops the camera on this
}

func TestAtMostMaxViewers(t *testing.T) {
	f := newFakeKVS(t)
	_, events := startMaster(t, f, "")
	phones := make([]*phone, MaxViewers+1)
	for i := range phones {
		phones[i] = newPhone(t, f, string(rune('a'+i)))
	}
	for i, p := range phones[:MaxViewers] {
		p.sendOffer()
		expect(t, events, event{"peers", i + 1})
	}
	last := phones[MaxViewers]
	last.sendOffer()
	expect(t, events, event{name: "refused"}) // before a place is freed
	_ = phones[0].pc.Close()
	expect(t, events, event{"peers", MaxViewers - 1})
	if last.answered() != 0 {
		t.Error("one viewer too many was let in")
	}
	last.sendOffer() // a place is free now
	expect(t, events, event{"peers", MaxViewers})
}

func TestReconnectsWhenAskedAndKeepsItsViewers(t *testing.T) {
	f := newFakeKVS(t)
	_, events := startMaster(t, f, "")
	p := newPhone(t, f, "l-1")
	p.sendOffer()
	expect(t, events, event{"peers", 1})
	f.tell(kvs.GoAway)
	eventually(t, "a second connection", func() bool { return f.masterConnections() == 2 })
	late := newPhone(t, f, "l-2")
	eventually(t, "the late phone is answered", func() bool {
		late.sendOffer()
		time.Sleep(100 * time.Millisecond)
		return late.answered() > 0
	})
	expect(t, events, event{"peers", 2}) // the first phone never noticed
}

func TestJunkFromTheChannelIsIgnored(t *testing.T) {
	f := newFakeKVS(t)
	_, events := startMaster(t, f, "")
	bad := newPhone(t, f, "l-bad")
	bad.send(kvs.SDPOffer, "not an offer")
	bad.send(kvs.SDPOffer, webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: "v=junk"})
	bad.send(kvs.ICECandidate, map[string]string{"candidate": "junk"})
	bad.send("SOMETHING_NEW", nil)
	good := newPhone(t, f, "l-good")
	good.sendOffer()
	expect(t, events, event{"peers", 1})
}

func TestAStaleChannelCacheIsLookedUpAgain(t *testing.T) {
	// The channel was deleted and made again: the cached address is dead.
	f := newFakeKVS(t)
	cache := t.TempDir() + "/live-channel.json"
	saveChannel(cache, &kvs.Channel{Region: "test-1", Name: "garage", ARN: "arn:old", WSS: "ws://127.0.0.1:1", HTTPS: "http://127.0.0.1:1"})
	startMaster(t, f, cache)
	if ch := loadChannel(cache, "garage", "test-1"); ch == nil || ch.ARN == "arn:old" {
		t.Errorf("cache still has %+v", ch)
	}
}
