// Package kvs talks to Kinesis Video Streams WebRTC signalling: it finds a
// channel's endpoints, fetches its ICE (STUN/TURN) servers, signs the
// WebSocket URL and carries SDP offers, answers and ICE candidates over it.
//
// The wire format is the one Amazon's own SDKs use: client messages are
// {"action", "recipientClientId", "messagePayload"}, server messages are
// {"senderClientId", "messageType", "messagePayload"}, and messagePayload is
// base64 of the JSON a browser gives for an RTCSessionDescription
// ({"type","sdp"}) or an RTCIceCandidate ({"candidate","sdpMid",...}).
package kvs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/kinesisvideo"
	kvtypes "github.com/aws/aws-sdk-go-v2/service/kinesisvideo/types"
	"github.com/aws/aws-sdk-go-v2/service/kinesisvideosignaling"
	sigtypes "github.com/aws/aws-sdk-go-v2/service/kinesisvideosignaling/types"
)

// Roles on a signalling channel. One master (the Pi) and up to 10 viewers.
const (
	Master = kvtypes.ChannelRoleMaster
	Viewer = kvtypes.ChannelRoleViewer
)

// Channel is a signalling channel and its endpoints for one role.
type Channel struct {
	Region string
	Name   string
	ARN    string
	WSS    string // wss://v-xxxx.kinesisvideo.<region>.amazonaws.com
	HTTPS  string // https://r-xxxx.kinesisvideo.<region>.amazonaws.com
}

// ICEServer is one STUN or TURN server, in the shape a browser's
// RTCPeerConnection takes (urls / username / credential).
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// Resolve looks the channel up by name and gets its endpoints for role.
func Resolve(ctx context.Context, cfg aws.Config, name string, role kvtypes.ChannelRole) (*Channel, error) {
	kv := kinesisvideo.NewFromConfig(cfg)
	d, err := kv.DescribeSignalingChannel(ctx, &kinesisvideo.DescribeSignalingChannelInput{ChannelName: &name})
	if err != nil {
		return nil, fmt.Errorf("describe channel %s: %w", name, err)
	}
	if d.ChannelInfo == nil || d.ChannelInfo.ChannelARN == nil {
		return nil, fmt.Errorf("channel %s has no ARN", name)
	}
	return ResolveARN(ctx, cfg, *d.ChannelInfo.ChannelARN, name, role)
}

// ResolveARN gets the endpoints of a channel whose ARN is already known.
func ResolveARN(ctx context.Context, cfg aws.Config, arn, name string, role kvtypes.ChannelRole) (*Channel, error) {
	kv := kinesisvideo.NewFromConfig(cfg)
	out, err := kv.GetSignalingChannelEndpoint(ctx, &kinesisvideo.GetSignalingChannelEndpointInput{
		ChannelARN: &arn,
		SingleMasterChannelEndpointConfiguration: &kvtypes.SingleMasterChannelEndpointConfiguration{
			Protocols: []kvtypes.ChannelProtocol{kvtypes.ChannelProtocolWss, kvtypes.ChannelProtocolHttps},
			Role:      role,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("channel endpoints: %w", err)
	}
	ch := &Channel{Region: cfg.Region, Name: name, ARN: arn}
	for _, e := range out.ResourceEndpointList {
		switch e.Protocol {
		case kvtypes.ChannelProtocolWss:
			ch.WSS = aws.ToString(e.ResourceEndpoint)
		case kvtypes.ChannelProtocolHttps:
			ch.HTTPS = aws.ToString(e.ResourceEndpoint)
		}
	}
	if ch.WSS == "" || ch.HTTPS == "" {
		return nil, errors.New("channel endpoints: no WSS or HTTPS endpoint returned")
	}
	return ch, nil
}

// ICEServers returns the channel's TURN servers (credentials valid about 5
// minutes) plus the regional STUN server, and how long the TURN credentials
// last. clientID is the viewer's id, or "" for the master.
func ICEServers(ctx context.Context, cfg aws.Config, ch *Channel, clientID string) ([]ICEServer, time.Duration, error) {
	sig := kinesisvideosignaling.NewFromConfig(cfg, func(o *kinesisvideosignaling.Options) {
		o.BaseEndpoint = aws.String(ch.HTTPS)
	})
	in := &kinesisvideosignaling.GetIceServerConfigInput{ChannelARN: &ch.ARN, Service: sigtypes.ServiceTurn}
	if clientID != "" {
		in.ClientId = &clientID
	}
	out, err := sig.GetIceServerConfig(ctx, in)
	if err != nil {
		return nil, 0, fmt.Errorf("ICE servers: %w", err)
	}
	servers := []ICEServer{{URLs: []string{STUN(ch.Region)}}}
	ttl := 5 * time.Minute
	for _, s := range out.IceServerList {
		servers = append(servers, ICEServer{
			URLs:       s.Uris,
			Username:   aws.ToString(s.Username),
			Credential: aws.ToString(s.Password),
		})
		if s.Ttl != nil && time.Duration(*s.Ttl)*time.Second < ttl {
			ttl = time.Duration(*s.Ttl) * time.Second
		}
	}
	return servers, ttl, nil
}

// STUN is the region's KVS STUN server.
func STUN(region string) string {
	return "stun:stun.kinesisvideo." + region + ".amazonaws.com:443"
}

// emptySHA256 is the payload hash of a GET with no body.
var emptySHA256 = func() string { h := sha256.Sum256(nil); return hex.EncodeToString(h[:]) }()

// SignedURL is the channel's WebSocket URL, presigned with SigV4 (service
// "kinesisvideo") so a client can connect with no AWS credentials of its
// own. clientID is required for a viewer and must be "" for the master.
func SignedURL(ctx context.Context, creds aws.Credentials, ch *Channel, clientID string, expires time.Duration, now time.Time) (string, error) {
	u, err := url.Parse(ch.WSS)
	if err != nil {
		return "", fmt.Errorf("bad WSS endpoint: %w", err)
	}
	q := url.Values{}
	q.Set("X-Amz-ChannelARN", ch.ARN)
	if clientID != "" {
		q.Set("X-Amz-ClientId", clientID)
	}
	q.Set("X-Amz-Expires", strconv.Itoa(int(expires.Seconds())))
	u.Path = "/"
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	signed, _, err := v4.NewSigner().PresignHTTP(ctx, creds, req, emptySHA256, "kinesisvideo", ch.Region, now.UTC())
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	return signed, nil
}
