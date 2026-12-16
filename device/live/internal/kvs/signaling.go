package kvs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Message types the signalling service sends.
const (
	SDPOffer           = "SDP_OFFER"
	SDPAnswer          = "SDP_ANSWER"
	ICECandidate       = "ICE_CANDIDATE"
	GoAway             = "GO_AWAY"              // reconnect within a minute
	ReconnectICEServer = "RECONNECT_ICE_SERVER" // TURN server going away
	StatusResponse     = "STATUS_RESPONSE"      // an error about a message we sent
)

// Message is one message from the signalling service.
type Message struct {
	Type     string // SDPOffer, SDPAnswer, ICECandidate, GoAway, ...
	SenderID string // the viewer's client id (empty when the master sent it)
	Payload  []byte // decoded JSON: a session description or an ICE candidate
	Status   string // STATUS_RESPONSE: what went wrong
}

type outgoing struct {
	Action      string `json:"action"`
	RecipientID string `json:"recipientClientId,omitempty"`
	Payload     string `json:"messagePayload"`
}

type incoming struct {
	SenderID string          `json:"senderClientId"`
	Type     string          `json:"messageType"`
	Payload  string          `json:"messagePayload"`
	Status   json.RawMessage `json:"statusResponse"`
}

// EncodeMessage builds a client message: payload is JSON-marshalled, then
// base64-encoded. recipient is a viewer's client id when the master sends,
// and "" when a viewer sends (it can only talk to the master).
func EncodeMessage(action, recipient string, payload any) ([]byte, error) {
	j, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(outgoing{Action: action, RecipientID: recipient, Payload: base64.StdEncoding.EncodeToString(j)})
}

// DecodeMessage parses a server message. ok is false for an empty frame
// (the service sends those) or anything that isn't a message.
func DecodeMessage(raw []byte) (Message, bool) {
	if len(raw) == 0 {
		return Message{}, false
	}
	var in incoming
	if err := json.Unmarshal(raw, &in); err != nil || in.Type == "" {
		return Message{}, false
	}
	m := Message{Type: in.Type, SenderID: in.SenderID}
	if in.Payload != "" {
		p, err := base64.StdEncoding.DecodeString(in.Payload)
		if err != nil {
			return Message{}, false
		}
		m.Payload = p
	}
	if len(in.Status) > 0 && string(in.Status) != "null" {
		m.Status = string(in.Status)
	}
	return m, true
}

// Conn is a WebSocket connection to the signalling channel.
type Conn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex
	done    chan struct{}
	once    sync.Once
}

// Dial connects to a presigned signalling URL. dial is the TCP dialer to use
// (IPv4 only on the Pi; see Dial4).
func Dial(ctx context.Context, signedURL string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (*Conn, error) {
	d := websocket.Dialer{
		NetDialContext:   dial,
		HandshakeTimeout: 10 * time.Second,
		Proxy:            http.ProxyFromEnvironment,
	}
	ws, resp, err := d.DialContext(ctx, signedURL, nil)
	if err != nil {
		if resp != nil {
			// 403: bad signature, expired URL or no permission on the channel.
			return nil, fmt.Errorf("signalling connect: %s", resp.Status)
		}
		return nil, fmt.Errorf("signalling connect: %w", err)
	}
	c := &Conn{ws: ws, done: make(chan struct{})}
	go c.keepAlive()
	return c, nil
}

// keepAlive pings every 30 s; the service drops a connection that is idle
// for 10 minutes.
func (c *Conn) keepAlive() {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			c.writeMu.Lock()
			err := c.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
			c.writeMu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

// Send sends one message (see EncodeMessage).
func (c *Conn) Send(action, recipient string, payload any) error {
	b, err := EncodeMessage(action, recipient, payload)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return c.ws.WriteMessage(websocket.TextMessage, b)
}

// Receive blocks for the next message. It returns an error once the
// connection is closed.
func (c *Conn) Receive() (Message, error) {
	for {
		_, raw, err := c.ws.ReadMessage()
		if err != nil {
			return Message{}, err
		}
		if m, ok := DecodeMessage(raw); ok {
			return m, nil
		}
	}
}

// Close closes the connection.
func (c *Conn) Close() error {
	var err error
	c.once.Do(func() {
		close(c.done)
		c.writeMu.Lock()
		_ = c.ws.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		c.writeMu.Unlock()
		err = c.ws.Close()
	})
	return err
}

// Dial4 dials TCP over IPv4 only. The Pi has no IPv6 route, and the house
// router never answers AAAA queries for some AWS names, so a dual-stack
// lookup can stall for 20 s (see cloud._connect_ipv4 in the daemon).
func Dial4(ctx context.Context, _, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return d.DialContext(ctx, "tcp4", addr)
}
