#!/usr/bin/env bash
# Tests release-body-check.sh: each case gives the notes, the body, and "ok" or "fail".
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/release-body-check.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
failures=0

# check <name> <notes text> <body text> <want: ok or fail>
check() {
  local name="$1" want="$4"
  printf '%s' "$2" >"$work/notes.md"
  printf '%s' "$3" >"$work/body.md"
  if "$script" "$work/notes.md" "$work/body.md" 2>"$work/err"; then got=ok; else got=fail; fi
  if [ "$got" != "$want" ]; then
    echo "FAIL $name: wanted $want, got $got $(cat "$work/err")"
    failures=$((failures + 1))
  elif [ "$got" = fail ]; then
    echo "ok   $name ($(cat "$work/err"))"
  else
    echo "ok   $name"
  fi
}

notes='
The first release candidate.

### Added

- Everything.
'

check "the body is the notes" "$notes" "$notes" ok
check "the body differs only in whitespace" "$notes" "$(printf '%s' "$notes" | sed 's/$/\r/')"$'\n\n' ok
check "an empty body" "$notes" $'\n' fail
check "a body with no notes at all" "$notes" "" fail
check "a body that is a git changelog" "$notes" '* 2a1db3f chore(release): 0.1.0-rc.1' fail
check "a body with only part of the notes" "$notes" 'The first release candidate.' fail
check "empty notes" $'\n\n' $'\n\n' fail

if [ "$failures" -ne 0 ]; then
  echo "$failures case(s) failed"
  exit 1
fi
