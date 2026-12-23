package api

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// -- fakes -----------------------------------------------------------------------------

type travelFakes struct {
	moves []Move
	state TravelState
}

var travelByStore sync.Map // *fakeStore -> *travelFakes, like fakesByStore

func (f *fakeStore) t() *travelFakes {
	v, _ := travelByStore.LoadOrStore(f, &travelFakes{})
	return v.(*travelFakes)
}

func (f *fakeStore) ListMoves(context.Context, string) ([]Move, error) {
	if f.failAll != nil {
		return nil, f.failAll
	}
	return append([]Move(nil), f.t().moves...), nil
}

func (f *fakeStore) SetMoveTemp(_ context.Context, _ string, at int64, c float64) error {
	for i, m := range f.t().moves {
		if m.AtMS == at {
			f.t().moves[i].OutdoorC = &c
			return nil
		}
	}
	return ErrNotFound
}

func (f *fakeStore) GetTravel(context.Context, string) (TravelState, error) { return f.t().state, nil }

func (f *fakeStore) SaveTravel(_ context.Context, _ string, st TravelState) (bool, error) {
	if st.Rev != f.t().state.Rev {
		return false, nil
	}
	st.Rev++
	f.t().state = st
	return true, nil
}

type fakeWeather struct {
	at  func(time.Time) float64
	err error
}

func (w *fakeWeather) Hourly(_ context.Context, from, now time.Time) (map[int64]float64, error) {
	if w.err != nil {
		return nil, w.err
	}
	out := map[int64]float64{}
	for h := from.Truncate(24 * time.Hour); h.Before(now.Add(time.Hour)); h = h.Add(time.Hour) {
		out[h.Unix()] = w.at(h)
	}
	return out, nil
}

// -- synthetic series --------------------------------------------------------------------

// This door: 12.51 s down with a spread of 0.02 s, a little slower in the
// cold. Four runs a day.
const (
	simBase  = 12.5
	simSlope = -0.01
)

type sim struct {
	rng  *rand.Rand
	runs []Move
}

func newSim() *sim { return &sim{rng: rand.New(rand.NewPCG(1, 2))} }

func dayAt(d int) time.Time { return t0.Truncate(24*time.Hour).AddDate(0, 0, d) }

// day adds four runs on day d at temperature c, extra seconds slower.
func (s *sim) day(d int, c, extra float64) {
	for i := range 4 {
		temp := c + float64(i) - 1.5
		s.runs = append(s.runs, Move{
			AtMS: dayAt(d).Add(time.Duration(8+3*i) * time.Hour).UnixMilli(), Dir: "down", Result: "arrived",
			TravelS:  simBase + simSlope*temp + extra + 0.02*s.rng.NormFloat64(),
			OutdoorC: &temp,
		})
	}
}

// baselineDays: 10 days (40 runs) between about -8 and +5 °C.
func (s *sim) baselineDays() {
	for d := range 10 {
		s.day(d, float64(d%5)*3-7, 0)
	}
}

func TestBaselineLineAndSpread(t *testing.T) {
	s := newSim()
	s.baselineDays()
	st, raised := evaluate(DirState{}, s.runs[:39], 0, dayAt(10))
	if st.Status != TravelCollecting || st.Baseline != nil || raised {
		t.Fatalf("39 runs: %+v", st)
	}
	st, _ = evaluate(st, s.runs, 0, dayAt(10))
	b := st.Baseline
	if st.Status != TravelOK || b == nil || b.Runs != 40 {
		t.Fatalf("40 runs: %+v", st)
	}
	if math.Abs(b.SlopeS-simSlope) > 0.003 || math.Abs(b.SigmaS-0.02) > 0.01 {
		t.Fatalf("slope %v sigma %v", b.SlopeS, b.SigmaS)
	}
	if watch, alert := b.levels(); watch != 0.3 || alert != 0.5 {
		t.Fatalf("levels %v %v: a steady door uses the floors", watch, alert)
	}
	noisy := &Baseline{SigmaS: 0.6} // a door that varies a lot gets wider levels
	if watch, alert := noisy.levels(); watch < 0.6 || alert < 0.9 {
		t.Fatalf("noisy levels %v %v", watch, alert)
	}
}

func TestBaselineDoesNotMoveWithLaterRuns(t *testing.T) {
	s := newSim()
	s.baselineDays()
	st, _ := evaluate(DirState{}, s.runs, 0, dayAt(10))
	first := *st.Baseline
	for d := 10; d < 45; d++ {
		s.day(d, 0, 0.02*float64(d-10))
		st, _ = evaluate(st, s.runs, 0, dayAt(d+1))
	}
	if *st.Baseline != first {
		t.Fatalf("baseline moved: %+v -> %+v", first, *st.Baseline)
	}
	if st.Status != TravelAlert { // slow wear, 0.02 s a day, is still caught
		t.Fatalf("slow wear: %+v drift %v", st.Status, *st.DriftS)
	}
}

func TestDriftReachesWatchThenAlertOnTheThirdCheck(t *testing.T) {
	s := newSim()
	s.baselineDays()
	st, _ := evaluate(DirState{}, s.runs, 0, dayAt(10))
	var got []string
	alerts := 0
	for d := 10; d < 24; d++ {
		s.day(d, 0, 0.55)
		var raised bool
		st, raised = evaluate(st, s.runs, 0, dayAt(d+1))
		if raised {
			alerts++
		}
		if len(got) == 0 || got[len(got)-1] != st.Status {
			got = append(got, st.Status)
		}
		if st.Status == TravelWatch && st.Over >= AlertChecks {
			t.Fatalf("over %d but still watch", st.Over)
		}
	}
	if strings.Join(got, " ") != "ok watch alert" || alerts != 1 {
		t.Fatalf("statuses %v, %d alerts", got, alerts)
	}
}

func TestAlertCountsThreeChecksWithNewRunsOnly(t *testing.T) {
	s := newSim()
	s.baselineDays()
	st, _ := evaluate(DirState{}, s.runs, 0, dayAt(10))
	for d := 10; d < 15; d++ {
		s.day(d, 0, 0.6) // 20 slow runs before the next check
	}
	st, raised := evaluate(st, s.runs, 0, dayAt(15))
	if st.Status != TravelWatch || st.Over != 1 || raised {
		t.Fatalf("first check: %+v", st)
	}
	for d := 16; d < 20; d++ { // nobody used the door: the same runs again
		if st, raised = evaluate(st, s.runs, 0, dayAt(d)); st.Over != 1 || raised {
			t.Fatalf("no new runs: %+v", st)
		}
	}
	s.day(20, 0, 0.6)
	st, _ = evaluate(st, s.runs, 0, dayAt(21))
	s.day(21, 0, 0.6)
	if st, raised = evaluate(st, s.runs, 0, dayAt(22)); !raised || st.Status != TravelAlert {
		t.Fatalf("third check: %+v", st)
	}
	s.day(22, 0, 0.6)
	if st, raised = evaluate(st, s.runs, 0, dayAt(23)); raised || st.Status != TravelAlert {
		t.Fatalf("alert repeated: %+v", st)
	}
	for d := 23; d < 28; d++ { // oiled: back to normal
		s.day(d, 0, 0)
	}
	if st, _ = evaluate(st, s.runs, 0, dayAt(28)); st.Status != TravelOK || st.Alerted || st.Over != 0 {
		t.Fatalf("after the fix: %+v", st)
	}
}

func TestColdSnapAndOutliersAreNotDrift(t *testing.T) {
	s := newSim()
	s.baselineDays()
	st, _ := evaluate(DirState{}, s.runs, 0, dayAt(10))
	for d := 10; d < 16; d++ {
		s.day(d, -16, 0) // slower, but as much as the cold explains
	}
	if st, _ = evaluate(st, s.runs, -16, dayAt(16)); st.Status != TravelOK || math.Abs(*st.DriftS) > 0.05 {
		t.Fatalf("cold snap: %s drift %v", st.Status, *st.DriftS)
	}

	s = newSim()
	s.baselineDays()
	st, _ = evaluate(DirState{}, s.runs, 0, dayAt(10))
	for d := 10; d < 15; d++ {
		s.day(d, 0, 0)
		s.runs[len(s.runs)-1].TravelS += 4 // one stuck run a day
	}
	if st, _ = evaluate(st, s.runs, 0, dayAt(15)); st.Status != TravelOK || math.Abs(*st.DriftS) > 0.05 {
		t.Fatalf("outliers: %s drift %v", st.Status, *st.DriftS)
	}
	if n := len(slowRuns(st.Baseline, s.runs)); n != 5 {
		t.Fatalf("%d slow runs, want 5", n)
	}
}

func TestOutOfRangeTemperatureIsNotJudged(t *testing.T) {
	s := newSim()
	s.baselineDays()
	st, _ := evaluate(DirState{}, s.runs, 0, dayAt(10))
	st.Over = 2
	for _, c := range []float64{-20, 25} {
		got, raised := evaluate(st, s.runs, c, dayAt(11))
		if got.Status != TravelNoBaseline || got.DriftS != nil || got.Over != 2 || raised {
			t.Fatalf("%v C: %+v", c, got)
		}
	}
}

func TestNarrowTemperaturesGiveNoSlope(t *testing.T) {
	s := newSim()
	for d := range 10 {
		s.day(d, 0, 0) // -1.5 to +1.5 °C
	}
	if b := fitBaseline(s.runs, t0, ""); b.SlopeS != 0 {
		t.Fatalf("slope %v from 3 degrees of spread", b.SlopeS)
	}
}

// -- the daily check ------------------------------------------------------------------------

// travelAlerter: the time is day 10, 00:02 UTC, after ten days of runs.
func travelAlerter(t *testing.T) (*Alerter, *fakeStore, *fakePusher, *sim, *time.Time, *[]string) {
	t.Helper()
	a, store, push, _ := alerter(t, "CLOSED", time.Hour)
	store.people["sub-me"].Role = RoleAdmin
	now := dayAt(10).Add(2 * time.Minute)
	a.Now = func() time.Time { return now }
	a.Weather = &fakeWeather{at: func(time.Time) float64 { return -2 }}
	var emails []string
	a.Email = func(_ context.Context, subject, _ string) error { emails = append(emails, subject); return nil }
	s := newSim()
	s.baselineDays()
	store.t().moves = append([]Move(nil), s.runs...)
	return a, store, push, s, &now, &emails
}

func TestDailyCheckRunsOnceADayAndFillsTemperatures(t *testing.T) {
	a, store, push, _, now, _ := travelAlerter(t)
	for i := range store.t().moves {
		store.t().moves[i].OutdoorC = nil
	}
	type point struct {
		at time.Time
		m  map[string]float64
	}
	var points []point
	a.Metrics = func(at time.Time, m map[string]float64) { points = append(points, point{at, m}) }

	res, err := a.CheckTravel(context.Background())
	if err != nil || res.Action != "checked" || res.Temps != 40 || res.Down != TravelOK || res.Up != TravelCollecting {
		t.Fatalf("%+v %v", res, err)
	}
	if store.t().moves[0].OutdoorC == nil || *store.t().moves[0].OutdoorC != -2 {
		t.Fatal("temperature not stored")
	}
	// The ten past days reach the dashboard, each stamped with its own day.
	if len(points) != 10 || !points[0].at.Equal(dayAt(0).Add(12*time.Hour)) || !points[9].at.Equal(dayAt(9).Add(12*time.Hour)) {
		t.Fatalf("%d metric days", len(points))
	}
	if m := points[0].m; m["OutdoorC"] != -2 || math.Abs(m["TravelDownS"]-simBase) > 0.2 || len(m) != 2 {
		t.Fatalf("metrics %v", m)
	}

	*now = now.Add(5 * time.Minute)
	if res, _ = a.CheckTravel(context.Background()); res.Action != "none" || len(points) != 10 {
		t.Fatalf("second run the same day: %+v", res)
	}
	*now = dayAt(11).Add(time.Minute)
	if res, _ = a.CheckTravel(context.Background()); res.Action != "checked" || len(points) != 11 {
		t.Fatalf("next day: %+v, %d points", res, len(points))
	}
	if _, ok := points[10].m["TravelDownS"]; ok {
		t.Fatal("a travel metric for a day nobody used the door")
	}
	if len(push.sent) != 0 {
		t.Fatalf("pushed %v", push.sent)
	}
}

func TestDailyCheckAlertsAdminsOnce(t *testing.T) {
	a, store, push, s, now, emails := travelAlerter(t)
	ctx := context.Background()
	if _, err := a.CheckTravel(ctx); err != nil {
		t.Fatal(err)
	}
	for d := 10; d < 24; d++ {
		s.day(d, 0, 0.8)
		store.t().moves = append([]Move(nil), s.runs...)
		*now = dayAt(d + 1).Add(time.Minute)
		if _, err := a.CheckTravel(ctx); err != nil {
			t.Fatal(err)
		}
	}
	n, ok := push.sent["https://web.push.apple.com/me"]
	if !ok || len(push.sent) != 1 || n.Title != "Garage door is taking longer to close" || !strings.HasPrefix(n.Body, "0.8 s slower than usual: 13.") {
		t.Fatalf("pushes %+v", push.sent)
	}
	if len(*emails) != 1 || (*emails)[0] != n.Title {
		t.Fatalf("emails %v", *emails)
	}
}

func TestDailyCheckWaitsForTheWeather(t *testing.T) {
	a, store, _, _, _, _ := travelAlerter(t)
	a.Weather = &fakeWeather{err: errors.New("timeout")}
	res, err := a.CheckTravel(context.Background())
	if err != nil || res.Action != "none" || store.t().state.Day != "" {
		t.Fatalf("%+v %v: a weather outage must not fail the run or use up the day", res, err)
	}
}

type busyTravel struct{ *fakeStore }

func (busyTravel) SaveTravel(context.Context, string, TravelState) (bool, error) { return false, nil }

func TestDailyCheckLosingTheClaimSaysNothing(t *testing.T) {
	a, store, push, _, _, emails := travelAlerter(t)
	points := 0
	a.Metrics = func(time.Time, map[string]float64) { points++ }
	a.Store = busyTravel{store}
	res, err := a.CheckTravel(context.Background())
	if err != nil || res.Action != "none" || points+len(push.sent)+len(*emails) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestOpenMeteo(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"hourly":{"time":[3600,7200,10800],"temperature_2m":[-1.5,null,2]}}`))
	}))
	defer srv.Close()
	w := &OpenMeteo{HTTP: srv.Client(), Base: srv.URL, Lat: 43.47, Lon: -80.52}
	got, err := w.Hourly(context.Background(), t0.Add(-200*24*time.Hour), t0)
	if err != nil || len(got) != 2 || got[3600] != -1.5 || got[10800] != 2 {
		t.Fatalf("%v %v", got, err)
	}
	if !strings.Contains(query, "past_days=92") || !strings.Contains(query, "latitude=43.47") {
		t.Fatalf("query %s", query)
	}
	bad := httptest.NewServer(http.NotFoundHandler())
	defer bad.Close()
	w.Base = bad.URL
	if _, err := w.Hourly(context.Background(), t0, t0); err == nil {
		t.Fatal("a 404 is an error")
	}
}

// -- the API ----------------------------------------------------------------------------------

func TestTravelRoutesAreAdminOnly(t *testing.T) {
	h, store, _ := newHandler()
	for name, c := range map[string]*Caller{
		"voice key": {Kind: "key", Scope: "operate"},
		"family":    {Kind: "person", Scope: "operate"},
	} {
		if r := h.getTravel(context.Background(), c, h.Log); r.StatusCode != 403 {
			t.Errorf("%s GET: %d", name, r.StatusCode)
		}
		req := request("POST", "/doors/{door}/health/travel/baseline", "", `{"mode":"fresh"}`)
		if r, _ := h.postBaseline(context.Background(), req, c, h.Log); r.StatusCode != 403 {
			t.Errorf("%s POST: %d", name, r.StatusCode)
		}
	}
	if store.t().state.Rev != 0 {
		t.Fatal("something was saved")
	}
}

func TestTravelAPIAndRefit(t *testing.T) {
	h, store, _ := newHandler()
	admin := &Caller{Kind: "person", Admin: true, Name: "Safwan"}
	s := newSim()
	s.baselineDays()
	h.Now = func() time.Time { return dayAt(10) }
	ctx := context.Background()
	post := func(body string) response {
		r, _ := h.postBaseline(ctx, request("POST", "/doors/{door}/health/travel/baseline", "", body), admin, h.Log)
		return r
	}

	if r := h.getTravel(ctx, admin, h.Log); r.StatusCode != 200 || !strings.Contains(r.Body, `"status":"collecting"`) || !strings.Contains(r.Body, `"points":[]`) {
		t.Fatalf("empty: %d %s", r.StatusCode, r.Body)
	}
	store.t().moves = append(append([]Move(nil), s.runs...),
		Move{AtMS: dayAt(9).UnixMilli(), Dir: "up", Result: "travel_timeout"},
		Move{AtMS: dayAt(9).UnixMilli() + 1, Dir: "down", Result: "arrived"}) // from part-way
	r := h.getTravel(ctx, admin, h.Log)
	for _, want := range []string{`"cycles":41`, `"timeouts_7d":1`, `"runs":40`, `"needed":40`} {
		if !strings.Contains(r.Body, want) {
			t.Fatalf("no %s in %s", want, r.Body)
		}
	}

	for _, bad := range []string{``, `{}`, `{"mode":"x"}`, `{"mode":"all","n":1}`} {
		if r := post(bad); r.StatusCode != 400 {
			t.Fatalf("%q: %d", bad, r.StatusCode)
		}
	}
	if r := post(`{"mode":"all"}`); r.StatusCode != 409 { // no runs up yet
		t.Fatalf("too few: %d %s", r.StatusCode, r.Body)
	}
	for _, m := range s.runs {
		m.Dir, m.AtMS = "up", m.AtMS+60000
		store.t().moves = append(store.t().moves, m)
	}
	if r := post(`{"mode":"all"}`); r.StatusCode != 200 || store.t().state.Up.Baseline.By != "Safwan" || store.t().state.Down.Status != TravelOK {
		t.Fatalf("all: %d %+v", r.StatusCode, store.t().state)
	}
	if r := post(`{"mode":"fresh"}`); r.StatusCode != 200 || !strings.Contains(r.Body, `"runs":0`) || store.t().state.Up.Baseline != nil {
		t.Fatalf("fresh: %d %s", r.StatusCode, r.Body)
	}
	if n := len(store.adminLog); n != 2 || store.adminLog[1].Action != "travel.baseline.fresh" {
		t.Fatalf("audit %+v", store.adminLog)
	}
}

func TestTravelSaveIsACompareAndSwap(t *testing.T) {
	in, _ := travelSave("t", "1", TravelState{})
	if *in.ConditionExpression != "attribute_not_exists(k)" || str(in.Key, "k") != "door-1#travel" {
		t.Fatalf("%+v", in)
	}
	in, _ = travelSave("t", "1", TravelState{Rev: 4})
	if *in.ConditionExpression != "rev = :old" || num(in.ExpressionAttributeValues, ":old") != 4 || num(in.ExpressionAttributeValues, ":new") != 5 {
		t.Fatalf("%+v", in.ExpressionAttributeValues)
	}
}
