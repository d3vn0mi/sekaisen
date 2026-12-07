#!/usr/bin/env bash
# Writes a tag's release notes: its section of CHANGELOG.md.
#
#   release-notes.sh <tag> <changelog> <notes file>
#
# The section is the lines after the heading that starts with "## [<version>]", where the version
# is the tag without its v. The match is a fixed string, so 0.1.0 never matches 0.1.0-rc.1. The
# section ends at the next "## [" heading or at the first link reference definition
# ("[x]: url"), so the links at the end of the file never reach the notes. A missing section or
# one with nothing but blank lines fails, before anything is built.
set -euo pipefail

if [ "$#" -ne 3 ]; then
  echo "usage: release-notes.sh <tag> <changelog> <notes file>" >&2
  exit 2
fi
tag="$1"
changelog="$2"
notes="$3"
version="${tag#v}"

if ! awk -v head="## [$version]" '
  index($0, head) == 1 { found = 1; inside = 1; next }
  inside && (index($0, "## [") == 1 || $0 ~ /^\[[^]]+\]: /) { exit }
  inside { print }
  END { if (!found) exit 1 }
' "$changelog" >"$notes"; then
  echo "$changelog has no section starting with '## [$version]'" >&2
  exit 1
fi
if ! grep -q '[^[:space:]]' "$notes"; then
  echo "$changelog's section '## [$version]' is empty" >&2
  exit 1
fi
