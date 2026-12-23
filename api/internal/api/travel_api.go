package api

// The maintenance trend, for the app's Device health card (admins only):
//
//	GET  /doors/{door}/health/travel            the last check, and 90 days of runs
//	POST /doors/{door}/health/travel/baseline   {"mode": "all"} or {"mode": "fresh"}
//
// "all" fits the baseline again over every run so far: after a season, so it
// covers more temperatures. "fresh" starts collecting a new one from now:
// after the door was serviced, when the old numbers no longer describe it.

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

const travelPointDays = 90

func (h *Handler) getTravel(ctx context.Context, c *Caller, log *slog.Logger) response {
	if c.Kind != "person" || !c.Admin {
		return errorResponse(403, "forbidden", "only an admin can see that")
	}
	st, moves, fail := h.loadTravel(ctx, log)
	if fail != nil {
		return *fail
	}
	return jsonResponse(200, travelBody(h.Cfg.Door, st, moves, h.now()))
}

func (h *Handler) loadTravel(ctx context.Context, log *slog.Logger) (TravelState, []Move, *response) {
	st, err := h.Store.GetTravel(ctx, h.Cfg.Door)
	var moves []Move
	if err == nil {
		moves, err = h.Store.ListMoves(ctx, h.Cfg.Door)
	}
	if err != nil {
		log.Error("travel read failed", "err", err)
		r := errorResponse(502, "store_error", "couldn't read the travel times; try again")
		return st, nil, &r
	}
	return st, moves, nil
}

func (h *Handler) postBaseline(ctx context.Context, req events.APIGatewayV2HTTPRequest, c *Caller, log *slog.Logger) (response, []any) {
	if c.Kind != "person" || !c.Admin {
		return errorResponse(403, "forbidden", "only an admin can do that"), nil
	}
	var body struct {
		Mode string `json:"mode"`
	}
	if msg := readStrictJSON(req, &body); msg != "" || (body.Mode != "all" && body.Mode != "fresh") {
		return errorResponse(400, "bad_request", `send {"mode": "all"} or {"mode": "fresh"}`), nil
	}
	st, moves, fail := h.loadTravel(ctx, log)
	if fail != nil {
		return *fail, nil
	}
	now := h.now()
	detail := "fresh start"
	if body.Mode == "fresh" {
		st.SinceMS = now.UnixMilli()
		st.Up = DirState{Status: TravelCollecting}
		st.Down = DirState{Status: TravelCollecting}
	} else {
		detail = ""
		for _, d := range travelDirs {
			runs := withTemps(fullRuns(moves, d, st.SinceMS))
			b := fitBaseline(runs, now, c.Name)
			if b == nil {
				return errorResponse(409, "not_enough_runs",
					fmt.Sprintf("a baseline needs %d full runs each way; there are %d %s so far", BaselineRuns, len(runs), d)), nil
			}
			// Judged against the new line right away. The old line's alert and
			// its count go with it.
			outdoor := b.TRefC
			if st.OutdoorC != nil {
				outdoor = *st.OutdoorC
			}
			next, _ := evaluate(DirState{Baseline: b, LastRunMS: math.MaxInt64}, runs, outdoor, now)
			next.LastRunMS = runs[len(runs)-1].AtMS
			*st.dir(d) = next
			detail += fmt.Sprintf("%s: %d runs, %.2f s. ", d, b.Runs, b.MedianS)
		}
	}
	won, err := h.Store.SaveTravel(ctx, h.Cfg.Door, st)
	if err != nil {
		log.Error("travel save failed", "err", err)
		return errorResponse(502, "store_error", "couldn't save the baseline; try again"), nil
	}
	if !won {
		return errorResponse(409, "conflict", "the daily check just ran; try again"), nil
	}
	h.auditAdmin(ctx, c, "travel.baseline."+body.Mode, "door-"+h.Cfg.Door, detail, log)
	return jsonResponse(200, travelBody(h.Cfg.Door, st, moves, now)), []any{"mode", body.Mode}
}

func travelBody(door string, st TravelState, moves []Move, now time.Time) map[string]any {
	week := now.AddDate(0, 0, -7).UnixMilli()
	body := map[string]any{
		"door":        door,
		"checked_at":  st.CheckedAt,
		"outdoor_c":   st.OutdoorC,
		"cycles":      cycles(moves),
		"timeouts_7d": timeoutsSince(moves, week),
	}
	if len(moves) > 0 {
		body["counting_since"] = moves[0].AtMS / 1000
	}
	for _, d := range travelDirs {
		body[d] = travelDirBody(st, d, moves, now, week)
	}
	return body
}

func travelDirBody(st TravelState, d string, moves []Move, now time.Time, week int64) map[string]any {
	type point struct {
		At       int64    `json:"at"`
		TravelS  float64  `json:"travel_s"`
		NormalS  float64  `json:"normal_s"` // at the baseline's temperature
		OutdoorC *float64 `json:"outdoor_c"`
	}
	s := st.dir(d)
	runs := fullRuns(moves, d, st.SinceMS)
	points := []point{}
	for _, m := range runs {
		if m.AtMS >= now.AddDate(0, 0, -travelPointDays).UnixMilli() {
			points = append(points, point{m.AtMS / 1000, m.TravelS, round3(s.Baseline.normal(m)), m.OutdoorC})
		}
	}
	slow := 0
	for _, m := range slowRuns(s.Baseline, runs) {
		if m.AtMS >= week {
			slow++
		}
	}
	status := s.Status
	if status == "" {
		status = TravelCollecting
	}
	out := map[string]any{
		"status": status, "runs": len(runs), "needed": BaselineRuns, "slow_7d": slow, "points": points,
	}
	if s.DriftS != nil {
		out["drift_s"], out["recent_s"] = round3(*s.DriftS), round3(*s.RecentS)
	}
	if b := s.Baseline; b != nil {
		watch, alert := b.levels()
		out["baseline"], out["watch_s"], out["alert_s"] = b, round3(watch), round3(alert)
	}
	return out
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
