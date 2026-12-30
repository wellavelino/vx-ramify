#!/usr/bin/env bash
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

step() { printf '== %s\n' "$*"; }

step "gofmt"
unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
  printf 'gofmt: files need formatting:\n%s\n' "$unformatted" >&2
  exit 1
fi

step "go vet"
go vet ./...

step "go build"
go build ./...

step "go mod tidy -diff"
go mod tidy -diff

step "go test -race"
CGO_ENABLED=1 go test -race -count=1 ./...

step "shellcheck"
if command -v shellcheck >/dev/null 2>&1; then
  shellcheck -s bash scripts/verify.sh scripts/virtax-pause-repro.sh demo/up.sh demo/transaction.sh demo/break.sh demo/check.sh demo/run-demo.sh demo/down.sh scripts/virtax-up.sh scripts/live.sh
else
  echo "shellcheck: not on PATH, skipped"
fi

step "staticcheck"
if command -v staticcheck >/dev/null 2>&1; then
  staticcheck ./...
else
  echo "staticcheck: not on PATH, skipped"
fi

step "govulncheck"
if command -v govulncheck >/dev/null 2>&1; then
  govulncheck ./...
else
  echo "govulncheck: not on PATH, skipped"
fi

echo "verify: all checks passed"
