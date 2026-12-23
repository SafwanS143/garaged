package api

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Settings, push subscriptions and alert bookkeeping, on the same Dynamo
// store:
//
//	settings  k (S)              "door-1": the alert settings
//	                             "door-1#alert": the last open-too-long alert sent
//	                             "door-1#presence": the Pi's last IoT lifecycle event
//	                             (written by the IoT rule garaged_presence)
//	                             "door-1#link": the last offline / back-online push
//	                             "door-1#travel": maintenance (dynamo_travel.go)
//	                             "door-1#cat": the last cat push (dynamo_cats.go)
//	push      sub (S), id (S)    one item per person per browser

func settingsKey(door string) string { return "door-" + door }
func alertKey(door string) string    { return "door-" + door + "#alert" }

func (d *Dynamo) GetSettings(ctx context.Context, door string) (Settings, error) {
	out, err := d.Client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &d.SettingsTable,
		Key:            map[string]av{"k": s(settingsKey(door))},
		ConsistentRead: aws.Bool(true), // a change applies to the very next check
	})
	if err != nil {
		return Settings{}, err
	}
	return settingsFrom(out.Item), nil
}

// settingsFrom fills in defaults for anything never set.
func settingsFrom(it map[string]av) Settings {
	set := DefaultSettings
	if v, ok := intAttr(it, "open_alert_min"); ok {
		set.OpenAlertMin = v
	}
	if v, ok := intAttr(it, "open_reminder_min"); ok {
		set.OpenReminderMin = v
	}
	if v, ok := it["cat_alerts"].(*types.AttributeValueMemberBOOL); ok {
		set.CatAlerts = v.Value
	}
	if v := str(it, "cat_hours"); v != "" {
		set.CatHours = v
	}
	if v, ok := intAttr(it, "cat_cooldown_min"); ok {
		set.CatCooldownMin = v
	}
	set.UpdatedAt, set.UpdatedBy = str(it, "updated_at"), str(it, "updated_by")
	return set
}

func (d *Dynamo) UpdateSettings(ctx context.Context, door string, c SettingsChange, by string, at time.Time) (Settings, Settings, error) {
	out, err := d.Client.UpdateItem(ctx, settingsUpdate(d.SettingsTable, door, c, by, at))
	if err != nil {
		return Settings{}, Settings{}, err
	}
	old := settingsFrom(out.Attributes) // ALL_OLD: empty the first time
	cur := c.Apply(old)
	cur.UpdatedAt, cur.UpdatedBy = at.UTC().Format(time.RFC3339), by
	return old, cur, nil
}

// settingsUpdate sets only the fields the change has, and returns the old
// item so the audit log can say old -> new without a separate read.
func settingsUpdate(table, door string, c SettingsChange, by string, at time.Time) *dynamodb.UpdateItemInput {
	expr := "SET updated_at = :t, updated_by = :by"
	values := map[string]av{":t": iso(at), ":by": s(by)}
	if c.OpenAlertMin != nil {
		expr += ", open_alert_min = :a"
		values[":a"] = n(int64(*c.OpenAlertMin))
	}
	if c.OpenReminderMin != nil {
		expr += ", open_reminder_min = :r"
		values[":r"] = n(int64(*c.OpenReminderMin))
	}
	if c.CatAlerts != nil {
		expr += ", cat_alerts = :ca"
		values[":ca"] = b(*c.CatAlerts)
	}
	if c.CatHours != nil {
		expr += ", cat_hours = :ch"
		values[":ch"] = s(*c.CatHours)
	}
	if c.CatCooldownMin != nil {
		expr += ", cat_cooldown_min = :cc"
		values[":cc"] = n(int64(*c.CatCooldownMin))
	}
	return &dynamodb.UpdateItemInput{
		TableName:                 &table,
		Key:                       map[string]av{"k": s(settingsKey(door))},
		UpdateExpression:          &expr,
		ExpressionAttributeValues: values,
		ReturnValues:              types.ReturnValueAllOld,
	}
}

func (d *Dynamo) GetAlertState(ctx context.Context, door string) (AlertState, error) {
	out, err := d.Client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &d.SettingsTable,
		Key:            map[string]av{"k": s(alertKey(door))},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil || out.Item == nil {
		return AlertState{}, err
	}
	return AlertState{
		Exists:       true,
		StateSinceMS: int64(num(out.Item, "state_since_ms")),
		SentAtMS:     int64(num(out.Item, "sent_at_ms")),
		Count:        int(num(out.Item, "count")),
	}, nil
}

func (d *Dynamo) ClaimAlert(ctx context.Context, door string, prev, next AlertState) (bool, error) {
	_, err := d.Client.PutItem(ctx, alertClaim(d.SettingsTable, door, prev, next))
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return false, nil
	}
	return err == nil, err
}

// alertClaim writes next only if the stored alert is still exactly prev: a
// compare-and-swap, so two runs can't both send.
func alertClaim(table, door string, prev, next AlertState) *dynamodb.PutItemInput {
	in := &dynamodb.PutItemInput{
		TableName: &table,
		Item: map[string]av{
			"k":              s(alertKey(door)),
			"state_since_ms": n(next.StateSinceMS),
			"sent_at_ms":     n(next.SentAtMS),
			"count":          n(int64(next.Count)),
		},
	}
	if prev.Exists {
		in.ConditionExpression = aws.String("state_since_ms = :since AND sent_at_ms = :sent")
		in.ExpressionAttributeValues = map[string]av{":since": n(prev.StateSinceMS), ":sent": n(prev.SentAtMS)}
	} else {
		in.ConditionExpression = aws.String("attribute_not_exists(k)")
	}
	return in
}

func presenceKey(door string) string { return "door-" + door + "#presence" }
func linkKey(door string) string     { return "door-" + door + "#link" }

func (d *Dynamo) GetPresence(ctx context.Context, door string) (Presence, error) {
	out, err := d.Client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &d.SettingsTable,
		Key:            map[string]av{"k": s(presenceKey(door))},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil || out.Item == nil {
		return Presence{}, err
	}
	return Presence{Event: str(out.Item, "event"), AtMS: int64(num(out.Item, "at_ms"))}, nil
}

func (d *Dynamo) GetLinkState(ctx context.Context, door string) (LinkState, error) {
	out, err := d.Client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &d.SettingsTable,
		Key:            map[string]av{"k": s(linkKey(door))},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil || out.Item == nil {
		return LinkState{}, err
	}
	off, _ := out.Item["offline"].(*types.AttributeValueMemberBOOL)
	return LinkState{Exists: true, Offline: off != nil && off.Value, SinceMS: int64(num(out.Item, "since_ms"))}, nil
}

func (d *Dynamo) ClaimLink(ctx context.Context, door string, prev, next LinkState) (bool, error) {
	_, err := d.Client.PutItem(ctx, linkClaim(d.SettingsTable, door, prev, next))
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return false, nil
	}
	return err == nil, err
}

// linkClaim is a compare-and-swap on the link state, like alertClaim.
func linkClaim(table, door string, prev, next LinkState) *dynamodb.PutItemInput {
	in := &dynamodb.PutItemInput{
		TableName: &table,
		Item:      map[string]av{"k": s(linkKey(door)), "offline": b(next.Offline), "since_ms": n(next.SinceMS)},
	}
	if prev.Exists {
		in.ConditionExpression = aws.String("since_ms = :since")
		in.ExpressionAttributeValues = map[string]av{":since": n(prev.SinceMS)}
	} else {
		in.ConditionExpression = aws.String("attribute_not_exists(k)")
	}
	return in
}

func (d *Dynamo) PutPushSub(ctx context.Context, p PushSub) error {
	_, err := d.Client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: &d.PushTable,
		Item: map[string]av{
			"sub": s(p.Person), "id": s(p.ID), "endpoint": s(p.Endpoint), "p256dh": s(p.P256dh),
			"auth": s(p.Auth), "device": s(p.Device), "saved_at": ms(p.SavedAt),
		},
	})
	return err
}

func (d *Dynamo) DeletePushSub(ctx context.Context, person, id string) error {
	_, err := d.Client.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: &d.PushTable,
		Key:       map[string]av{"sub": s(person), "id": s(id)},
	})
	return err
}

// ListPushSubs returns one person's subscriptions, or everyone's for "".
func (d *Dynamo) ListPushSubs(ctx context.Context, person string) ([]PushSub, error) {
	var items []map[string]av
	if person == "" {
		var err error
		if items, err = d.scanAll(ctx, d.PushTable); err != nil {
			return nil, err
		}
	} else {
		out, err := d.Client.Query(ctx, &dynamodb.QueryInput{
			TableName:                 &d.PushTable,
			KeyConditionExpression:    aws.String("#sub = :s"),
			ExpressionAttributeNames:  map[string]string{"#sub": "sub"},
			ExpressionAttributeValues: map[string]av{":s": s(person)},
		})
		if err != nil {
			return nil, err
		}
		items = out.Items
	}
	subs := make([]PushSub, 0, len(items))
	for _, it := range items {
		subs = append(subs, PushSub{
			Person: str(it, "sub"), ID: str(it, "id"), Endpoint: str(it, "endpoint"),
			P256dh: str(it, "p256dh"), Auth: str(it, "auth"), Device: str(it, "device"),
			SavedAt: msTime(it, "saved_at"),
		})
	}
	return subs, nil
}

func intAttr(it map[string]av, k string) (int, bool) {
	v, ok := it[k].(*types.AttributeValueMemberN)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(v.Value)
	return i, err == nil
}
