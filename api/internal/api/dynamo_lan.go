package api

import (
	"context"
	"errors"
	"sort"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// LAN passkeys live on the person's item as a map, credential id -> {spki,
// label, added_at}: `lan_keys`. The probe is an item in the settings table,
// "door-<n>#lanprobe".

func lanKeysFrom(it map[string]av) []LanKey {
	m, ok := it["lan_keys"].(*types.AttributeValueMemberM)
	if !ok {
		return nil
	}
	keys := make([]LanKey, 0, len(m.Value))
	for id, v := range m.Value {
		kv, ok := v.(*types.AttributeValueMemberM)
		if !ok {
			continue
		}
		keys = append(keys, LanKey{ID: id, SPKI: str(kv.Value, "spki"), Label: str(kv.Value, "label"), AddedAt: str(kv.Value, "added_at")})
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].AddedAt < keys[j].AddedAt })
	return keys
}

// AddLanKey adds a LAN passkey to a person who exists and isn't removed,
// unless they already have max.
func (d *Dynamo) AddLanKey(ctx context.Context, sub string, k LanKey, max int) error {
	// The map must exist before a key can be set inside it.
	_, err := d.Client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &d.PeopleTable,
		Key:                       map[string]av{"sub": s(sub)},
		UpdateExpression:          aws.String("SET lan_keys = if_not_exists(lan_keys, :empty)"),
		ConditionExpression:       aws.String("attribute_exists(#sub) AND #st <> :removed"),
		ExpressionAttributeNames:  map[string]string{"#sub": "sub", "#st": "status"},
		ExpressionAttributeValues: map[string]av{":empty": &types.AttributeValueMemberM{Value: map[string]av{}}, ":removed": s(StatusRemoved)},
	})
	if err := notFoundIfConditionFailed(err); err != nil {
		return err
	}
	_, err = d.Client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:        &d.PeopleTable,
		Key:              map[string]av{"sub": s(sub)},
		UpdateExpression: aws.String("SET lan_keys.#k = :v"),
		// Replacing a key with the same id is fine; a sixth one isn't.
		ConditionExpression:      aws.String("#st <> :removed AND (attribute_exists(lan_keys.#k) OR size(lan_keys) < :max)"),
		ExpressionAttributeNames: map[string]string{"#k": k.ID, "#st": "status"},
		ExpressionAttributeValues: map[string]av{
			":v": &types.AttributeValueMemberM{Value: map[string]av{
				"spki": s(k.SPKI), "label": s(k.Label), "added_at": s(k.AddedAt),
			}},
			":max":     n(int64(max)),
			":removed": s(StatusRemoved),
		},
	})
	var cf *types.ConditionalCheckFailedException
	if errors.As(err, &cf) {
		return ErrTooMany
	}
	return err
}

// RemoveLanKey removes one; ErrNotFound if it isn't there.
func (d *Dynamo) RemoveLanKey(ctx context.Context, sub, id string) error {
	_, err := d.Client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                &d.PeopleTable,
		Key:                      map[string]av{"sub": s(sub)},
		UpdateExpression:         aws.String("REMOVE lan_keys.#k"),
		ConditionExpression:      aws.String("attribute_exists(lan_keys.#k)"),
		ExpressionAttributeNames: map[string]string{"#k": id},
	})
	return notFoundIfConditionFailed(err)
}

func lanProbeKey(door string) string { return "door-" + door + "#lanprobe" }

func (d *Dynamo) PutLanProbe(ctx context.Context, door string, p LanProbe) error {
	// An update, not a put: the API's role may only update settings items
	// (infra/main/api.tf), so it can never replace one whole.
	_, err := d.Client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                &d.SettingsTable,
		Key:                      map[string]av{"k": s(lanProbeKey(door))},
		UpdateExpression:         aws.String("SET #ok = :ok, #ms = :ms, at_ms = :at, #by = :by"),
		ExpressionAttributeNames: map[string]string{"#ok": "ok", "#ms": "ms", "#by": "by"},
		ExpressionAttributeValues: map[string]av{
			":ok": b(p.OK), ":ms": n(int64(p.MS)), ":at": n(p.AtMS), ":by": s(p.By),
		},
	})
	return err
}

func (d *Dynamo) GetLanProbe(ctx context.Context, door string) (*LanProbe, error) {
	out, err := d.Client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: &d.SettingsTable,
		Key:       map[string]av{"k": s(lanProbeKey(door))},
	})
	if err != nil || out.Item == nil {
		return nil, err
	}
	return &LanProbe{OK: isTrue(out.Item, "ok"), MS: num(out.Item, "ms"), AtMS: int64(num(out.Item, "at_ms")), By: str(out.Item, "by")}, nil
}
