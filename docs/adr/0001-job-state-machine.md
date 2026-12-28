# ADR 0001: Runner state machine

- **Status:** Accepted, 2026-12-26
- **Scope:** v0.1, one `ci-runnerd` process on one host

## Context

`ci-runnerd` can be killed at any moment, including between two related steps such as starting a container and recording that it started. The target is 0 lost jobs and 0 leaked containers when it is killed with `kill -9` during a 50-job matrix.

Two facts about GitHub shape the design:

- **Runners are not tied to jobs.** We create runners, and GitHub assigns a job to any idle one. When a container starts, we don't know which job it will get.
- **A message is acknowledged only after we handle it.** `Listener.Run` in `actions/scaleset` v0.5.0 calls `DeleteMessage` after `Scale` returns without an error. Handlers must therefore tolerate seeing the same message twice.

## Decision

### Track runners, not jobs

There is one SQLite row per runner and no jobs table. The key is a random name, `cir-<random>`, which is also the container name and the Docker label `ci-runner.name`. Job details are filled in on `JobStarted`.

Columns: `name`, `state`, `reason`, `github_runner_id`, `job_id`, `repo`, `workflow`, `created_at`, `started_at`, `finished_at`, `updated_at`. Rows are never pruned, because the benchmarks use them.

### States

```
pending ──▶ idle ──▶ busy ──▶ done
   │         │        │
   └─────────┴────────┴─────▶ failed(reason)
```

| Transition | When | Owner |
|---|---|---|
| insert `pending` | Before `docker run` | Scaler |
| `pending → idle` | `docker run` succeeded, or startup recovery | Scaler |
| `idle → busy` | `JobStarted` | Scaler |
| `busy → done` | `JobCompleted`, **before** the container is removed | Scaler |
| `pending → failed(start_error)` | `docker run` failed, or startup recovery | Scaler |
| any live state `→ failed(*)` | See the reconciler rules | Reconciler |

`done` means the runner finished its job, not that the job passed. GitHub holds the job's result.

Failure reasons: `start_error`, `timeout`, `orphaned`, `exited_without_job`.

### Every transition is a compare-and-swap

The Store has one method per allowed move, so a caller can't request a move that isn't in the table above:

```go
func (s *Store) MarkIdle(ctx context.Context, name string) (bool, error)
func (s *Store) MarkBusy(ctx context.Context, name string, job Job, startedAt time.Time) (bool, error)
func (s *Store) MarkDone(ctx context.Context, name string, finishedAt time.Time) (bool, error)
func (s *Store) MarkFailed(ctx context.Context, name string, from State, reason Reason) (bool, error)
// UPDATE runners SET state=?, ... WHERE name=? AND state=?
```

Each returns `false` if the row was not in the expected state, which callers treat as a harmless no-op. `MarkBusy` saves the job details and the state in one write, so a crash can't leave one without the other.

If the Scaler and reconciler race, the second write changes nothing. Duplicate messages are handled the same way. Only the Scaler moves a runner forward.

### Docker decides what exists; SQLite records what we intended

The reconciler runs every 60 seconds:

| Row | Container | Action |
|---|---|---|
| `pending` for over 60 s | Missing | `failed(start_error)` |
| `idle` or `busy` | Running | Nothing, unless over the time limit |
| `busy` for over 60 min | Running | `failed(timeout)`, remove container |
| `idle` or `busy` | Missing | `failed(orphaned)` |
| `busy` | Exited, grace period over | `failed(orphaned)`, remove container |
| `idle` | Exited, grace period over | `failed(exited_without_job)`, remove container |
| `done`, `failed` or no row | Any state | Remove container |

Whenever a runner is marked `failed`, its registration is also deleted from GitHub. A failed container removal is retried on the next pass. A failed GitHub deletion is only logged, so an offline runner can stay listed on GitHub.

The Scaler keeps working during a pass, so rows are read twice: before and after listing containers. A runner has lost its container only if its row was there **before** the list. A container is a leftover only if it has no live row **after** the list. Reading once, in either order, could kill a runner that had just started.

**Grace period: 30 seconds**, counted from the container's exit or our reconnection to GitHub, whichever is later. Normally `JobCompleted` arrives first, but after a crash or a network delay the container may exit long before we hear about it. Without the wait, a successful job could be recorded as a failure. Until we have reconnected, no runner is failed for having an exited container.

### Startup recovery

Before connecting to GitHub, the Scaler checks the container for each `pending` row:

| Container | Action |
|---|---|
| Running | `pending → idle`; it may already have a job |
| Created but never started | Remove it, `failed(start_error)`, delete the GitHub registration |
| Started, then exited | `pending → idle`, then the grace period applies |
| Missing | `failed(start_error)`, delete the GitHub registration |

The runner image is also pulled at startup, so a slow first pull doesn't trip the 60-second `pending` limit.

### Exit on database write errors

If a SQLite write fails, `ci-runnerd` exits and systemd restarts it, which runs the startup recovery above. For example, `docker run` may succeed while saving `idle` fails. Running containers are not affected, because they belong to Docker.

- A `Mark` method that returns `false` is not an error.
- SQLite's `busy_timeout` is set, so brief lock contention waits instead of causing an exit.
- The GitHub message being handled is not acknowledged, because `Scale` never returns successfully.
- The systemd unit uses `Restart=always` and `RestartSec=5`. With systemd's default 100 ms delay, repeated failures would hit its start limit and it would stop retrying.

### Message handling

- Jobs that GitHub offers (`JobAvailable`) are claimed with `AcquireJobs`, but only for allowed repos.
- The last `TotalAssignedJobs` is remembered and checked on quiet polls too, so a failed runner is replaced even if no new message arrives.
- If GitHub or Docker can't start a runner, it becomes `failed(start_error)` and the Scaler tries again on the next poll. This doesn't stop the process.
- If `JobCompleted` arrives for an `idle` runner, `JobStarted` was missed. The Scaler moves it through `busy` to `done`.
- `started_at` and `finished_at` come from GitHub's timestamps inside the messages, because `JobStarted` can arrive as late as `JobCompleted` does.
- After `JobCompleted`, the container gets up to 10 seconds to exit by itself before it is removed. New runners are started first, so they don't wait for this.

### No scale-down

The Scaler starts `min(TotalAssignedJobs, maxRunners) − live runners`, and never removes surplus idle ones. Deleting an idle runner races with GitHub assigning it a job. Agent PRs cause bursts and frequent cancellations, so surplus runners are common, and the next push can use them without waiting for a container to start.

### One locked-down profile for every job

A `pull_request` run uses the workflow file from the PR, so untrusted code could edit `runs-on` to pick a more relaxed pool. With one profile there is nothing to pick. Labels for agent PRs may be used for metrics, never for isolation.

## Alternatives rejected

- **Jobs table, or states keyed on the job:** the job isn't known when the container starts.
- **`stopping` and `orphaned` states:** retries and the `reason` column already cover them.
- **Retrying failed database writes in the process:** a second recovery path to build and test, when startup recovery already covers it.
- **In-memory locks:** they don't survive a crash.
- **Killing every `pending` container at startup:** less code, but it can kill a running job.
- **A separate pool for agent PRs:** it needs routing that the PR itself can change.

## Consequences

- A crashed runner holds its slot for roughly 30–90 seconds before it is detected.
- Idle containers can stay up indefinitely. If stale ones become a problem, add a 24-hour limit to the reconciler.
- If the database stays unwritable, for example because the disk is full, `ci-runnerd` keeps restarting and takes no new jobs until someone fixes it.
- After a crash, GitHub refuses a new session until the old one expires, which took about a minute. Running jobs are not affected, but new ones wait. A normal stop closes the session, so a restart takes seconds.
- A legitimate job longer than 60 minutes is killed.
- If `JobCompleted` arrives after the grace period, the runner stays `failed(orphaned)` even if the job passed. This affects our statistics, not GitHub's result.

## Measured on 2026-12-26

Real jobs on `ci-runner-test`, on a Mac with 2 runners. These are small samples.

| Question | Result |
|---|---|
| Are missed messages delivered to a new session after `kill -9`? | Yes. Jobs that finished while `ci-runnerd` was down for 50 s were recorded as `done` after the restart. |
| Are jobs lost in crashes? | No. 4 of 4 jobs passed through one long outage, and 12 of 12 through five crashes. No containers or GitHub runners were left over. |
| Does a 50-job matrix survive five `kill -9`s? | Yes. 50 of 50 jobs passed and were recorded as `done`, with nothing left over. This one ran on a simulated Ubuntu server on the Mac, with 6 runners (`bench/crash.py`, seed 385655). |
| When does `JobCompleted` arrive? | 0.1–2.3 s before the container exits (8 jobs). |
| When does `JobStarted` arrive? | 3–28 s after the job starts (8 jobs), often together with `JobCompleted`. |
| How long does reconnecting take after a crash? | 63–74 s when restarted at once (5 crashes). |

**Repeated on a real server, 2026-12-27** (Google Cloud `n2-standard-8`): 50 of 50 jobs passed through five `kill -9`s, with nothing left over. The 30-second grace period stays as it is: none of the 140 jobs run that day was wrongly marked as failed.
