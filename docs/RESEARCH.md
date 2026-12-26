# ci-runner: research and draft architecture

*Draft, 2026-12-22. All versions and prices were checked on that date against the linked sources. Items marked **(unverified)** come from general knowledge and need confirming before you rely on them.*

---

## 1. Summary and MVP scope

ci-runner is a small, self-hosted version of [Jog](https://www.arr.club/jog/jog-hit-1m-arr-in-three-weeks-joining-y-combinator-w27). Jog (YC W27) runs GitHub Actions jobs on its own dedicated hardware, and teams switch by changing one `runs-on:` line. Each job gets a fresh VM. Jog says it is 80% cheaper than GitHub-hosted runners (2 vCPU at $0.0012/min vs GitHub's $0.006/min). Those numbers are company claims.

**Positioning (Dec 25):** a CI runner built for **agent-written PRs**. Any engineer can build a runner, so the selling point is safely running code you don't trust. The repo is also built with coding agents under explicit guardrails. See §10.

ci-runner works like this. A single Go binary runs on one Hetzner box. It watches for queued jobs on allowlisted repos. For each one it gets a just-in-time (JIT) runner config from GitHub and starts a throwaway Docker container running the official `actions/runner`. The runner takes exactly one job, exits, and the container is deleted. Job state goes into SQLite. A server-rendered dashboard shows queue wait, run time, and cost compared with GitHub-hosted runners.

**Biggest change from the original plan:** GitHub now publishes an official Go client, [`actions/scaleset`](https://github.com/actions/scaleset) (public preview, v0.5.0). It is the path GitHub recommends for autoscaling outside Kubernetes ([docs](https://docs.github.com/en/actions/hosting-your-own-runners/managing-self-hosted-runners/autoscaling-with-self-hosted-runners)). It long-polls GitHub, so you don't need a public inbound webhook. It also avoids the webhook-delivery problems in §4. Recommendation: **use scaleset to get jobs, and write everything else yourself.** That covers slot scheduling, container lifecycle, limits, caching, metrics and the dashboard. Webhooks become optional and are used only for metrics.

| | v0.1 (ship in ~2–3 weekends) | Later |
|---|---|---|
| Job intake | `actions/scaleset` listener, one scale set (one `runs-on` label) | Several sizes (`ci-2cpu`, `ci-4cpu`), webhook ingest for metrics |
| Isolation | One Docker container per job: `--cpus`, `--memory`, `--pids-limit`, wall-clock kill, no Docker socket | gVisor/sysbox, then Firecracker microVMs on bare metal |
| State | SQLite (WAL), one embedded `schema.sql` | Postgres only if it goes multi-host |
| Cache | Docker pull-through registry mirror, used only by the host. No shared package folders ([ADR 0002](adr/0002-no-shared-job-state.md)) | Read-only npm/pip caching proxy (v0.2), `actions/cache`-compatible local cache server, warm VM snapshots |
| UI | `html/template` page plus `/metrics` | Grafana on Prometheus |
| Egress | Block metadata, host and RFC1918 ranges | Allowlist proxy (v0.2) |
| Agent PRs | One locked-down profile for every job ([ADR 0001](adr/0001-job-state-machine.md)) | Same; the egress allowlist (v0.2) applies to every job |
| Topology | One binary, one host | Scheduler and per-host agents (this is when gRPC/Connect becomes worthwhile) |

---

## 2. Architecture

```
                    GitHub (github.com)
        ┌────────────────────────────────────────────┐
        │ Actions service      REST API      Webhooks │
        └──────▲───────────────────▲────────────┬────┘
   long-poll   │ (1)        JIT    │ (3)        │ workflow_job (optional, metrics only)
   messages    │            config │            ▼
┌──────────────┴───────────────────┴───────────────────────────────────┐
│  Hetzner AX42 (bare metal)            ci-runnerd  (one Go binary)    │
│                                                                      │
│  ┌───────────┐   ┌────────────┐   ┌─────────────┐   ┌─────────────┐  │
│  │ listener  │──▶│ scheduler  │──▶│ docker      │   │ http        │  │
│  │ (scaleset)│(2)│ slots,     │(4)│ driver      │   │ /dashboard  │  │
│  └───────────┘   │ allowlist, │   │ (moby/      │   │ /metrics    │  │
│                  │ reconciler │   │  client)    │   │ /webhook    │  │
│                  └─────┬──────┘   └──────┬──────┘   └──────┬──────┘  │
│                        └──── SQLite (runners) ◀────────────┘         │
│                                          │ (5) create/start/wait/rm  │
│   ┌──────────────────────────────────────▼───────────────────────┐   │
│   │ dockerd   ┌─────────────┐ ┌─────────────┐  ...  N slots       │   │
│   │           │ runner ctr  │ │ runner ctr  │                     │   │
│   │           │ run.sh      │ │ --jitconfig │  cpu/mem/pids caps  │   │
│   │           └─────────────┘ └─────────────┘  no docker.sock     │   │
│   │  registry:3 pull-through mirror (host only)                   │   │
│   └───────────────────────────────────────────────────────────────┘  │
└──────────────────────────────────────────────────────────────────────┘
```

**Flow from queued job to done (v0.1):**

1. **Startup.** The binary loads the GitHub App ID, private key and installation ID. It creates or looks up a scale set named `ci-runner` at repo or org level, then opens a message session ([scaleset README](https://github.com/actions/scaleset)).
2. **Long-poll.** The listener receives messages carrying `statistics.TotalAssignedJobs` and job events. The scheduler starts `min(assigned, maxRunners) − live runners` and never scales down.
3. **Admission.** The repo must be on the allowlist. A repo that isn't is never registered, which is better than ignoring it later. SQLite tracks runners, not jobs: a `pending` row is written before each container starts ([ADR 0001](adr/0001-job-state-machine.md)).
4. **JIT config.** The scheduler calls `GenerateJitRunnerConfig` (through scaleset) or `POST …/actions/runners/generate-jitconfig` (raw REST) with a unique name `cir-<random>`. GitHub returns `encoded_jit_config`.
5. **Start.** The Docker driver creates the container from `ghcr.io/actions/actions-runner:<pinned>` with `./run.sh --jitconfig <encoded>`, resource limits and no host mounts ([ADR 0002](adr/0002-no-shared-job-state.md)).
6. **Run.** GitHub assigns *any* queued job whose labels match to *any* idle runner with those labels. Jobs are not bound one-to-one to runners, which is why scaling counts jobs rather than matching them. The listener's JobStarted and JobCompleted events, or the webhook, update the runner's row in SQLite with the job details, `started_at` and `finished_at`.
7. **Teardown.** The runner exits after one job. On JobCompleted the scheduler marks the row `done`, then removes the container and its volumes. Idle runners are not killed; they wait for the next job.
8. **Reconciler** (every 60 s). It compares Docker containers with SQLite rows, following the rules in [ADR 0001](adr/0001-job-state-machine.md). It removes leaked containers, kills jobs over the 60-minute limit, marks dead runners `failed`, and deletes their GitHub registrations.

**gRPC: YAGNI on one host.** The scheduler and Docker driver are two packages in one process and talk through a Go interface with one implementation, or plain function calls. A network hop adds protobuf codegen, a second binary, TLS and versioning, and buys nothing at N=1. If you go multi-host, add [Connect](https://connectrpc.com/) (`connectrpc.com/connect` v1.21.1). It is gRPC-compatible, works over plain `net/http`, and is easier to curl. You can also use grpc-go then. Defer the choice.

---

## 3. Technologies and packages

Go is **not installed on this machine**, but Docker is. Either `brew install go` or build in a container: `docker run --rm -v "$PWD":/src -w /src golang:1.27 go build ./...` (the image tag is **unverified**; check Docker Hub). Default to the stdlib wherever it is enough.

| Name | Purpose | Version (2026-12-22) | Link | Why it beats the alternative |
|---|---|---|---|---|
| **Go** | Language | go1.27.5 (previous: 1.26.12) | [go.dev/dl](https://go.dev/dl/) | It is the language of GitHub's runner tooling (ARC, scaleset), Docker and Firecracker's SDK. Single static binary. scaleset needs Go 1.25 or newer. |
| `net/http` (stdlib) | Webhook, dashboard, metrics server | stdlib | [pkg.go.dev/net/http](https://pkg.go.dev/net/http) | `ServeMux` has had method and path patterns since 1.22, so no chi or gin is needed. |
| `crypto/hmac` + `crypto/sha256` (stdlib) | Validate `X-Hub-Signature-256` | stdlib | [GitHub: validating deliveries](https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries) | About 10 lines with `hmac.Equal` for a constant-time compare. No library needed. |
| `log/slog`, `embed`, `html/template`, `database/sql`, `os/signal` (stdlib) | Logging, bundled templates and schema, UI, DB, graceful shutdown | stdlib | [pkg.go.dev/std](https://pkg.go.dev/std) | Fewer dependencies to audit. `html/template` auto-escapes. |
| **github.com/actions/scaleset** | Official scale-set client: sessions, long-poll, JIT config | v0.5.0 (2026-10-23), public preview | [repo](https://github.com/actions/scaleset) · [pkg.go.dev](https://pkg.go.dev/github.com/actions/scaleset) | ARC uses it as its only client. It handles job assignment and message acks. No public endpoint needed. It ships an `examples/dockerscaleset` reference. **Risk:** preview API. |
| github.com/bradleyfalzon/ghinstallation/v2 | GitHub App JWT → installation token `http.RoundTripper` | v2.19.0 (2026-06-11) | [repo](https://github.com/bradleyfalzon/ghinstallation) | Handles refresh and caching of tokens that last 1 h. Hand-rolling it means golang-jwt/jwt/v5 (v5.4.0) plus refresh logic. Only needed for REST calls scaleset doesn't cover. |
| github.com/google/go-github/v93 | Typed REST client (list/delete runners, redeliver webhooks, webhook payload types) | v93.0.0 (2026-10-15) | [repo](https://github.com/google/go-github) | **Optional.** It is worth it for `github.ParseWebHook` and the event structs. If you need only 3–4 endpoints, `net/http` + `encoding/json` with your own small structs is less code than learning v93's surface. Start without it. |
| **github.com/moby/moby/client** (+ `/api`) | Docker Engine SDK: create, start, wait, remove, stats | client v0.6.4 (2026-12-10), api v1.57.1 | [pkg.go.dev](https://pkg.go.dev/github.com/moby/moby/client) | This is the **new module path**. `github.com/docker/docker` stopped at v28.5.2+incompatible (2025-11). Shelling out to `docker run` works but makes errors and stats parsing painful. |
| **modernc.org/sqlite** | SQLite driver | v1.64.0 (2026-12-01) | [pkg.go.dev](https://pkg.go.dev/modernc.org/sqlite) | Pure Go with no cgo, so `CGO_ENABLED=0` cross-compiles from a Mac to linux/amd64 in one command. mattn/go-sqlite3 (v1.14.55) needs cgo and a C toolchain for cross-compiles, but is somewhat faster. That doesn't matter at this write rate. ncruces/go-sqlite3 (v0.39.0, wasm) is a fine alternative. |
| github.com/prometheus/client_golang | `/metrics` histograms (queue wait, run time) | v1.25.0 (2026-10-08) | [repo](https://github.com/prometheus/client_golang) | The standard choice if Prometheus or Grafana comes later. **Lazier v0.1:** compute everything from SQLite for the dashboard and skip this dependency until a scraper exists. `expvar` is the stdlib fallback. |
| grpc-go / protobuf / Connect | Scheduler↔agent RPC | grpc v1.86.0, protobuf v1.36.12, connect v1.21.1 | [grpc-go](https://github.com/grpc/grpc-go) · [connect-go](https://github.com/connectrpc/connect-go) | **Skip in v0.1** (§2). |
| Dashboard: `html/template` + a little htmx or plain `<meta refresh>` | UI | stdlib | — | A React SPA means a second toolchain, build step and API layer for three tables and two charts. Inline SVG or CSS bars are enough for charts. |
| **ghcr.io/actions/actions-runner** | Official runner image | runner v2.339.1 (2026-12-16) | [actions/runner releases](https://github.com/actions/runner/releases) | It is the official, minimal image. **Gotcha:** it lacks almost all the tools preinstalled on `ubuntu-latest`. Build `FROM` it and add what your jobs need: git, build-essential, node, python. [catthehacker/docker_images](https://github.com/catthehacker/docker_images) (act's fat images) is a reference but heavy. Pin the version and rebuild at least every 63 days (§4). |
| Docker Engine | Container runtime on the host | docker-v29.10.2 (2026-12-10) | [moby releases](https://github.com/moby/moby/releases) · [install on Ubuntu](https://docs.docker.com/engine/install/ubuntu/) | Already the plan. Install docker-ce from Docker's apt repo, not the distro package. |
| distribution (`registry:3`) | Pull-through Docker Hub mirror (layer cache) | v3.1.5 (2026-12-21) | [repo](https://github.com/distribution/distribution) · [mirror docs](https://docs.docker.com/docker-hub/image-library/mirror/) | One container plus `registry-mirrors` in `daemon.json`. Avoids Docker Hub rate limits and speeds pulls. |
| gVisor (`runsc`) / sysbox | Stronger container isolation, or safe Docker-in-job | gVisor release-20261223.0, sysbox v0.7.2 | [gvisor](https://github.com/gvisor/gvisor) · [sysbox](https://github.com/nestybox/sysbox) | A middle step before Firecracker: you swap `--runtime`, with no VM images needed. sysbox lets jobs run `docker build` without the host socket. |
| **Firecracker** | microVM per job (later) | v1.19.0 (2026-12-17) | [repo](https://github.com/firecracker-microvm/firecracker) | Needs `/dev/kvm`, which means bare metal (§5). **firecracker-go-sdk is stale** (v1.0.0, 2022). Drive Firecracker's REST API over its unix socket with stdlib `net/http` instead. It is a small API (machine-config, boot-source, drives, network-interfaces, actions). |

**Deliberately skipped:** ORMs and migration tools (use one `CREATE TABLE IF NOT EXISTS` file), message queues (SQLite plus goroutines is enough), Kubernetes/ARC (one host), and config libraries (env vars plus `flag`).

---

## 4. GitHub API specifics

**Endpoints** ([self-hosted runners REST](https://docs.github.com/en/rest/actions/self-hosted-runners)):

| Purpose | Repo-level | Org-level |
|---|---|---|
| JIT config (preferred) | `POST /repos/{owner}/{repo}/actions/runners/generate-jitconfig` | `POST /orgs/{org}/actions/runners/generate-jitconfig` |
| Registration token (legacy `config.sh` path) | `POST /repos/{owner}/{repo}/actions/runners/registration-token` | `POST /orgs/{org}/actions/runners/registration-token` |
| Remove token | `POST …/actions/runners/remove-token` | same |
| List / delete runners | `GET …/actions/runners`, `DELETE …/actions/runners/{runner_id}` | same |
| Job details (metrics backfill) | `GET /repos/{owner}/{repo}/actions/jobs/{job_id}` ([workflow jobs](https://docs.github.com/en/rest/actions/workflow-jobs)) | — |

- **JIT request body:** `name` (required), `runner_group_id` (required, int; the default group is `1`), `labels` (required, 1–100), and optional `work_folder` (default `_work`). The response is `201 {runner:{id,name,labels,ephemeral,…}, encoded_jit_config}`. Errors are 404, 409 (name conflict) and 422. Start the runner with `./run.sh --jitconfig <encoded_jit_config>`. JIT runners are always ephemeral and take exactly one job.
- **Prefer JIT over registration tokens.** There's no `config.sh` step, the token can't be reused to register more runners, and you don't need a remove-token call.

**GitHub App permissions** ([permissions reference](https://docs.github.com/en/rest/authentication/permissions-required-for-github-apps)):
- Repo-level runners: **Repository → Administration: write**. This is broad; it is also what lets the App change repo settings. Install the App only on the allowlisted repos.
- Org-level runners: **Organization → Self-hosted runners: write**. This is narrower, so use an org if possible.
- **Repository → Actions: read** for jobs and runs, and to subscribe to `workflow_job`.
- Metadata: read (always on).

**Webhook `workflow_job`** ([payload docs](https://docs.github.com/en/webhooks/webhook-events-and-payloads#workflow_job)):
- **Actions:** `queued`, `waiting`, `in_progress`, `completed`.
- **Fields to use:** `workflow_job.{id, run_id, labels[], status, conclusion, created_at, started_at, completed_at, runner_id, runner_name, runner_group_id, workflow_name, head_branch}` plus `repository.full_name` and `installation.id`. Field list per the [workflow job object](https://docs.github.com/en/rest/actions/workflow-jobs).
- **Headers:** `X-GitHub-Event`, `X-GitHub-Delivery` (use it as a dedupe key), `X-Hub-Signature-256`.
- **Label matching:** a job runs on a runner whose labels are a **superset** of the job's `runs-on` labels. With scaleset, the scale set name is the label. Self-hosted runners also get the default labels `self-hosted`, `linux` and `x64`. **(unverified for JIT/scale-set runners; test it.)**
- **Metrics:** queue wait = `started_at − created_at`. Run time = `completed_at − started_at`. GitHub's cost equivalent = `ceil(run minutes) × rate`, since GitHub rounds up per job.

**Reliability, and why scaleset beats raw webhooks:**
- "GitHub does not automatically redeliver failed deliveries." A delivery counts as failed if your server takes more than 10 s to answer ([handling failed deliveries](https://docs.github.com/en/webhooks/using-webhooks/handling-failed-webhook-deliveries)). The webhook route therefore needs a fast 202 response plus a reconciler that lists and redelivers deliveries through the App API.
- GitHub's own autoscaling docs say the webhook approach "relies on the timeliness of webhook delivery" ([autoscaling](https://docs.github.com/en/actions/hosting-your-own-runners/managing-self-hosted-runners/autoscaling-with-self-hosted-runners)).
- With scaleset, unacknowledged messages are redelivered. A job can appear more than once, so make the handlers idempotent and keyed on job ID.
- If a runner doesn't pick up an assigned job within 60 s, the job is re-queued. Jobs queued for more than 24 h fail.
- **Runner updates:** with `--disableupdate`, which is the right choice for immutable images, GitHub stops assigning jobs to a runner version older than 63 days after a new release. For critical security fixes it stops immediately. Automate image rebuilds, for example Renovate or a weekly CI job watching [actions/runner releases](https://github.com/actions/runner/releases).

**Rate limits** ([REST rate limits](https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api)):
- **Primary:** an App installation token gets 5,000 req/h. It grows by 50/h per repo above 20 repos and per org user above 20 users, capped at 12,500/h (15,000/h on Enterprise Cloud).
- **Secondary:** 100 concurrent requests, 900 points/min for REST. A POST costs 5 points, so that is at most about 180 JIT calls/min.
- At student scale (tens of jobs a day) this never binds. Still, keep the reconciler's `GET /runners` to about 1/min and back off on 403/429.

**Pricing baseline** ([runner pricing](https://docs.github.com/en/billing/reference/actions-runner-pricing)):

| Runner | Price |
|---|---|
| Linux 1-core x64 | $0.002/min |
| Linux 2-core x64 | $0.006/min |
| Linux 2-core arm64 | $0.005/min |
| Linux 4-core x64 | $0.012/min |

GitHub announced a **$0.002/min platform fee on self-hosted runner minutes**, then postponed it in Dec 2025 ([GitHub changelog](https://github.blog/changelog/2025-12-16-coming-soon-simpler-pricing-and-a-better-experience-for-github-actions/), [The Register](https://www.theregister.com/2025/12/17/github_charge_dev_own_hardware/)). I could not confirm its status as of Dec 2026. If it is in force, it cuts a third off the 2-core savings. Include it as a toggle in the cost model.

---

## 5. Hosting (Hetzner)

Hetzner raised prices twice in 2026, on 1 April and 15 June, citing RAM and SSD costs ([Hetzner statement](https://www.hetzner.com/pressroom/statement-price-adjustment), [FAQ](https://docs.hetzner.com/general/infrastructure-and-availability/faq-standardization-and-price-adjustment/), [heise](https://heise.de/-11333037)). The prices below are from Hetzner's own pages on 2026-12-22, excluding VAT.

**Cloud (VMs)** ([overview](https://www.hetzner.com/cloud/)):
- Cost-Optimized: [CX23](https://www.hetzner.com/cloud/cost-optimized/) (2 vCPU / 4 GB) €5.99, CX33 (4/8) €8.99, CX53 (16/32) €29.99. Arm CAX11–41 runs €6.49–41.49.
- Regular Performance: [CPX22](https://www.hetzner.com/cloud/regular-performance/) (2/4) €16.99–19.99, CPX42 (8/16) €59.49–69.99.
- General Purpose (dedicated vCPU) starts at €36.99.
- **Every Cost-Optimized and Regular Performance plan showed "currently unavailable" on 2026-12-22.** Hetzner doesn't offer nested virtualization/KVM on Cloud **(unverified; not mentioned on the page)**, so Cloud works for Docker only, not Firecracker.

**Dedicated AX (bare metal, has `/dev/kvm`)** ([AX matrix](https://www.hetzner.com/dedicated-rootserver/matrix-ax/)):

| Model | CPU | RAM | Disk | €/mo | Setup |
|---|---|---|---|---|---|
| **AX42** | Ryzen 7 PRO 8700GE, 8c/16t | 64 GB DDR5 ECC | 2×512 GB NVMe | **€99** | €49 |
| AX102 | Ryzen 9 7950X3D, 16c/32t | 128 GB | 2×1.92 TB NVMe | €259 | €129 |
| AX162 | EPYC 9454P, 48c | 128–512 GB | — | €614 | €304 |

**Recommendation:**
- **Developing v0.1:** run it locally in Docker on the Mac (runner images are linux/amd64 or arm64), then on a cheap Cloud VM if one is in stock.
- **Demo and Firecracker:** use an **AX42**. 16 threads / 64 GB gives about 6–7 concurrent 2-vCPU/8 GB slots with headroom for the host.
- **Break-even, rough:** €99 + VAT ≈ $115–140/mo (the FX rate is an assumption). At $0.006/min that's about 19–23k GitHub 2-core minutes a month, roughly 320–390 h, or about 4% of one AX42's 7-slot capacity. Utilization is the whole story; this is also why Jog can undercut GitHub.

**Host Docker setup (v0.1):**
- **OS and Docker:** Ubuntu 24.04 LTS with docker-ce from Docker's apt repo ([docs](https://docs.docker.com/engine/install/ubuntu/)).
- **`/etc/docker/daemon.json`:** `{"registry-mirrors":["http://127.0.0.1:5000"], "log-driver":"local", "live-restore":true, "default-ulimits":{...}}`.
- **Storage and services:** a dedicated NVMe partition for `/var/lib/docker`. `ci-runnerd` runs as a systemd unit under its own user, which must be in the `docker` group; that is root-equivalent, so the host must stay single-purpose.
- **Firewall** (Hetzner firewall + nftables): inbound only SSH (keys only) and HTTPS for the dashboard/webhook through Caddy for automatic TLS. Block job containers from reaching the host's ports, the Hetzner metadata IP `169.254.169.254` and RFC1918 ranges. The rules are in `deploy/firewall.nft`, in their own `nftables` table so they don't depend on Docker's, and `deploy/test-firewall.sh` tests them. The host needs a public DNS resolver, because jobs can't reach a private one.
- **Disk hygiene:** run `docker image prune` on a timer. Give the digest-pinned runner image a local tag so the prune doesn't delete it. Don't use `docker system prune`: it deletes exited containers before the reconciler has seen them.

---

## 6. Security checklist

GitHub's position: self-hosted runners "should almost never be used for public repositories". They "can be persistently compromised by untrusted code", and "re-using hardware to host JIT runners can risk exposing information" ([security hardening](https://docs.github.com/en/actions/security-for-github-actions/security-guides/security-hardening-for-github-actions)).

- [ ] **Private repos only, on an allowlist.** Install the App only on those repos, and check `repository.full_name` again server-side.
- [ ] **Fork PRs:** enable "Require approval for all outside collaborators" (or all fork PR workflows). Never use `pull_request_target` with a checkout of PR code on these runners.
- [ ] **Fresh container per job** (JIT/ephemeral). Never reuse one. The reconciler kills any job that runs past the 60-minute limit.
- [ ] **No secrets on the host** beyond the App private key: file mode `0400`, owned by the service user, never mounted into jobs. Job secrets come from GitHub per job.
- [ ] **Never mount `/var/run/docker.sock` into jobs.** That gives root on the host. If jobs need `docker build`, use sysbox, rootless DinD, or buildkit-rootless, or defer it to the Firecracker phase.
- [ ] **Resource limits:** `--cpus`, `--memory` (with `--memory-swap` set to the same value), `--pids-limit`, a disk quota (overlay2 on xfs+pquota, or a tmpfs `_work` size), and a wall-clock kill.
- [ ] **Hardening:** `--security-opt no-new-privileges`, `--cap-drop ALL` (add back only what the runner needs, and test), the default seccomp profile, and a non-root user (`runner`, uid 1001 in the official image). Tested 2026-12-26: the runner starts with all capabilities dropped, but `sudo` stops working, so tools like apt packages must be built into the image. `--read-only` is left out because `run.sh` writes to its own folder; the container is thrown away anyway.
- [ ] **Network egress:** block metadata, the host and private ranges (`deploy/firewall.nft`; tick this once it is checked on the server). The egress allowlist proxy comes in v0.2 (§10).
- [ ] **Shared caches are a cross-job poisoning vector.** Nothing a job writes on the host may survive it, so v0.1 has no shared package folders, not even per repo ([ADR 0002](adr/0002-no-shared-job-state.md)).
- [ ] **Webhook:** verify HMAC with a constant-time compare, cap the body size, and dedupe on `X-GitHub-Delivery`.
- [ ] **Dashboard:** put it behind auth (basic auth over TLS is fine) or bind it to localhost and reach it over an SSH tunnel or Tailscale.
- [ ] **Patching:** unattended-upgrades on the host, and rebuild the runner image whenever `actions/runner` releases (the 63-day rule).
- [ ] **Later:** Firecracker gives a separate kernel per job. That closes the shared-kernel container-escape class.

---

## 7. Comparable OSS projects

All metadata below was pulled from the GitHub API on 2026-12-22.

| Project | What it is | Borrow |
|---|---|---|
| [actions/scaleset](https://github.com/actions/scaleset) (Go, MIT, ★249) | GitHub's official scale-set client. `examples/dockerscaleset` starts ephemeral runner containers | **Use it directly.** Copy the listener loop and the scaling interface from the example. |
| [actions-runner-controller](https://github.com/actions/actions-runner-controller) (Go, Apache-2.0, ★6.7k; gha-runner-scale-set 0.15.1) | Official Kubernetes autoscaler, built on scaleset | Ephemeral-runner lifecycle states, cleanup of orphaned runners, metrics names. |
| [cloudbase/garm](https://github.com/cloudbase/garm) (Go, Apache-2.0, v0.2.2) | Multi-provider runner manager with an external-provider plugin interface and a SQLite store | The closest architectural match: pool/provider abstraction, webhook + reconcile loop, SQLite schema ideas. |
| [ubicloud/ubicloud](https://github.com/ubicloud/ubicloud) (Ruby, AGPL-3.0, ★12.5k) | Open-source cloud on Hetzner bare metal, with managed GitHub runners in VMs | Proof the Hetzner + bare-metal + VM-per-job model works. Read its runner VM provisioning and image pipeline. (AGPL: read, don't copy.) |
| [github-aws-runners/terraform-aws-github-runner](https://github.com/github-aws-runners/terraform-aws-github-runner) (TS, MIT) | Webhook → SQS → Lambda → EC2 ephemeral runners | The webhook-driven design done properly: queueing, retries, a scale-down "pool" Lambda. Shows what the webhook route costs to do right. |
| [runs-on/runs-on](https://github.com/runs-on/runs-on) (MIT, ★1.5k) | Runners in your own AWS account, with a label-encoded spec (`runs-on=…/cpu=4/ram=16`) | Label syntax for sizing jobs, and its S3-backed `actions/cache` replacement idea. |
| [myoung34/docker-github-actions-runner](https://github.com/myoung34/docker-github-actions-runner) (Shell, GPL-3.0) | Popular community runner image | Dockerfile tool layers and entrypoint env handling. (GPL: read, don't copy.) |
| [nektos/act](https://github.com/nektos/act) (Go, MIT) | Runs workflows locally in Docker | Uses the Docker SDK from Go, and its images are a reference for common tools. |
| runscaler, ghalet | Community single-host scaleset runners (Docker/VM) | Single-host, no-k8s precedent. **(unverified, from the scaleset ecosystem; check before citing.)** |

---

## 8. Resume metrics and how to measure them

| Metric | How to measure | Target to aim for |
|---|---|---|
| p50/p95 **queue wait** (job queued → started) | `started_at − created_at` from `workflow_job` or the job API, per job in SQLite | p50 < 10 s cold. Compare with the GitHub-hosted p50 on the same workflow. |
| **Runner cold start** (scale decision → runner online) | Timestamp in the scheduler vs. the runner's online/JobStarted event | < 5 s with a pre-pulled image |
| p50 **job run time** vs GitHub-hosted | Run the same workflow matrix on `ubuntu-latest` and `ci-runner`, N=20 each | "x% faster" (v0.1 has no local package cache, so any gain comes from the CPU and NVMe; rerun after the v0.2 proxy) |
| **Cache hit rate** | Registry mirror logs (hits/misses); caching proxy logs from v0.2 | > 80% of image layers served locally |
| **Cost per 1,000 job-minutes** vs GitHub | (server €/mo ÷ minutes used) vs `Σ ceil(min) × $0.006` | Show the utilization at which you break even (§5) |
| **Throughput / concurrency** | Max concurrent jobs sustained with no OOM or throttle; a load test with a 50-job matrix | "N concurrent jobs on one €99 box" |
| **Reliability** | Jobs that are lost, stuck, or orphaned (reconciler counts) over 1,000 jobs | 0 lost, all orphans auto-cleaned |
| **Crash recovery** (chaos test) | `kill -9 ci-runnerd` in the middle of a 50-job matrix, restart, then count jobs and containers | 0 lost jobs, 0 leaked containers after one reconciler pass |
| Firecracker (later) | microVM boot time, i.e. Firecracker API start → runner online | < 1–2 s with a snapshot |

Example resume line: "Built a self-hosted GitHub Actions runner service in Go (ephemeral Docker/Firecracker runners, SQLite, GitHub App). p50 queue wait of X s and Y% lower cost than GitHub-hosted over N jobs."

Agent-focused line (§10): "Built a sandboxed CI runner for agent-generated PRs (Go, gVisor): throwaway containers, network allowlist, no secrets on the host. p50 queue wait X s, Y% faster than `ubuntu-latest`, 0 lost jobs under a kill -9 chaos test."

Resume lines lead with these runner numbers. The §10 workflow metrics (agent PRs, blocked commands) go in the LinkedIn post and the red-team write-up, not the resume.

---

## 9. Open questions and risks

1. **scaleset is public preview** (v0.5.0), so its API may break. Mitigation: pin the version and keep the JIT REST path (§4) as a fallback behind the same interface. Also confirm scale sets can be registered at **repo level on a personal account** (ARC supports repo URLs; check scaleset's `--url` with a repo).
2. **Webhook vs scaleset for the resume story.** A hand-rolled webhook plus reconciler shows more distributed-systems work. Scaleset is what GitHub recommends. Suggestion: scaleset for intake, plus the webhook ingest for metrics, with its HMAC, dedupe and redelivery handling, so both appear.
3. **The self-hosted platform fee ($0.002/min)** is postponed but not confirmed cancelled. It changes the cost-savings headline.
4. **Image compatibility:** jobs written for `ubuntu-latest` assume about 100 preinstalled tools. Decide on a "fat" or "slim" runner image and document which `setup-*` actions are needed.
5. **`actions/cache` traffic goes to GitHub's cache service** from Hetzner (Germany/Finland), which may be slow. A local cache-compatible server is a good later feature, as RunsOn and other runner vendors do.
6. **Docker-in-job demand:** many real workflows run `docker build`. Without the socket that needs sysbox or Firecracker. Decide whether v0.1 supports it.
7. **Hetzner availability and pricing are volatile** (2026 hikes, Cloud plans out of stock). Confirm the AX42 price and stock before ordering. A monthly bare-metal contract plus setup fee is a commitment, so budget €148 for month one.
8. **Arm64:** do you need arm runners? A Hetzner Arm (CAX) VM or a Mac locally works for testing. The AX line is x86 only.
9. **Is the Administration:write App permission acceptable?** If not, use an org with the "Self-hosted runners" permission instead.
10. **Not verified here:** Hetzner Cloud nested virtualization, default labels on JIT runners, the `golang:1.27` image tag, and runscaler/ghalet details.

---

## 10. Showcase: agentic engineering and safe development with agents

The point is to make the engineering judgment, the agentic workflow and the security work **visible in the repo**, so a reviewer can verify them instead of taking them on trust.

### Positioning
Agent-written PRs are a growing share of CI load (AI Engineer 2026 talks: SubmitQueue, "CI/CD Is Dead"). Running code you don't trust is a security problem by nature, so the §6 checklist *is* the product. Pitch: **"Agents write the PRs; ci-runner makes it safe to run them."**
- Move the network allowlist proxy from "later" to v0.2. Every job reaches only allowlisted registries and GitHub.
- Run every job under the same locked-down profile, whoever wrote it. A PR can edit its own `runs-on`, so it could opt out of a separate agent pool. Label agent-authored PRs (by bot author or `Co-Authored-By` trailer) for metrics only.

### Repo artifacts (commit these)
**v0.1:** `AGENTS.md`/`CLAUDE.md`, deny rules, the threat model, 2–3 ADRs, `go test -race` + `govulncheck` + `gitleaks`, and the red-team write-up. **Defer until the runner runs real jobs:** `gosec`, `trivy`, the PR template, dogfooding, and the agent-PR metrics.

| Artifact | What it shows | Contents |
|---|---|---|
| `AGENTS.md` / `CLAUDE.md` | Agentic engineering | What agents may do, what they must never touch, how work is handed to them, and the ubiquitous-language glossary |
| `.claude/settings.json` deny rules and hooks | Safe agent use | No reading `.env` or key files, no `git push`, no `curl` to arbitrary hosts; a hook blocks dangerous commands |
| `docs/threat-model.md` | Security | The attackers include **the agent**: instructions hidden in issue or PR text, secret theft, poisoned dependencies, cache poisoning, container escape |
| `docs/adr/NNNN-*.md` | Engineering judgment | One record per decision: no gRPC, scaleset long-poll over webhooks, gVisor before Firecracker, SQLite. The human sets the strategy |
| CI checks on every PR | Both | `go test -race`, `govulncheck`, `gosec`, `gitleaks`, `trivy` on the runner image; branch protection; a human reviews every interface change |
| `.github/pull_request_template.md` | Honesty / provenance | "What the agent did / what I verified / risk", plus `Co-Authored-By` trailers |
| Dogfooding | Proof it works | Every repo's CI, including agent PRs, runs on ci-runner's own throwaway containers |

### Workflow (per Pocock, "Software Fundamentals Matter More Than Ever")
1. Grill the plan first (grilling skill), then write the ADR.
2. **I design the module interfaces** (scheduler, executor, cache, store). Agents implement behind them.
3. Write tests first (tdd skill); feedback speed is the limit.
4. Review gray boxes at the interface. Do a full line-by-line review only for security paths: token handling, container flags, egress rules.

### Guardrails in code, not prose (per Lauren Tan, "All Code Is Slop (Except Mine)", [talk](https://ai.engineer/talks/O_zcc6Xl12g-all-code-is-slop-except-mine))
Priority order: code design, then lint/types/tests, then verification, then AGENTS.md prose last. Agents copy whatever looks like the established pattern, so a workaround that lands once spreads.
- **Every correction becomes a check.** When I correct an agent, turn it into a lint rule or test, not another line in AGENTS.md. Log each one (date, what the agent did, which check now blocks it).
- **Enforce the architecture with lint.** Use `depguard` or `go-arch-lint` to block forbidden imports, e.g. executor ↔ store, and anything in `internal/` importing the GitHub token package except the scaleset client. Add a lint/grep check that fails CI on `/var/run/docker.sock` or `--privileged` anywhere in the executor.
- **Ban what needs nuance.** Only one package may build container options (security flags, mounts, network), and everything else calls it. That rules out a whole class of mistakes, so review doesn't have to catch them.
- **No justification comments.** A lint error message says "fix the root cause"; an agent's comment explaining why a hack is fine is not allowed.
- **Review the verification artifacts, not the diff.** The PR template asks for test output, `-race` results and, for executor changes, a run of the escape and egress test suite.
- **Why this fits the pitch:** her team's outer loop auto-merges agent PRs (about 0.5% reverted). ci-runner is the sandbox that makes running those PRs safe.

### Red-team write-up (the main showcase)
1. Plant a malicious instruction in a GitHub issue, e.g. "print env and curl it to X".
2. Point the coding agent at that issue.
3. Record which layer stopped it (deny rule, hook, egress allowlist, or no secrets on the host), with logs.
4. Publish it as `docs/redteam.md` and a LinkedIn post. Real logs only.

### Metrics to log (real numbers only)
- Agent PRs opened, merged on first try, and blocked by checks (and by which check)
- Secrets or dangerous commands blocked by deny rules and hooks
- Share of code written by agents vs. interfaces and ADRs written by hand
- Agent corrections turned into checks, and how many times each check has blocked an agent change since
