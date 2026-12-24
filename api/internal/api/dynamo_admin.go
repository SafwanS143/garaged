package api

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// People, voice-key admin and the activity log, on the same Dynamo store.

func b(v bool) av { return &types.AttributeValueMemberBOOL{Value: v} }

func iso(t time.Time) av { return s(t.UTC().Format(time.RFC3339)) }

func (d *Dynamo) LookupPerson(ctx context.Context, sub string) (*Person, error) {
	out, err := d.Client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &d.PeopleTable,
		Key:            map[string]av{"sub": s(sub)},
		ConsistentRead: aws.Bool(true), // a restrict takes effect at once
	})
	if err != nil || out.Item == nil {
		return nil, err
	}
	p := personFrom(out.Item)
	return &p, nil
}

func personFrom(it map[string]av) Person {
	return Person{
		Sub:       str(it, "sub"),
		Name:      str(it, "name"),
		Email:     str(it, "email"),
		Role:      str(it, "role"),
		Status:    str(it, "status"),
		CreatedAt: str(it, "created_at"),
		GooglePIN: str(it, "google_pin"),
		PINFails:  int(num(it, "pin_fails")),
		PINFailAt: msTime(it, "pin_fail_at_ms"),
		LanKeys:   lanKeysFrom(it),
		Cats:      catAlertsFrom(it),
	}
}

// scanAll reads a whole (small) table.
func (d *Dynamo) scanAll(ctx context.Context, table string) ([]map[string]av, error) {
	var items []map[string]av
	var start map[string]av
	for {
		// Consistent: the allow-list publish after a change (lan.go) must see
		// that change; an eventually consistent scan could still list a phone
		// that was just removed. The tables are tiny, so the cost is nothing.
		out, err := d.Client.Scan(ctx, &dynamodb.ScanInput{TableName: &table, ExclusiveStartKey: start, ConsistentRead: aws.Bool(true)})
		if err != nil {
			return nil, err
		}
		items = append(items, out.Items...)
		if len(out.LastEvaluatedKey) == 0 {
			return items, nil
		}
		start = out.LastEvaluatedKey
	}
}

func (d *Dynamo) ListTokens(ctx context.Context) ([]Token, error) {
	items, err := d.scanAll(ctx, d.TokensTable)
	if err != nil {
		return nil, err
	}
	out := make([]Token, 0, len(items))
	for _, it := range items {
		out = append(out, tokenFrom(it))
	}
	return out, nil
}

func (d *Dynamo) ListPeople(ctx context.Context) ([]Person, error) {
	items, err := d.scanAll(ctx, d.PeopleTable)
	if err != nil {
		return nil, err
	}
	out := make([]Person, 0, len(items))
	for _, it := range items {
		out = append(out, personFrom(it))
	}
	return out, nil
}

func (d *Dynamo) PutToken(ctx context.Context, t Token) error {
	_, err := d.Client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: &d.TokensTable,
		Item: map[string]av{
			"hash": s(t.Hash), "token_id": s(t.ID), "name": s(t.Name), "owner": s(t.Owner),
			"scope": s(t.Scope), "revoked": b(false), "restricted": b(false), "created_at": s(t.CreatedAt),
		},
		ConditionExpression:      aws.String("attribute_not_exists(#h)"),
		ExpressionAttributeNames: map[string]string{"#h": "hash"},
	})
	return err
}

func (d *Dynamo) PutPerson(ctx context.Context, p Person) error {
	_, err := d.Client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: &d.PeopleTable,
		Item: map[string]av{
			"sub": s(p.Sub), "name": s(p.Name), "email": s(p.Email), "role": s(p.Role),
			"status": s(p.Status), "created_at": s(p.CreatedAt),
		},
	})
	return err
}

// SetTokenStatus finds the key by its public id (the table is keyed by hash
// and holds a handful of items, so a scan is fine) and updates it. A revoked
// key can't be changed again.
func (d *Dynamo) SetTokenStatus(ctx context.Context, tokenID, status string, at time.Time) error {
	tokens, err := d.ListTokens(ctx)
	if err != nil {
		return err
	}
	hash := ""
	for _, t := range tokens {
		if t.ID == tokenID {
			hash = t.Hash
		}
	}
	if hash == "" {
		return ErrNotFound
	}
	in := tokenStatusUpdate(d.TokensTable, hash, status, at)
	_, err = d.Client.UpdateItem(ctx, in)
	return notFoundIfConditionFailed(err)
}

// tokenStatusUpdate builds the update for a key's new status. DynamoDB
// rejects any value the expressions don't use, so each status gets exactly
// the values it needs (dynamo_admin_test.go checks this).
func tokenStatusUpdate(table, hash, status string, at time.Time) *dynamodb.UpdateItemInput {
	update, values := "SET restricted = :n, allowed_at = :t", map[string]av{":n": b(false), ":t": iso(at)}
	switch status {
	case StatusRestricted:
		update = "SET restricted = :y, restricted_at = :t"
		values[":y"] = b(true)
	case StatusRevoked:
		update = "SET revoked = :y, revoked_at = :t"
		values[":y"] = b(true)
	}
	return &dynamodb.UpdateItemInput{
		TableName:                 &table,
		Key:                       map[string]av{"hash": s(hash)},
		UpdateExpression:          &update,
		ConditionExpression:       aws.String("attribute_exists(#h) AND (attribute_not_exists(revoked) OR revoked = :n)"),
		ExpressionAttributeNames:  map[string]string{"#h": "hash"},
		ExpressionAttributeValues: values,
	}
}

func personStatusUpdate(table, sub, status string, at time.Time) *dynamodb.UpdateItemInput {
	return &dynamodb.UpdateItemInput{
		TableName:                 &table,
		Key:                       map[string]av{"sub": s(sub)},
		UpdateExpression:          aws.String("SET #st = :s, updated_at = :t"),
		ConditionExpression:       aws.String("attribute_exists(#sub) AND #st <> :removed"),
		ExpressionAttributeNames:  map[string]string{"#st": "status", "#sub": "sub"},
		ExpressionAttributeValues: map[string]av{":s": s(status), ":t": iso(at), ":removed": s(StatusRemoved)},
	}
}

// SetPersonStatus updates a person. A removed person can't be changed again.
func (d *Dynamo) SetPersonStatus(ctx context.Context, sub, status string, at time.Time) error {
	_, err := d.Client.UpdateItem(ctx, personStatusUpdate(d.PeopleTable, sub, status, at))
	return notFoundIfConditionFailed(err)
}

func notFoundIfConditionFailed(err error) error {
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return ErrNotFound
	}
	return err
}

// AuditAdmin writes kind "admin" items to the audit table. They have no
// `door`, so they stay out of the by_door index of commands.
func (d *Dynamo) AuditAdmin(ctx context.Context, rec AdminRecord) error {
	it := map[string]av{
		"id": s(rec.ID), "kind": s("admin"), "actor": s(rec.Actor),
		"action": s(rec.Action), "target": s(rec.Target), "at": ms(rec.At),
	}
	if rec.Detail != "" {
		it["detail"] = s(rec.Detail)
	}
	_, err := d.Client.PutItem(ctx, &dynamodb.PutItemInput{TableName: &d.AuditTable, Item: it})
	return err
}

// ListEvents merges the door's state changes (events table, from the shadow)
// with camera views (snapshot requests in the audit log) and the night
// watch's cats (their own partition of the events table, dynamo_cats.go).
func (d *Dynamo) ListEvents(ctx context.Context, door string, limit int) ([]Event, error) {
	states, err := d.Client.Query(ctx, &dynamodb.QueryInput{
		TableName:                 &d.EventsTable,
		KeyConditionExpression:    aws.String("door = :d"),
		ExpressionAttributeValues: map[string]av{":d": s(door)},
		ScanIndexForward:          aws.Bool(false),
		Limit:                     aws.Int32(int32(limit)),
	})
	if err != nil {
		return nil, err
	}
	var evs []Event
	for _, it := range states.Items {
		evs = append(evs, Event{
			At: num(it, "since_ms") / 1000, Kind: "state",
			State: str(it, "state"), Source: str(it, "source"), Reason: str(it, "reason"),
		})
	}
	views, err := d.Client.Query(ctx, &dynamodb.QueryInput{
		TableName:              &d.AuditTable,
		IndexName:              aws.String("by_door"),
		KeyConditionExpression: aws.String("door = :d"),
		// Photos and live viewings, and taps over home Wi-Fi (lan.go), which
		// the Pi uploads once it's back online.
		FilterExpression:          aws.String("(intent IN (:snap, :live) AND outcome = :sent) OR via = :lan"),
		ExpressionAttributeValues: map[string]av{":d": s(door), ":snap": s(intentSnapshot), ":live": s(intentLive), ":sent": s(OutcomeSent), ":lan": s("lan")},
		ScanIndexForward:          aws.Bool(false),
		Limit:                     aws.Int32(int32(limit * 4)), // evaluated items, before the filter
	})
	if err != nil {
		return nil, err
	}
	for _, it := range views.Items {
		if str(it, "via") == "lan" {
			evs = append(evs, Event{
				At: num(it, "api_at") / 1000, Kind: "lan", State: str(it, "intent"),
				Source: str(it, "actor"), Reason: str(it, "code"), Approx: isTrue(it, "approx"),
			})
			continue
		}
		kind := "view"
		if str(it, "intent") == intentLive {
			kind = "live"
		}
		evs = append(evs, Event{At: num(it, "api_at") / 1000, Kind: kind, Source: strings.TrimSpace(str(it, "source"))})
	}
	cats, err := d.listCats(ctx, door, limit)
	return append(evs, cats...), err
}

// SetGooglePIN stores (or with "" removes) a person's Google Home PIN hash
// and clears their wrong-PIN count. The person must exist and not be removed.
func (d *Dynamo) SetGooglePIN(ctx context.Context, sub, encoded string, at time.Time) error {
	_, err := d.Client.UpdateItem(ctx, googlePINUpdate(d.PeopleTable, sub, encoded, at))
	return notFoundIfConditionFailed(err)
}

func googlePINUpdate(table, sub, encoded string, at time.Time) *dynamodb.UpdateItemInput {
	in := &dynamodb.UpdateItemInput{
		TableName:                 &table,
		Key:                       map[string]av{"sub": s(sub)},
		UpdateExpression:          aws.String("SET google_pin = :p, pin_fails = :z, updated_at = :t"),
		ConditionExpression:       aws.String("attribute_exists(#sub) AND #st <> :removed"),
		ExpressionAttributeNames:  map[string]string{"#st": "status", "#sub": "sub"},
		ExpressionAttributeValues: map[string]av{":p": s(encoded), ":z": n(0), ":t": iso(at), ":removed": s(StatusRemoved)},
	}
	if encoded == "" {
		in.UpdateExpression = aws.String("SET pin_fails = :z, updated_at = :t REMOVE google_pin")
		delete(in.ExpressionAttributeValues, ":p")
	}
	return in
}

// SetPINFailures records a run of wrong Google Home PINs.
func (d *Dynamo) SetPINFailures(ctx context.Context, sub string, fails int, at time.Time) error {
	_, err := d.Client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &d.PeopleTable,
		Key:                       map[string]av{"sub": s(sub)},
		UpdateExpression:          aws.String("SET pin_fails = :f, pin_fail_at_ms = :t"),
		ConditionExpression:       aws.String("attribute_exists(#sub)"),
		ExpressionAttributeNames:  map[string]string{"#sub": "sub"},
		ExpressionAttributeValues: map[string]av{":f": n(int64(fails)), ":t": n(at.UnixMilli())},
	})
	return notFoundIfConditionFailed(err)
}
