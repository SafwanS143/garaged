package api

// The daily maintenance check, part of the 5-minute alerts Lambda. The first
// run after midnight UTC (early evening in Waterloo) does it: it fills in the
// outdoor temperature of new moves, checks both directions (travel.go), emits
// the daily metrics, and tells the admins if a direction reached its alert
// level. The day is claimed with a compare-and-swap on the state item, so an
// overlapping run can't alert twice.
//
// No weather: nothing is saved, and the next run 5 minutes later tries again.
// That isn't an error, or an Open-Meteo outage would set off the
// "checks failing" alarm.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Weather is hourly outdoor temperatures: unix time of the hour -> °C.
type Weather interface {
	Hourly(ctx context.Context, from, now time.Time) (map[int64]float64, error)
}

// TravelStore is the history table and the travel state.
type TravelStore interface {
	// ListMoves returns every recorded move, oldest first.
	ListMoves(ctx context.Context, door string) ([]Move, error)
	SetMoveTemp(ctx context.Context, door string, atMS int64, outdoorC float64) error
	GetTravel(ctx context.Context, door string) (TravelState, error)
	// SaveTravel stores st only if the stored revision is still st.Rev.
	SaveTravel(ctx context.Context, door string, st TravelState) (bool, error)
}

const (
	dayFormat = "2006-01-02"
	// Open-Meteo's forecast API goes back this far.
	maxWeatherDays = 92
	// CloudWatch takes metrics up to two weeks old, so the backfilled days
	// reach the dashboard too.
	maxMetricDays = 13
)

// TravelResult is one run's outcome, logged as one line.
type TravelResult struct {
	Action string   `json:"action"` // "none" or "checked"
	Why    string   `json:"why,omitempty"`
	Temps  int      `json:"temps_added,omitempty"`
	Up     string   `json:"up,omitempty"`
	Down   string   `json:"down,omitempty"`
	Days   int      `json:"metric_days,omitempty"`
	Raised []string `json:"raised,omitempty"`
	Sent   int      `json:"sent,omitempty"`
}

// CheckTravel does the daily check if it hasn't been done today.
func (a *Alerter) CheckTravel(ctx context.Context) (TravelResult, error) {
	res := TravelResult{Action: "none"}
	if a.Weather == nil {
		return res, nil
	}
	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}
	now = now.UTC()
	st, err := a.Store.GetTravel(ctx, a.Door)
	if err != nil {
		return res, fmt.Errorf("travel state: %w", err)
	}
	today := now.Format(dayFormat)
	if st.Day == today {
		return res, nil
	}
	moves, err := a.Store.ListMoves(ctx, a.Door)
	if err != nil {
		return res, fmt.Errorf("moves: %w", err)
	}

	days := metricDays(st.MetricDay, moves, now)
	from := now.Add(-24 * time.Hour)
	if len(days) > 0 && days[0].Before(from) {
		from = days[0]
	}
	oldest := now.AddDate(0, 0, -maxWeatherDays+1)
	for _, m := range moves {
		if at := time.UnixMilli(m.AtMS); m.OutdoorC == nil && at.After(oldest) && at.Before(from) {
			from = at
		}
	}
	temps, err := a.Weather.Hourly(ctx, from, now)
	if err != nil {
		a.logger().Warn("no weather; the maintenance check will try again", "err", err)
		res.Why = "no weather"
		return res, nil
	}
	outdoor, ok := meanTemp(temps, now.Add(-24*time.Hour), now)
	if !ok {
		a.logger().Warn("weather has no recent hours; the maintenance check will try again")
		res.Why = "no weather"
		return res, nil
	}
	for i, m := range moves {
		if m.OutdoorC != nil {
			continue
		}
		if c, ok := temps[(m.AtMS/1000+1800)/3600*3600]; ok {
			if err := a.Store.SetMoveTemp(ctx, a.Door, m.AtMS, c); err != nil {
				return res, fmt.Errorf("move temperature: %w", err)
			}
			moves[i].OutdoorC = &c
			res.Temps++
		}
	}

	next := st
	next.Day, next.CheckedAt, next.OutdoorC = today, now.Unix(), &outdoor
	next.MetricDay = now.AddDate(0, 0, -1).Format(dayFormat)
	for _, d := range travelDirs {
		runs := fullRuns(moves, d, st.SinceMS)
		cur, raised := evaluate(*st.dir(d), runs, outdoor, now)
		*next.dir(d) = cur
		if raised {
			res.Raised = append(res.Raised, d)
		}
	}
	won, err := a.Store.SaveTravel(ctx, a.Door, next)
	if err != nil {
		return res, fmt.Errorf("save travel state: %w", err)
	}
	if !won {
		res.Why = "another run did it, or an admin just refitted"
		res.Raised = nil
		return res, nil
	}
	res.Action, res.Up, res.Down, res.Days = "checked", next.Up.Status, next.Down.Status, len(days)

	for _, d := range travelDirs {
		for _, m := range slowRuns(next.dir(d).Baseline, fullRuns(moves, d, max(st.SinceMS, st.dir(d).LastRunMS+1))) {
			a.logger().Warn("slow run", "dir", d, "travel_s", m.TravelS, "at", time.UnixMilli(m.AtMS).UTC().Format(time.RFC3339))
		}
	}
	a.emitTravel(days, moves, temps, &next)
	return res, a.announceTravel(ctx, &res, &next, now)
}

// metricDays are the whole UTC days not yet on the dashboard, oldest first:
// from the day after last (or the first move) up to yesterday.
func metricDays(last string, moves []Move, now time.Time) []time.Time {
	today := now.Truncate(24 * time.Hour)
	first := today.AddDate(0, 0, -maxMetricDays)
	if t, err := time.Parse(dayFormat, last); err == nil {
		if n := t.AddDate(0, 0, 1); n.After(first) {
			first = n
		}
	} else if len(moves) == 0 {
		return nil
	} else if n := time.UnixMilli(moves[0].AtMS).UTC().Truncate(24 * time.Hour); n.After(first) {
		first = n
	}
	var out []time.Time
	for d := first; d.Before(today); d = d.AddDate(0, 0, 1) {
		out = append(out, d)
	}
	return out
}

func meanTemp(temps map[int64]float64, from, to time.Time) (float64, bool) {
	sum, n := 0.0, 0
	for h, c := range temps {
		if h >= from.Unix() && h < to.Unix() {
			sum += c
			n++
		}
	}
	if n == 0 {
		return 0, false
	}
	return sum / float64(n), true
}

// emitTravel records TravelUpS, TravelDownS (the day's median, brought to the
// baseline's temperature once there is one) and OutdoorC, stamped at noon of
// their day. A day without full runs has no travel metric.
func (a *Alerter) emitTravel(days []time.Time, moves []Move, temps map[int64]float64, st *TravelState) {
	if a.Metrics == nil {
		return
	}
	for _, day := range days {
		end := day.AddDate(0, 0, 1)
		m := map[string]float64{}
		if c, ok := meanTemp(temps, day, end); ok {
			m["OutdoorC"] = c
		}
		for d, name := range map[string]string{"up": "TravelUpS", "down": "TravelDownS"} {
			var runs []Move
			for _, r := range fullRuns(moves, d, day.UnixMilli()) {
				if r.AtMS < end.UnixMilli() {
					runs = append(runs, r)
				}
			}
			if len(runs) > 0 {
				m[name] = median(normals(st.dir(d).Baseline, runs))
			}
		}
		if len(m) > 0 {
			a.Metrics(day.Add(12*time.Hour), m)
		}
	}
}

// announceTravel pushes to the admins and sends an email for each direction
// that just reached its alert level.
func (a *Alerter) announceTravel(ctx context.Context, res *TravelResult, st *TravelState, now time.Time) error {
	if len(res.Raised) == 0 {
		return nil
	}
	subs, err := a.adminPhones(ctx)
	if err != nil {
		return err
	}
	for _, d := range res.Raised {
		n := travelNotification(a.Door, d, st.dir(d))
		o := PushOptions{TTL: 24 * time.Hour, Urgency: "normal", Topic: "door-" + a.Door + "-travel-" + d}
		res.Sent += sendAll(ctx, a.Push, a.Store, subs, n, o, now, a.logger()).Sent
		if a.Email != nil {
			if err := a.Email(ctx, n.Title, n.Body); err != nil {
				return fmt.Errorf("email: %w", err)
			}
		}
	}
	return nil
}

func travelNotification(door, dir string, st *DirState) Notification {
	verb := "open"
	if dir == "down" {
		verb = "close"
	}
	return Notification{
		Title: "Garage door is taking longer to " + verb,
		Body: fmt.Sprintf("%.1f s slower than usual: %.1f s, up from %.1f s (temperature allowed for). "+
			"Check the tracks and rollers, and oil the hinges. Leave the springs to a technician.",
			*st.DriftS, *st.RecentS, st.Baseline.MedianS),
		Tag: "door-" + door + "-travel-" + dir, URL: "/#/settings",
	}
}

// OpenMeteo is api.open-meteo.com: free for non-commercial use, no key. Its
// only input is a city-level position.
type OpenMeteo struct {
	HTTP     *http.Client
	Base     string // "" = the real one
	Lat, Lon float64
}

func (o *OpenMeteo) Hourly(ctx context.Context, from, now time.Time) (map[int64]float64, error) {
	base := o.Base
	if base == "" {
		base = "https://api.open-meteo.com"
	}
	days := int(now.Sub(from).Hours()/24) + 1
	q := url.Values{
		"latitude":      {strconv.FormatFloat(o.Lat, 'f', 2, 64)},
		"longitude":     {strconv.FormatFloat(o.Lon, 'f', 2, 64)},
		"hourly":        {"temperature_2m"},
		"past_days":     {strconv.Itoa(min(days, maxWeatherDays))},
		"forecast_days": {"1"},
		"timeformat":    {"unixtime"},
		"timezone":      {"GMT"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/forecast?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("open-meteo answered %d", resp.StatusCode)
	}
	var doc struct {
		Hourly struct {
			Time []int64    `json:"time"`
			Temp []*float64 `json:"temperature_2m"`
		} `json:"hourly"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("open-meteo: %w", err)
	}
	if len(doc.Hourly.Time) == 0 || len(doc.Hourly.Time) != len(doc.Hourly.Temp) {
		return nil, fmt.Errorf("open-meteo: %d times, %d temperatures", len(doc.Hourly.Time), len(doc.Hourly.Temp))
	}
	out := make(map[int64]float64, len(doc.Hourly.Time))
	for i, t := range doc.Hourly.Time {
		if c := doc.Hourly.Temp[i]; c != nil && *c > -60 && *c < 60 {
			out[t] = *c
		}
	}
	return out, nil
}
