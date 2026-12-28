"""Recompute #68 from ramlab JSONL. Pass four independent series per Mac."""
from __future__ import annotations

import argparse
import json
from collections import Counter
from pathlib import Path
from statistics import median

MIB = 1 << 20
BRANCHES = ("base", "host", "control", "limit")
MARGIN, LIMIT, THRESHOLD = (x * MIB for x in (128, 320, 80))


def require(ok, message):
    if not ok:
        raise ValueError(message)


def p95(values):
    return sorted(values)[(95 * len(values) - 1) // 100] if values else None


def eligible(task):
    return (task["verified"] and task["quality"] == "sampled"
            and task["samples"] >= 2 and (task["peak"] or 0) > 0)


def verify(rows):
    meta, model = rows[0], rows[9]
    series, trials = meta["series"], meta["trials"]
    require(meta["phase"] == "protocol" and series in range(1, 5)
            and trials == (1 if meta["pilot"] else 10)
            and (meta["margin"], meta["limit"], meta["threshold"]) == (MARGIN, LIMIT, THRESHOLD)
            and len(rows) == 14 + 4 * trials, "invalid protocol or incomplete series")
    calibration = meta["calibration"]
    free = calibration["relative_free"]
    drops = [max(0, x-y) for x, y in zip(free, free[8:])]
    step = 16 * MIB
    require(len(free) == (13 if meta["pilot"] else 121)
            and len(calibration["t"]) == len(free)
            and all(0 <= t - i*250 < 100 for i, t in enumerate(calibration["t"]))
            and calibration["p95_drop"] == p95(drops) and calibration["max_drop"] == max(drops)
            and calibration["reserve"] == max(1, (max(drops) + step-1)//step) * step, "calibration")
    expected = []
    for i, role in enumerate("AB"):
        peaks = []
        for n, row in enumerate(rows[1+4*i:5+4*i], 1):
            t, = row["tasks"]
            require((row["phase"], row["branch"], row["trial"], t["role"]) ==
                    ("train", "train", n, role), "invalid training order")
            if eligible(t):
                peaks.append(t["peak"])
        value = int(median(peaks)) if len(peaks) >= 3 else None
        expected.append(value if value and value <= MARGIN else None)
    require(model["phase"] == "model" and model["median"] == expected, "non-training estimate")
    for pos, row in enumerate(rows[10:]):
        trial, j = divmod(pos, 4)
        branch = BRANCHES[(series-1+trial+(0, 1, 3, 2)[j]) % 4]
        require((row["phase"], row["branch"], row["trial"]) ==
                ("test" if trial else "warm", branch, trial), "invalid rotation")
        require([(t["role"], t["ready"]) for t in row["tasks"]] == [("A", 0), ("B", 250)], "readiness")
    for row in rows[1:9] + rows[10:]:
        for t in row["tasks"]:
            require(type(t["probes"]) is int and t["probes"] >= 0, "invalid probe count")
            if not t["verified"]:
                require(row.get("error"), "missing failure")
                continue
            require(t["verified"] is True and t["state"] == "succeeded" and
                    t["ready"] <= t["accepted"] <= t["start"] <= t["loaded"] <
                    t["done"] <= t["end"] <= row["elapsed"]+5
                    and t["start"]-t["accepted"] == t["wait_ms"], "invalid timing")
            require((t["probes"] > 0) == (row["branch"] in ("host", "limit")), "admission path")
            prior = t["prior"]
            if prior is not None:
                other = 1 if t["role"] == "A" else 0
                require(t["probes"] > 0 and prior["reserved"] == expected[other]+MARGIN and
                        any(s["t"] == prior["t"] and s["m"][other] == prior["measured"]
                            for s in row.get("trace") or []), "unaligned commitment")
    return series, expected


def observed(row):
    # Inspect the points themselves, even zero-length or isolated pressure
    # readings that cannot be counted as intervals with sustained pressure.
    trace = row.get("trace")
    if row.get("error") or not trace:
        return False
    if not (0 <= trace[0]["t"] <= 100 and trace[-1]["t"] == row["elapsed"]):
        return False
    if any(not 0 <= b["t"] - a["t"] <= 250 for a, b in zip(trace, trace[1:])):
        return False
    if any(type(s["p"]) is not int or s["p"] != 1 or len(s["m"]) != 2 for s in trace):
        return False
    for task in row["tasks"]:
        slot = 0 if task["role"] == "A" else 1
        if row["phase"] != "train" and not eligible(task):
            return False
        if task["pressure_max"] != 1 or not any(
                task["loaded"] <= s["t"] <= task["done"] and (s["m"][slot] or 0) > 0 for s in trace):
            return False
    return (all(row[k] is not None and row[k] >= 0 for k in ("cpu_us", "swap_in", "swap_out"))
            and (row["rss"] or 0) > 0)


def above(sample, tasks):
    if not all(t["verified"] for t in tasks):
        return None
    total = 0
    for m, t in zip(sample["m"], tasks):
        if m is not None:
            require(m > 0, "invalid footprint")
            total += m
        elif t["start"] is not None and t["start"] <= sample["t"] < t["end"]:
            return None
    return total > THRESHOLD


def exposure(row):
    # Assign a short interval only when both endpoint observations agree.
    # Split normal, warning and critical pressure. No interpolation over gaps.
    out = Counter()
    trace = row["trace"]
    require(trace and trace[-1]["t"] == row["elapsed"], "incomplete sample series")
    out["pressure_unknown_ms"] = out["synthetic_unknown_ms"] = trace[0]["t"]
    for a, b in zip(trace, trace[1:]):
        dt = b["t"] - a["t"]
        require(dt >= 0, "reordered samples")
        if dt > 250:
            out["long_gaps"] += 1
        if dt > 250 or a["p"] != b["p"] or a["p"] not in (1, 2, 4):
            out["pressure_unknown_ms"] += dt
        else:
            out[{1: "normal_ms", 2: "warning_ms", 4: "critical_ms"}[a["p"]]] += dt
        left, right = above(a, row["tasks"]), above(b, row["tasks"])
        if dt > 250 or left is None or left != right:
            out["synthetic_unknown_ms"] += dt
        elif left:
            out["above_ms"] += dt
    return out


def summarize(series, branch):
    rows = [(r, estimates) for run, estimates in series for r in run[14:] if r["branch"] == branch]
    elapsed = sum(r["elapsed"] for r, _ in rows)
    costs = ("cpu_us", "rss", "swap_in", "swap_out")
    out, failures, initial = Counter(), Counter(), Counter()
    starts, queues, delays, b_starts, b_queues, errors = [], [], [], [], [], []
    for row, estimates in rows:
        a, b = row["tasks"]
        if row.get("error"):
            failures[row["error"]] += 1
        if row.get("trace"):
            out.update(exposure(row))
            out["samples"] += len(row["trace"])
        else:
            out["pressure_unknown_ms"] += row["elapsed"]
            out["synthetic_unknown_ms"] += row["elapsed"]
        if a["verified"] and b["verified"]:
            out["overlap_pairs"] += min(a["done"], b["done"]) > max(a["loaded"], b["loaded"])
        for task, pred in zip((a, b), estimates):
            if task["initial_reason"]:
                initial[task["initial_reason"]] += 1
            if not task["verified"]:
                continue
            starts.append(task["start"]-task["ready"])
            queues.append(task["wait_ms"])
            if task is b:
                b_starts.append(starts[-1])
                b_queues.append(queues[-1])
                delays.append(task["end"]-task["ready"])
            if eligible(task) and pred is not None:
                errors.append(task["peak"] - pred)
            out["prior_seen"] += task["prior"] is not None
    n = len(rows)
    stats = {k: out[k] for k in ("normal_ms", "warning_ms", "critical_ms", "pressure_unknown_ms", "long_gaps",
                                  "above_ms", "synthetic_unknown_ms", "overlap_pairs", "samples", "prior_seen")}
    stats.update(pairs=n, planned=2*n, verified=len(starts), b_verified=len(delays),
                 failed_pairs=dict(failures), initial_reasons=dict(initial), elapsed_ms=elapsed,
                 per_hour=len(starts)*3600000/elapsed if elapsed and not failures else None,
                 queue_p95=p95(queues), start_p95=p95(starts), b_start_p95=p95(b_starts),
                 b_queue_p95=p95(b_queues), b_result_p95=p95(delays), measured=len(errors),
                 mae=sum(map(abs, errors))/len(errors) if errors else None,
                 underestimated=sum(x > 0 for x in errors),
                 above_margin=sum(x > MARGIN for x in errors),
                 max_under=max(0, max(errors)) if errors else None)
    for k in costs:
        valid = [r[k] for r, _ in rows if r[k] is not None]
        stats[k] = (max if k == "rss" else sum)(valid) if len(valid) == n else None
        stats[k+"_missing"] = n - len(valid)
    return stats


def first_project(records):
    # A and B full builds from #30 are the only class prior. Project C
    # never updates it, even in the second independent background.
    train = [t["eligible"] for r in records if r["phase"] == "train" for t in r["runs"]
             if t["role"] in ("A", "B") and t["target"] == "full" and t["eligible"]]
    forecast = max(train) + MARGIN
    result = []
    for row in records:
        if row["scenario"] != "new":
            continue
        t, = row["runs"]
        require(t["role"] == "C" and t["target"] == "full" and t["launch"]["n"] == 0
                and t["eligible"] and t["launch"]["pressure"] == 1, "unexpected new project")
        for cap in (320*MIB, 192*MIB, 128*MIB):
            result.append(dict(background=row["phase"], capacity=cap, class_start=forecast <= cap,
                               trial_excess=max(0, t["eligible"]-cap), observed=t["eligible"]))
    return dict(training=len(train), forecast=forecast, tests=result)


def load(path):
    with open(path, encoding="utf-8") as f:
        return [json.loads(line) for line in f]


def analyze(runs):
    series, numbers = [], set()
    for rows in runs:
        n, pred = verify(rows)
        require(n not in numbers, "duplicate series")
        numbers.add(n)
        series.append((rows, pred))
    stats = {b: summarize(series, b) for b in BRANCHES}
    incomplete = Counter(r["phase"] for rows, _ in series for r in rows[1:9] + rows[10:] if not observed(r))
    complete = (len(numbers) == 4 and not incomplete
                and all(not rows[0]["pilot"] and all(pred) for rows, pred in series))
    base, host = stats["base"], stats["host"]
    control, limit = stats["control"], stats["limit"]
    normal = complete and not any(r["warning_ms"] or r["critical_ms"] or r["long_gaps"] for r in (base, host))
    return dict(series=sorted(numbers), complete=complete, incomplete=dict(incomplete), branches=stats,
                throughput_90=10*base["elapsed_ms"] >= 9*host["elapsed_ms"] if normal else None,
                latency_120=host["b_result_p95"]*5 <= 6*base["b_result_p95"] if normal else None,
                synthetic_decrease=(limit["above_ms"] + limit["synthetic_unknown_ms"] < control["above_ms"])
                if complete else None,
                overload_proven=False)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("reports", nargs="+", type=Path)
    result = analyze([load(p) for p in parser.parse_args().reports])
    result["first_project"] = first_project(load(Path(__file__).resolve().parents[1]/"docs/memory-matrix.jsonl"))
    print(json.dumps(result, indent=2))
