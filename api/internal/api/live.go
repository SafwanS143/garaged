package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/kinesisvideo"
	kvtypes "github.com/aws/aws-sdk-go-v2/service/kinesisvideo/types"
	"github.com/aws/aws-sdk-go-v2/service/kinesisvideosignaling"
	sigtypes "github.com/aws/aws-sdk-go-v2/service/kinesisvideosignaling/types"
)

// -- POST /doors/{door}/live -------------------------------------------------------
//
// A tap on the camera in the app: {} (or {"renew": false}). The Lambda
// audits it, tells the Pi to start streaming (MQTT <prefix>/live, action
// "start") and returns what the phone needs to join the door's Kinesis Video
// Streams signalling channel as a viewer: a WebSocket URL presigned with the
// Lambda's role (viewer only, this channel only, valid 60 s) and the
// STUN/TURN servers. While live view stays on screen the app sends
// {"renew": true} every RenewEvery; that only keeps the Pi streaming
// (action "renew"): no audit entry, no new URL.
//
// Signed-in people only. Voice keys can't watch: a key on a lost phone
// shouldn't become a camera.

// intentLive marks a live viewing in the audit log.
const intentLive = "live"

// Live-view timing the app follows; the Pi enforces the same numbers.
const (
	LiveRenewEvery = 25 * time.Second
	LiveIdle       = 60 * time.Second  // the Pi stops this long after the last start/renew
	LiveMax        = 600 * time.Second // and this long after the last start (tap)
)

type liveRequest struct {
	Renew bool `json:"renew"`
}

// liveMessage is what the Pi receives on <prefix>/live; docs/iot.md.
type liveMessage struct {
	ID       string  `json:"id"`
	IssuedAt float64 `json:"issued_at"`
	TTL      int     `json:"ttl"`
	Action   string  `json:"action"` // "start" or "renew"
	Source   string  `json:"source"`
}

func (h *Handler) postLive(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) (response, []any) {
	if c.Kind != "person" {
		return errorResponse(403, "forbidden", "live video is only in the app"), nil
	}
	if !c.Allows("status") {
		return errorResponse(403, "forbidden", "you can't see the garage"), nil
	}
	if h.Live == nil {
		return errorResponse(503, "live_off", "live video isn't set up"), nil
	}
	var body liveRequest
	if req.Body != "" {
		raw := []byte(req.Body)
		if req.IsBase64Encoded {
			raw, _ = base64.StdEncoding.DecodeString(req.Body)
		}
		if len(raw) > 1024 || json.Unmarshal(raw, &body) != nil {
			return errorResponse(400, "bad_request", `send {} to start, or {"renew": true}`), nil
		}
	}
	now := h.now()
	id := "l" + h.newID()[1:] // "l-<ms>-<hex>"
	attrs := []any{"live_id", id, "renew", body.Renew}
	msg := liveMessage{ID: id, IssuedAt: unixSeconds(now), TTL: h.Cfg.CommandTTL, Action: "renew", Source: c.Source}

	if body.Renew {
		payload, _ := json.Marshal(msg)
		if err := h.Door.Publish(ctx, h.Cfg.TopicPrefix+"/live", payload); err != nil {
			log.Error("publish failed", "err", err, "live_id", id)
			return errorResponse(502, "publish_failed", "couldn't reach the door's message broker"), attrs
		}
		return jsonResponse(200, map[string]any{"status": "renewed", "renew_every_s": int(LiveRenewEvery.Seconds())}), attrs
	}

	rec := CommandRecord{
		ID: id, Door: h.Cfg.Door, Intent: intentLive, TokenID: c.ID, Actor: c.Name, Owner: c.Owner,
		Source: c.Source, IP: req.RequestContext.HTTP.SourceIP, APIAt: apiTime(req, now),
		Outcome: OutcomeSent, IssuedAt: now,
	}
	if err := h.Store.StartCommand(ctx, rec, nil); err != nil {
		log.Error("audit write failed", "err", err, "live_id", id)
		return errorResponse(502, "store_error", "couldn't record the request; nothing was sent"), attrs
	}

	// Tell the Pi first (its camera and AWS connection take a second or
	// two), and sign the phone's way in at the same time.
	msg.Action = "start"
	payload, _ := json.Marshal(msg)
	var (
		wg              sync.WaitGroup
		pubErr, viewErr error
		viewer          *ViewerInfo
		publishedAt     time.Time
	)
	wg.Go(func() {
		pubErr = h.Door.Publish(ctx, h.Cfg.TopicPrefix+"/live", payload)
		publishedAt = h.now()
	})
	wg.Go(func() { viewer, viewErr = h.Live.Viewer(ctx, id) })
	wg.Wait()

	outcome := OutcomeSent
	if pubErr != nil {
		outcome = OutcomePublishFailed
		log.Error("publish failed", "err", pubErr, "live_id", id)
	}
	if err := h.Store.SetOutcome(ctx, id, outcome, publishedAt); err != nil {
		log.Error("audit update failed", "err", err, "live_id", id)
	}
	if pubErr != nil {
		return errorResponse(502, "publish_failed", "couldn't reach the door's message broker"), attrs
	}
	if viewErr != nil {
		log.Error("live viewer setup failed", "err", viewErr, "live_id", id)
		return errorResponse(502, "live_unavailable", "couldn't set up live video; try again"), attrs
	}
	return jsonResponse(200, map[string]any{
		"id":            id,
		"channel_arn":   viewer.ChannelARN,
		"client_id":     viewer.ClientID,
		"signaling_url": viewer.URL,
		"ice_servers":   viewer.ICEServers,
		"renew_every_s": int(LiveRenewEvery.Seconds()),
		"idle_s":        int(LiveIdle.Seconds()),
		"max_s":         int(LiveMax.Seconds()),
	}), attrs
}

// -- Kinesis Video Streams ------------------------------------------------------

// ICEServer is a STUN or TURN server in the shape RTCPeerConnection takes.
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// ViewerInfo is what a phone needs to join the signalling channel.
type ViewerInfo struct {
	ChannelARN string
	ClientID   string
	URL        string // presigned wss:// URL, valid ViewerURLTTL
	ICEServers []ICEServer
}

// LiveVideo is the door's signalling channel.
type LiveVideo interface {
	// Viewer signs clientID into the channel as a viewer.
	Viewer(ctx context.Context, clientID string) (*ViewerInfo, error)
}

// ViewerURLTTL is how long a viewer URL stays valid. The app connects at once.
const ViewerURLTTL = 60 * time.Second

// KVS is LiveVideo on Kinesis Video Streams.
type KVS struct {
	AWS        aws.Config
	ChannelARN string

	mu       sync.Mutex
	wss      string
	https    string
	resolved time.Time
}

// endpoints are per channel and role, and stable: looked up once per
// container (re-checked hourly) to keep a tap fast.
func (k *KVS) endpoints(ctx context.Context) (string, string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.wss != "" && time.Since(k.resolved) < time.Hour {
		return k.wss, k.https, nil
	}
	out, err := kinesisvideo.NewFromConfig(k.AWS).GetSignalingChannelEndpoint(ctx, &kinesisvideo.GetSignalingChannelEndpointInput{
		ChannelARN: &k.ChannelARN,
		SingleMasterChannelEndpointConfiguration: &kvtypes.SingleMasterChannelEndpointConfiguration{
			Protocols: []kvtypes.ChannelProtocol{kvtypes.ChannelProtocolWss, kvtypes.ChannelProtocolHttps},
			Role:      kvtypes.ChannelRoleViewer,
		},
	})
	if err != nil {
		return "", "", fmt.Errorf("channel endpoints: %w", err)
	}
	var wss, https string
	for _, e := range out.ResourceEndpointList {
		switch e.Protocol {
		case kvtypes.ChannelProtocolWss:
			wss = aws.ToString(e.ResourceEndpoint)
		case kvtypes.ChannelProtocolHttps:
			https = aws.ToString(e.ResourceEndpoint)
		}
	}
	if wss == "" || https == "" {
		return "", "", errors.New("channel endpoints: none returned")
	}
	k.wss, k.https, k.resolved = wss, https, time.Now()
	return wss, https, nil
}

// Warm looks the channel's endpoints up ahead of the first tap (and opens a
// connection to KVS on the way), so a Lambda cold start doesn't add it to a
// viewing. Errors are left for Viewer to report.
func (k *KVS) Warm(ctx context.Context) {
	_, _, _ = k.endpoints(ctx)
}

func (k *KVS) Viewer(ctx context.Context, clientID string) (*ViewerInfo, error) {
	wss, https, err := k.endpoints(ctx)
	if err != nil {
		return nil, err
	}
	var (
		wg      sync.WaitGroup
		servers []ICEServer
		iceErr  error
		signed  string
		signErr error
	)
	wg.Go(func() { servers, iceErr = k.iceServers(ctx, https, clientID) })
	wg.Go(func() {
		creds, err := k.AWS.Credentials.Retrieve(ctx)
		if err != nil {
			signErr = err
			return
		}
		signed, signErr = SignViewerURL(ctx, creds, k.AWS.Region, wss, k.ChannelARN, clientID, ViewerURLTTL, time.Now())
	})
	wg.Wait()
	if signErr != nil {
		return nil, signErr
	}
	if iceErr != nil {
		return nil, iceErr
	}
	return &ViewerInfo{ChannelARN: k.ChannelARN, ClientID: clientID, URL: signed, ICEServers: servers}, nil
}

func (k *KVS) iceServers(ctx context.Context, https, clientID string) ([]ICEServer, error) {
	sig := kinesisvideosignaling.NewFromConfig(k.AWS, func(o *kinesisvideosignaling.Options) {
		o.BaseEndpoint = aws.String(https)
	})
	out, err := sig.GetIceServerConfig(ctx, &kinesisvideosignaling.GetIceServerConfigInput{
		ChannelARN: &k.ChannelARN, ClientId: &clientID, Service: sigtypes.ServiceTurn,
	})
	if err != nil {
		return nil, fmt.Errorf("ICE servers: %w", err)
	}
	servers := []ICEServer{{URLs: []string{"stun:stun.kinesisvideo." + k.AWS.Region + ".amazonaws.com:443"}}}
	for _, s := range out.IceServerList {
		servers = append(servers, ICEServer{URLs: s.Uris, Username: aws.ToString(s.Username), Credential: aws.ToString(s.Password)})
	}
	return servers, nil
}

var emptySHA256 = func() string { h := sha256.Sum256(nil); return hex.EncodeToString(h[:]) }()

// SignViewerURL presigns the channel's WebSocket URL (SigV4, service
// "kinesisvideo") for one viewer, the way Amazon's own SDKs do.
func SignViewerURL(ctx context.Context, creds aws.Credentials, region, wss, channelARN, clientID string, ttl time.Duration, now time.Time) (string, error) {
	u, err := url.Parse(wss)
	if err != nil {
		return "", err
	}
	q := url.Values{}
	q.Set("X-Amz-ChannelARN", channelARN)
	q.Set("X-Amz-ClientId", clientID)
	q.Set("X-Amz-Expires", strconv.Itoa(int(ttl.Seconds())))
	u.Path = "/"
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	signed, _, err := v4.NewSigner().PresignHTTP(ctx, creds, req, emptySHA256, "kinesisvideo", region, now.UTC())
	return signed, err
}
