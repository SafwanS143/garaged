package api

// Predictive maintenance (docs/maintenance.md): is the door getting slower?
//
// The Pi records every move in the garaged-history table (an IoT rule on
// <prefix>/moves), with the travel time of each full run, from one reed
// letting go to the other one closing. This file is the arithmetic, without
// I/O; travel_check.go runs it once a day and travel_api.go serves it.
//
// Per direction (up and down wear differently):
//
//  1. Baseline: the first 40 full runs, as a robust line of travel against
//     outdoor temperature. Fitted once; only an admin refits it, so slow wear
//     never drifts into it.
//  2. Each run is brought to the baseline's reference temperature.
//  3. Drift: the median of the last 20 runs minus the baseline's median.
//  4. Watch and alert levels, the alert only after 3 checks in a row.

import (
	"math"
	"slices"
	"time"
)

const (
	// BaselineRuns full runs make a baseline.
	BaselineRuns = 40
	// DriftRuns is how many of the latest runs are compared with it.
	DriftRuns = 20
	// AlertChecks checks in a row over the alert level, each with at least
	// one new run, raise the alert.
	AlertChecks = 3
	// maxFitRuns bounds a refit over everything (it compares every pair).
	maxFitRuns = 1000

	WatchMinS = 0.3
	AlertMinS = 0.5
	watchSE   = 4.0
	alertSE   = 6.0

	// A run this much over the baseline is logged on its own.
	SlowRunS = 2.0
	// Further than this outside the baseline's temperatures, don't judge.
	OutOfRangeC = 10.0
	// With less temperature spread than this, a slope would be mostly noise.
	minSlopeRangeC = 5.0
	minPairC       = 1.0
)

// Statuses of one direction.
const (
	TravelCollecting = "collecting"  // fewer than BaselineRuns full runs yet
	TravelOK         = "ok"          //
	TravelWatch      = "watch"       // slower than the watch level
	TravelAlert      = "alert"       // over the alert level AlertChecks times running
	TravelNoBaseline = "no_baseline" // too hot or cold today for this baseline
)

// Move is one item of the history table: the door reached an end, or didn't
// within the travel timeout.
type Move struct {
	AtMS     int64
	Dir      string   // "up" or "down"
	Result   string   // "arrived" or "travel_timeout"
	TravelS  float64  // full runs only; 0 = none
	OutdoorC *float64 // filled in by the daily check
}

func (m Move) usable() bool { return m.TravelS > 0 && m.OutdoorC != nil }

// Baseline is one direction's fitted line.
type Baseline struct {
	MedianS  float64 `json:"median_s"` // at TRefC
	SlopeS   float64 `json:"slope_s_per_c"`
	SigmaS   float64 `json:"sigma_s"` // robust spread of one run around the line
	TRefC    float64 `json:"t_ref_c"`
	TMinC    float64 `json:"t_min_c"`
	TMaxC    float64 `json:"t_max_c"`
	Runs     int     `json:"runs"`
	FittedAt int64   `json:"fitted_at"` // unix seconds
	By       string  `json:"by,omitempty"`
}

// normal is a run's travel time brought to the reference temperature.
func (b *Baseline) normal(m Move) float64 {
	if b == nil || m.OutdoorC == nil {
		return m.TravelS
	}
	return m.TravelS - b.SlopeS*(*m.OutdoorC-b.TRefC)
}

// levels are the drifts that mean watch and alert: a fixed floor, or several
// standard errors of a DriftRuns median if this door's runs vary that much.
func (b *Baseline) levels() (watch, alert float64) {
	se := 1.2533 * b.SigmaS / math.Sqrt(DriftRuns) // of a median, for normal noise
	return max(WatchMinS, watchSE*se), max(AlertMinS, alertSE*se)
}

// DirState is what's kept for one direction between checks.
type DirState struct {
	Baseline  *Baseline `json:"baseline,omitempty"`
	Status    string    `json:"status"`
	DriftS    *float64  `json:"drift_s,omitempty"`
	RecentS   *float64  `json:"recent_s,omitempty"` // median of the last DriftRuns, normalised
	Over      int       `json:"over,omitempty"`     // checks in a row over the alert level
	Alerted   bool      `json:"alerted,omitempty"`
	LastRunMS int64     `json:"last_run_ms,omitempty"` // newest run a check has seen
}

// TravelState is the settings item "door-1#travel".
type TravelState struct {
	Rev       int64    `json:"-"`                  // compare-and-swap; 0 = never saved
	SinceMS   int64    `json:"since_ms,omitempty"` // runs before this are ignored (after a repair)
	Day       string   `json:"day,omitempty"`      // UTC day of the last check
	MetricDay string   `json:"metric_day,omitempty"`
	CheckedAt int64    `json:"checked_at,omitempty"`
	OutdoorC  *float64 `json:"outdoor_c,omitempty"` // mean of the 24 h before the check
	Up        DirState `json:"up"`
	Down      DirState `json:"down"`
}

func (t *TravelState) dir(d string) *DirState {
	if d == "up" {
		return &t.Up
	}
	return &t.Down
}

var travelDirs = []string{"up", "down"}

// fullRuns are one direction's runs with a travel time since sinceMS, oldest
// first.
func fullRuns(moves []Move, dir string, sinceMS int64) []Move {
	var out []Move
	for _, m := range moves {
		if m.Dir == dir && m.TravelS > 0 && m.AtMS >= sinceMS {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b Move) int { return int(a.AtMS - b.AtMS) })
	return out
}

func withTemps(runs []Move) []Move {
	var out []Move
	for _, m := range runs {
		if m.usable() {
			out = append(out, m)
		}
	}
	return out
}

// fitBaseline fits runs that all have temperatures. Nil if there are too few.
func fitBaseline(runs []Move, at time.Time, by string) *Baseline {
	if len(runs) < BaselineRuns {
		return nil
	}
	if len(runs) > maxFitRuns {
		runs = runs[len(runs)-maxFitRuns:]
	}
	temps := make([]float64, len(runs))
	for i, m := range runs {
		temps[i] = *m.OutdoorC
	}
	b := &Baseline{
		TRefC: median(temps), TMinC: slices.Min(temps), TMaxC: slices.Max(temps),
		Runs: len(runs), FittedAt: at.Unix(), By: by,
	}
	if b.TMaxC-b.TMinC >= minSlopeRangeC {
		b.SlopeS = theilSen(runs)
	}
	norm := normals(b, runs)
	b.MedianS = median(norm)
	off := make([]float64, len(norm))
	for i, v := range norm {
		off[i] = math.Abs(v - b.MedianS)
	}
	b.SigmaS = 1.4826 * median(off) // MAD to standard deviation
	return b
}

// theilSen is the median slope over every pair of runs far enough apart in
// temperature. A few odd runs can't move it, unlike least squares.
func theilSen(runs []Move) float64 {
	var slopes []float64
	for i, a := range runs {
		for _, b := range runs[i+1:] {
			if dt := *b.OutdoorC - *a.OutdoorC; math.Abs(dt) >= minPairC {
				slopes = append(slopes, (b.TravelS-a.TravelS)/dt)
			}
		}
	}
	if len(slopes) == 0 {
		return 0
	}
	return median(slopes)
}

func normals(b *Baseline, runs []Move) []float64 {
	out := make([]float64, len(runs))
	for i, m := range runs {
		out[i] = b.normal(m)
	}
	return out
}

// median doesn't change its argument. 0 for none.
func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := slices.Clone(v)
	slices.Sort(s)
	if n := len(s); n%2 == 0 {
		return (s[n/2-1] + s[n/2]) / 2
	}
	return s[len(s)/2]
}

// evaluate is one daily check of one direction. raised: the alert starts now.
func evaluate(st DirState, runs []Move, outdoorC float64, now time.Time) (next DirState, raised bool) {
	next = st
	next.DriftS, next.RecentS = nil, nil
	runs = withTemps(runs)
	if next.Baseline == nil && len(runs) >= BaselineRuns {
		next.Baseline = fitBaseline(runs[:BaselineRuns], now, "")
	}
	fresh := len(runs) > 0 && runs[len(runs)-1].AtMS > st.LastRunMS
	if fresh {
		next.LastRunMS = runs[len(runs)-1].AtMS
	}
	b := next.Baseline
	if b == nil || len(runs) == 0 {
		next.Status = TravelCollecting
		return next, false
	}
	if outdoorC < b.TMinC-OutOfRangeC || outdoorC > b.TMaxC+OutOfRangeC {
		next.Status = TravelNoBaseline // the count of checks in a row waits
		return next, false
	}

	recent := median(normals(b, runs[max(0, len(runs)-DriftRuns):]))
	drift := recent - b.MedianS
	next.RecentS, next.DriftS = &recent, &drift
	watch, alert := b.levels()
	switch {
	case drift <= alert:
		next.Over = 0
	case fresh: // the same runs again aren't new evidence
		next.Over++
	}
	if next.Over >= AlertChecks && !next.Alerted {
		next.Alerted, raised = true, true
	}
	if drift <= watch {
		next.Alerted = false
	}
	switch {
	case next.Alerted:
		next.Status = TravelAlert
	case drift > watch:
		next.Status = TravelWatch
	default:
		next.Status = TravelOK
	}
	return next, raised
}

// slowRuns are runs more than SlowRunS over the baseline.
func slowRuns(b *Baseline, runs []Move) []Move {
	var out []Move
	if b == nil {
		return nil
	}
	for _, m := range runs {
		if b.normal(m) > b.MedianS+SlowRunS {
			out = append(out, m)
		}
	}
	return out
}

// cycles counts one per arrival at the closed end, however the run started.
func cycles(moves []Move) int {
	n := 0
	for _, m := range moves {
		if m.Dir == "down" && m.Result == "arrived" {
			n++
		}
	}
	return n
}

func timeoutsSince(moves []Move, sinceMS int64) int {
	n := 0
	for _, m := range moves {
		if m.Result == "travel_timeout" && m.AtMS >= sinceMS {
			n++
		}
	}
	return n
}
