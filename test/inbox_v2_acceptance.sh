#!/bin/sh
# P5 of ply-inbox-v2: p99 over 200 real process calls per operation with 500
# conversations and 50 000 messages, and writes again in one conversation with
# 10 000 messages; fails when changes without news or changes --from-end is
# over 100 ms, or a write or the first page of message list over 300 ms. Check the machine load first (ply machine
# status). Seeding takes about fifteen minutes.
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
