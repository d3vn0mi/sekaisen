#!/usr/bin/env bash
# Tests release-notes.sh on small changelogs: each case gives a tag, a changelog, and either the
# exact notes it must write or "fail".
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/release-notes.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
failures=0

# check <name> <tag> <changelog text> <want notes text, or "fail">
check() {
  local name="$1" tag="$2" changelog="$3" want="$4"
  printf '%s' "$changelog" >"$work/CHANGELOG.md"
  rm -f "$work/notes.md"
  if "$script" "$tag" "$work/CHANGELOG.md" "$work/notes.md" 2>"$work/err"; then
    if [ "$want" = fail ]; then
      echo "FAIL $name: wanted a failure, got notes:"
      cat "$work/notes.md"
      failures=$((failures + 1))
    elif [ "$(cat "$work/notes.md")" != "$want" ]; then
      echo "FAIL $name: notes differ; got:"
      cat "$work/notes.md"
      failures=$((failures + 1))
    else
      echo "ok   $name"
    fi
  elif [ "$want" = fail ]; then
    echo "ok   $name ($(cat "$work/err"))"
  else
    echo "FAIL $name: failed: $(cat "$work/err")"
    failures=$((failures + 1))
  fi
}

changelog='# Changelog

## [Unreleased]

## [0.1.0-rc.2] - 2026-12-20

## [0.1.0-rc.1] - 2026-12-10

### Added

- The first release candidate.

## [0.0.9] - 2026-01-01

### Fixed

- An old fix.

[Unreleased]: https://example.invalid/compare/v0.1.0-rc.2...HEAD
[0.1.0-rc.2]: https://example.invalid/compare/v0.1.0-rc.1...v0.1.0-rc.2
'

check "a section with content" v0.1.0-rc.1 "$changelog" '
### Added

- The first release candidate.'
check "the last section, before the link lines" v0.0.9 "$changelog" '
### Fixed

- An old fix.'
check "an empty section in the middle" v0.1.0-rc.2 "$changelog" fail
check "a missing section" v0.1.0 "$changelog" fail
check "a prefix of a version is not that version" v0.1.0-rc "$changelog" fail

last_empty='# Changelog

## [Unreleased]

## [0.1.0-rc.1] - 2026-12-10

[Unreleased]: https://example.invalid/compare/v0.1.0-rc.1...HEAD
[0.1.0-rc.1]: https://example.invalid/releases/tag/v0.1.0-rc.1
'
check "an empty last section followed by link lines" v0.1.0-rc.1 "$last_empty" fail

if [ "$failures" -ne 0 ]; then
  echo "$failures case(s) failed"
  exit 1
fi
