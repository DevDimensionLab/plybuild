#!/usr/bin/env bash
# make test runs this first, so a missing PLY_ROUNDTRIP_ROOT stops it at once.

set -euo pipefail

. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)/roundtrip_root.sh"
roundtrip_root 'make test' ply-make-test-check
