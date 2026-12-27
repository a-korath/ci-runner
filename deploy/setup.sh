#!/bin/bash
# Sets up ci-runner on a fresh Ubuntu 24.04 server, or updates it. Safe to run
# again. From your own machine, in the repo:
#
#   GOOS=linux GOARCH=amd64 go build -o ci-runnerd ./cmd/ci-runnerd
#   rsync -a --exclude .git --exclude '*.pem' --exclude '*.db*' ./ root@SERVER:/opt/ci-runner/
#   ssh root@SERVER /opt/ci-runner/deploy/setup.sh
#
# The first run stops before starting the service and says what is missing: the
# settings in /etc/ci-runner/env and the private key.
set -euo pipefail
cd "$(dirname "$0")/.."

say() { echo "==> $*"; }
die() { echo "error: $*" >&2; exit 1; }

[ "$(id -u)" = 0 ] || die "run this as root"
. /etc/os-release
[ "$ID $VERSION_ID" = "ubuntu 24.04" ] || die "this needs Ubuntu 24.04, not $PRETTY_NAME"
[ -f ci-runnerd ] || die "ci-runnerd is missing; build it first (see the top of this script)"
./ci-runnerd -h >/dev/null 2>&1 || die "ci-runnerd doesn't run here; was it built for $(dpkg --print-architecture)?"

say "installing Docker and nftables"
export DEBIAN_FRONTEND=noninteractive
apt-get update -q >/dev/null
apt-get install -y -q ca-certificates curl nftables unattended-upgrades >/dev/null
install -d -m 755 /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu $VERSION_CODENAME stable" \
  > /etc/apt/sources.list.d/docker.list
if [ ! -e /etc/docker/daemon.json ]; then
  install -d /etc/docker
  # Jobs keep running while Docker itself is updated.
  echo '{ "live-restore": true }' > /etc/docker/daemon.json
fi
apt-get update -q >/dev/null
apt-get install -y -q docker-ce docker-ce-cli containerd.io docker-buildx-plugin >/dev/null
systemctl enable -q --now docker

say "installing files"
id ci-runner >/dev/null 2>&1 ||
  useradd --system --home-dir /var/lib/ci-runner --shell /usr/sbin/nologin ci-runner
install -d -m 750 -g ci-runner /etc/ci-runner
[ -e /etc/ci-runner/env ] || install -m 644 deploy/env.example /etc/ci-runner/env
install -m 644 deploy/firewall.nft /etc/ci-runner/firewall.nft
install -m 644 deploy/ci-runnerd.service /etc/systemd/system/ci-runnerd.service
install -m 755 ci-runnerd /usr/local/bin/ci-runnerd
systemctl daemon-reload

say "building the runner image (several minutes the first time)"
image=$(docker build -q -t ci-runner/runner:pinned images/runner)
sed -i "s|^IMAGE=.*|IMAGE=$image|" /etc/ci-runner/env

say "checking the firewall from inside a job container"
nft -f /etc/ci-runner/firewall.nft
# The same options as ensureNetwork in internal/executor.
docker network inspect ci-runner >/dev/null 2>&1 ||
  docker network create -o com.docker.network.bridge.name=br-ci-runner \
    -o com.docker.network.bridge.enable_icc=false ci-runner >/dev/null
from_job() {
  docker run --rm --network ci-runner --cap-drop ALL --security-opt no-new-privileges "$image" bash -c "$1"
}
dropped() { # total packets our rules have dropped
  nft list table inet ci_runner | awk '/drop/ { for (i = 1; i < NF; i++) if ($i == "packets") n += $(i + 1) } END { print n + 0 }'
}
gateway=$(docker network inspect -f '{{(index .IPAM.Config 0).Gateway}}' ci-runner)
address=$(ip -4 route get 1.1.1.1 | awk '{ for (i = 1; i < NF; i++) if ($i == "src") print $(i + 1) }')
[ -n "$gateway" ] && [ -n "$address" ] || die "could not find this server's addresses"
from_job 'curl -fsS -m 20 -o /dev/null https://api.github.com/zen' ||
  die "jobs can't reach GitHub. Is this server's DNS resolver public? Jobs can't use a private one"
for target in "$gateway/22" "$address/22" 169.254.169.254/80 10.0.0.1/80 172.16.0.1/80 192.168.0.1/80; do
  before=$(dropped)
  # Failing to connect isn't enough, since nothing may be listening there. The
  # rules must also have dropped the packets.
  if from_job "timeout 3 bash -c '</dev/tcp/$target'" 2>/dev/null; then die "a job can reach $target"; fi
  [ "$(dropped)" -gt "$before" ] || die "the firewall didn't drop a job's packets to $target"
  echo "    blocked: $target"
done

missing=
grep -qE '^REPO=owner/name$|^(REPO|CLIENT_ID|INSTALLATION_ID|MAX_RUNNERS)=$' /etc/ci-runner/env &&
  missing+=$'\n  - fill in /etc/ci-runner/env'
if [ -e /etc/ci-runner/app.pem ]; then
  chown ci-runner: /etc/ci-runner/app.pem
  chmod 400 /etc/ci-runner/app.pem
else
  missing+=$'\n  - copy the App\'s private key to /etc/ci-runner/app.pem'
fi
if [ -n "$missing" ]; then
  echo "Everything is installed, but not started. Still to do:$missing"
  echo "Then run this script again."
  exit 0
fi

say "starting ci-runnerd"
systemctl enable -q ci-runnerd
systemctl restart ci-runnerd
for _ in $(seq 100); do # after a crash, GitHub holds the old session for about a minute
  pid=$(systemctl show -P MainPID ci-runnerd)
  if [ "$pid" != 0 ] && grep -q "waiting for jobs" < <(journalctl -q --no-pager "_PID=$pid"); then
    docker image prune -f >/dev/null # the previous runner image
    say "ci-runnerd is waiting for jobs"
    exit 0
  fi
  sleep 1
done
journalctl -q --no-pager -u ci-runnerd -n 20
die "ci-runnerd didn't connect to GitHub; see the log above"
