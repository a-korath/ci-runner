#!/bin/bash
# Tests ci-runnerd.service on a throwaway Ubuntu "server": a container running
# systemd and its own Docker daemon. Needs Docker and Go.
set -euo pipefail
cd "$(dirname "$0")/.."

server=ci-svc-test-$$ fail=0 tmp=$(mktemp -d)
cleanup() { docker rm -f -v "$server" >/dev/null 2>&1 || true; rm -rf "$tmp"; }
trap cleanup EXIT

on() { docker exec "$server" "$@"; }
prop() { on systemctl show -P "$1" ci-runnerd; }
rules() { on nft list table inet ci_runner >/dev/null 2>&1; }
logged() { grep -q "$1" < <(on journalctl -u ci-runnerd --no-pager); }
check() { # name command...
  local name=$1; shift
  for _ in $(seq 30); do if "$@"; then echo "  ok    $name"; return; fi; sleep 1; done
  echo "  FAIL  $name"; fail=1
}
running_as_new_process() { local p; p=$(prop MainPID); [ "$p" != 0 ] && [ "$p" != "$1" ]; }
is() { [ "$(prop "$1")" = "$2" ]; }

docker build -q -t ci-svc-test - >/dev/null <<'DOCKERFILE'
FROM ubuntu:24.04
RUN apt-get update && apt-get install -y --no-install-recommends systemd systemd-sysv docker.io nftables ca-certificates && rm -rf /var/lib/apt/lists/*
CMD ["/sbin/init"]
DOCKERFILE
docker run -d --privileged --cgroupns=private --tmpfs /run --tmpfs /tmp --dns 1.1.1.1 \
  -v /var/lib/docker -v /var/lib/containerd --name "$server" ci-svc-test >/dev/null
for _ in $(seq 60); do on docker info >/dev/null 2>&1 && break; sleep 1; done

on useradd --system --home-dir /var/lib/ci-runner --shell /usr/sbin/nologin ci-runner
on mkdir -p /etc/ci-runner
openssl genrsa -out "$tmp/app.pem" 2048 2>/dev/null # belongs to no real App
cat > "$tmp/env" <<'ENV'
REPO=example/example
CLIENT_ID=not-a-real-app
INSTALLATION_ID=1
IMAGE=alpine@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
MAX_RUNNERS=1
ENV
CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/ci-runnerd" ./cmd/ci-runnerd
docker cp -q "$tmp/ci-runnerd" "$server":/usr/local/bin/ci-runnerd
docker cp -q "$tmp/env" "$server":/etc/ci-runner/env
docker cp -q "$tmp/app.pem" "$server":/etc/ci-runner/app.pem
docker cp -q deploy/firewall.nft "$server":/etc/ci-runner/firewall.nft
docker cp -q deploy/ci-runnerd.service "$server":/etc/systemd/system/ci-runnerd.service
on sh -c 'chown -R root:root /etc/ci-runner /usr/local/bin/ci-runnerd && chown ci-runner /etc/ci-runner/app.pem && chmod 400 /etc/ci-runner/app.pem'
on systemctl daemon-reload

echo "unit file:"
check "systemd accepts it" on systemd-analyze verify /etc/systemd/system/ci-runnerd.service

echo "real ci-runnerd, with credentials GitHub rejects:"
on systemctl start ci-runnerd
check "reaches Docker and GitHub from the sandbox" logged "401 Unauthorized"
check "restarts after failing" logged "restart counter is at 2"
check "database is private" on sh -c '[ "$(stat -c "%U %a" /var/lib/ci-runner)" = "ci-runner 700" ]'
on systemctl stop ci-runnerd

echo "stand-in that keeps running:"
on sh -c 'printf "#!/bin/sh\nexec sleep infinity\n" > /usr/local/bin/ci-runnerd'
on nft delete table inet ci_runner
on systemctl start ci-runnerd
pid=$(prop MainPID)
check "runs as ci-runner" on sh -c "[ \$(stat -c %U /proc/$pid) = ci-runner ]"
check "loads the firewall" rules
on kill -9 "$pid"
check "restarts after kill -9" running_as_new_process "$pid"

pid=$(prop MainPID)
on systemctl restart nftables
check "restarts with nftables" running_as_new_process "$pid"
check "firewall is back after an nftables restart" rules
pid=$(prop MainPID)
on systemctl reload nftables
check "firewall is back after an nftables reload" rules
check "reload didn't restart it" is MainPID "$pid"

on systemctl stop ci-runnerd
on sh -c 'echo broken > /etc/ci-runner/firewall.nft'
on systemctl start ci-runnerd 2>/dev/null || true
sleep 7
check "never starts without the firewall" is ExecMainStartTimestampMonotonic 0
exit $fail
