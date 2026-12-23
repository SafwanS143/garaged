package api

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// The maintenance records (travel.go):
//
//	history   k "door-1#move", t (unix ms)   one per move (IoT rule garaged_moves_to_history)
//	settings  k "door-1#travel"              the baselines and the last check: doc (JSON), rev

func moveKey(door string) string   { return "door-" + door + "#move" }
func travelKey(door string) string { return "door-" + door + "#travel" }

func (d *Dynamo) ListMoves(ctx context.Context, door string) ([]Move, error) {
	var out []Move
	var start map[string]av
	for {
		page, err := d.Client.Query(ctx, &dynamodb.QueryInput{
			TableName:                 &d.HistoryTable,
			KeyConditionExpression:    aws.String("k = :k"),
			ExpressionAttributeValues: map[string]av{":k": s(moveKey(door))},
			ExclusiveStartKey:         start,
		})
		if err != nil {
			return nil, err
		}
		for _, it := range page.Items {
			out = append(out, moveFrom(it))
		}
		if start = page.LastEvaluatedKey; start == nil {
			return out, nil
		}
	}
}

func moveFrom(it map[string]av) Move {
	m := Move{AtMS: int64(num(it, "t")), Dir: str(it, "dir"), Result: str(it, "result"), TravelS: num(it, "travel_s")}
	if _, ok := it["outdoor_c"].(*types.AttributeValueMemberN); ok {
		c := num(it, "outdoor_c")
		m.OutdoorC = &c
	}
	return m
}

func (d *Dynamo) SetMoveTemp(ctx context.Context, door string, atMS int64, outdoorC float64) error {
	_, err := d.Client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &d.HistoryTable,
		Key:                 map[string]av{"k": s(moveKey(door)), "t": n(atMS)},
		UpdateExpression:    aws.String("SET outdoor_c = :c"),
		ConditionExpression: aws.String("attribute_exists(k)"),
		ExpressionAttributeValues: map[string]av{
			":c": &types.AttributeValueMemberN{Value: strconv.FormatFloat(outdoorC, 'f', 1, 64)},
		},
	})
	return err
}

func (d *Dynamo) GetTravel(ctx context.Context, door string) (TravelState, error) {
	out, err := d.Client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &d.SettingsTable,
		Key:            map[string]av{"k": s(travelKey(door))},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil || out.Item == nil {
		return TravelState{}, err
	}
	var st TravelState
	if err := json.Unmarshal([]byte(str(out.Item, "doc")), &st); err != nil {
		return TravelState{}, err
	}
	st.Rev = int64(num(out.Item, "rev"))
	return st, nil
}

func (d *Dynamo) SaveTravel(ctx context.Context, door string, st TravelState) (bool, error) {
	in, err := travelSave(d.SettingsTable, door, st)
	if err != nil {
		return false, err
	}
	_, err = d.Client.UpdateItem(ctx, in)
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return false, nil
	}
	return err == nil, err
}

// travelSave is a compare-and-swap on rev, so the daily check and an admin's
// refit can't overwrite each other.
func travelSave(table, door string, st TravelState) (*dynamodb.UpdateItemInput, error) {
	doc, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	in := &dynamodb.UpdateItemInput{
		TableName:                 &table,
		Key:                       map[string]av{"k": s(travelKey(door))},
		UpdateExpression:          aws.String("SET doc = :d, rev = :new"),
		ConditionExpression:       aws.String("attribute_not_exists(k)"),
		ExpressionAttributeValues: map[string]av{":d": s(string(doc)), ":new": n(st.Rev + 1)},
	}
	if st.Rev > 0 {
		in.ConditionExpression = aws.String("rev = :old")
		in.ExpressionAttributeValues[":old"] = n(st.Rev)
	}
	return in, nil
}
