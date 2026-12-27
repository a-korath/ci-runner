#!/bin/bash
# Installs language versions where the setup-go, setup-node and setup-python
# actions look first, so jobs don't download them. Every download must match
# tools.sha256. To change a version, edit it both here and there.
set -euo pipefail

case "$(dpkg --print-architecture)" in
  amd64) arch=x64 go_arch=amd64 ;;
  arm64) arch=arm64 go_arch=arm64 ;;
  *) echo "unsupported architecture" >&2; exit 1 ;;
esac
tmp=$(mktemp -d)

fetch() { # name url
  curl -fsSL --retry 3 -o "$tmp/$1" "$2"
  (cd "$tmp" && grep "  $1\$" /build/tools.sha256 | sha256sum -c -)
}

install() { # tool version url
  local name="$1-$2-$arch" dir="$RUNNER_TOOL_CACHE/$1/$2"
  fetch "$name" "$3"
  mkdir -p "$dir/$arch"
  tar -xf "$tmp/$name" -C "$dir/$arch" --strip-components=1 --no-same-owner
  touch "$dir/$arch.complete" # the actions ignore a version without this
}

install go 1.27.5 "https://go.dev/dl/go1.27.5.linux-$go_arch.tar.gz"
for v in 22.24.0 24.24.0; do
  install node "$v" "https://nodejs.org/dist/v$v/node-v$v-linux-$arch.tar.xz"
done

# Python comes with its own installer.
fetch "python-3.13.18-$arch" "https://github.com/actions/python-versions/releases/download/3.13.18-40336726450/python-3.13.18-linux-24.04-$arch.tar.gz"
mkdir "$tmp/python"
tar -xf "$tmp/python-3.13.18-$arch" -C "$tmp/python" --no-same-owner
(cd "$tmp/python" && bash ./setup.sh)

# Node 24 is also the default for jobs that don't use setup-node.
for bin in node npm npx; do
  ln -s "$RUNNER_TOOL_CACHE/node/24.24.0/$arch/bin/$bin" "/usr/local/bin/$bin"
done

# Jobs may add other versions. Like everything else, those die with the container.
chown -R runner:runner "$RUNNER_TOOL_CACHE"
rm -rf "$tmp"
