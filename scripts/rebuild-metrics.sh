#!/bin/sh
# Rebuild #1618: current checkout values, not the installed release or live DB.
# Go lines: wc -l (including blanks, comments and generated code) for every
# non-ignored *.go file in Git plus untracked files; *_test.go is counted apart.
# Commands: visible top-level rows in this checkout's posse --help.
# Config keys: key rows in this checkout's posse config schema (templates once).
# Failure codes: distinct literal first arguments to *Failure, Code fields and
# code assignments in production Go. Includes wrapper and adapter errors; does
# not infer codes supplied by external programs or assembled at runtime.
# SQL tables: replay CREATE/DROP TABLE and ALTER TABLE RENAME in Goose Up sections
# in version order, plus goose_db_version and posse_migration_checksums. SQLite
# internal tables are excluded. DDL must start on its own line.
# Notice kinds: distinct source literals in Notice structs, noticeKind assignments
# and maps, *Notice/*NoticeKind constants, addNotice/createNotice helpers, kind/
# summary assignments, model-error markers and SQL notice inserts. Dynamic kinds
# from external input are not inferred. Unlike #1618 this is not live DB history.
# Lead words: whitespace-separated words in all Go string literals (excluding
# imports/comments) in lead_instructions.go plus lead-guidance.md. Escape sequences
# separating words count as whitespace. Includes all conditional instruction paths.
# Tokens per Change Task: median of input, output, cache read and cache write
# tokens in task_launch_usage over the last 20 landed Change Tasks of the posse
# Project in $POSSE_HOME/posse.db. Report only; Tasks without usage rows are
# left out and counted.
# Targets are from #1618. Production's 42000 goal is stricter than its 60000 floor.
# --check [<base>] also fails on a Go file, test or generated, over 1000 lines
# unless scripts/file-length-ceilings records a higher ceiling for it. Given a
# base commit, it fails when that file raises a ceiling above the base's, so
# ceilings only go down. --check needs only Git and POSIX tools; the full
# report also needs Go and Python 3.
# shellcheck disable=SC2016
set -eu
export LC_ALL=C
cd "$(git rev-parse --show-toplevel)"

go_lines() {
  git -C . ls-files -z --cached --others --exclude-standard "$@" |
    xargs -0 sh -c 'for path do [ ! -f "$path" ] || wc -l < "$path"; done' sh |
    awk '{ n += $1 } END { print n+0 }'
}

tree_lines() {
  git ls-tree -r "$1" |
    awk -v kind="$2" '$2 == "blob" && /\.go$/ && (/_test\.go$/ == (kind == "test")) { print $3 }' |
    xargs sh -c 'for oid do git cat-file blob "$oid"; done' sh |
    wc -l | tr -d ' '
}

check_ceiling() {
  file=scripts/$1-lines-ceiling
  if [ -n "$merged" ]; then
    ceiling=$(git show "$merged:$file") || exit 1
  else
    ceiling=$(cat "$file") || exit 1
  fi
  case "$ceiling" in
    ''|*[!0-9]*)
      echo "$file must contain one non-negative integer" >&2
      exit 1 ;;
  esac
  if [ -n "$base" ]; then
    previous=$(git show "$base:$file") || exit 1
    if [ "$ceiling" -le "$previous" ]; then
      ceiling=$(tree_lines "$base" "$1")
      file=$base
    fi
  fi
  if [ "$2" -gt "$ceiling" ]; then
    printf '%s Go lines: %s exceeds ceiling %s (%s)\n' "$1" "$2" "$ceiling" "$file" >&2
    return 1
  fi
  printf '%s Go lines: %s <= %s (%s); target <= %s\n' "$1" "$2" "$ceiling" "$file" "$3"
}

# check_file_lengths reads "<kind> <lines> <path>" rows of kind base, ceiling
# and file. It reports every file over its ceiling, and with a base every
# ceiling above the base's. A path without a ceiling has a ceiling of 1000.
check_file_lengths() {
  awk -v has_base="$1" '
    NF < 3 { next }
    {
      kind = $1; lines = $2 + 0; path = $0
      sub(/^[a-z]+ [0-9]+ /, "", path)
    }
    kind == "base" { base[path] = lines; next }
    kind == "ceiling" { ceiling[path] = lines; next }
    { length_of[path] = lines }
    END {
      for (path in ceiling) {
        allowed = path in base ? base[path] : 1000
        if (has_base && ceiling[path] > allowed) {
          printf "scripts/file-length-ceilings raises %s from %d to %d; ceilings only go down\n", path, allowed, ceiling[path] > "/dev/stderr"
          failed = 1
        }
      }
      for (path in length_of) {
        allowed = path in ceiling ? ceiling[path] : 1000
        if (length_of[path] > allowed) {
          printf "%s has %d lines, over its ceiling of %d; split it or cut lines\n", path, length_of[path], allowed > "/dev/stderr"
          failed = 1
        }
      }
      exit failed
    }'
}

production=$(go_lines '*.go' ':!:*_test.go')
test_lines=$(go_lines '*_test.go')
case "${1:-}" in
  --check)
    failed=0
    base=${2-}
    merged=
    if [ -z "$base" ] && git rev-parse --verify -q origin/main >/dev/null; then
      base=origin/main
    fi
    if [ -n "$base" ] && ! git merge-base --is-ancestor "$base" HEAD; then
      if [ -n "$(git status --porcelain -- '*.go' 'scripts/*-lines-ceiling')" ]; then
        echo "Commit Go and ceiling changes before checking the merge with $base" >&2
        exit 1
      fi
      merged=$(git merge-tree --write-tree "$base" HEAD) || { echo "$merged" >&2; exit 1; }
      production=$(tree_lines "$merged" production)
      test_lines=$(tree_lines "$merged" test)
    fi
    check_ceiling production "$production" 42000 || failed=1
    check_ceiling test "$test_lines" 35000 || failed=1
    has_base=
    if [ -n "$base" ] && git cat-file -e "$base:scripts/file-length-ceilings" 2>/dev/null; then
      has_base=1
    fi
    if {
      [ -z "$has_base" ] || git show "$base:scripts/file-length-ceilings" | sed 's/^/base /'
      [ ! -f scripts/file-length-ceilings ] || sed 's/^/ceiling /' scripts/file-length-ceilings
      git -C . ls-files -z --cached --others --exclude-standard '*.go' |
        xargs -0 sh -c 'for path do [ ! -f "$path" ] || printf "file %s %s\n" "$(wc -l < "$path")" "$path"; done' sh
    } | check_file_lengths "$has_base"; then
      printf 'Go file lengths: within 1000 lines or scripts/file-length-ceilings\n'
    else
      failed=1
    fi
    exit "$failed" ;;
  '') ;;
  *) echo 'usage: scripts/rebuild-metrics.sh [--check [<base>]]' >&2; exit 2 ;;
esac

help=$(go run ./cmd/posse --help)
commands=$(printf '%s\n' "$help" | awk '/^commands:/ { commands=1; next } commands && /^  [^ ]/ { n++ } END { print n+0 }')
schema=$(go run ./cmd/posse config schema)
keys=$(printf '%s\n' "$schema" | awk '/^    key:/ { n++ } END { print n+0 }')

failures=$(git -C . ls-files -z --cached --others --exclude-standard '*.go' ':!:*_test.go' |
  xargs -0 awk '
    /^[[:space:]]*\/\// { next }
    {
      line=$0
      while (match(line, /([[:alnum:]_.]*Failure[[:space:]]*\([[:space:]]*|Code:[[:space:]]*|code[[:space:]]*:?=[[:space:]]*)"[a-z][a-z0-9_]*"/)) {
        code=substr(line, RSTART, RLENGTH)
        sub(/^[^"]*"/, "", code); sub(/"$/, "", code)
        print code
        line=substr(line, RSTART+RLENGTH)
      }
    }' | sort -u | wc -l | tr -d ' ')

tables=$(awk '
  BEGIN { tables["goose_db_version"]=1; tables["posse_migration_checksums"]=1 }
  FNR == 1 { up=0 }
  /-- \+goose Up/ { up=1; next }
  /-- \+goose Down/ { up=0; next }
  up {
    line=tolower($0)
    gsub(/["`;()]/, " ", line)
    sub(/if not exists /, "", line); sub(/if exists /, "", line)
    split(line, fields)
    if (fields[1] == "create" && fields[2] == "table") tables[fields[3]]=1
    if (fields[1] == "drop" && fields[2] == "table") delete tables[fields[3]]
    if (fields[1] == "alter" && fields[2] == "table" && fields[4] == "rename" && fields[5] == "to") {
      delete tables[fields[3]]; tables[fields[6]]=1
    }
  }
  END { for (table in tables) if (table !~ /^sqlite_/) n++; print n+0 }
' internal/store/migrations/*.sql)

notices=$(git -C . ls-files -z --cached --others --exclude-standard '*.go' 'internal/store/migrations/*.sql' ':!:*_test.go' |
  xargs -0 awk '
    FNR == 1 { notice=0; sql=0; down=0 }
    /-- \+goose Down/ { down=1 }
    down || /^[[:space:]]*\/\// { next }
    /Notice\{/ { notice=1 }
    {
      line=$0
      if (notice && match(line, /Kind:[[:space:]]*"[a-z][a-z0-9_]*"/)) {
        kind=substr(line, RSTART, RLENGTH)
        sub(/^[^"]*"/, "", kind); sub(/"$/, "", kind); print kind
      }
      if (line ~ /}/) notice=0
      if (line ~ /(createNotice(WithData)?|addNotice)\(/) {
        if (match(line, /"[a-z][a-z0-9_]*"/)) print substr(line, RSTART+1, RLENGTH-2)
      }
      if (line ~ /noticeKind[[:space:]]*:?=/ || line ~ /[[:alnum:]_]*Notice(Kind)?[[:space:]]*=[[:space:]]*"/ || line ~ /kind,[[:space:]]*summary[[:space:]]*=/ || line ~ /kind:[[:space:]]*"model_/) {
        while (match(line, /"[a-z][a-z0-9]*_[a-z0-9_]+"/)) {
          print substr(line, RSTART+1, RLENGTH-2); line=substr(line, RSTART+RLENGTH)
        }
      }
      line=$0
      if (line ~ /INSERT (OR IGNORE )?INTO notices/) sql=1
      if (sql && match(line, /(VALUES[[:space:]]*\(|SELECT[[:space:]]+)[[:alnum:]_?. ,]*\047[a-z][a-z0-9_]*\047/)) {
        kind=substr(line, RSTART, RLENGTH)
        sub(/^[^\047]*\047/, "", kind); sub(/\047$/, "", kind); print kind
        sql=0
      }
      if (sql && line !~ /INSERT (OR IGNORE )?INTO notices/ && line ~ /`/) sql=0
    }' | sort -u | wc -l | tr -d ' ')

words=$({
  awk '
    /^import \(/ { imports=1; next }
    imports && /^\)/ { imports=0; next }
    imports || /^[[:space:]]*\/\// { next }
    {
      for (i=1; i<=length($0); i++) {
        c=substr($0,i,1)
        if (quoted) {
          if (c == "\\" && quoted == "\"") {
            c=substr($0,++i,1)
            if (c ~ /[nrt]/) printf " "; else printf "%s", c
          } else if (c == quoted) { quoted=""; printf " " }
          else printf "%s", c
        } else if (c == "\"" || c == "`") quoted=c
        else if (c == "/" && substr($0,i+1,1) == "/") break
      }
      printf "\n"
    }
  ' internal/app/lead_instructions.go
  cat internal/setup/assets/lead-guidance.md
} | wc -w | tr -d ' ')

printf 'production_go_lines: %s target <= 42000\n' "$production"
printf 'test_go_lines: %s target <= 35000\n' "$test_lines"
printf 'commands: %s target <= 20\n' "$commands"
printf 'config_keys: %s target <= 30\n' "$keys"
printf 'failure_codes: %s target <= 60\n' "$failures"
printf 'sql_tables: %s target <= 15\n' "$tables"
printf 'notice_kinds: %s target <= 15\n' "$notices"
printf 'lead_instruction_words: %s target <= 1000\n' "$words"

python3 -I - "${POSSE_HOME:-$HOME/.posse}/posse.db" <<'EOF'
import pathlib
import sqlite3
import statistics
import sys

try:
    db = sqlite3.connect(pathlib.Path(sys.argv[1]).resolve().as_uri() + "?mode=ro", uri=True)
    rows = db.execute("""
        SELECT (SELECT SUM(input_tokens + output_tokens + cache_read_tokens + cache_write_tokens)
                FROM task_launch_usage WHERE task_id = t.id)
        FROM tasks t
        JOIN projects p ON p.id = t.project_id
        JOIN transitions m ON m.task_id = t.id AND m.to_state = 'merged'
        WHERE p.name = 'posse' AND t.type = 'change'
        GROUP BY t.id
        ORDER BY MAX(m.at) DESC
        LIMIT 20""").fetchall()
except sqlite3.Error as error:
    print(f"median_tokens_per_change_task: unknown ({error})")
    sys.exit()
known = [tokens for (tokens,) in rows if tokens is not None]
median = round(statistics.median(known)) if known else "unknown"
print(f"median_tokens_per_change_task: {median} ({len(known)} of the last {len(rows)} landed Change Tasks have usage)")
EOF
