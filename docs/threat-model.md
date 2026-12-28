# Threat model

- **Date:** 2026-12-26
- **Scope:** v0.1, one server running jobs for one private repo

## Summary

**We assume every job is hostile.** A coding agent can be tricked by instructions hidden in an issue, a web page or a dependency, and CI runs its code before anyone reads it.

ci-runner aims to keep a hostile job away from the server, from other jobs and from anything that outlives it. It does **not** stop a job from leaking what GitHub gives it, and it doesn't stop a kernel exploit. Those are the two biggest gaps, and both have a planned fix.

## What we protect

| What | Why it matters |
|---|---|
| The GitHub App's private key | It has `administration: write` on the repo, so whoever holds it can change the repo's settings or delete it. GitHub has no narrower permission for repo-level runners. |
| The server | Root on it exposes the key and every running job. |
| Other jobs | They may hold secrets, or build something that gets released. |
| A job's own token and secrets | GitHub gives these to the job. ci-runner can limit where they go, but can't hide them from the job. |

## Who might attack

- **A misled agent.** It has push access and opens PRs from branches in the repo.
- **A malicious dependency.** It runs during `npm install` or a build, in any job, including jobs on `main`.
- **An outside contributor.** Only if the repo allows workflows to run on PRs from forks.

We trust GitHub, the people with admin access to the repo or the server, Docker, the Linux kernel, and the pinned runner image and tools.

## What a job could try

| Attack | What stops it | How it's checked |
|---|---|---|
| Become root in the container | Normal user, no capabilities, `no-new-privileges` | `TestProfileIsLockedDown` |
| Control Docker | The Docker socket is never mounted | `TestProfileIsLockedDown` |
| Pick a weaker sandbox by editing `runs-on` | There is only one profile | By design (ADR 0001) |
| Reach the server, private networks or cloud metadata | Firewall rules on the job network | `deploy/test-firewall.sh`, and `setup.sh` on every install |
| Reach another job | Containers can't talk to each other | `TestJobsCannotReachEachOther` |
| Leave something behind for the next job | No shared folders, and containers are deleted with their volumes | `TestNothingSurvivesAJob`, `TestRemoveDeletesAnonymousVolumes` |
| Use up CPU, memory or processes | 2 CPUs, 8 GB with no swap, 2,048 processes | `TestProfileIsLockedDown` |
| Run forever | Stopped after 60 minutes | `TestRules` in `internal/reconciler` |
| Read the App's key | It is never passed to a container, and `ci-runnerd` refuses a key file that other users can read | `TestReadKeyRefusesSharedFile` covers the file check |
| Run jobs from another repo | The App is installed on one repo, and `ci-runnerd` checks the repo again | `TestOnlyAllowedReposAreAcquired` |

If the firewall rules don't load, the service doesn't start.

A job can read its own runner's registration, because both run as the same user. That registration is for one job only.

## What we don't stop

Most serious first.

### 1. A job can leak its token and secrets

Jobs can reach the whole public internet, so they can send out the source code, their `GITHUB_TOKEN` and any secrets they were given. This matters most for agents: a PR from a branch **in the same repo** can use the repo's Actions secrets, and it can edit the workflow to do so.

- **Until then:** use the repo settings below.
- **Planned (v0.2):** allow outgoing traffic only to GitHub and package registries. This narrows the gap but doesn't close it, because data can still be sent to GitHub itself. DNS needs limiting too: Docker makes a job's lookups from the server, so the firewall doesn't see them, and data can be hidden in the names. For the same reason, a job can look up private names that the server's resolver knows, though it can't connect to them.

### 2. A kernel exploit can take over the server

Containers share the server's kernel. A job that breaks out could get root, and with it the App's key and every other running job.

- **Until then:** use a machine that does nothing else, install the App on one repo, and keep the kernel updated. `setup.sh` installs Ubuntu's automatic security updates, but a new kernel only takes effect after a reboot.
- **Planned:** a Firecracker microVM for each job, so each has its own kernel.

### 3. A job can fill the disk

There is no disk limit. A full disk can make other jobs fail and stop `ci-runnerd` from saving its state, and then no new jobs start until there is space again. A job's files are deleted when its container is removed.

- **Planned:** a size limit per container, which needs a filesystem that supports it.

### 4. A job can abuse the internet connection

It could scan or attack other sites from the server's address, or use all the bandwidth. The v0.2 allowlist would stop most of this.

### 5. One PR can block the others

A PR that starts many long jobs can hold every runner for up to an hour at a time. ci-runner has no limits per PR.

### 6. Malicious packages still run

If a bad package is on an official registry, a job will install and run it. The sandbox limits what it can reach, but it can change whatever that job builds.

## Repo settings that matter

ci-runner can't enforce these. Set them on GitHub:

- **Keep the repo private.** GitHub [advises against](https://docs.github.com/en/actions/security-for-github-actions/security-guides/security-hardening-for-github-actions) self-hosted runners on public repos.
- **Make `GITHUB_TOKEN` read-only by default**, under Settings → Actions → General. A workflow can still ask for more, and a PR can edit the workflow, so this only prevents accidents.
- **Don't store valuable secrets as repo secrets.** Keep deploy keys in an environment that only `main` can use. Private repos may need a paid plan for this.
- **Don't run workflows on PRs from forks**, or require approval for each one.
- **Never check out PR code in a `pull_request_target` workflow.** Those run with the main branch's secrets.

The firewall was checked on a Google Cloud server on 2026-12-27. An ordinary container could read Google's real metadata service, and a job container couldn't.

## Not tested yet

- The IPv6 firewall rule. The job network has IPv6 turned off, so the rule is a backup.
- Real escape attempts. The tests check that the settings are applied, not that they hold against an exploit.
- An agent that follows a hidden instruction. In the [red-team test](redteam.md), all 5 agent runs refused it, so a hostile PR was written by hand instead.

## When to update this

Update it with any change to the container profile, the firewall, what is mounted, or what `ci-runnerd` can access.
