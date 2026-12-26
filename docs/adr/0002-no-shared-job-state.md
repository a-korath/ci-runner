# ADR 0002: Nothing a job writes on the host survives it

- **Status:** Accepted, 2026-12-26
- **Scope:** v0.1, with the direction for v0.2
- **Related:** [ADR 0001](0001-job-state-machine.md), which treats every job as untrusted

## Context

The draft architecture mounted shared npm and pip folders from the host into every job container. A pull request's job could put a tampered package in a shared folder, and a later job on `main`, possibly with deploy secrets, could install it. Deleting the container doesn't help, because the folder outlives it.

A folder per repo doesn't fix this, since a PR and `main` share a repo. Lockfile hashes don't fully fix it either: pip, for example, can reuse wheels built locally by an earlier job.

## Decision

**Nothing a job writes on our host survives that job.**

### v0.1: no host package cache

- No host folders are mounted into job containers.
- Containers are removed together with their anonymous volumes (`docker rm -f -v`).
- The runner image is pinned by digest, so every job starts from the same image. It also gets a local tag, because `docker image prune` can delete unused images that have no tag.
- The Docker registry mirror stays. Only the host's Docker daemon uses it, and jobs must not be able to reach it.
- `actions/cache` still works. It is stored by GitHub, not on our host, and GitHub stops `main` from restoring caches created by a PR.

### v0.2: a read-only caching proxy

- Jobs can download through the proxy but not upload to it.
- The proxy fetches packages from the official registries itself, so a job never supplies the contents.
- It holds no credentials, so private packages are not cached.
- It sits on the same controlled network route as the egress allowlist.

## Alternatives rejected

- **Shared writable folders:** the fastest option, but one job can tamper with the next.
- **Writable folders per repo:** a PR can still tamper with `main`.
- **Read-only folders filled by a trusted process:** safe, but something has to decide what goes in them and keep them current. The proxy does this on demand.
- **Building the proxy in v0.1:** it belongs with the egress allowlist, which is v0.2 work.

## Consequences

- Every v0.1 job downloads its packages again unless the workflow uses `actions/cache`. The cost has not been measured. The v0.1 benchmark becomes the baseline for judging the proxy.
- A malicious package that is already on an official registry is not stopped by this decision, and the proxy would cache it. This belongs in the threat model.

## Checks

- Job A writes files everywhere it can. Job B then confirms that none of them are present.
- After a job is removed, none of its containers or volumes remain.
- A job cannot connect to the registry mirror.
