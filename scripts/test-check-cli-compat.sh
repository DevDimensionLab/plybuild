#!/usr/bin/env bash

set -euo pipefail
export LC_ALL=C LANG=C

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
. "$repo_root/scripts/compat_root.sh"
. "$repo_root/scripts/compat_root_test.sh"
compat_run_root 'cli compatibility meta-test' ply-cli-compat-test
temp_root=$run_root
fake_repo="$temp_root/repo"
checker="$fake_repo/scripts/check-cli-compat.sh"
prefix=ply-cli-compat
mkdir -p "$fake_repo/test/compat" "$fake_repo/scripts" "$temp_root/base" "$temp_root/bin"
cp "$repo_root/scripts/check-cli-compat.sh" "$repo_root/scripts/compat_root.sh" "$fake_repo/scripts/"
cat >"$temp_root/bin/go" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "${1-}" == run ]] || exit 90
printf '%s %s\n' "$TMPDIR" "$GOTMPDIR" >>"$FAKE_LOG"
if [[ "${FAKE_MODE-}" == hang ]]; then printf 'hang %s\n' "$$" >>"$FAKE_LOG"; exec sleep 60; fi
cat "$FAKE_TREE"
EOF
chmod +x "$temp_root/bin/go"
printf 'module example.invalid/cli\n\ngo 1.18\n' >"$fake_repo/go.mod"
cp "$repo_root/test/compat/export_cli.go" \
	"$repo_root/test/compat/check_cli_report.py" "$fake_repo/test/compat/"

fail() {
	printf 'cli compatibility meta-test: %s\n' "$*" >&2
	exit 1
}

write_tree() {
	local path=$1
	local commands=$2
	printf '{"schema_version":1,"root":"ply","commands":%s}\n' "$commands" >"$path"
}

write_allowlist() {
	local deltas=$1
	printf '{"schema_version":1,"base_ref":"v1.0.1","allowed_deltas":%s}\n' \
		"$deltas" >"$fake_repo/test/compat/cli-allowlist.json"
}

run_checker() {
	CLI_COMPAT_REPO="$fake_repo" \
	CLI_COMPAT_BASELINE="$temp_root/stored-base.json" \
	CLI_COMPAT_BASE_GENERATED="$temp_root/generated-base.json" \
	CLI_COMPAT_CURRENT_GENERATED="$temp_root/current.json" \
	CLI_COMPAT_REPORT_OUT="$temp_root/report.json" \
		"$checker" "$@"
}

expect_failure() {
	local expected=$1
	shift
	if "$@" >"$temp_root/failure.stdout" 2>"$temp_root/failure.stderr"; then
		fail "expected failure containing: $expected"
	fi
	grep -F "$expected" "$temp_root/failure.stderr" >/dev/null || {
		sed -n '1,80p' "$temp_root/failure.stderr" >&2
		fail "missing failure text: $expected"
	}
}

command_a='{"path":"ply","use":"ply","flags":[{"scope":"persistent","name":"debug","default":"false","usage":"debug"}]}'
command_b='{"path":"ply status","use":"status","flags":[{"scope":"local","name":"show","default":"false","usage":"show"}]}'
write_tree "$temp_root/stored-base.json" "[$command_a,$command_b]"
cp "$temp_root/stored-base.json" "$temp_root/generated-base.json"
write_tree "$temp_root/current.json" "[$command_b,$command_a]"
write_allowlist '[]'
run_checker >"$temp_root/pass.stdout"
grep -F 'cli compatibility: PASS' "$temp_root/pass.stdout" >/dev/null ||
	fail 'reordered equivalent tree did not pass'

write_tree "$temp_root/current.json" "[$command_a]"
expect_failure 'CLI deltas do not match allowlist' run_checker

# Rebaseline a stale list, then verify it with the default, read-only check.
write_allowlist '[{"obsolete":true},{"obsolete":true}]'
write_tree "$temp_root/current.json" '[]'
expect_failure 'allowed_deltas must be canonically sorted and unique' run_checker
grep -F 'scripts/check-cli-compat.sh --write-allowlist' "$temp_root/failure.stderr" >/dev/null ||
	fail 'noncanonical allowlist did not explain how to regenerate it'
run_checker --write-allowlist
run_checker
python3 - "$fake_repo/test/compat/cli-allowlist.json" <<'PY'
import json
import sys
from pathlib import Path

deltas = json.loads(Path(sys.argv[1]).read_text())["allowed_deltas"]
assert [(delta["kind"], delta["path"]) for delta in deltas] == [
    ("command_removed", "ply"),
    ("command_removed", "ply status"),
]
PY
write_allowlist '[]'

changed_flag='{"path":"ply","use":"ply","flags":[{"scope":"persistent","name":"debug","default":"true","usage":"changed"}]}'
write_tree "$temp_root/current.json" "[$changed_flag,$command_b]"
expect_failure 'CLI deltas do not match allowlist' run_checker
grep -F 'scripts/check-cli-compat.sh --write-allowlist' "$temp_root/failure.stderr" >/dev/null ||
	fail 'CLI drift did not explain how to regenerate the allowlist'
grep -F 'review the allowlist diff before committing' "$temp_root/failure.stderr" >/dev/null ||
	fail 'CLI drift did not require reviewing the allowlist diff'

run_checker --write-allowlist
changed_again='{"path":"ply","use":"ply","flags":[{"scope":"persistent","name":"debug","default":"true","usage":"changed again"}]}'
write_tree "$temp_root/current.json" "[$changed_again,$command_b]"
expect_failure 'CLI deltas do not match allowlist' run_checker
grep -F -- '- ply#persistent:debug usage: "debug" -> "changed"' "$temp_root/failure.stderr" >/dev/null ||
	fail 'CLI drift did not show the stale field'
grep -F -- '+ ply#persistent:debug usage: "debug" -> "changed again"' "$temp_root/failure.stderr" >/dev/null ||
	fail 'CLI drift did not show the new field'
if grep -F 'default' "$temp_root/failure.stderr" >/dev/null; then
	fail 'CLI drift included an unchanged allowlisted field'
fi
write_allowlist '[]'

extra='{"path":"ply extra","use":"extra","short":"before"}'
write_tree "$temp_root/current.json" "[$command_a,$command_b,$extra]"
run_checker --write-allowlist
extra_changed='{"path":"ply extra","use":"extra","short":"after"}'
write_tree "$temp_root/current.json" "[$command_a,$command_b,$extra_changed]"
expect_failure 'CLI deltas do not match allowlist' run_checker
grep -F -- '~ ply extra short: "before" -> "after"' "$temp_root/failure.stderr" >/dev/null ||
	fail 'CLI drift did not show the changed field of an allowlisted added command'
write_allowlist '[]'

cp "$temp_root/stored-base.json" "$temp_root/current.json"
printf '\n' >>"$temp_root/generated-base.json"
expect_failure 'stored v1.0.1 CLI baseline is stale' run_checker
cp "$temp_root/stored-base.json" "$temp_root/generated-base.json"

run_exporter() {
	CLI_COMPAT_REPO="$fake_repo" \
	CLI_COMPAT_BASELINE="$temp_root/stored-base.json" \
	CLI_COMPAT_BASE_DIR="$temp_root/base" \
	CLI_COMPAT_REPORT_OUT="${REPORT_OUT-$temp_root/report.json}" \
	GO="$temp_root/bin/go" \
		${checker_exec:-} "$checker"
}
run_pass() { FAKE_TREE="$temp_root/stored-base.json" run_exporter; }
run_fail() { FAKE_TREE="$temp_root/generated-base.json" run_exporter; }
printf '\n' >>"$temp_root/generated-base.json"
check_compat_root

printf 'cli compatibility meta-test: PASS (order, removal, flag, and stale-baseline controls; owned root, temp, cleanup)\n'
