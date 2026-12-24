package api

// A tap, end to end, without AWS or a garage: this package's Handler and
// Dynamo store on one side, the Pi's own daemon on simulated hardware
// (device/tests/pi_bridge.py) on the other, and between them the topics, IoT
// policies and IoT rules exactly as infra/main defines them. It catches what
// no single component's tests can: a field the Pi sends that a rule drops, a
// topic the policy refuses, a code the API has no words for.
//
//	DYNAMODB_ENDPOINT=http://localhost:8000 GARAGED_PYTHON=<python with device/ installed> go test -run EndToEnd ./internal/api

import (
	"bufio"
	"context"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// -- IoT rules ----------------------------------------------------------------------------

type iotRule struct {
	name, topic, table string
	fields             [][2]string // expression, name
	where              []string
}

var expandTF = strings.NewReplacer("${var.topic_prefix}", "garage/door-1", "${local.door}", "1", "${var.thing_name}", "garage-door-1")

// iotRules reads every aws_iot_topic_rule that isn't a metric or a presence event.
func iotRules(t *testing.T) []iotRule {
	t.Helper()
	src := readInfra(t)
	var out []iotRule
	for name, body := range tfBlocks(src, `resource "aws_iot_topic_rule" "(\w+)"`) {
		table := regexp.MustCompile(`aws_dynamodb_table\.(\w+)\.name`).FindStringSubmatch(body)
		sql := regexp.MustCompile(`^SELECT (.+) FROM '(.+?)' WHERE (.+)$`).FindStringSubmatch(expandTF.Replace(tfAttr(body, "sql")))
		if table == nil || sql == nil || strings.HasPrefix(sql[2], "$aws/events") {
			continue
		}
		r := iotRule{name: name, topic: sql[2], table: table[1], where: strings.Split(sql[3], " AND ")}
		for _, f := range strings.Split(sql[1], ", ") {
			expr, as, ok := strings.Cut(f, " AS ")
			if !ok {
				as = expr
			}
			r.fields = append(r.fields, [2]string{expr, as})
		}
		out = append(out, r)
	}
	if len(out) != 6 { // acks, events, moves, wan, two for home access
		t.Fatalf("read %d rules from infra/main; is one written in a way this test can't read?", len(out))
	}
	return out
}

// field finds a.b.c in a message.
func field(doc map[string]any, path string) (any, bool) {
	var v any = doc
	for _, k := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = m[k]; !ok {
			return nil, false
		}
	}
	return v, true
}

var (
	floorTimes = regexp.MustCompile(`^floor\(([\w.]+) \* (\d+)\)$`)
	floorStamp = regexp.MustCompile(`^floor\(timestamp\(\) / 1000\) \+ (\d+)$`)
	startsWith = regexp.MustCompile(`^startswith\((\w+), '(.*)'\)$`)
	notMissing = regexp.MustCompile(`^NOT (isNull|isUndefined)\(([\w.]+)\)$`)
)

// apply runs a rule on a message: the item it writes, or nil. seen collects
// the message fields the rule found. Only the SQL the rules use is known;
// anything else fails the test.
func (r iotRule) apply(t *testing.T, doc map[string]any, now time.Time, seen map[string]bool) map[string]any {
	t.Helper()
	for _, w := range r.where {
		if m := notMissing.FindStringSubmatch(w); m != nil {
			if v, ok := field(doc, m[2]); (m[1] == "isUndefined" && !ok) || (m[1] == "isNull" && ok && v == nil) {
				return nil
			}
		} else if m := startsWith.FindStringSubmatch(w); m != nil {
			if v, _ := field(doc, m[1]); !strings.HasPrefix(fmt.Sprint(v), m[2]) {
				return nil
			}
		} else {
			t.Fatalf("%s: WHERE %s isn't supported here", r.name, w)
		}
	}
	item := map[string]any{}
	for _, f := range r.fields {
		expr, as := f[0], f[1]
		if strings.HasPrefix(expr, "'") {
			item[as] = strings.Trim(expr, "'")
		} else if expr == "timestamp()" {
			item[as] = now.UnixMilli()
		} else if m := floorStamp.FindStringSubmatch(expr); m != nil {
			add, _ := strconv.ParseInt(m[1], 10, 64)
			item[as] = now.Unix() + add
		} else {
			path, times := expr, 0.0
			if m := floorTimes.FindStringSubmatch(expr); m != nil {
				path = m[1]
				times, _ = strconv.ParseFloat(m[2], 64)
			} else if !regexp.MustCompile(`^[\w.]+$`).MatchString(expr) {
				t.Fatalf("%s: SELECT %s isn't supported here", r.name, expr)
			}
			v, ok := field(doc, path)
			if !ok {
				continue // IoT leaves the attribute out
			}
			seen[path] = true
			if times != 0 {
				v = int64(v.(float64) * times)
			}
			item[as] = v
		}
	}
	return item
}

// toAV stores a JSON value the way the dynamodbv2 action does.
func toAV(v any) av {
	switch v := v.(type) {
	case string:
		return s(v)
	case bool:
		return b(v)
	case nil:
		return &types.AttributeValueMemberNULL{Value: true}
	case float64:
		return f(strconv.FormatFloat(v, 'f', -1, 64))
	default:
		return f(fmt.Sprint(v))
	}
}

// -- the garage -----------------------------------------------------------------------------

// pi is the daemon, and IoT Core around it.
type pi struct {
	t       *testing.T
	in      io.Writer
	out     *bufio.Scanner
	store   *Dynamo
	rules   []iotRule
	allowed map[string][]string // "publish"/"subscribe" -> topics the Pi's policies allow
	seen    map[string]map[string]bool
	sent    map[string][]map[string]any // everything published, by topic
	now     time.Time
	shadow  map[string]any
	presses int
	dropped bool // the link is down: messages to the Pi go nowhere (clean session)
}

type piReply struct {
	Now        float64           `json:"now"`
	Presses    int               `json:"presses"`
	Published  []json.RawMessage `json:"published"`
	Subscribed []string          `json:"subscribed"`
	Reply      map[string]any    `json:"reply"`
}

func startPi(t *testing.T, store *Dynamo, start string) *pi {
	t.Helper()
	python := os.Getenv("GARAGED_PYTHON")
	if python == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("CI must run this: set GARAGED_PYTHON")
		}
		t.Skip("set GARAGED_PYTHON (a Python with device/ installed) to run the end-to-end tests; scripts/test.sh does")
	}
	cmd := exec.Command(python, "../../../device/tests/pi_bridge.py", start)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	must(t, err)
	out, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Wait() })
	p := &pi{t: t, in: in, out: bufio.NewScanner(out), store: store, rules: iotRules(t), allowed: piTopics(t),
		seen: map[string]map[string]bool{}, sent: map[string][]map[string]any{}}
	p.out.Buffer(nil, 1<<20)
	for _, r := range p.rules {
		p.seen[r.name] = map[string]bool{}
	}
	p.connect()
	return p
}

// piTopics reads what the device certificate may publish and subscribe to.
func piTopics(t *testing.T) map[string][]string {
	t.Helper()
	src := strings.ReplaceAll(readInfra(t), "${local.shadow}", "$aws/things/garage-door-1/shadow")
	list := func(name string) []string {
		m := regexp.MustCompile(`(?s)\n  ` + name + ` = \[(.*?)\n  \]`).FindStringSubmatch(src)
		if m == nil {
			t.Fatalf("no local %s in infra/main", name)
		}
		var out []string
		for _, q := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[1], -1) {
			out = append(out, expandTF.Replace(q[1]))
		}
		return out
	}
	out := map[string][]string{"subscribe": list("listen"), "publish": list("publish")}
	for _, policy := range tfBlocks(src, `resource "aws_iot_policy" "(\w+)"`) {
		for kind, re := range map[string]string{"subscribe": `topicfilter/([^"]+)"`, "publish": `"iot:Publish"\s*\n\s*Resource = "\$\{local.arn\}:topic/([^"]+)"`} {
			for _, m := range regexp.MustCompile(re).FindAllStringSubmatch(policy, -1) {
				out[kind] = append(out[kind], expandTF.Replace(m[1]))
			}
		}
	}
	return out
}

func (p *pi) do(op string, args map[string]any) map[string]any {
	p.t.Helper()
	req := map[string]any{"op": op}
	maps.Copy(req, args)
	b, _ := json.Marshal(req)
	if _, err := p.in.Write(append(b, '\n')); err != nil {
		p.t.Fatalf("the daemon stopped: %v", err)
	}
	if !p.out.Scan() {
		p.t.Fatalf("the daemon stopped after %s", b)
	}
	var r piReply
	must(p.t, json.Unmarshal(p.out.Bytes(), &r))
	p.now, p.presses = time.UnixMicro(int64(r.Now*1e6)), r.Presses
	for _, topic := range r.Subscribed {
		if !slices.Contains(p.allowed["subscribe"], topic) {
			p.t.Errorf("the Pi subscribes to %s, which its policy doesn't allow: IoT Core would drop the connection", topic)
		}
	}
	for _, raw := range r.Published {
		var topic string
		var doc map[string]any
		must(p.t, json.Unmarshal(raw, &[]any{&topic, &doc}))
		p.published(topic, doc)
	}
	return r.Reply
}

// published is IoT Core receiving a message: policy, shadow, rules.
func (p *pi) published(topic string, doc map[string]any) {
	p.t.Helper()
	if !slices.Contains(p.allowed["publish"], topic) {
		p.t.Errorf("the Pi publishes to %s, which its policy doesn't allow", topic)
	}
	p.sent[topic] = append(p.sent[topic], doc)
	shadow := "$aws/things/garage-door-1/shadow"
	switch topic {
	case shadow + "/get":
		if p.shadow == nil {
			p.deliver(shadow+"/get/rejected", []byte(`{"code":404}`))
			return
		}
		b, _ := json.Marshal(map[string]any{"state": map[string]any{"reported": p.shadow}})
		p.deliver(shadow+"/get/accepted", b)
	case shadow + "/update":
		if p.shadow == nil {
			p.shadow = map[string]any{}
		}
		reported, _ := field(doc, "state.reported")
		for k, v := range reported.(map[string]any) {
			if p.shadow[k] = v; v == nil {
				delete(p.shadow, k)
			}
		}
		topic = shadow + "/update/accepted"
	}
	for _, r := range p.rules {
		if r.topic != topic {
			continue
		}
		if row := r.apply(p.t, doc, p.now, p.seen[r.name]); row != nil {
			item := map[string]av{}
			for k, v := range row {
				item[k] = toAV(v)
			}
			table := map[string]string{"audit": p.store.AuditTable, "events": p.store.EventsTable, "history": p.store.HistoryTable}[r.table]
			putRule(p.t, p.store, table, item)
		}
	}
}

func (p *pi) deliver(topic string, payload []byte) {
	p.t.Helper()
	p.do("deliver", map[string]any{"topic": topic, "payload": base64.StdEncoding.EncodeToString(payload)})
}

func (p *pi) advance(s float64)  { p.t.Helper(); p.do("advance", map[string]any{"s": s}) }
func (p *pi) connect()           { p.t.Helper(); p.dropped = false; p.do("connect", nil) }
func (p *pi) drop()              { p.t.Helper(); p.dropped = true; p.do("drop", nil) }
func (p *pi) camera(says string) { p.t.Helper(); p.do("camera", map[string]any{"says": says}) }

// Publish and Shadow make it the API's DoorLink.
func (p *pi) Publish(_ context.Context, topic string, payload []byte) error {
	if !p.dropped {
		p.deliver(topic, payload)
	}
	return nil
}

func (p *pi) PublishRetained(ctx context.Context, topic string, payload []byte) error {
	return p.Publish(ctx, topic, payload)
}

func (p *pi) Shadow(context.Context) ([]byte, error) {
	if p.shadow == nil {
		return nil, ErrNoShadow
	}
	return json.Marshal(map[string]any{"state": map[string]any{"reported": p.shadow}})
}

type garage struct {
	*pi
	h *Handler
}

func newGarage(t *testing.T, start string) garage {
	t.Helper()
	store, _ := testDynamo(t)
	p := startPi(t, store, start)
	h := &Handler{
		Cfg: DefaultConfig(), Store: store, Door: p, Photos: &fakePhotos{}, Verifier: fakeVerifier{}, LanRPID: "app.example",
		Log: slog.New(slog.DiscardHandler), Now: func() time.Time { return p.now },
		Sleep: func(_ context.Context, d time.Duration) error { p.advance(d.Seconds()); return nil },
	}
	must(t, store.PutPerson(t.Context(), Person{Sub: "sub-mom", Name: "Mom", Email: "mom@example.com", Role: RoleFamily, Status: StatusActive}))
	must(t, store.PutToken(t.Context(), Token{Hash: HashToken(siri), ID: "t-1", Name: "Mom's iPhone", Owner: "Mom", Scope: "operate"}))
	return garage{p, h}
}

const (
	app  = "jwt:sub-mom"
	siri = goodToken
)

func (g garage) call(token, method, path string, params map[string]string, body string) map[string]any {
	g.t.Helper()
	req := request(method, path, token, body)
	req.RequestContext.TimeEpoch = g.now.UnixMilli()
	maps.Copy(req.PathParameters, params)
	status, out, _ := call(g.t, g.h, req)
	if status >= 500 {
		g.t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	out["http"] = status
	return out
}

// tap sends a command and returns the Pi's answer, as the caller sees it.
func (g garage) tap(token, body string) map[string]any {
	g.t.Helper()
	r := g.call(token, "POST", "/doors/{door}/commands", nil, body)
	if r["http"] != 202 && r["http"] != 200 {
		return r
	}
	res := g.call(token, "GET", "/doors/{door}/commands/{id}", map[string]string{"id": r["id"].(string)}, "")
	ack, _ := res["ack"].(map[string]any)
	if ack == nil {
		return map[string]any{"code": "no answer"}
	}
	ack["speech"] = r["speech"]
	return ack
}

func (g garage) expect(what string, got map[string]any, code string, state DoorStateName) {
	g.t.Helper()
	s := g.call(app, "GET", "/doors/{door}/status", nil, "")
	if got["code"] != code || s["state"] != string(state) {
		g.t.Errorf("%s: got %v, door %v; want %s, %s", what, got, s["state"], code, state)
	}
}

// DoorStateName is a door state as the Pi names it.
type DoorStateName string

// -- the tests --------------------------------------------------------------------------------

func TestEndToEndEveryTapReachesTheDoorAndBack(t *testing.T) {
	g := newGarage(t, "closed")
	g.expect("close when closed", g.tap(app, `{"intent":"close"}`), "noop", "CLOSED")
	if g.presses != 0 {
		t.Fatal("a close moved a closed door")
	}
	g.advance(3)
	g.expect("open", g.tap(app, `{"intent":"open"}`), "pressed", "OPENING")
	if s := g.call(app, "GET", "/doors/{door}/status", nil, ""); s["source"] != "app (Mom)" || s["online"] != true {
		t.Errorf("status %v", s)
	}
	g.expect("a second tap at once", map[string]any{"code": g.tap(app, `{"intent":"open"}`)["error"]}, "rate_limited", "OPENING")
	g.advance(14)
	g.expect("open when open", g.tap(siri, `{"intent":"open"}`), "noop", "OPEN")
	g.advance(3)
	siriCloses := g.tap(siri, `{"intent":"close"}`)
	g.expect("Siri closes", siriCloses, "pressed", "CLOSING")
	if siriCloses["speech"] != "Closing the garage." {
		t.Errorf("Siri says %q", siriCloses["speech"])
	}
	g.advance(3)
	g.expect("the app's Reverse", g.tap(app, `{"intent":"stop"}`), "pressed", "OPENING")
	g.advance(14)

	// The photo eye: the door comes back up by itself. Voice can't close it
	// until someone who can see it does.
	g.tap(app, `{"intent":"close"}`)
	g.advance(4)
	g.do("wall_button", nil) // reversed by the opener, not by us
	g.advance(14)
	paused := g.tap(siri, `{"intent":"close"}`)
	g.expect("Siri after a reversal", paused, "paused", "OPEN")
	g.advance(3)
	g.expect("the app after a reversal", g.tap(app, `{"intent":"close"}`), "pressed", "CLOSING")
	g.advance(14)

	// Part-way, where the camera has a say.
	g.tap(app, `{"intent":"open"}`)
	g.advance(5)
	g.expect("stop", g.tap(app, `{"intent":"stop"}`), "pressed", "PARTIAL")
	g.camera("moving")
	g.advance(4)
	g.expect("press while it moves", g.tap(app, `{"intent":"press"}`), "moving", "PARTIAL")
	g.camera("unavailable")
	g.advance(4)
	blind := g.tap(app, `{"intent":"press"}`)
	if blind["code"] != "pressed" || blind["motion_check"] != "unavailable" {
		t.Errorf("a press the camera couldn't check: %v", blind)
	}
	g.advance(14)

	// Activity and maintenance see all of it.
	events := g.call(app, "GET", "/doors/{door}/events", nil, "")["events"].([]any)
	if len(events) < 10 {
		t.Errorf("%d events in Activity", len(events))
	}
	moves, err := g.store.ListMoves(t.Context(), "1")
	must(t, err)
	if len(moves) < 4 || moves[0].Dir != "up" || moves[0].TravelS < 10 {
		t.Errorf("moves %+v", moves)
	}
	g.everyFieldArrives("acks", "bytes", "capture_ms", "upload_ms") // a snapshot's; below
	g.everyFieldArrives("events")
	g.everyFieldArrives("moves", "cpu_c") // a real Pi's
	for hop := range tfHops(t) {
		if !slices.ContainsFunc(g.sent["garage/door-1/timings"], func(m map[string]any) bool { _, ok := m[hop]; return ok }) {
			t.Errorf("no timings message ever had %s", hop)
		}
	}
}

// everyFieldArrives fails if a rule selects a field no message had: the Pi
// renamed it, or the rule is wrong. `not` are the ones this test can't make.
func (p *pi) everyFieldArrives(rule string, not ...string) {
	p.t.Helper()
	for _, r := range p.rules {
		if r.name != rule {
			continue
		}
		for _, f := range r.fields {
			path := f[0]
			if m := floorTimes.FindStringSubmatch(path); m != nil {
				path = m[1]
			}
			if strings.ContainsAny(path, "'(") || p.seen[rule][path] || slices.Contains(not, path) {
				continue
			}
			p.t.Errorf("rule %s stores %q, but the Pi never sent it", rule, path)
		}
		return
	}
	p.t.Errorf("no rule %s", rule)
}

func tfHops(t *testing.T) map[string]bool {
	out := map[string]bool{}
	for _, body := range tfBlocks(strings.Replace(readInfra(t), "hops = {", "hops {", 1), "hops") {
		for _, m := range regexp.MustCompile(`(?m)^\s*(\w+_ms)\s*=`).FindAllStringSubmatch(body, -1) {
			out[m[1]] = true
		}
	}
	if len(out) < 7 {
		t.Fatalf("read %d hops", len(out))
	}
	return out
}

func TestEndToEndNothingMovesLate(t *testing.T) {
	g := newGarage(t, "closed")
	// Sent while the Pi is offline: gone, not saved up.
	g.drop()
	g.expect("offline", g.tap(app, `{"intent":"open"}`), "no answer", "CLOSED")
	g.advance(45)
	g.connect()
	g.advance(1)
	// Held up on the way for longer than it's good for.
	late := *g.h
	late.Now = func() time.Time { return g.now.Add(-11 * time.Second) }
	r := garage{g.pi, &late}.call(app, "POST", "/doors/{door}/commands", nil, `{"intent":"open"}`)
	res := g.call(app, "GET", "/doors/{door}/commands/{id}", map[string]string{"id": r["id"].(string)}, "")
	if ack := res["ack"].(map[string]any); ack["code"] != "expired" {
		t.Errorf("a late command: %v", ack)
	}
	if g.presses != 0 {
		t.Fatal("the door moved")
	}
	g.everyFieldArrives("wan", "wifi_drops") // a real Pi's
	if n := len(g.sent["garage/door-1/wan"]); n != 1 {
		t.Errorf("%d outages logged", n)
	}
}

func TestEndToEndSnapshot(t *testing.T) {
	g := newGarage(t, "closed")
	r := g.call(app, "POST", "/doors/{door}/snapshots", nil, "")
	res := g.call(app, "GET", "/doors/{door}/snapshots/{id}", map[string]string{"id": r["id"].(string)}, "")
	if res["status"] != "ready" || res["url"] == nil {
		t.Errorf("got %v", res)
	}
	g.everyFieldArrives("acks", "motion_check", "motion_check_ms")
}

func TestEndToEndHomeAccess(t *testing.T) {
	g := newGarage(t, "closed")
	const key = "AAAAAAAAAAAAAAAAAAAAAA"
	lan := func(id, intent string) map[string]any {
		return g.do("lan", map[string]any{"request": map[string]any{"op": "command", "id": id, "intent": intent, "person": "sub-mom", "key": key}})
	}
	if r := lan("h-0000000000", "open"); r["ok"] != false {
		t.Fatalf("a phone nobody added: %v", r)
	}
	if r := g.call(app, "POST", "/me/lan-keys", nil, `{"id":"`+key+`","spki":"`+ecSPKI(t, elliptic.P256())+`","label":"iPhone app"}`); r["http"] != 201 {
		t.Fatalf("turning it on: %v", r)
	}
	g.drop()
	if r := lan("h-1111111111", "open"); r["code"] != "pressed" {
		t.Fatalf("at home with no internet: %v", r)
	}
	g.advance(40)
	g.connect() // the tap goes in the log now
	g.advance(1)
	events, _ := json.Marshal(g.call(app, "GET", "/doors/{door}/events", nil, "")["events"])
	if !strings.Contains(string(events), `"kind":"lan"`) {
		t.Errorf("not in Activity: %s", events)
	}
	g.everyFieldArrives("lan_audit_cmd")
	g.everyFieldArrives("lan_audit_ack")

	// Turned off: refused from then on.
	if r := g.call(app, "DELETE", "/me/lan-keys/{id}", map[string]string{"id": key}, ""); r["http"] != 200 {
		t.Fatalf("turning it off: %v", r)
	}
	if r := lan("h-2222222222", "close"); r["ok"] != false || g.presses != 1 {
		t.Errorf("after it was turned off: %v", r)
	}
}

func TestEndToEndCatAtNight(t *testing.T) {
	g := newGarage(t, "closed")
	ctx := t.Context()
	must(t, g.store.PutPerson(ctx, Person{Sub: "sub-me", Name: "Safwan", Role: RoleAdmin, Status: StatusActive}))
	must(t, g.store.PutPushSub(ctx, PushSub{Person: "sub-me", ID: "1", Endpoint: adminPhone, P256dh: "p", Auth: "a", SavedAt: g.now}))
	const admin = "jwt-admin:sub-me"
	hours := g.now.Add(-time.Hour).UTC().Format("15:04") + "-" + g.now.Add(time.Hour).UTC().Format("15:04")
	if r := g.call(admin, "PUT", "/me/cat-alerts", nil, `{"on":true,"hours":"`+hours+`"}`); r["http"] != 200 || r["sent_to_garage"] != true {
		t.Fatalf("settings: %v", r)
	}
	if r := g.call(app, "PUT", "/me/cat-alerts", nil, `{"on":true,"hours":"02:00-02:01"}`); r["http"] != 200 {
		t.Fatalf("mom's: %v", r)
	}
	both := []any{hours, "02:00-02:01"}
	slices.SortFunc(both, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
	same(t, "what the night watch was told", g.do("watch", nil), map[string]any{"hours": both})

	// The rule in infra/main/vision.tf: the whole message, marked.
	rule := expandTF.Replace(tfAttr(tfBlocks(readInfra(t), `resource "aws_iot_topic_rule" "(\w+)"`)["detections"], "sql"))
	const topic = "garage/door-1/detections"
	same(t, "the rule", rule, "SELECT *, 'detection' AS type FROM '"+topic+"' WHERE startswith(id, 'd-')")

	push, saver := newFakePusher(), &fakeSaver{}
	a := &Alerter{Door: "1", Store: g.store, Push: push, Photos: saver, Now: func() time.Time { return g.now }, Log: slog.New(slog.DiscardHandler)}
	var actions []string
	for range 2 {
		before := len(g.sent[topic])
		g.do("cat", nil)
		if len(g.sent[topic]) != before+1 {
			t.Fatalf("the Pi sent %d messages", len(g.sent[topic])-before)
		}
		msg := g.sent[topic][before]
		msg["type"] = "detection"
		b, _ := json.Marshal(msg)
		if !IsDetection(b) {
			t.Fatal("the Lambda wouldn't know it")
		}
		res, err := a.HandleDetection(ctx, b)
		must(t, err)
		actions = append(actions, res.Action)
		g.advance(60)
	}
	same(t, "one notification", actions, []string{"push", "cooldown"})
	evs := g.call(app, "GET", "/doors/{door}/events", nil, "")["events"].([]any)
	var photos []string
	for _, e := range evs {
		if e := e.(map[string]any); e["kind"] == "cat" {
			photos = append(photos, e["photo"].(string))
		}
	}
	if len(photos) != 2 {
		t.Fatalf("activity: %v", evs)
	}
	for _, token := range []string{admin, app} {
		if r := g.call(token, "PUT", "/me/cat-alerts", nil, `{"on":false}`); r["http"] != 200 {
			t.Fatalf("off: %v", r)
		}
	}
	same(t, "nobody wants it", g.do("watch", nil), map[string]any{"hours": []any{}})
	r := g.call(app, "GET", "/doors/{door}/detections/{id}/photo", map[string]string{"id": photos[1]}, "")
	if url, _ := r["url"].(string); !strings.Contains(url, saver.keys[0]) || push.sent[adminPhone].URL != "/#/activity?cat="+photos[1] {
		t.Errorf("%v, stored %v, pushed %v", r, saver.keys, push.sent)
	}
}
