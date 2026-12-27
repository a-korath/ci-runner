#!/bin/bash
# Every check that doesn't run the code. CI runs this too. Needs Go and Docker.
set -euo pipefail
cd "$(dirname "$0")"

say() { echo "==> $*"; }

say "Go lint and package rules"
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run
say "go.mod is tidy"
go mod tidy -diff
say "known vulnerabilities"
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
say "secrets, in every commit"
go run github.com/zricethezav/gitleaks/v8@v8.30.1 git --no-banner --redact .
say "workflows"
go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12 .github/workflows/*.yml bench/bench.yml
say "shell scripts"
git ls-files -z '*.sh' | xargs -0 docker run --rm -v "$PWD:/mnt:ro" koalaman/shellcheck@sha256:58f379f5dc85dd049c9795f66706745f7cf9c8638f5149f4a5b87c0d42de4149 --severity=warning
say "Python scripts"
python3 bench/compare.py --help >/dev/null # also runs its self-test
python3 bench/crash.py --help >/dev/null
say "all checks passed"
