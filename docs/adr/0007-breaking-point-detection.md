# ADR-0007: Breaking-point detection

- Status: Accepted
- Date: 2026-12-10
- Module: M3

## Context

A ramp report already names the second where p99 crossed the SLO (ADR-0006). What a reader wants from a ramp is one number: how much load the target takes before it falls over, and how sure the report is about it. Two questions hide in that:

1. **Capacity.** Where does the target stop keeping up with the offered rate? That is the knee of the throughput curve: answered requests per second against offered requests per second, which follows the diagonal and then bends away from it.
2. **Sustainable rate.** What is the highest offered rate the target held while meeting its latency objective, for long enough to count?

The data is a per-second series. It is noisy (the offered count of a second varies with scheduling, answers of a request land in the wall-clock second they arrive in, not the one they were scheduled in), it can have seconds without load (gaps between stages, the end of a run), and some runs never reach the knee or start past it. A detector that always names a point would invent a breaking point for a target that kept up with everything; one that needs a clean curve would find nothing on real data.

## Decision

**Goodput, not throughput.** Each series point gains `goodput_rps`: HTTP answers with a status below 400 that arrived in that wall-clock second. A rate limiter or a failing backend answers fast with `429` or `503`, so raw throughput keeps up with the offered rate while the useful work plateaus; goodput shows the plateau.

**Knee = goodput falls short of the offered rate, smoothed and confirmed** (`method: goodput-ratio`). Only open-model seconds within the planned duration with offered load count (closed-model "offered" is the throughput itself, so it has no knee; seconds after the last stage carry only late answers). **Latency lag.** Goodput counts an answer in the second it arrives, the offered count in the second it was scheduled, so a target that takes L seconds to answer even at low load delivers in second t what was offered in second t − L. The detector estimates that unloaded lag as the 10th percentile of the per-second median latencies (`lag_s`; ignored below 0.1 s, capped at 30 s) and compares goodput with the offered count shifted by it (split between the two seconds a fractional lag straddles). Only the unloaded latency is used: shifting by each second's own latency would follow the target into overload and hide the knee, since requests that queue still arrive at the rate the target delivers. With a lag the knee's `offered_rps` is the shifted rate, the one whose answers were due in that second.

For each such second the ratio is the sum of goodput over the sum of (shifted) offered requests in a centered 3-second window (`smoothing_s`); a second without load is absent rather than zero, so a gap narrows the window instead of faking a drop. The knee is the first second whose ratio is below 0.9 (`threshold`) and stays below for 5 consecutive seconds (`confirm_s`) of elapsed time within the same stage: a dip at the end of one stage and another at the start of a later one are two blips, not one knee. Smoothing spreads a dip of d seconds over d + 2, so confirming over 5 lets dips of up to 2 s pass. The knee reports its second, stage and step, the offered rate there, the smoothed goodput and ratio, and `last_ok_offered_rps`, the highest offered rate of a second that kept up before it. `peak_goodput_rps` is the highest smoothed goodput of the run: the capacity estimate when the ramp went past it.

**No knee is claimed on too little data.** With fewer than 8 usable seconds, or a drop only in the last seconds that cannot be confirmed, `detected` is false and `reason` says which. A confirmed shortfall before 3 seconds have kept up is a **warm-up** (a slow start, or a lag the shift did not cover): the scan goes on and counts the baseline again after it, and a later knee says it followed a warm-up. Only when no second ever kept up does the report say the run started past the breaking point; when fewer than 3 kept up after a warm-up it says the run never settled. A curve that keeps up to its end reports "no knee" and the highest rate tested, unless goodput was short of the offered rate on average (in dips each too short to confirm a knee): that is reported as `unstable` with `low` confidence, never as "kept up".

**Confidence** is `high` when at least 5 seconds kept up before the knee and the median ratio from the knee on is below 0.75 (a collapse, not a graze); `medium` for a knee with a shorter baseline or a shallow drop (a plateau just past the threshold); `low` when the offered rate at the knee was not above what had already been sustained (a constant-rate stage where the target degraded over time: the knee then says "when", not "at what rate"); `none` without a knee (`low` for an unstable run).

**Sustainable rate** (with an SLO). A window of `sustain_s` consecutive seconds qualifies when every second had responses with the SLO percentile within the objective and the window's goodput is at least 90 % of its offered requests. `max_rps` is the lowest offered rate inside the best qualifying window, i.e. the rate held for the whole window; `from_s`, `to_s` and `value_ms` (the worst percentile in it) locate it. Closed-model seconds count here: their rate is what they sent.

**Computed with the report.** The detector is a pure function of the per-second series (the SLO percentile comes from the per-second histograms while a run is held in memory, from the point's p50/p90/p95/p99 when recomputed from a stored report; for another percentile a recomputed `sustainable` is not found and its `reason` says the points do not carry it), so live reports, final reports and tests share it, and the comparison report (M4) reads it from each run.

## Alternatives considered

- **Kneedle (maximum distance from the chord of the normalized curve).** Finds the point of maximum curvature on a smooth, monotonic curve. On a real ramp the curve is not monotonic after the collapse (goodput drops towards zero), noise and gaps create spurious curvature, and Kneedle always returns a point, so it needs its own "is there a knee at all" test anyway. The ratio has a direct meaning ("the target answered less than 90 % of what was asked"), copes with gaps by construction and says "no knee" when there is none.
- **Latency knee only (the SLO crossing).** Already reported; it needs an objective and misses fast failures (a rate limiter keeps latency low while rejecting). The breaking point complements it.
- **Scheduled-second success ratio (errors of the requests scheduled in a second).** Aligned with the offered count, but blind to a target that queues without failing (all requests eventually succeed, late); wall-clock goodput falls in both cases.
- **Fitting a model (e.g. the Universal Scalability Law) to the curve.** Extrapolates capacity beyond the tested range, which is attractive, but needs many points across the curve and fails silently on the shapes real targets have past saturation (collapse rather than retrograde scaling).

## Consequences

- On the recorded degrading ramp the knee lands where the SLO crossing is and the sustainable rate just below it ([results](../benchmarks/p5-degrading-ramp.md)); `scripts/demo-p5.sh` asserts both fall within a band around the upstream's theoretical 400 req/s limit.
- Goodput is counted in the wall-clock second the answer arrived in. The lag shift covers a target that is slow even at low load (unit tests ramp against targets answering in 0.5, 1 and 2 s and find the knee within a few percent of the same target answering at once); latency that varies a lot at low load is covered only up to its 10th percentile, and what is left shows as a warm-up or a shallower ratio. On targets answering in milliseconds there is no shift.
- The threshold and windows are constants, documented in the report itself (`threshold`, `smoothing_s`, `confirm_s`) so a reader can judge the claim. A ramp that spends fewer than about 10 s past the knee cannot confirm it: ramps should run well past the expected limit.
- On a linear ramp the sustainable rate is the start of a `sustain_s`-second window, so it sits about (`sustain_s` − 1) × the ramp slope below the last second within the SLO.
