package api

// The Dynamo store against a real DynamoDB engine (DynamoDB Local), with the
// tables made from the Terraform that makes the real ones. The handler tests
// use a fake store, which can't notice an expression DynamoDB rejects, a field
// that's written but never read back, or a call the Lambda's IAM policy doesn't
// allow; each of those has reached the live stack before.
//
//	DYNAMODB_ENDPOINT=http://localhost:8000 go test ./internal/api -run Dynamo
//
// scripts/test.sh starts one if Docker or Java is there. Without
// DYNAMODB_ENDPOINT these are skipped, except in CI, where that's a failure.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go/middleware"
)

const infraDir = "../../../infra/main/"

// -- just enough HCL ------------------------------------------------------------------

// tfBlocks returns the bodies of every `head {...}` in src, by the last label
// in head's match ("" if it has none).
func tfBlocks(src, head string) map[string]string {
	out := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^\s*`+head+`\s*\{`).FindAllStringSubmatchIndex(src, -1) {
		label := fmt.Sprint(len(out))
		if len(m) > 2 {
			label = src[m[2]:m[3]]
		}
		depth, end := 1, m[1]
		for ; depth > 0 && end < len(src); end++ {
			switch src[end] {
			case '{':
				depth++
			case '}':
				depth--
			}
		}
		out[label] = src[m[1] : end-1]
	}
	return out
}

func tfAttr(body, name string) string {
	m := regexp.MustCompile(`(?m)^\s*` + name + `\s*=\s*"([^"]*)"`).FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	return m[1]
}

func readInfra(t *testing.T) string {
	t.Helper()
	files, err := os.ReadDir(infraDir)
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".tf") {
			b, err := os.ReadFile(infraDir + f.Name())
			if err != nil {
				t.Fatal(err)
			}
			all.WriteString(strings.ReplaceAll(string(b), "\r\n", "\n") + "\n")
		}
	}
	return all.String()
}

// tfTables are the CreateTable inputs of infra/main, by Terraform label.
func tfTables(t *testing.T) map[string]*dynamodb.CreateTableInput {
	t.Helper()
	out := map[string]*dynamodb.CreateTableInput{}
	for label, body := range tfBlocks(readInfra(t), `resource "aws_dynamodb_table" "(\w+)"`) {
		in := &dynamodb.CreateTableInput{TableName: aws.String(tfAttr(body, "name")), BillingMode: types.BillingModePayPerRequest}
		for _, a := range tfBlocks(body, "attribute") {
			in.AttributeDefinitions = append(in.AttributeDefinitions, types.AttributeDefinition{
				AttributeName: aws.String(tfAttr(a, "name")), AttributeType: types.ScalarAttributeType(tfAttr(a, "type"))})
		}
		in.KeySchema = keySchema(tfAttr(body, "hash_key"), tfAttr(body, "range_key"))
		for _, g := range tfBlocks(body, "global_secondary_index") {
			var hash, rng string
			for _, k := range tfBlocks(g, "key_schema") {
				if tfAttr(k, "key_type") == "HASH" {
					hash = tfAttr(k, "attribute_name")
				} else {
					rng = tfAttr(k, "attribute_name")
				}
			}
			in.GlobalSecondaryIndexes = append(in.GlobalSecondaryIndexes, types.GlobalSecondaryIndex{
				IndexName: aws.String(tfAttr(g, "name")), KeySchema: keySchema(hash, rng),
				Projection: &types.Projection{ProjectionType: types.ProjectionType(tfAttr(g, "projection_type"))}})
		}
		out[label] = in
	}
	return out
}

func keySchema(hash, rng string) []types.KeySchemaElement {
	ks := []types.KeySchemaElement{{AttributeName: &hash, KeyType: types.KeyTypeHash}}
	if rng != "" {
		ks = append(ks, types.KeySchemaElement{AttributeName: &rng, KeyType: types.KeyTypeRange})
	}
	return ks
}

// -- the store ---------------------------------------------------------------------------

// testDynamo is a store on fresh tables, and the calls it makes, as
// "<terraform label> <IAM action>".
func testDynamo(t *testing.T) (*Dynamo, func() []string) {
	t.Helper()
	endpoint := os.Getenv("DYNAMODB_ENDPOINT")
	if endpoint == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("CI must run these: set DYNAMODB_ENDPOINT")
		}
		t.Skip("set DYNAMODB_ENDPOINT (a DynamoDB Local) to run the store tests; scripts/test.sh does")
	}
	var mu sync.Mutex
	labels, calls := map[string]string{}, map[string]bool{}
	note := func(table *string, action string) {
		mu.Lock()
		defer mu.Unlock()
		calls[labels[aws.ToString(table)]+" dynamodb:"+action] = true
	}
	record := middleware.InitializeMiddlewareFunc("record", func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		switch p := in.Parameters.(type) {
		case *dynamodb.GetItemInput:
			note(p.TableName, "GetItem")
		case *dynamodb.PutItemInput:
			note(p.TableName, "PutItem")
		case *dynamodb.UpdateItemInput:
			note(p.TableName, "UpdateItem")
		case *dynamodb.DeleteItemInput:
			note(p.TableName, "DeleteItem")
		case *dynamodb.QueryInput:
			note(p.TableName, "Query")
		case *dynamodb.ScanInput:
			note(p.TableName, "Scan")
		case *dynamodb.TransactWriteItemsInput: // IAM checks each item as its own action
			for _, it := range p.TransactItems {
				if it.Put != nil {
					note(it.Put.TableName, "PutItem")
				}
				if it.Update != nil {
					note(it.Update.TableName, "UpdateItem")
				}
			}
		default:
			t.Errorf("a call the IAM check doesn't know: %T", p)
		}
		return next.HandleInitialize(ctx, in)
	})
	options := dynamodb.Options{
		Region: "ca-central-1", BaseEndpoint: &endpoint,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	}
	admin := dynamodb.New(options)
	names := map[string]string{}
	for label, in := range tfTables(t) {
		name := fmt.Sprintf("%s-%d", *in.TableName, time.Now().UnixNano())
		in.TableName, names[label], labels[name] = &name, name, label
		if _, err := admin.CreateTable(t.Context(), in); err != nil {
			t.Fatalf("create %s: %v", label, err)
		}
		t.Cleanup(func() {
			_, _ = admin.DeleteTable(context.Background(), &dynamodb.DeleteTableInput{TableName: &name})
		})
	}
	options.APIOptions = append(options.APIOptions, func(s *middleware.Stack) error {
		return s.Initialize.Add(record, middleware.After)
	})
	d := &Dynamo{
		Client: dynamodb.New(options), TokensTable: names["tokens"], AuditTable: names["audit"], LimitsTable: names["limits"],
		PeopleTable: names["people"], EventsTable: names["events"], SettingsTable: names["settings"],
		PushTable: names["push"], HistoryTable: names["history"],
	}
	return d, func() []string { return slices.Sorted(maps.Keys(calls)) }
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func got[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		must(t, err)
		return v
	}
}

func same(t *testing.T, what string, have, want any) {
	t.Helper()
	if !reflect.DeepEqual(have, want) {
		t.Errorf("%s:\n got %+v\nwant %+v", what, have, want)
	}
}

// putRule writes an item the way an IoT rule does.
func putRule(t *testing.T, d *Dynamo, table string, item map[string]av) {
	t.Helper()
	opts := d.Client.Options()
	opts.APIOptions = opts.APIOptions[:0:0] // not one of the Lambda's calls
	_, err := dynamodb.New(opts).PutItem(t.Context(), &dynamodb.PutItemInput{TableName: &table, Item: item})
	must(t, err)
}

func f(v string) av { return &types.AttributeValueMemberN{Value: v} }

func TestDynamoVoiceKeys(t *testing.T) {
	d, _ := testDynamo(t)
	ctx := t.Context()
	k := Token{Hash: "h1", ID: "t-1", Name: "Dad's iPhone", Owner: "Dad", Scope: "close-only", CreatedAt: "2026-12-10T18:30:00Z"}
	must(t, d.PutToken(ctx, k))
	if d.PutToken(ctx, k) == nil {
		t.Error("the same key was stored twice")
	}
	same(t, "lookup", *got(d.LookupToken(ctx, "h1"))(t), k)
	if x := got(d.LookupToken(ctx, "nope"))(t); x != nil {
		t.Errorf("found %+v", x)
	}
	must(t, d.TouchToken(ctx, "h1", t0))
	if d.TouchToken(ctx, "nope", t0) == nil {
		t.Error("touching an unknown key made one")
	}
	for _, st := range []string{StatusRestricted, StatusActive, StatusRevoked} {
		must(t, d.SetTokenStatus(ctx, "t-1", st, t0))
		all := got(d.ListTokens(ctx))(t)
		if len(all) != 1 || keyStatus(all[0]) != st || all[0].LastUsedAt == "" {
			t.Errorf("%s: %+v", st, all)
		}
	}
	for _, id := range []string{"t-1", "t-unknown"} { // revoked is for good
		if err := d.SetTokenStatus(ctx, id, StatusActive, t0); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", id, err)
		}
	}
}

func command(id string, at time.Time) (CommandRecord, *Limit) {
	return CommandRecord{ID: id, Door: "1", Intent: "open", Outcome: OutcomeSent, TokenID: "t-1", Actor: "Mom", Owner: "Mom",
			Source: "app (Mom)", IP: "192.0.2.1", APIAt: at, IssuedAt: at},
		&Limit{Door: "1", Now: at, Cooldown: 3 * time.Second, HourlyMax: 3}
}

func TestDynamoCommandsAndLimits(t *testing.T) {
	d, _ := testDynamo(t)
	ctx := t.Context()
	start := func(id string, at time.Time) error {
		rec, lim := command(id, at)
		return d.StartCommand(ctx, rec, lim)
	}
	limited := func(err error, rule string, retry time.Duration) {
		t.Helper()
		var le *LimitError
		if !errors.As(err, &le) || le.Rule != rule || le.RetryAfter != retry {
			t.Errorf("got %+v, want %s in %s", err, rule, retry)
		}
	}
	must(t, start("c-1", t0))
	limited(start("c-2", t0.Add(time.Second)), "cooldown", 2*time.Second)
	if rec, _, _ := d.GetCommand(ctx, "c-2"); rec != nil {
		t.Error("a refused command was recorded as sent")
	}
	must(t, start("c-3", t0.Add(3*time.Second)))
	must(t, start("c-4", t0.Add(6*time.Second)))
	limited(start("c-5", t0.Add(9*time.Second)), "hourly", 30*time.Minute-9*time.Second)
	must(t, start("c-6", t0.Add(30*time.Minute))) // the next clock hour
	rec, _ := command("c-6", t0)
	if d.StartCommand(ctx, rec, nil) == nil {
		t.Error("the same id was recorded twice")
	}

	must(t, d.SetOutcome(ctx, "c-1", OutcomePublishFailed, t0.Add(50*time.Millisecond)))
	if d.SetOutcome(ctx, "c-unknown", OutcomeSent, t0) == nil {
		t.Error("an outcome made a command")
	}
	r, ack, err := d.GetCommand(ctx, "c-1")
	must(t, err)
	if ack != nil || r.Outcome != OutcomePublishFailed || !r.APIAt.Equal(t0) || r.Source != "app (Mom)" {
		t.Errorf("got %+v, ack %+v", r, ack)
	}
}

// Everything the Pi puts in an ack must come back out: motion_check was
// stored but never read, so the app couldn't say the camera hadn't checked.
func TestDynamoReadsTheWholeAck(t *testing.T) {
	d, _ := testDynamo(t)
	putRule(t, d, d.AuditTable, map[string]av{
		"id": s("c-1"), "kind": s("ack"), "ok": b(true), "code": s("pressed"), "message": s("pressed"), "state": s("UNKNOWN"),
		"received_at": f("1.5"), "done_at": f("2.5"), "bytes": f("3"), "capture_ms": f("4"), "upload_ms": f("5"),
		"motion_check": s("unavailable"), "motion_check_ms": f("13.6"),
	})
	_, ack, err := d.GetCommand(t.Context(), "c-1")
	must(t, err)
	v := reflect.ValueOf(*ack)
	for i := range v.NumField() {
		if v.Field(i).IsZero() {
			t.Errorf("Ack.%s is never read from the table", v.Type().Field(i).Name)
		}
	}
}

func TestDynamoOneOfManyTapsAtOnceWins(t *testing.T) {
	d, _ := testDynamo(t)
	errs := make([]error, 8)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			rec, lim := command(fmt.Sprintf("c-%d", i), t0)
			errs[i] = d.StartCommand(context.Background(), rec, lim)
		})
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		var le *LimitError
		if err == nil {
			won++
		} else if !errors.As(err, &le) {
			t.Errorf("a losing tap got %v, want a rate limit", err)
		}
	}
	if won != 1 {
		t.Errorf("%d of 8 taps went through", won)
	}
}

func TestDynamoPeople(t *testing.T) {
	d, _ := testDynamo(t)
	ctx := t.Context()
	mom := Person{Sub: "sub-mom", Name: "Mom", Email: "mom@example.com", Role: RoleFamily, Status: StatusActive, CreatedAt: "2026-12-10T18:30:00Z", Cats: DefaultCatAlerts}
	must(t, d.PutPerson(ctx, mom))
	same(t, "person", *got(d.LookupPerson(ctx, "sub-mom"))(t), mom)
	if p := got(d.LookupPerson(ctx, "nobody"))(t); p != nil {
		t.Errorf("found %+v", p)
	}
	same(t, "list", got(d.ListPeople(ctx))(t), []Person{mom})

	must(t, d.SetPINFailures(ctx, "sub-mom", 2, t0))
	if p := got(d.LookupPerson(ctx, "sub-mom"))(t); p.PINFails != 2 || !p.PINFailAt.Equal(t0) {
		t.Errorf("pin failures %+v", p)
	}
	must(t, d.SetGooglePIN(ctx, "sub-mom", "hash", t0))
	if p := got(d.LookupPerson(ctx, "sub-mom"))(t); p.GooglePIN != "hash" || p.PINFails != 0 {
		t.Errorf("pin set %+v", p)
	}
	must(t, d.SetGooglePIN(ctx, "sub-mom", "", t0))
	if p := got(d.LookupPerson(ctx, "sub-mom"))(t); p.GooglePIN != "" {
		t.Errorf("pin removed %+v", p)
	}

	key := func(i int) LanKey {
		return LanKey{ID: fmt.Sprintf("key-%d", i), SPKI: "c3BraQ", Label: "iPhone", AddedAt: fmt.Sprintf("2026-12-1%dT00:00:00Z", i)}
	}
	for i := range MaxLanKeys {
		must(t, d.AddLanKey(ctx, "sub-mom", key(i), MaxLanKeys))
	}
	must(t, d.AddLanKey(ctx, "sub-mom", key(0), MaxLanKeys)) // the same phone again
	if err := d.AddLanKey(ctx, "sub-mom", key(9), MaxLanKeys); !errors.Is(err, ErrTooMany) {
		t.Errorf("one too many: %v", err)
	}
	must(t, d.RemoveLanKey(ctx, "sub-mom", "key-1"))
	if err := d.RemoveLanKey(ctx, "sub-mom", "key-1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("removed twice: %v", err)
	}
	if p := got(d.LookupPerson(ctx, "sub-mom"))(t); len(p.LanKeys) != MaxLanKeys-1 || p.LanKeys[0] != key(0) {
		t.Errorf("lan keys %+v", p.LanKeys)
	}

	must(t, d.SetPersonStatus(ctx, "sub-mom", StatusRestricted, t0))
	must(t, d.SetPersonStatus(ctx, "sub-mom", StatusRemoved, t0))
	for what, err := range map[string]error{ // removed is for good, and nobody is made by an update
		"allow removed":   d.SetPersonStatus(ctx, "sub-mom", StatusActive, t0),
		"allow unknown":   d.SetPersonStatus(ctx, "nobody", StatusActive, t0),
		"pin removed":     d.SetGooglePIN(ctx, "sub-mom", "hash", t0),
		"pin fails":       d.SetPINFailures(ctx, "nobody", 1, t0),
		"lan key removed": d.AddLanKey(ctx, "sub-mom", key(1), MaxLanKeys),
		"lan key unknown": d.AddLanKey(ctx, "nobody", key(1), MaxLanKeys),
		"unlan unknown":   d.RemoveLanKey(ctx, "nobody", "key-1"),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v, want ErrNotFound", what, err)
		}
	}
}

func TestDynamoActivity(t *testing.T) {
	d, _ := testDynamo(t)
	ctx := t.Context()
	putRule(t, d, d.EventsTable, map[string]av{"door": s("1"), "since_ms": n(5000), "state": s("OPEN"), "source": s("local"), "reason": s("arrived")})
	putRule(t, d, d.EventsTable, map[string]av{"door": s("2"), "since_ms": n(5000), "state": s("OPEN")})
	add := func(id, intent, outcome string, at int64) {
		rec, _ := command(id, time.UnixMilli(at))
		rec.Intent, rec.Outcome = intent, outcome
		must(t, d.StartCommand(ctx, rec, nil))
	}
	add("s-1", intentSnapshot, OutcomeSent, 1000)
	add("l-1", intentLive, OutcomeSent, 2000)
	add("s-2", intentSnapshot, OutcomePublishFailed, 3000)
	add("c-1", "open", OutcomeSent, 4000) // the door's own event says it
	must(t, d.AuditAdmin(ctx, AdminRecord{ID: "a-1", Actor: "Safwan", Action: "key.create", Target: "t-1", Detail: "x", At: t0}))
	// What the IoT rule garaged_lan_audit_cmd writes (infra/main/lan.tf).
	putRule(t, d, d.AuditTable, map[string]av{
		"id": s("h-1"), "kind": s("cmd"), "door": s("1"), "intent": s("close"), "outcome": s("sent"), "actor": s("Mom"),
		"via": s("lan"), "api_at": n(6000), "code": s("pressed"), "ok": b(true), "approx": b(true),
	})
	evs := got(d.ListEvents(ctx, "1", 50))(t)
	slices.SortFunc(evs, func(a, b Event) int { return int(a.At - b.At) })
	same(t, "events", evs, []Event{
		{At: 1, Kind: "view", Source: "app (Mom)"},
		{At: 2, Kind: "live", Source: "app (Mom)"},
		{At: 5, Kind: "state", State: "OPEN", Source: "local", Reason: "arrived"},
		{At: 6, Kind: "lan", State: "close", Source: "Mom", Reason: "pressed", Approx: true},
	})
}

func TestDynamoCats(t *testing.T) {
	d, _ := testDynamo(t)
	ctx := t.Context()
	at := t0.UnixMilli()
	putRule(t, d, d.EventsTable, map[string]av{"door": s("1"), "since_ms": n(at), "state": s("CLOSED")}) // the same moment
	if !got(d.PutCat(ctx, "1", Cat{AtMS: at, Score: 0.81, Model: "m", Photo: true}))(t) || got(d.PutCat(ctx, "1", Cat{AtMS: at}))(t) {
		t.Error("the first is new, the second isn't")
	}
	got(d.PutCat(ctx, "1", Cat{AtMS: at + 1000}))(t)
	evs := got(d.ListEvents(ctx, "1", 50))(t)
	slices.SortFunc(evs, func(a, b Event) int { return strings.Compare(a.Kind+a.Photo, b.Kind+b.Photo) })
	same(t, "events", evs, []Event{
		{At: float64(at+1000) / 1000, Kind: "cat"},
		{At: float64(at) / 1000, Kind: "cat", Photo: catID(at)},
		{At: float64(at) / 1000, Kind: "state", State: "CLOSED"},
	})

	claim := func(after time.Duration) bool {
		return got(d.ClaimCatPush(ctx, "1", "sub-me", t0.Add(after), 30*time.Minute))(t)
	}
	same(t, "claims", []bool{claim(0), claim(29 * time.Minute), claim(30 * time.Minute), claim(31 * time.Minute)}, []bool{true, false, true, false})

	if !got(d.ClaimCatPush(ctx, "1", "sub-mom", t0, 30*time.Minute))(t) {
		t.Error("someone else's cooldown counted")
	}

	on, hours, cool := true, "23:00-05:00", 60
	for _, sub := range []string{"sub-me", "sub-mom", "sub-gone"} {
		must(t, d.PutPerson(ctx, Person{Sub: sub, Name: sub, Role: RoleFamily, Status: StatusActive}))
	}
	must(t, d.SetPersonStatus(ctx, "sub-gone", StatusRemoved, t0))
	old, cur, err := d.SetCatAlerts(ctx, "sub-mom", CatAlertsChange{On: &on, Hours: &hours}, t0)
	must(t, err)
	same(t, "before and after", []CatAlerts{old, cur}, []CatAlerts{DefaultCatAlerts, {On: true, Hours: hours, CooldownMin: 30}})
	_, cur, err = d.SetCatAlerts(ctx, "sub-mom", CatAlertsChange{CooldownMin: &cool}, t0)
	must(t, err)
	same(t, "the rest stays", cur, CatAlerts{On: true, Hours: hours, CooldownMin: 60})
	mom := got(d.LookupPerson(ctx, "sub-mom"))(t)
	if mom.Cats != cur || mom.Name != "sub-mom" || got(d.LookupPerson(ctx, "sub-me"))(t).Cats != DefaultCatAlerts {
		t.Errorf("stored %+v", mom)
	}
	for _, sub := range []string{"sub-gone", "sub-nobody"} {
		if _, _, err := d.SetCatAlerts(ctx, sub, CatAlertsChange{On: &on}, t0); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", sub, err)
		}
	}
}

func TestDynamoSettingsAndAlerts(t *testing.T) {
	d, _ := testDynamo(t)
	ctx := t.Context()
	same(t, "defaults", got(d.GetSettings(ctx, "1"))(t), DefaultSettings)
	m := 45
	old, cur, err := d.UpdateSettings(ctx, "1", SettingsChange{OpenAlertMin: &m}, "Safwan", t0)
	must(t, err)
	if old != DefaultSettings || cur.OpenAlertMin != 45 || cur.OpenReminderMin != DefaultSettings.OpenReminderMin {
		t.Errorf("old %+v cur %+v", old, cur)
	}
	same(t, "settings", got(d.GetSettings(ctx, "1"))(t), cur)

	probe := LanProbe{OK: true, MS: 140, AtMS: 5, By: "Mom"}
	if p := got(d.GetLanProbe(ctx, "1"))(t); p != nil {
		t.Errorf("a probe already: %+v", p)
	}
	must(t, d.PutLanProbe(ctx, "1", probe))
	same(t, "probe", *got(d.GetLanProbe(ctx, "1"))(t), probe)

	none := got(d.GetAlertState(ctx, "1"))(t)
	first := AlertState{Exists: true, StateSinceMS: 1, SentAtMS: 2, Count: 1}
	second := AlertState{Exists: true, StateSinceMS: 1, SentAtMS: 3, Count: 2}
	claims := []struct {
		prev, next AlertState
		won        bool
	}{{none, first, true}, {none, first, false}, {first, second, true}, {first, second, false}}
	for i, c := range claims {
		if won := got(d.ClaimAlert(ctx, "1", c.prev, c.next))(t); won != c.won {
			t.Errorf("alert claim %d: %v", i, won)
		}
	}
	same(t, "alert", got(d.GetAlertState(ctx, "1"))(t), second)

	same(t, "no presence", got(d.GetPresence(ctx, "1"))(t), Presence{})
	putRule(t, d, d.SettingsTable, map[string]av{"k": s("door-1#presence"), "event": s("disconnected"), "at_ms": n(7)})
	same(t, "presence", got(d.GetPresence(ctx, "1"))(t), Presence{Event: "disconnected", AtMS: 7})

	unknown := got(d.GetLinkState(ctx, "1"))(t)
	off := LinkState{Exists: true, Offline: true, SinceMS: 7}
	if !got(d.ClaimLink(ctx, "1", unknown, off))(t) || got(d.ClaimLink(ctx, "1", unknown, off))(t) {
		t.Error("the first offline must be claimed exactly once")
	}
	same(t, "link", got(d.GetLinkState(ctx, "1"))(t), off)
}

func TestDynamoPushSubscriptions(t *testing.T) {
	d, _ := testDynamo(t)
	ctx := t.Context()
	mom := PushSub{Person: "sub-mom", ID: "1", Endpoint: "https://web.push.apple.com/x", P256dh: "p", Auth: "a", Device: "iPhone", SavedAt: t0.Local()}
	dad := mom
	dad.Person, dad.ID = "sub-dad", "2"
	must(t, d.PutPushSub(ctx, mom))
	must(t, d.PutPushSub(ctx, dad))
	list := got(d.ListPushSubs(ctx, "sub-mom"))(t)
	if len(list) != 1 || !list[0].SavedAt.Equal(t0) {
		t.Fatalf("got %+v", list)
	}
	list[0].SavedAt = mom.SavedAt
	same(t, "sub", list[0], mom)
	must(t, d.DeletePushSub(ctx, "sub-mom", "1"))
	must(t, d.DeletePushSub(ctx, "sub-mom", "1")) // already gone is fine
	if all := got(d.ListPushSubs(ctx, ""))(t); len(all) != 1 || all[0].Person != "sub-dad" {
		t.Errorf("got %+v", all)
	}
}

func TestDynamoTravel(t *testing.T) {
	d, _ := testDynamo(t)
	ctx := t.Context()
	putRule(t, d, d.HistoryTable, map[string]av{"k": s("door-1#move"), "t": n(1000), "dir": s("up"), "result": s("arrived"), "travel_s": f("12.85")})
	putRule(t, d, d.HistoryTable, map[string]av{"k": s("door-1#wan"), "t": n(2000)})
	must(t, d.SetMoveTemp(ctx, "1", 1000, -7.3))
	if d.SetMoveTemp(ctx, "1", 9999, 1) == nil {
		t.Error("a temperature made a move")
	}
	c := -7.3
	same(t, "moves", got(d.ListMoves(ctx, "1"))(t), []Move{{AtMS: 1000, Dir: "up", Result: "arrived", TravelS: 12.85, OutdoorC: &c}})

	st := got(d.GetTravel(ctx, "1"))(t)
	if !got(d.SaveTravel(ctx, "1", st))(t) || got(d.SaveTravel(ctx, "1", st))(t) {
		t.Error("a stale save must lose")
	}
	if next := got(d.GetTravel(ctx, "1"))(t); next.Rev != st.Rev+1 || !got(d.SaveTravel(ctx, "1", next))(t) {
		t.Errorf("rev %d", next.Rev)
	}
}

// -- IAM: each Lambda may make every call its store makes --------------------------------------

// allowed are a role's DynamoDB permissions, as "<terraform label> <action>".
func allowed(t *testing.T, role string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, body := range tfBlocks(readInfra(t), `resource "aws_iam_role_policy" "(\w+)"`) {
		if !regexp.MustCompile(`role\s*=\s*aws_iam_role\.` + role + `\.id`).MatchString(body) {
			continue
		}
		// Statements are plain objects inside a list; none holds another "Action".
		for _, st := range regexp.MustCompile(`(?s)Action\s*=\s*(\[[^\]]*\]|"[^"]*")\s*\n\s*Resource\s*=\s*(\[[^\]]*\]|[^\n]*)`).FindAllStringSubmatch(body, -1) {
			for _, a := range regexp.MustCompile(`dynamodb:\w+`).FindAllString(st[1], -1) {
				for _, tb := range regexp.MustCompile(`aws_dynamodb_table\.(\w+)\.arn`).FindAllStringSubmatch(st[2], -1) {
					out[tb[1]+" "+a] = true
				}
			}
		}
	}
	return out
}

func TestDynamoCallsAreAllowedByIAM(t *testing.T) {
	sub, hash, ctx, m := "sub-1", "h1", t.Context(), 30
	rec, lim := command("c-1", t0)
	person := Person{Sub: sub, Name: "Mom", Email: "m@example.com", Role: RoleFamily, Status: StatusActive, CreatedAt: "x"}
	// Every method of Store and AlertStore; only the calls matter here.
	run := map[string]func(d *Dynamo){
		"PutToken": func(d *Dynamo) {
			_ = d.PutToken(ctx, Token{Hash: hash, ID: "t-1", Name: "n", Owner: "o", Scope: "operate", CreatedAt: "x"})
		},
		"LookupToken": func(d *Dynamo) { _, _ = d.LookupToken(ctx, hash) },
		"TouchToken":  func(d *Dynamo) { _ = d.TouchToken(ctx, hash, t0) },
		"ListTokens":  func(d *Dynamo) { _, _ = d.ListTokens(ctx) },
		"SetTokenStatus": func(d *Dynamo) {
			_ = d.PutToken(ctx, Token{Hash: hash, ID: "t-1"})
			_ = d.SetTokenStatus(ctx, "t-1", StatusRestricted, t0)
		},
		"StartCommand":    func(d *Dynamo) { _ = d.StartCommand(ctx, rec, lim); _ = d.StartCommand(ctx, rec, nil) },
		"SetOutcome":      func(d *Dynamo) { _ = d.SetOutcome(ctx, "c-1", OutcomeSent, t0) },
		"GetCommand":      func(d *Dynamo) { _, _, _ = d.GetCommand(ctx, "c-1") },
		"PutPerson":       func(d *Dynamo) { _ = d.PutPerson(ctx, person) },
		"LookupPerson":    func(d *Dynamo) { _, _ = d.LookupPerson(ctx, sub) },
		"ListPeople":      func(d *Dynamo) { _, _ = d.ListPeople(ctx) },
		"SetPersonStatus": func(d *Dynamo) { _ = d.SetPersonStatus(ctx, sub, StatusActive, t0) },
		"AuditAdmin":      func(d *Dynamo) { _ = d.AuditAdmin(ctx, AdminRecord{ID: "a", At: t0}) },
		"ListEvents":      func(d *Dynamo) { _, _ = d.ListEvents(ctx, "1", 50) },
		"GetSettings":     func(d *Dynamo) { _, _ = d.GetSettings(ctx, "1") },
		"UpdateSettings":  func(d *Dynamo) { _, _, _ = d.UpdateSettings(ctx, "1", SettingsChange{OpenAlertMin: &m}, "x", t0) },
		"PutPushSub":      func(d *Dynamo) { _ = d.PutPushSub(ctx, PushSub{Person: sub, ID: "1"}) },
		"DeletePushSub":   func(d *Dynamo) { _ = d.DeletePushSub(ctx, sub, "1") },
		"ListPushSubs":    nil, // below: the API reads one person's, the alerts everyone's
		"SetGooglePIN":    func(d *Dynamo) { _ = d.SetGooglePIN(ctx, sub, "x", t0) },
		"SetPINFailures":  func(d *Dynamo) { _ = d.SetPINFailures(ctx, sub, 1, t0) },
		"AddLanKey":       func(d *Dynamo) { _ = d.PutPerson(ctx, person); _ = d.AddLanKey(ctx, sub, LanKey{ID: "k"}, 5) },
		"RemoveLanKey":    func(d *Dynamo) { _ = d.RemoveLanKey(ctx, sub, "k") },
		"SetCatAlerts":    func(d *Dynamo) { _, _, _ = d.SetCatAlerts(ctx, sub, CatAlertsChange{}, t0) },
		"PutLanProbe":     func(d *Dynamo) { _ = d.PutLanProbe(ctx, "1", LanProbe{}) },
		"GetLanProbe":     func(d *Dynamo) { _, _ = d.GetLanProbe(ctx, "1") },
		"GetPresence":     func(d *Dynamo) { _, _ = d.GetPresence(ctx, "1") },
		"GetLinkState":    func(d *Dynamo) { _, _ = d.GetLinkState(ctx, "1") },
		"ClaimLink":       func(d *Dynamo) { _, _ = d.ClaimLink(ctx, "1", LinkState{}, LinkState{Offline: true}) },
		"GetAlertState":   func(d *Dynamo) { _, _ = d.GetAlertState(ctx, "1") },
		"ClaimAlert":      func(d *Dynamo) { _, _ = d.ClaimAlert(ctx, "1", AlertState{}, AlertState{Count: 1}) },
		"ListMoves":       func(d *Dynamo) { _, _ = d.ListMoves(ctx, "1") },
		"SetMoveTemp":     func(d *Dynamo) { _ = d.SetMoveTemp(ctx, "1", 1, 1) },
		"GetTravel":       func(d *Dynamo) { _, _ = d.GetTravel(ctx, "1") },
		"PutCat":          func(d *Dynamo) { _, _ = d.PutCat(ctx, "1", Cat{AtMS: 1}) },
		"ClaimCatPush":    func(d *Dynamo) { _, _ = d.ClaimCatPush(ctx, "1", sub, t0, time.Hour) },
		"SaveTravel":      func(d *Dynamo) { _, _ = d.SaveTravel(ctx, "1", TravelState{}) },
	}
	for _, role := range []struct {
		name  string
		store reflect.Type
		subs  string // whose push subscriptions it lists
		skip  []string
	}{
		{"api", reflect.TypeFor[Store](), sub, []string{"SetMoveTemp"}}, // the daily check's
		{"alerts", reflect.TypeFor[AlertStore](), "", nil},
	} {
		t.Run(role.name, func(t *testing.T) {
			d, calls := testDynamo(t)
			for i := range role.store.NumMethod() {
				name := role.store.Method(i).Name
				fn, known := run[name]
				if name == "ListPushSubs" {
					fn = func(d *Dynamo) { _, _ = d.ListPushSubs(ctx, role.subs) }
				}
				if !known {
					t.Errorf("%s is new: add it here, so its IAM permission is checked", name)
				} else if !slices.Contains(role.skip, name) {
					fn(d)
				}
			}
			may := allowed(t, role.name)
			if len(may) == 0 {
				t.Fatal("found no DynamoDB permissions in the Terraform")
			}
			for _, call := range calls() {
				if !may[call] {
					t.Errorf("garaged-%s calls %q, which its IAM policy doesn't allow", role.name, call)
				}
			}
		})
	}
}
