#!/bin/bash
# Tests firewall.nft on a throwaway "server": a container running its own
# Docker daemon, next to a neighbour that plays the private network and the
# cloud metadata service. Needs only Docker.
#
# Every target must be reachable before the rules load. Otherwise "blocked"
# afterwards would prove nothing.
set -euo pipefail
cd "$(dirname "$0")"

id=ci-fw-test-$$ server=$id-server neighbour=$id-neighbour fail=0
cleanup() {
  docker rm -f -v "$server" "$neighbour" >/dev/null 2>&1 || true
  docker network rm "$id" >/dev/null 2>&1 || true
}
trap cleanup EXIT

on() { docker exec "$server" "$@"; }
listen='while true; do printf "HTTP/1.0 200 OK\r\n\r\nok" | nc -l -p PORT >/dev/null 2>&1; done'

docker network create "$id" >/dev/null
docker run -d --name "$neighbour" --network "$id" --cap-add NET_ADMIN alpine:3 sh -c \
  "ip addr add 169.254.169.254/32 dev eth0; ${listen/PORT/80}" >/dev/null
# Public DNS, like the real server: a private resolver would be blocked too.
docker run -d --privileged --name "$server" --network "$id" --dns 1.1.1.1 docker:29-dind >/dev/null
for _ in $(seq 60); do on docker info >/dev/null 2>&1 && break; sleep 1; done
on apk add -q nftables

private=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$id\").IPAddress}}" "$neighbour")
host=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$id\").IPAddress}}" "$server")
on ip route add 169.254.169.254 via "$private" dev eth0 onlink

# The same network options as ensureNetwork in internal/executor.
on docker network create -o com.docker.network.bridge.name=br-ci-runner \
  -o com.docker.network.bridge.enable_icc=false ci-runner >/dev/null
gateway=$(on docker network inspect -f '{{(index .IPAM.Config 0).Gateway}}' ci-runner)

docker exec -d "$server" sh -c "${listen/PORT/8080}"
on docker run -d -q --name other -p 8081:80 alpine:3 sh -c "${listen/PORT/80}" >/dev/null
other=$(on docker inspect -f '{{.NetworkSettings.Networks.bridge.IPAddress}}' other)
on docker run -d -q --name job --network ci-runner --cap-drop ALL alpine:3 sleep 3600 >/dev/null
sleep 1

check() { # from want name url
  local got=blocked
  for _ in 1 2 3; do
    if on docker exec "$1" wget -q -T 3 -O /dev/null "$4" 2>/dev/null; then got=reachable; break; fi
  done
  if [ "$got" = "$2" ]; then echo "  ok    $3: $got"; else echo "  FAIL  $3: $got, want $2"; fail=1; fi
}
checks() { # want, for everything a job must not reach
  check job "$1" "host, through the job network" "http://$gateway:8080/"
  check job "$1" "host, through its main address" "http://$host:8080/"
  check job "$1" "port published by another container" "http://$host:8081/"
  check job "$1" "container on another network" "http://$other/"
  check job "$1" "private network" "http://$private/"
  check job "$1" "cloud metadata" "http://169.254.169.254/"
  check job reachable "public internet, by name" "https://api.github.com/zen"
}

echo "before the rules:"
# Docker already separates its own networks, so that one starts out blocked.
checks reachable | sed '/another network/s/FAIL  \(.*\): blocked.*/note  \1: already blocked by Docker/' | tee /tmp/$id.before
grep -q FAIL /tmp/$id.before && fail=1
rm /tmp/$id.before

docker cp -q firewall.nft "$server":/firewall.nft
on nft -f /firewall.nft
on nft -f /firewall.nft # loading twice must work
echo "after the rules:"
checks blocked
check other reachable "other containers still reach the private network" "http://$private/"

on docker restart -t 0 job >/dev/null
docker exec "$server" sh -c 'nft list table inet ci_runner | grep -c drop' | grep -qx 3 || { echo "  FAIL  rules missing"; fail=1; }
check job blocked "cloud metadata, after the job restarts" "http://169.254.169.254/"
exit $fail
