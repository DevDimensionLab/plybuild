#!/bin/sh
# P5 of ply-inbox-v2: p99 over 200 real process calls per operation with 500
# conversations and 50 000 messages, and writes again in one conversation with
# 10 000 messages; fails when changes without news or changes --from-end is
# over 100 ms, or a write or the first page of message list over 300 ms.
# Then the archive with a second owner: 50 000 messages archived in five runs
# beside 2000 active ones; fails when message put or event put during the runs
# is over 300 ms, the first page of message list afterwards over 100 ms, or a
# reader's start over 3 s. Check the machine load first (ply machine status).
# Seeding the two data sets takes about half an hour.
#
#   PLY_GO=/abs/sdk/bin/go scripts/with-go test/inbox_v2_acceptance.sh
#
# Everything is written below a new directory in $TMPDIR and removed after.
set -eu
export LC_ALL=C LANG=C
root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd -P)
test "$#" -eq 0 || { printf 'Usage: %s\n' "$0" >&2; exit 2; }
work=$(mktemp -d "${TMPDIR:?TMPDIR must be set}/inbox-v2-acceptance.XXXXXX")
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT
mkdir "$work/bin" "$work/run"
cd "$root"
go build -o "$work/bin/ply" ./cmd/ply
go build -o "$work/bin/inboxv2seed" ./test/inboxv2seed
python3 -I test/inbox_v2_acceptance.py "$work/run" "$work/bin/ply" "$work/bin/inboxv2seed"
