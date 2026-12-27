#!/usr/bin/env python3
"""Kills ci-runnerd with kill -9 while it runs a matrix of real jobs, then
checks that no job was lost and nothing was left behind.

    bench/crash.py --repo OWNER/TEST-REPO --on "ssh root@SERVER"

--on is the command that runs things on the server. systemd must restart
ci-runnerd (see deploy/ci-runnerd.service), and no other jobs may be running.
The test repo needs the test.yml workflow. Exits with 1 if any check fails.
"""
import argparse, json, random, re, shlex, subprocess, sys, time

# Runs on the server. Prints the number of runners in each state.
COUNT_ROWS = """
import json, sqlite3
db = sqlite3.connect("file:/var/lib/ci-runner/ci-runner.db?mode=ro", uri=True)
print(json.dumps(dict(db.execute("SELECT state || CASE reason WHEN '' THEN '' ELSE '/' || reason END, count(*) FROM runners GROUP BY 1"))))
"""


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--repo", required=True)
    ap.add_argument("--on", required=True, help='such as "ssh root@SERVER"')
    ap.add_argument("--jobs", type=int, default=50)
    ap.add_argument("--seconds", type=int, default=30, help="how long each job runs")
    ap.add_argument("--crashes", type=int, default=5)
    ap.add_argument("--seed", type=int, default=random.randrange(10**6), help="repeats the same crash timing")
    a = ap.parse_args()
    rng = random.Random(a.seed)

    def run(cmd, stdin=None):
        for attempt in range(5):
            p = subprocess.run(cmd, input=stdin, capture_output=True, text=True)
            if p.returncode == 0:
                return p.stdout.strip()
            if cmd[:2] == ["gh", "workflow"]:
                break  # it may have started, so running it again could run it twice
            time.sleep(3 * (attempt + 1))
        raise RuntimeError(f"{shlex.join(cmd)}: {p.stderr.strip()}")

    on = lambda script: run([*shlex.split(a.on), "sh"], script)
    rows = lambda: json.loads(on(f"python3 - <<'PY'\n{COUNT_ROWS}\nPY"))
    pid = lambda: on("systemctl show -P MainPID ci-runnerd")
    containers = lambda: int(on("docker ps -aq --filter label=ci-runner.name | wc -l"))
    log = lambda text: print(time.strftime("%H:%M:%S"), text, flush=True)

    def connected():
        p = pid()
        return p != "0" and "yes" == on(f'journalctl -q --no-pager _PID={p} | grep -q "waiting for jobs" && echo yes || echo no')

    def jobs(run_id):
        out = run(["gh", "api", "--paginate", f"repos/{a.repo}/actions/runs/{run_id}/jobs?per_page=100", "--jq", ".jobs[]|[.status, .conclusion]|@json"])
        return [json.loads(line) for line in out.splitlines()]

    if containers() or not connected():
        sys.exit("ci-runnerd must be connected and idle before the test")
    before = rows()
    out = run(["gh", "workflow", "run", "test.yml", "-R", a.repo, "-f", f"jobs={json.dumps(list(range(1, a.jobs + 1)))}", "-f", f"seconds={a.seconds}"])
    run_id = re.search(r"/runs/(\d+)", out).group(1)
    started = time.time()
    log(f"run {run_id}: {a.jobs} jobs, {a.crashes} crashes, seed {a.seed}")

    crashes = 0
    while crashes < a.crashes:
        # Crash only while jobs run and ci-runnerd is connected, at a random moment.
        while not (containers() and connected()):
            if all(s == "completed" for s, _ in jobs(run_id) or [["", ""]]):
                break
            time.sleep(1)
        else:
            time.sleep(rng.uniform(0, a.seconds))
            running = int(on("docker ps -q --filter label=ci-runner.name | wc -l"))
            if not running:
                continue
            on(f"kill -9 {pid()}")
            crashes += 1
            log(f"crash {crashes}, with {running} containers running")
            continue
        break

    while not all(s == "completed" for s, _ in jobs(run_id)):
        time.sleep(5)
    log(f"all jobs finished after {time.time() - started:.0f}s; waiting for one reconciler pass")
    while not connected():
        time.sleep(1)
    time.sleep(100)  # one 60 s interval, plus the 30 s grace period

    results = jobs(run_id)
    after = rows()
    new = {k: v - before.get(k, 0) for k, v in after.items() if v != before.get(k, 0)}
    passed = sum(c == "success" for _, c in results)
    registered = int(run(["gh", "api", f"repos/{a.repo}/actions/runners", "--jq", ".total_count"]))
    failed = False
    for name, got, want in [
        ("crashes", crashes, a.crashes),
        ("jobs passed", passed, a.jobs),
        ("jobs recorded as done", new.get("done", 0), a.jobs),
        ("containers left over", containers(), 0),
        ("runners left on GitHub", registered, 0),
    ]:
        failed |= got != want
        print(f"  {'ok  ' if got == want else 'FAIL'} {name}: {got} (want {want})")
    print(f"  new rows by state: {new}")
    sys.exit(failed)


if __name__ == "__main__":
    main()
