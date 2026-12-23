#!/bin/sh
set -eu

# The pull request gate. CI runs each step as its own job; run the whole
# script before posse publish. The test step always runs tests that scan the
# whole repository, plus tests for changed packages. Changes are measured against
# $PREFLIGHT_BASE, by default origin/main.
cd "$(git rev-parse --show-toplevel)"

if [ -z "${PREFLIGHT_BASE-}" ]; then
  git fetch --quiet origin main || printf 'preflight: could not fetch origin/main; using the local ref\n' >&2
  PREFLIGHT_BASE=origin/main
fi
base=$(git merge-base "$PREFLIGHT_BASE" HEAD)
migrations_dir=internal/store/migrations
failed=0

step() {
  printf '== %s\n' "$1"
}

fail() {
  printf 'preflight: %s\n' "$1" >&2
  failed=1
}

version_of() {
  name=${1##*/}
  printf '%s\n' "${name%%_*}"
}

# worktree_tree writes the worktree, untracked files included, as a git tree.
# It works on a copy of the index; -p keeps the mtime git compares files with.
worktree_tree() {
  index=$(mktemp)
  cp -p "$(git rev-parse --git-path index)" "$index"
  GIT_INDEX_FILE=$index git add --all
  GIT_INDEX_FILE=$index git write-tree
  rm -f "$index"
}

lint() {
  step "line ceilings"
  scripts/rebuild-metrics.sh --check "$PREFLIGHT_BASE" || fail "a line ceiling is exceeded"

  step "rebuild metrics tests"
  PYTHONDONTWRITEBYTECODE=1 python3 -m unittest scripts/tests/test_rebuild_metrics.py || fail "rebuild metrics tests failed"

  step "format"
  unformatted=$(git ls-files -z '*.go' | xargs -0 gofmt -l)
  if [ -n "$unformatted" ]; then
    printf '%s\n' "$unformatted" >&2
    fail "gofmt -w the files above"
  fi

  step "vet"
  go vet -tags=e2e,perf ./... || fail "go vet failed"

  step "staticcheck"
  scripts/staticcheck.sh || fail "staticcheck failed"

  step "generated code"
  before=$(worktree_tree)
  go generate ./... || fail "go generate failed"
  git diff --exit-code "$before" "$(worktree_tree)" || fail "go generate changed files; commit the regenerated output"

  step "new migration timestamp versions"
  base_migrations=$(git ls-tree -r --name-only "$base" "$migrations_dir/")
  for path in "$migrations_dir"/*.sql; do
    git cat-file -e "$base:$path" 2>/dev/null && continue
    version=$(version_of "$path")
    if ! printf '%s\n' "$version" | grep -Eq '^[0-9]{14}$'; then
      fail "$path is a new migration; use a 14-digit goose timestamp version (goose create without -s)"
      continue
    fi
    if ! awk -v version="$version" 'BEGIN {
      year = substr(version, 1, 4) + 0
      month = substr(version, 5, 2) + 0
      day = substr(version, 7, 2) + 0
      hour = substr(version, 9, 2) + 0
      minute = substr(version, 11, 2) + 0
      second = substr(version, 13, 2) + 0
      days[1] = 31; days[2] = 28; days[3] = 31; days[4] = 30
      days[5] = 31; days[6] = 30; days[7] = 31; days[8] = 31
      days[9] = 30; days[10] = 31; days[11] = 30; days[12] = 31
      if (year % 400 == 0 || year % 4 == 0 && year % 100 != 0) days[2] = 29
      valid = year > 0 && month >= 1 && month <= 12 && day >= 1 && day <= days[month] && hour <= 23 && minute <= 59 && second <= 59
      exit !valid
    }'; then
      fail "$path has an invalid goose timestamp version"
      continue
    fi
    other=$(printf '%s\n' "$base_migrations" | awk -F/ -v v="$version" '{ name = $NF; sub(/_.*/, "", name); if (name == v) print $0 }')
    if [ -n "$other" ]; then
      fail "$path reuses timestamp version $version of $other on the base; create a new timestamped migration"
    fi
  done
}

build() {
  step "build"
  for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
    CGO_ENABLED=0 GOOS=${target%/*} GOARCH=${target#*/} go build -o /dev/null ./cmd/posse || fail "build for $target failed"
  done
}

# changed_packages prints the package of every file changed since the base:
# the nearest directory, upward, that holds Go files. internal/e2e is left to
# the e2e step and the full suite on main.
changed_packages() {
  { git diff --name-only --no-renames "$base"; git ls-files --others --exclude-standard; } |
    while IFS= read -r path; do
      dir=$(dirname "$path")
      until [ "$dir" = . ] || ls "$dir"/*.go >/dev/null 2>&1; do
        dir=$(dirname "$dir")
      done
      case "$dir" in
        . | internal/e2e) ;;
        *) printf './%s\n' "$dir" ;;
      esac
    done | LC_ALL=C sort -u
}

test_changed() {
  step "repository-wide checks and tests of changed packages"
  packages=$(changed_packages)
  if [ -z "$packages" ]; then
    printf 'no changed Go packages\n'
  fi
  { printf '%s\n' "$packages"; printf './internal/cli\n'; } |
    LC_ALL=C sort -u | xargs go test -count=1 -timeout=30m || fail "tests of repository-wide checks and changed packages failed"
}

# e2e runs the E2E tests that execute the code changed since the base, chosen
# by scripts/e2e-select.py from main's coverage map; CI splits them into shards.
e2e() {
  step "selected E2E tests"
  pattern_file=$(mktemp)
  if ! python3 scripts/e2e-select.py select --base "$base" --run-pattern "$pattern_file"; then
    rm -f "$pattern_file"
    fail "E2E selection failed"
    return
  fi
  pattern=$(cat "$pattern_file")
  rm -f "$pattern_file"
  [ -n "$pattern" ] || return 0
  go test -tags=e2e,perf -parallel=4 -count=1 -timeout=2h -run "$pattern" ./internal/e2e || fail "selected E2E tests failed"
}

case "${1-}" in
  lint) lint ;;
  build) build ;;
  test) test_changed ;;
  e2e) e2e ;;
  '') lint; build; test_changed; e2e ;;
  *) echo 'usage: scripts/preflight.sh [lint|build|test|e2e]' >&2; exit 2 ;;
esac

if [ "$failed" -ne 0 ]; then
  exit 1
fi
printf 'preflight passed.\n'
