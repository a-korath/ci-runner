# The image every job runs in. Jobs can't use sudo, so the tools they need are
# installed here. Build it on the host and pass its ID to ci-runnerd:
#
#   ci-runnerd -image "$(docker build -q images/runner)" ...
#
# When actions/runner has a new release, update the digest here and
# DefaultImage in internal/executor. GitHub stops sending jobs to old runners.

# actions-runner 2.339.1
FROM ghcr.io/actions/actions-runner@sha256:c42d2486c3e48af611257202bf1616cceaa916d5b56d5a1c84a5a138d206e84f

USER root
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      build-essential pkg-config \
      python3-pip python3-venv \
      file rsync wget xz-utils zip zstd \
 && rm -rf /var/lib/apt/lists/*

ENV RUNNER_TOOL_CACHE=/opt/hostedtoolcache
COPY install-tools.sh tools.sha256 /build/
RUN bash /build/install-tools.sh

USER runner
# Let `npm install -g` and `pip install` work without sudo. pip normally
# refuses on Ubuntu to protect the system, but this one is thrown away.
ENV NPM_CONFIG_PREFIX=/home/runner/.npm-global \
    PIP_BREAK_SYSTEM_PACKAGES=1 \
    PATH=/home/runner/.npm-global/bin:/home/runner/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
