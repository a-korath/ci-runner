# ci-runner

**A self-hosted GitHub Actions runner for pull requests written by coding agents.**

An agent's PR is code that nobody has read yet, and CI runs it anyway. ci-runner gives every job its own locked-down container, blocks it from the server and private networks, and deletes everything it wrote. If ci-runner itself crashes, running jobs carry on and it picks them up again when it restarts.

[How it works](#how-it-works) • [Results](#results) • [Security](#security) • [Set up a server](#set-up-a-server) • [Development](#development) • [Design docs](#design-docs)

> [!IMPORTANT]
> This is a work in progress. It has been tested with real GitHub jobs on a rented cloud server, but only for a few hours. Use it only with private repos.

To use it, change one line in a workflow:

```yaml
jobs:
  test:
    runs-on: ci-runner
```

## How it works

`ci-runnerd` is one Go program on one server. It has no web server and opens no ports: it asks GitHub for work.

```mermaid
flowchart LR
    GH[GitHub Actions]
    subgraph server [Your server]
        S[Scaler] --> DB[(SQLite)]
        R[Reconciler] --> DB
        S -->|starts and removes| C[One container per job]
        R -->|cleans up| C
    end
    S <-->|long poll| GH
    C <-->|runs one job| GH
```

1. The **Scaler** hears from GitHub that jobs are waiting. It records a new runner in SQLite, then starts a container for it.
2. The container runs GitHub's official runner, which takes exactly one job.
3. When the job ends, the container and everything in it are deleted.
4. Every 60 seconds the **Reconciler** compares SQLite with Docker. It removes leftover containers, stops jobs that run for over an hour, and marks runners that died.

Each runner moves through a small set of states, and only forwards:

```
pending ──▶ idle ──▶ busy ──▶ done
   └─────────┴────────┴─────▶ failed(reason)
```

Three rules make it safe to kill at any moment:

- **Intent is saved first.** The `pending` row exists before the container does, so a crash never leaves a container that nobody knows about.
- **Every move is a compare-and-swap.** If a message arrives twice, or the Scaler and Reconciler race, the second write does nothing.
- **GitHub's messages are acknowledged last.** If `ci-runnerd` dies while handling one, GitHub sends it again.

## Results

Measured with real GitHub jobs on a Google Cloud `n2-standard-8` server: 8 vCPUs (4 physical cores) and 32 GB of memory.

### Crash safety

`ci-runnerd` was killed with `kill -9` five times, at random moments, while it ran 50 jobs that each sleep for 30 seconds:

| Check | Result |
|---|---|
| Jobs passed | 50 of 50 |
| Jobs recorded as done | 50 of 50 |
| Containers left over | 0 |
| Runners left on GitHub | 0 |

### Speed

One job at a time, 20 runs of each build on each runner, median / 95th percentile:

| Build | Time | ci-runner | `ubuntu-latest` | Difference in median |
|---|---|---|---|---|
| Go ([`cli/cli`](https://github.com/cli/cli)) | Wait to start | 4 s / 4 s | 7 s / 8 s | |
| | Whole job | 77 s / 78 s | 118 s / 130 s | **35% less time** |
| TypeScript ([`microsoft/TypeScript`](https://github.com/microsoft/TypeScript)) | Wait to start | 4 s / 5 s | 7 s / 18 s | |
| | Whole job | 44 s / 46 s | 52 s / 67 s | **15% less time** |

That is the best case, because each job had idle CPU cores around it. Every job may use 2 CPUs, so running more at once slows them down (median for the whole job, 12 jobs of each build at 4 and 6):

| Jobs at once | Go | TypeScript |
|---|---|---|
| 1 | 77 s | 44 s |
| 4 | 115 s | 56.5 s |
| 6 | 166 s | 80.5 s |
| `ubuntu-latest`, for comparison | 118 s | 52 s |

With one runner per 2 vCPUs, jobs take about as long as they do on GitHub. With more runners than that, they are slower.

To repeat these, use [`bench/crash.py`](bench/crash.py) and [`bench/compare.py`](bench/compare.py). The raw speed results are in [`bench/results`](bench/results).

## Security

Every job gets the same container, whoever wrote the PR. A PR can edit its own workflow file, so if there were a more relaxed option, it could choose it.

- **No privileges:** a normal user, no Linux capabilities, no `sudo` and no Docker socket.
- **Limits:** 2 CPUs, 8 GB of memory, 2,048 processes and 60 minutes.
- **Network:** jobs can reach the public internet, but not the server, private networks, cloud metadata or each other.
- **No leftovers:** no shared folders or caches on the server, so one job can't tamper with the next.

> [!WARNING]
> Jobs share the server's kernel, so a kernel exploit could take over the server. Jobs can also send anything they can read to the internet. The [threat model](docs/threat-model.md) covers these and the other known gaps.

The [red-team test](docs/redteam.md) ran a hostile PR against ci-runner and lists what was blocked and what got through.

The lockdown has a cost. Jobs can't use `sudo`, `docker build`, or the `container:` and `services:` workflow keys. The [runner image](images/runner/Dockerfile) includes Go, Python, Node and common build tools.

## Set up a server

You need a machine used for nothing else, running Ubuntu 24.04, and a private repo.

1. Create a [GitHub App](https://docs.github.com/en/apps/creating-github-apps) with the repository permission **Administration: read and write**. Install it on that one repo only, and download its private key.
2. Build ci-runner and copy it to the server:

   ```bash
   GOOS=linux GOARCH=amd64 go build -o ci-runnerd ./cmd/ci-runnerd
   rsync -a --exclude .git --exclude '*.pem' --exclude '*.db*' ./ root@SERVER:/opt/ci-runner/
   ssh root@SERVER /opt/ci-runner/deploy/setup.sh
   ```

3. The script stops and tells you what is missing. Fill in `/etc/ci-runner/env` and copy the key to `/etc/ci-runner/app.pem`.
4. Run the script again. It starts the service and waits until it is connected to GitHub.

Each time it runs, [`setup.sh`](deploy/setup.sh) tries to reach the server, private networks and cloud metadata from inside a container, and stops if anything gets through. To update ci-runner, repeat steps 2 and 4.

## Development

You need Go 1.27 and Docker.

```bash
./check.sh                  # lint, package rules, vulnerabilities and secrets
go test -race ./...         # everything; uses the real Docker daemon
go test -short ./...        # skips the tests that need Docker
deploy/test-firewall.sh     # the firewall, on a throwaway server
deploy/test-service.sh      # the systemd service, on a throwaway server
```

GitHub runs all of these on every pull request, except the `-short` tests. The linter also enforces the design: only `internal/executor` can talk to Docker, only `internal/store` can use the database, and options that weaken a job's container are banned. [CHECKS.md](docs/CHECKS.md) lists past mistakes and what blocks each one now.

| Folder | What it does |
|---|---|
| `cmd/ci-runnerd` | Reads the settings and connects the parts |
| `internal/store` | Saves runners in SQLite, with one method per allowed move |
| `internal/scaler` | Handles GitHub's messages and starts runners |
| `internal/reconciler` | Cleans up after crashes and stuck jobs |
| `internal/executor` | The only package that sets container options |
| `images/runner` | The image that jobs run in |
| `deploy` | Setup script, firewall and systemd service |
| `bench` | Speed comparison and crash test |

## Design docs

- [Threat model](docs/threat-model.md): what a malicious job could try, what stops it and what doesn't
- [Red-team test](docs/redteam.md): a tricked agent and a hostile PR, with results
- [ADR 0001](docs/adr/0001-job-state-machine.md): the state machine and crash recovery
- [ADR 0002](docs/adr/0002-no-shared-job-state.md): why there are no shared caches
- [Research](docs/RESEARCH.md): the original research and draft plan

**Next:** an allowlist for outgoing traffic with a package cache, then a Firecracker microVM for each job.
