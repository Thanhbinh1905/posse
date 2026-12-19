#!/bin/sh
set -eu

cd "$(git rev-parse --show-toplevel)"
version=$(cat scripts/staticcheck-version)
staticcheck="honnef.co/go/tools/cmd/staticcheck@$version"

# Workers can write the shared module cache but not $GOPATH/pkg/sumdb.
if [ -n "${POSSE_TASK_TEMP:-}" ]; then
  export GOPATH="$POSSE_TASK_TEMP/staticcheck-gopath"
fi

if [ "${1-}" = "--version" ]; then
  exec go run "$staticcheck" -version
fi

exec go run "$staticcheck" -tags=e2e,perf ./...
