package api

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Dynamo is the Store on three DynamoDB tables (see infra/main/api.tf):
//
//	tokens  hash (S)                 one item per device token
//	audit   id (S), kind (S)         kind "cmd": the command, written by this
//	                                 Lambda; kind "ack": the Pi's reply,
//	                                 written by an IoT rule
//	limits  k (S)                    rate-limit counters, expired by TTL
//	people  sub (S)                  one item per person (Cognito user)
//	events  door (S), since_ms (N)   door state changes, written by an IoT
//	                                 rule from the shadow
//	settings, push                   see dynamo_push.go
//	history                          see dynamo_travel.go
type Dynamo struct {
	Client        *dynamodb.Client
	TokensTable   string
	AuditTable    string
	LimitsTable   string
	PeopleTable   string
	EventsTable   string
	SettingsTable string
	PushTable     string
	HistoryTable  string
}

type av = types.AttributeValue

func s(v string) av     { return &types.AttributeValueMemberS{Value: v} }
func n(v int64) av      { return &types.AttributeValueMemberN{Value: strconv.FormatInt(v, 10)} }
func ms(t time.Time) av { return n(t.UnixMilli()) }

func (d *Dynamo) LookupToken(ctx context.Context, hash string) (*Token, error) {
	out, err := d.Client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &d.TokensTable,
		Key:            map[string]av{"hash": s(hash)},
		ConsistentRead: aws.Bool(true), // a revoke takes effect at once
	})
	if err != nil {
		return nil, err
	}
	if out.Item == nil {
		return nil, nil
	}
	t := tokenFrom(out.Item)
	return &t, nil
}

func tokenFrom(it map[string]av) Token {
	return Token{
		Hash:       str(it, "hash"),
		ID:         str(it, "token_id"),
		Name:       str(it, "name"),
		Owner:      str(it, "owner"),
		Scope:      str(it, "scope"),
		Revoked:    isTrue(it, "revoked"),
		Restricted: isTrue(it, "restricted"),
		CreatedAt:  str(it, "created_at"),
		LastUsedAt: str(it, "last_used_at"),
	}
}

func (d *Dynamo) TouchToken(ctx context.Context, hash string, at time.Time) error {
	_, err := d.Client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &d.TokensTable,
		Key:                       map[string]av{"hash": s(hash)},
		UpdateExpression:          aws.String("SET last_used_at = :t"),
		ConditionExpression:       aws.String("attribute_exists(#h)"),
		ExpressionAttributeNames:  map[string]string{"#h": "hash"},
		ExpressionAttributeValues: map[string]av{":t": s(at.UTC().Format(time.RFC3339))},
	})
	return err
}

func cooldownKey(door string) string { return "door-" + door + "#last" }

func hourKey(door string, now time.Time) (string, int64) {
	hour := now.Unix() / 3600
	return fmt.Sprintf("door-%s#hour#%d", door, hour), hour
}

func (d *Dynamo) StartCommand(ctx context.Context, rec CommandRecord, limit *Limit) error {
	put := &types.Put{
		TableName:           &d.AuditTable,
		Item:                auditItem(rec),
		ConditionExpression: aws.String("attribute_not_exists(id)"),
	}
	if limit == nil {
		_, err := d.Client.PutItem(ctx, &dynamodb.PutItemInput{
			TableName: put.TableName, Item: put.Item, ConditionExpression: put.ConditionExpression,
		})
		return err
	}

	now := limit.Now
	hk, hour := hourKey(limit.Door, now)
	_, err := d.Client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: []types.TransactWriteItem{
			// 0: at most one command per cooldown.
			{Update: &types.Update{
				TableName:           &d.LimitsTable,
				Key:                 map[string]av{"k": s(cooldownKey(limit.Door))},
				UpdateExpression:    aws.String("SET at_ms = :now, expires_at = :exp"),
				ConditionExpression: aws.String("attribute_not_exists(at_ms) OR at_ms <= :cut"),
				ExpressionAttributeValues: map[string]av{
					":now": ms(now),
					":cut": ms(now.Add(-limit.Cooldown)),
					":exp": n(now.Add(time.Hour).Unix()),
				},
				ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
			}},
			// 1: at most HourlyMax per clock hour.
			{Update: &types.Update{
				TableName:           &d.LimitsTable,
				Key:                 map[string]av{"k": s(hk)},
				UpdateExpression:    aws.String("ADD n :one SET expires_at = :exp"),
				ConditionExpression: aws.String("attribute_not_exists(n) OR n < :max"),
				ExpressionAttributeValues: map[string]av{
					":one": n(1),
					":max": n(int64(limit.HourlyMax)),
					":exp": n((hour + 2) * 3600),
				},
			}},
			// 2: the audit entry.
			{Put: put},
		},
	})
	var tce *types.TransactionCanceledException
	if errors.As(err, &tce) {
		if lim := limitFromCancel(tce.CancellationReasons, limit); lim != nil {
			return lim
		}
	}
	return err
}

// limitFromCancel turns a cancelled transaction into a LimitError, or nil if
// it was cancelled for another reason (then it's a real error).
func limitFromCancel(reasons []types.CancellationReason, limit *Limit) *LimitError {
	code := func(i int) string {
		if i < len(reasons) && reasons[i].Code != nil {
			return *reasons[i].Code
		}
		return ""
	}
	switch {
	case code(0) == "ConditionalCheckFailed":
		retry := limit.Cooldown
		if old, ok := reasons[0].Item["at_ms"].(*types.AttributeValueMemberN); ok {
			if last, err := strconv.ParseInt(old.Value, 10, 64); err == nil {
				retry = time.UnixMilli(last).Add(limit.Cooldown).Sub(limit.Now)
			}
		}
		return &LimitError{Rule: "cooldown", RetryAfter: retry}
	case code(0) == "TransactionConflict" || code(1) == "TransactionConflict":
		// Two commands at the same moment: one wins, the other is a double tap.
		return &LimitError{Rule: "cooldown", RetryAfter: limit.Cooldown}
	case code(1) == "ConditionalCheckFailed":
		next := time.Unix((limit.Now.Unix()/3600+1)*3600, 0)
		return &LimitError{Rule: "hourly", RetryAfter: next.Sub(limit.Now)}
	}
	return nil
}

func auditItem(rec CommandRecord) map[string]av {
	it := map[string]av{
		"id":       s(rec.ID),
		"kind":     s("cmd"),
		"door":     s(rec.Door),
		"intent":   s(rec.Intent),
		"outcome":  s(rec.Outcome),
		"token_id": s(rec.TokenID),
		"actor":    s(rec.Actor),
		"source":   s(rec.Source),
		"api_at":   ms(rec.APIAt),
	}
	if rec.Owner != "" {
		it["owner"] = s(rec.Owner)
	}
	if rec.IP != "" {
		it["ip"] = s(rec.IP)
	}
	if !rec.IssuedAt.IsZero() {
		it["issued_at"] = ms(rec.IssuedAt)
	}
	if rec.Detail != "" {
		it["detail"] = s(rec.Detail)
	}
	return it
}

func (d *Dynamo) SetOutcome(ctx context.Context, id, outcome string, publishedAt time.Time) error {
	_, err := d.Client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &d.AuditTable,
		Key:                       map[string]av{"id": s(id), "kind": s("cmd")},
		UpdateExpression:          aws.String("SET outcome = :o, published_at = :p"),
		ConditionExpression:       aws.String("attribute_exists(id)"),
		ExpressionAttributeValues: map[string]av{":o": s(outcome), ":p": ms(publishedAt)},
	})
	return err
}

func (d *Dynamo) GetCommand(ctx context.Context, id string) (*CommandRecord, *Ack, error) {
	out, err := d.Client.Query(ctx, &dynamodb.QueryInput{
		TableName:                 &d.AuditTable,
		KeyConditionExpression:    aws.String("id = :id"),
		ExpressionAttributeValues: map[string]av{":id": s(id)},
		ConsistentRead:            aws.Bool(true),
	})
	if err != nil {
		return nil, nil, err
	}
	var rec *CommandRecord
	var ack *Ack
	for _, it := range out.Items {
		switch str(it, "kind") {
		case "cmd":
			rec = &CommandRecord{
				ID:          id,
				Door:        str(it, "door"),
				Intent:      str(it, "intent"),
				Outcome:     str(it, "outcome"),
				TokenID:     str(it, "token_id"),
				Actor:       str(it, "actor"),
				Source:      str(it, "source"),
				APIAt:       msTime(it, "api_at"),
				IssuedAt:    msTime(it, "issued_at"),
				PublishedAt: msTime(it, "published_at"),
				Detail:      str(it, "detail"),
			}
		case "ack":
			ack = &Ack{
				OK:         isTrue(it, "ok"),
				Code:       str(it, "code"),
				Message:    str(it, "message"),
				State:      str(it, "state"),
				ReceivedAt: num(it, "received_at"),
				DoneAt:     num(it, "done_at"),
				Bytes:      int64(num(it, "bytes")),
				CaptureMS:  int64(num(it, "capture_ms")),
				UploadMS:   int64(num(it, "upload_ms")),

				MotionCheck:   str(it, "motion_check"),
				MotionCheckMS: num(it, "motion_check_ms"),
			}
		}
	}
	return rec, ack, nil
}

func str(it map[string]av, k string) string {
	if v, ok := it[k].(*types.AttributeValueMemberS); ok {
		return v.Value
	}
	return ""
}

func isTrue(it map[string]av, k string) bool {
	v, ok := it[k].(*types.AttributeValueMemberBOOL)
	return ok && v.Value
}

func num(it map[string]av, k string) float64 {
	if v, ok := it[k].(*types.AttributeValueMemberN); ok {
		f, _ := strconv.ParseFloat(v.Value, 64)
		return f
	}
	return 0
}

func msTime(it map[string]av, k string) time.Time {
	if v := num(it, k); v > 0 {
		return time.UnixMilli(int64(v))
	}
	return time.Time{}
}
