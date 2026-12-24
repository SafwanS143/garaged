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

// Cats are in the events table under "<door>#cat", so the IoT rule's door
// states and these never touch each other's items.

func catPartition(door string) string { return door + "#cat" }

// catPushKey is one person's last cat push.
func catPushKey(door, sub string) string { return "door-" + door + "#cat#" + sub }

// A person's cat alerts are on their own item in the people table.

func catAlertsFrom(it map[string]av) CatAlerts {
	c := DefaultCatAlerts
	c.On = isTrue(it, "cat_on")
	if v := str(it, "cat_hours"); v != "" {
		c.Hours = v
	}
	if v, ok := intAttr(it, "cat_cooldown_min"); ok {
		c.CooldownMin = v
	}
	return c
}

// SetCatAlerts writes only what the change has.
func (d *Dynamo) SetCatAlerts(ctx context.Context, sub string, c CatAlertsChange, at time.Time) (CatAlerts, CatAlerts, error) {
	expr := "SET updated_at = :t"
	values := map[string]av{":t": iso(at), ":removed": s(StatusRemoved)}
	if c.On != nil {
		expr += ", cat_on = :on"
		values[":on"] = b(*c.On)
	}
	if c.Hours != nil {
		expr += ", cat_hours = :h"
		values[":h"] = s(*c.Hours)
	}
	if c.CooldownMin != nil {
		expr += ", cat_cooldown_min = :c"
		values[":c"] = n(int64(*c.CooldownMin))
	}
	out, err := d.Client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &d.PeopleTable,
		Key:                       map[string]av{"sub": s(sub)},
		UpdateExpression:          &expr,
		ConditionExpression:       aws.String("attribute_exists(#sub) AND #st <> :removed"),
		ExpressionAttributeNames:  map[string]string{"#sub": "sub", "#st": "status"},
		ExpressionAttributeValues: values,
		ReturnValues:              types.ReturnValueAllOld,
	})
	if err := notFoundIfConditionFailed(err); err != nil {
		return CatAlerts{}, CatAlerts{}, err
	}
	old := catAlertsFrom(out.Attributes)
	return old, c.Apply(old), nil
}

const catKeepFor = 90 * 24 * time.Hour // like the door's own events

// PutCat adds a visit unless it's there already.
func (d *Dynamo) PutCat(ctx context.Context, door string, c Cat) (bool, error) {
	return d.putIf(ctx, &dynamodb.PutItemInput{
		TableName: &d.EventsTable,
		Item: map[string]av{
			"door":       s(catPartition(door)),
			"since_ms":   n(c.AtMS),
			"score":      &types.AttributeValueMemberN{Value: strconv.FormatFloat(c.Score, 'f', 2, 64)},
			"model":      s(c.Model),
			"photo":      b(c.Photo),
			"expires_at": n(time.UnixMilli(c.AtMS).Add(catKeepFor).Unix()),
		},
		ConditionExpression: aws.String("attribute_not_exists(door)"),
	})
}

// ClaimCatPush records a push to sub at now, unless their last was under
// cooldown ago.
func (d *Dynamo) ClaimCatPush(ctx context.Context, door, sub string, now time.Time, cooldown time.Duration) (bool, error) {
	return d.putIf(ctx, &dynamodb.PutItemInput{
		TableName:                 &d.SettingsTable,
		Item:                      map[string]av{"k": s(catPushKey(door, sub)), "sent_at_ms": ms(now)},
		ConditionExpression:       aws.String("attribute_not_exists(k) OR sent_at_ms <= :before"),
		ExpressionAttributeValues: map[string]av{":before": ms(now.Add(-cooldown))},
	})
}

// putIf is a conditional put: false when the condition says no.
func (d *Dynamo) putIf(ctx context.Context, in *dynamodb.PutItemInput) (bool, error) {
	_, err := d.Client.PutItem(ctx, in)
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return false, nil
	}
	return err == nil, err
}

func (d *Dynamo) listCats(ctx context.Context, door string, limit int) ([]Event, error) {
	out, err := d.Client.Query(ctx, &dynamodb.QueryInput{
		TableName:                 &d.EventsTable,
		KeyConditionExpression:    aws.String("door = :d"),
		ExpressionAttributeValues: map[string]av{":d": s(catPartition(door))},
		ScanIndexForward:          aws.Bool(false),
		Limit:                     aws.Int32(int32(limit)),
	})
	if err != nil {
		return nil, err
	}
	var evs []Event
	for _, it := range out.Items {
		at := int64(num(it, "since_ms"))
		e := Event{At: float64(at) / 1000, Kind: "cat"}
		if isTrue(it, "photo") {
			e.Photo = catID(at)
		}
		evs = append(evs, e)
	}
	return evs, nil
}
