// Package api is the garage door's HTTP API, run as one Lambda behind an API
// Gateway HTTP API:
//
//	POST /doors/{door}/commands       {"intent": "open"}  -> 202, command sent to the Pi
//	GET  /doors/{door}/status                             -> door state from the shadow
//	GET  /doors/{door}/commands/{id}                      -> one command and the Pi's ack
//	POST /doors/{door}/snapshots                          -> 202, the Pi takes a photo
//	GET  /doors/{door}/snapshots/{id}                     -> pending, or a link to the photo
//
// Callers authenticate with a per-device bearer token (Cognito JWTs come
// later). The handler only talks to the outside world through the Store and
// DoorLink interfaces, so it is tested without AWS.
package api

import (
	"context"
	"errors"
	"time"
)

// Intents the Pi understands. "status" is not an intent: it's the permission
// to read status, used in token scopes.
var intents = map[string]bool{"open": true, "close": true, "stop": true, "press": true}

// What each token scope may do. An unknown scope may do nothing.
var scopes = map[string]map[string]bool{
	"operate":    {"open": true, "close": true, "stop": true, "press": true, "status": true},
	"close-only": {"close": true, "stop": true, "status": true},
}

// Token is a stored device token. Only the SHA-256 hash of the secret is kept.
type Token struct {
	Hash    string
	ID      string // short public id, for listing and revoking
	Name    string // device name, e.g. "Safwan's iPhone"
	Owner   string
	Scope   string
	Revoked bool
}

// Allows reports whether the token's scope permits an action.
func (t *Token) Allows(action string) bool {
	return scopes[t.Scope][action]
}

// Audit outcomes of a command.
const (
	OutcomeSent          = "sent"           // published to the Pi
	OutcomePublishFailed = "publish_failed" // audited, but IoT Core refused it
	OutcomeRateLimited   = "rate_limited"
	OutcomeForbidden     = "forbidden" // the token's scope doesn't allow the intent
)

// CommandRecord is one command in the audit log.
type CommandRecord struct {
	ID          string
	Door        string
	Intent      string
	Outcome     string
	TokenID     string
	Actor       string // who, e.g. "Safwan's iPhone"
	Owner       string
	Source      string // what the Pi records as having moved the door
	IP          string
	APIAt       time.Time // when API Gateway received the request
	IssuedAt    time.Time // issued_at in the command message
	PublishedAt time.Time // when IoT Core accepted the publish
	Detail      string    // why it was refused, if it was
}

// Ack is the Pi's reply to a command, written to the audit table by an IoT rule.
type Ack struct {
	OK         bool    `json:"ok"`
	Code       string  `json:"code"`
	Message    string  `json:"message"`
	State      string  `json:"state"`
	ReceivedAt float64 `json:"received_at"`
	DoneAt     float64 `json:"done_at"`
	// Snapshot acks only.
	Bytes     int64 `json:"bytes,omitempty"`
	CaptureMS int64 `json:"capture_ms,omitempty"`
	UploadMS  int64 `json:"upload_ms,omitempty"`
}

// Limit is the rate limit to apply when a command is recorded.
type Limit struct {
	Door      string
	Now       time.Time
	Cooldown  time.Duration // at most one command per Cooldown
	HourlyMax int           // and at most this many per clock hour
}

// LimitError means the command was not recorded because a limit was hit.
type LimitError struct {
	Rule       string // "cooldown" or "hourly"
	RetryAfter time.Duration
}

func (e *LimitError) Error() string { return "rate limited (" + e.Rule + ")" }

// ErrNoShadow means the door has never reported its state.
var ErrNoShadow = errors.New("no shadow")

// Store is DynamoDB: tokens, the audit log and the rate-limit counters.
type Store interface {
	// LookupToken returns the token with this hash, or nil if there is none.
	LookupToken(ctx context.Context, hash string) (*Token, error)
	// TouchToken records that the token was just used.
	TouchToken(ctx context.Context, hash string, at time.Time) error
	// StartCommand writes rec to the audit log. With a limit, it first takes a
	// rate-limit slot, atomically with the write; if the limit is hit nothing
	// is written and the error is a *LimitError.
	StartCommand(ctx context.Context, rec CommandRecord, limit *Limit) error
	// SetOutcome updates a command's outcome after the publish.
	SetOutcome(ctx context.Context, id, outcome string, publishedAt time.Time) error
	// GetCommand returns a command and its ack (nil until the Pi replies), or
	// a nil record if there's no such command.
	GetCommand(ctx context.Context, id string) (*CommandRecord, *Ack, error)
}

// DoorLink is AWS IoT Core.
type DoorLink interface {
	// Publish sends a command message (QoS 1).
	Publish(ctx context.Context, topic string, payload []byte) error
	// Shadow returns the thing's shadow document, or ErrNoShadow.
	Shadow(ctx context.Context) ([]byte, error)
}

// Photos is the private S3 bucket the Pi uploads snapshots to. Both methods
// only sign a URL locally; neither makes a network call.
type Photos interface {
	// UploadURL is a presigned PUT for key (Content-Type image/jpeg) that the
	// Pi uses once. It carries the Lambda's own credentials, so it must not
	// outlive the request by much.
	UploadURL(ctx context.Context, key string, ttl time.Duration) (string, error)
	// ViewURL is a presigned GET for key.
	ViewURL(ctx context.Context, key string, ttl time.Duration) (string, error)
}
