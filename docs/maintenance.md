# Predictive maintenance

A garage door that needs oil, or whose springs are tiring, moves a little slower for weeks before it stops working. garaged times every full run, compares it with what's normal for this door at that temperature, and tells the admins when it has clearly slowed down.

Code: [device/garaged/machine.py](../device/garaged/machine.py) (timing), [api/internal/api/travel.go](../api/internal/api/travel.go) (the arithmetic), [travel_check.go](../api/internal/api/travel_check.go) (the daily check). Infrastructure: [infra/main/history.tf](../infra/main/history.tf).

```
Pi ──garage/door-1/moves──> IoT rule ──> garaged-history (one item per move, kept for good)
                                              │
alerts Lambda, once a day ── outdoor temperature (Open-Meteo) ──> drift ──> app, dashboard, push + email
```

## What is timed

Travel time runs from **one reed switch letting go to the other one closing**. It's the same measurement whoever started the door.

That wasn't true before v0.10.0. For our own presses, `travel_s` started when the relay pulse ended; for the wall button, when the reed let go. The same physical run read differently:

| Direction | App or voice, old way | Wall button | App or voice, reed to reed |
| --- | --- | --- | --- |
| Opening | 12.97-13.01 s | 12.81-12.85 s | 12.84-12.89 s |
| Closing | 12.32-12.37 s | 12.46-12.51 s | 12.50-12.55 s |

The opener takes about 0.47 s to start opening and 0.16 s to start closing, against a pulse of 0.4 s. Left alone, a family that switched from remotes to the app would have looked like 0.15-0.2 s of drift, half the watch level.

A run that started part-way, or reversed, has no travel time. It still counts towards the cycles if it reached an end.

## The daily check

The first alerts run after midnight UTC (early evening in Waterloo) does it, per direction:

1. **Temperature.** Each new move gets the outdoor temperature of its hour. The garage is unheated, and cold grease is stiff. The Pi's CPU temperature is recorded too but not used: the camera's load moves it.
2. **Baseline.** The first 40 full runs, fitted as a line of travel against temperature (Theil-Sen, the median of all pairwise slopes, so a few odd runs can't tilt it). With under 5 °C of spread there's no slope, only a median. The baseline then stays put, so slow wear can't creep into it.
3. **Drift.** The median of the last 20 runs, each brought to the baseline's temperature, minus the baseline's median.
4. **Level.**

| Status | When | What happens |
| --- | --- | --- |
| collecting | fewer than 40 full runs | the app shows n of 40 |
| ok | drift up to the watch level | |
| watch | over **0.3 s**, or 4 standard errors if that's more | amber in the app |
| alert | over **0.5 s**, or 6 standard errors if that's more, on **3 checks in a row** | red in the app, one push to the admins, one email |
| not judged | today is over 10 °C outside the baseline's temperatures | nothing: a December baseline says little about July |

A check with no new runs doesn't count towards the three. An alert clears when the drift is back under the watch level. Only slowing down is flagged.

Also tracked: runs over 2 s slower than the baseline (logged, and counted in the app), `travel_timeout`s in the last 7 days (usually someone stopping the door with the wall button; if nobody did, a reed is missing its magnet), and cycles (arrivals at the closed end). Torsion springs are commonly rated for about 10,000.

**If Open-Meteo is down**, nothing is saved and the next run, 5 minutes later, tries again.

### Why these numbers

0.5 s is about 4% of a run. It's far above this door's noise and well below the point where a door is obviously struggling. The design assumed runs vary by ±0.2 s. Measured reed to reed they vary by about 0.02-0.04 s, so the floors decide, not the standard errors. They could be tighter, but the unknown for now is how much a real cold spell slows this door. Look again once the baseline has seen one.

## First numbers (backfilled Dec 22, 2026)

[scripts/backfill_moves.py](../scripts/backfill_moves.py) rebuilt the moves from before v0.10.0 out of the cloud's events table, plus the Pi's journal for Dec 15, before that table existed. Runs we started are corrected to reed to reed with their own logged motor-start time, or the door's median where it wasn't logged.

| | Opening | Closing |
| --- | --- | --- |
| Full runs, Dec 15-20 | 17 | 17 |
| Median | 12.85 s | 12.51 s |
| Spread (robust standard deviation) | 0.036 s | 0.016 s |
| Range | 12.64-12.89 s | 12.46-12.55 s |
| Outdoor temperature | -7.3 to 2.0 °C | -7.3 to 2.0 °C |

49 moves in all: 34 full runs, 12 that reached an end from part-way, and 3 timeouts (the wall-button stops from the motion check's tests). 28 cycles.

These are provisional: a baseline needs 40 runs each way. At the 2 or so a day of the first week, that's early January. The design expected about 10 moves a day; the real number is about 6.

The two fastest openings (12.64 and 12.66 s) each came seconds after the door had just moved or twitched off its closed reed. Medians ignore them.

## Changing what's normal

Settings → Admin → Device health → **Update what's normal** (it appears once there's a baseline):

- **Use every run so far**: refits over everything, so the line covers more temperatures. For a change of season.
- **Start over after a service**: forgets the old baseline and collects 40 new runs. For new springs, rollers or a motor adjustment.

Both are in the audit log (`travel.baseline.all`, `travel.baseline.fresh`).

## Where it shows

- **App:** the Device health card, admins only ([api.md](api.md#get-doors1healthtravel--post-doors1healthtravelbaseline)).
- **Dashboard:** `TravelUpS`, `TravelDownS` (the day's median) and `OutdoorC` (the day's mean), one point a day at 12:00 UTC of the day it describes. Travel and temperature are two charts, not two axes on one.

## Privacy

Moves are kept without expiry, so they don't say who: `source` is only `app`, `voice`, `google`, `local` or `cli`. Who pressed stays in the activity log, for 90 days. Open-Meteo gets the city's coordinates to 2 decimals, and nothing else about the garage. Weather data by [Open-Meteo.com](https://open-meteo.com/) (CC BY 4.0).

## Cost

About US$0.04 a month: three metrics with data one hour in 24. The table, the rule, the once-a-day reads and the emails round to zero.

## Limits

- A move while the Pi's clock isn't set yet (just after a power cut with no internet) isn't recorded.
- A move during an internet outage is sent once it's back, unless garaged restarts first.
- It says *that* the door slowed down, not why.
