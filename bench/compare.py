#!/usr/bin/env python3
"""Compares ci-runner with GitHub's ubuntu-latest on the same real builds.

    bench/compare.py --repo OWNER/TEST-REPO --runs 20

Each runner does one job at a time, so jobs never compete with each other. The
two runners work side by side, so both see the same network and GitHub
conditions. Times come from GitHub and are whole seconds:

    queue   from the job being created to it starting
    build   the build commands only
    run     the whole job, including checkout and setup
    total   queue + run

Raw results are saved to bench/results. Needs the gh CLI, and uses GitHub-hosted minutes.
"""
import argparse, concurrent.futures, datetime, json, math, pathlib, re, statistics, subprocess, time

RUNNERS = ["ci-runner", "ubuntu-latest"]
WORKLOADS = ["go", "typescript"]


def gh(*args):
    for attempt in range(5):
        p = subprocess.run(["gh", *args], capture_output=True, text=True)
        if p.returncode == 0:
            return p.stdout
        if args[0] == "workflow":
            break  # it may have started, so running it again could run it twice
        time.sleep(5 * (attempt + 1))
    raise RuntimeError(f"gh {' '.join(args)}: {p.stderr.strip()}")


def seconds(start, end):
    parse = lambda s: datetime.datetime.fromisoformat(s.replace("Z", "+00:00"))
    return (parse(end) - parse(start)).total_seconds()


def run_one(repo, runner, workload):
    out = gh("workflow", "run", "bench.yml", "-R", repo, "-f", f"runner={runner}", "-f", f"workload={workload}")
    run_id = re.search(r"/runs/(\d+)", out).group(1)
    while True:
        time.sleep(5)
        jobs = json.loads(gh("api", f"repos/{repo}/actions/runs/{run_id}/jobs"))["jobs"]
        if jobs and jobs[0]["status"] == "completed":
            break
    j = jobs[0]
    r = {"runner": runner, "workload": workload, "run_id": run_id, "conclusion": j["conclusion"]}
    if j["conclusion"] == "success":
        r["queue"] = seconds(j["created_at"], j["started_at"])
        r["run"] = seconds(j["started_at"], j["completed_at"])
        r["total"] = r["queue"] + r["run"]
        r["steps"] = {s["name"]: seconds(s["started_at"], s["completed_at"]) for s in j["steps"] if s["conclusion"] == "success"}
        r["build"] = build_time(r["steps"])
    print(f"  {runner:13} {workload:10} {j['conclusion']:8} queue {r.get('queue', '-')}s, run {r.get('run', '-')}s", flush=True)
    return r


def build_time(steps):
    """Leaves out the checkout, which mostly measures the network to GitHub."""
    return sum(t for name, t in steps.items() if name.startswith("Run ") and not name.startswith("Run actions/"))


def p95(values):
    """The smallest value that at least 95% of values don't exceed."""
    return sorted(values)[math.ceil(0.95 * len(values)) - 1]


def report(results):
    lines = ["| Workload | Time | ci-runner p50 / p95 | ubuntu-latest p50 / p95 | Difference at p50 |", "|---|---|---|---|---|"]
    for w in WORKLOADS:
        for metric in ["queue", "build", "run", "total"]:
            ours, theirs = ([r[metric] for r in results if r["runner"] == n and r["workload"] == w and metric in r] for n in RUNNERS)
            if not ours or not theirs:
                continue
            a, b = statistics.median(ours), statistics.median(theirs)
            change = "same" if a == b else f"{abs(1 - a / b):.0%} {'less' if a < b else 'more'} time" if b else "-"
            lines.append(f"| {w} | {metric} | {a:g} s / {p95(ours):g} s | {b:g} s / {p95(theirs):g} s | {change} |")
    lines.append("")
    for n in RUNNERS:
        mine = [r for r in results if r["runner"] == n]
        ok = sum(r["conclusion"] == "success" for r in mine)
        lines.append(f"{n}: {ok} of {len(mine)} jobs passed. Failed jobs are left out of the times.")
    return "\n".join(lines)


def self_test():
    assert p95(list(range(1, 21))) == 19 and p95([7]) == 7
    assert build_time({"Set up job": 1, "Run actions/checkout@v4": 9, "Run go build ./...": 5, "Post Run actions/checkout@v4": 1}) == 5
    assert seconds("2026-01-01T00:00:59Z", "2026-01-01T00:01:01Z") == 2
    ok = lambda runner, q, r: {"runner": runner, "workload": "go", "conclusion": "success", "queue": q, "run": r, "total": q + r}
    text = report([ok("ci-runner", 5, 60), ok("ubuntu-latest", 4, 80), {"runner": "ci-runner", "workload": "go", "conclusion": "failure"}])
    assert "| go | run | 60 s / 60 s | 80 s / 80 s | 25% less time |" in text, text
    assert "| go | queue | 5 s / 5 s | 4 s / 4 s | 25% more time |" in text, text
    assert "ci-runner: 1 of 2 jobs passed" in text, text


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--repo", required=True)
    ap.add_argument("--runs", type=int, default=20, help="jobs per runner and workload")
    ap.add_argument("--note", default="", help="saved with the results, such as the machine used")
    a = ap.parse_args()

    def series(runner):
        # Alternate workloads, so slow periods don't hit only one of them.
        return [run_one(a.repo, runner, w) for _ in range(a.runs) for w in WORKLOADS]

    with concurrent.futures.ThreadPoolExecutor() as pool:
        results = [r for s in pool.map(series, RUNNERS) for r in s]
    now = datetime.datetime.now(datetime.timezone.utc)
    path = pathlib.Path(__file__).parent / "results" / f"{now:%Y-%m-%d-%H%M}.json"
    path.parent.mkdir(exist_ok=True)
    path.write_text(json.dumps({"note": a.note, "repo": a.repo, "results": results}, indent=1) + "\n")
    print(f"\n{report(results)}\n\nSaved to {path}")


self_test()
if __name__ == "__main__":
    main()
