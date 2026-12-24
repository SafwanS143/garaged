// Package api is the garage door's HTTP API, run as one Lambda behind an API
// Gateway HTTP API:
//
//	POST /doors/{door}/commands       {"intent": "open"}  -> 202, command sent to the Pi
//	GET  /doors/{door}/status                             -> door state from the shadow
//	GET  /doors/{door}/commands/{id}                      -> one command and the Pi's ack
//	POST /doors/{door}/snapshots                          -> 202, the Pi takes a photo
//	GET  /doors/{door}/snapshots/{id}                     -> pending, or a link to the photo
//	POST /doors/{door}/live                               -> join live video (people only)
//	GET  /doors/{door}/events                             -> the activity log
//	GET|PUT /doors/{door}/settings                        -> alert settings (PUT: admins only)
//	GET  /doors/{door}/health/travel                      -> travel times and drift (admins only)
//	POST /doors/{door}/health/travel/baseline             -> refit the baseline (admins only)
//	GET  /push/key, POST /push/subscriptions, ...         -> notifications on this phone
//	GET  /me                                              -> who the caller is
//	PUT|DELETE /me/google-pin                             -> your Google Home PIN
//	POST /google/fulfillment                              -> Google Home (google.go)
//	GET|POST /admin/keys, POST /admin/keys/{id}/{action}     voice keys (admins only)
//	GET|POST /admin/people, POST /admin/people/{id}/{action} people (admins only)
//
// Callers send either a per-device voice key ("gdt_...", for Siri and Galaxy
// shortcuts) or a Cognito access token (the PWA). The handler only talks to
// the outside world through interfaces, so it is tested without AWS.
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

// Token is a stored device token (a voice key). Only the SHA-256 hash of the
// secret is kept.
type Token struct {
	Hash       string
	ID         string // short public id, for listing and revoking
	Name       string // device name, e.g. "Safwan's iPhone"
	Owner      string
	Scope      string
	Revoked    bool // permanent
	Restricted bool // refused until an admin allows it again
	CreatedAt  string
	LastUsedAt string
}

// Allows reports whether the token's scope permits an action.
func (t *Token) Allows(action string) bool {
	return scopes[t.Scope][action]
}

// Person is someone who signs in to the PWA (a Cognito user). The table
// keeps what Cognito doesn't: their display name and whether they may act.
type Person struct {
	Sub       string // Cognito user id
	Name      string // e.g. "Mom"; becomes the command source "app (Mom)"
	Email     string
	Role      string // RoleAdmin or RoleFamily
	Status    string // StatusActive, StatusRestricted or StatusRemoved
	CreatedAt string

	// Google Home (google.go): the PIN hash for opening by voice ("" = none)
	// and the run of wrong PINs.
	GooglePIN string
	PINFails  int
	PINFailAt time.Time

	// Home access (lan.go): this person's LAN passkeys, one per phone.
	LanKeys []LanKey

	Cats CatAlerts // their cat alerts (cats.go)
}

// Roles and statuses.
const (
	RoleAdmin  = "admin"
	RoleFamily = "family"

	StatusActive     = "active"
	StatusRestricted = "restricted"
	StatusRevoked    = "revoked" // voice keys
	StatusRemoved    = "removed" // people
)

// Caller is whoever sent the request: a voice key or a signed-in person.
type Caller struct {
	Kind   string // "key" or "person"
	ID     string // token id, or the person's Cognito sub
	Name   string // device or person name
	Owner  string
	Scope  string // what it may do; people always "operate"
	Admin  bool   // people in garage-admins only; never a key
	Source string // what the Pi records: "voice (Dad's iPhone)" or "app (Mom)"
	hash   string // keys only: for last_used_at
	token  string // people only: their access token, for their own passkeys
	person *Person
}

// Allows reports whether the caller may do an action.
func (c *Caller) Allows(action string) bool {
	return scopes[c.Scope][action]
}

// Event is one entry in the activity log: a door state change reported by
// the Pi, or someone looking at the camera.
type Event struct {
	At     float64 `json:"at"`               // unix seconds
	Kind   string  `json:"kind"`             // "state", "view" (a photo), "live" (live video), "lan" (a tap over home Wi-Fi) or "cat"
	State  string  `json:"state"`            // state events: the new state; lan: the intent
	Source string  `json:"source"`           // "app (Mom)", "voice (Dad's iPhone)", "local"; lan: the person
	Reason string  `json:"reason,omitempty"` // lan: the Pi's answer (pressed, noop, refused...)
	Approx bool    `json:"approx,omitempty"` // lan: the Pi's clock may have been wrong
	Photo  string  `json:"photo,omitempty"`  // cat: the id to ask for its photo with, while there is one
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
	// A press while PARTIAL or FAULT: the Pi's camera check (docs/v2.md).
	// still | moving | unavailable | skipped (the app confirmed).
	MotionCheck   string  `json:"motion_check,omitempty"`
	MotionCheckMS float64 `json:"motion_check_ms,omitempty"`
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

	// LookupPerson returns the person with this Cognito sub, or nil.
	LookupPerson(ctx context.Context, sub string) (*Person, error)
	// ListTokens and ListPeople return every voice key and person.
	ListTokens(ctx context.Context) ([]Token, error)
	ListPeople(ctx context.Context) ([]Person, error)
	// PutToken stores a new voice key; PutPerson a new person.
	PutToken(ctx context.Context, t Token) error
	PutPerson(ctx context.Context, p Person) error
	// SetTokenStatus and SetPersonStatus change a status (see the Status
	// constants). They return ErrNotFound if there's no such key or person.
	SetTokenStatus(ctx context.Context, tokenID, status string, at time.Time) error
	SetPersonStatus(ctx context.Context, sub, status string, at time.Time) error
	// AuditAdmin records an admin action (who, what, on what).
	AuditAdmin(ctx context.Context, rec AdminRecord) error
	// ListEvents returns the door's state changes, camera views and cats, newest
	// first, at most limit of each.
	ListEvents(ctx context.Context, door string, limit int) ([]Event, error)

	// GetSettings returns the door's alert settings (defaults if never set).
	GetSettings(ctx context.Context, door string) (Settings, error)
	// UpdateSettings applies a change and returns the settings before and after.
	UpdateSettings(ctx context.Context, door string, c SettingsChange, by string, at time.Time) (old, cur Settings, err error)
	// PutPushSub saves (or refreshes) one browser's subscription.
	PutPushSub(ctx context.Context, p PushSub) error
	// DeletePushSub removes one; removing one that isn't there is not an error.
	DeletePushSub(ctx context.Context, person, id string) error
	// ListPushSubs returns one person's subscriptions, or everyone's for "".
	ListPushSubs(ctx context.Context, person string) ([]PushSub, error)

	// SetGooglePIN stores a person's Google Home PIN hash ("" removes it) and
	// clears their wrong-PIN count.
	SetGooglePIN(ctx context.Context, sub, encoded string, at time.Time) error
	// SetPINFailures records a run of wrong PINs (0 clears it).
	SetPINFailures(ctx context.Context, sub string, fails int, at time.Time) error

	// Home access (lan.go). AddLanKey returns ErrNotFound for a removed or
	// unknown person and ErrTooMany past max; RemoveLanKey ErrNotFound if
	// the key isn't there.
	AddLanKey(ctx context.Context, sub string, k LanKey, max int) error
	RemoveLanKey(ctx context.Context, sub, id string) error
	// SetCatAlerts changes a person's cat alerts and returns them before and
	// after; ErrNotFound for a removed or unknown person.
	SetCatAlerts(ctx context.Context, sub string, c CatAlertsChange, at time.Time) (old, cur CatAlerts, err error)
	PutLanProbe(ctx context.Context, door string, p LanProbe) error
	GetLanProbe(ctx context.Context, door string) (*LanProbe, error)
	// GetPresence is the Pi's last IoT connect/disconnect event (link.go).
	GetPresence(ctx context.Context, door string) (Presence, error)
	TravelStore // the maintenance trend (travel_api.go)
}

// AdminRecord is one admin action in the audit log.
type AdminRecord struct {
	ID     string
	Actor  string // the admin's name
	Action string // e.g. "key.restrict", "person.add"
	Target string // token id or person sub
	Detail string // e.g. the device or person name
	At     time.Time
}

// ErrNotFound means there's no such key or person.
var ErrNotFound = errors.New("not found")

// ErrExists means a person with that email already exists.
var ErrExists = errors.New("already exists")

// Directory is the Cognito user pool.
type Directory interface {
	// Invite creates a user who gets a temporary password by email, puts
	// them in the group for role, and returns their sub.
	Invite(ctx context.Context, email, name, role string) (string, error)
	// Replace deletes the account with that email and invites them afresh,
	// with a new sub: for a removed person coming back.
	Replace(ctx context.Context, email, name, role string) (string, error)
	// Disable stops the user signing in and signs them out everywhere.
	Disable(ctx context.Context, sub string) error
	// Passkeys counts the signed-in user's passkeys. Cognito only answers the
	// user's own access token (with the aws.cognito.signin.user.admin scope).
	Passkeys(ctx context.Context, accessToken string) (int, error)
}

// TokenVerifier checks a Cognito access token.
type TokenVerifier interface {
	Verify(ctx context.Context, raw string) (*Claims, error)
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
