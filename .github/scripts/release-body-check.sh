#!/usr/bin/env bash
# Checks that a draft release's body is its release notes, before the release is published.
#
#   release-body-check.sh <notes file> <body file>
#
# The two are compared without their whitespace, so line endings and the trailing newline do not
# matter. Empty notes, or a body that is not the notes (such as the empty body goreleaser leaves when
# it never read the notes), fail.
set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: release-body-check.sh <notes file> <body file>" >&2
  exit 2
fi
notes="$(tr -d '[:space:]' <"$1")"
body="$(tr -d '[:space:]' <"$2")"

if [ -z "$notes" ]; then
  echo "the release notes are empty" >&2
  exit 1
fi
if [ "$body" != "$notes" ]; then
  echo "the release body is not its release notes ($(wc -c <"$2") bytes of body, $(wc -c <"$1") of notes)" >&2
  exit 1
fi
