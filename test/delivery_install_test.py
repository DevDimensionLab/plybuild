#!/usr/bin/env python3
"""scripts/delivery-install against a fake checkout, fake package-cli,
acceptance, consumer-impact and ply-install, and a fake global ply in a HOME
under TMPDIR. Git runs without the caller's GIT_ variables, system or global
configuration. Nothing outside the test's own directory is read or changed,
except the script under test."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parent.parent / "scripts" / "delivery-install"

FAKE_PLY = """#!/bin/sh
printf '{"version":"%s","source_commit":"%s"}\\n' '{version}' '{commit}'
"""

FAKE_PACKAGE_CLI = r'''#!/usr/bin/env python3
import hashlib, json, os, subprocess, sys
from datetime import datetime, timezone
from pathlib import Path
output = Path(sys.argv[1])
fake = Path(os.environ["FAKE_ROOT"])
with open(fake / "calls", "a") as calls:
    calls.write("package-cli\n")
if output.exists():
    raise SystemExit("Package output must be absent and outside the source checkout")
commit = os.environ.get("FAKE_PACKAGE_COMMIT") or subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=Path(__file__).resolve().parent.parent, text=True).strip()
version = output.name.removeprefix("ply-")
package = output / f"ply-{version}-darwin-arm64"
package.mkdir(parents=True)
(package / "ply").write_text((fake / "ply.template").read_text().replace("{version}", version).replace("{commit}", commit))
(package / "ply").chmod(0o755)
shutil = __import__("shutil")
shutil.copy(fake / "ply-install", package / "ply-install")
digest = lambda p: "sha256:" + hashlib.sha256(p.read_bytes()).hexdigest()
(package / "manifest.json").write_text(json.dumps(dict(version=version, source_commit=commit, sha256=digest(package / "ply"), installer_sha256=digest(package / "ply-install"))))
pin = "sha256:" + hashlib.sha256((package / "manifest.json").read_bytes()).hexdigest()
(output / "manifest.sha256").write_text(pin + "\n")
print(json.dumps(dict(directory=str(output), package=str(package), manifest_sha256=pin, version=version, source_commit=commit)))
'''

FAKE_PLY_INSTALL = """#!/bin/sh
# --package P --destination D --sha256 S
echo "$2" >> "$FAKE_ROOT/installer-runs"
mkdir -p "$4.backups" && cp "$4" "$4.backups/previous" && cp "$2/ply" "$4"
"""

FAKE_ACCEPTANCE = """#!/bin/sh
test ! -f "$FAKE_ROOT/acceptance-fails"
"""

FAKE_IMPACT = """#!/bin/sh
if test -f "$FAKE_ROOT/impact.json"; then cat "$FAKE_ROOT/impact.json"; else echo '{"consumers": []}'; fi
"""

FAKE_GO = r'''#!/usr/bin/env python3
import os, subprocess, sys
from pathlib import Path
args = sys.argv[1:]
if args[:2] == ["version", "-m"]:
    binary = Path(args[2])
    revision = binary.read_text().split("revision=")[1].split()[0]
    print(f"{binary}: go1.27.4\n\tpath\tgithub.com/devdimensionlab/plybuild/cmd/claude-statusline-relay\n\tbuild\tvcs.revision={revision}\n\tbuild\tvcs.modified=false")
elif args[0] == "build" and args[-1] == "./cmd/claude-statusline-relay":
    with open(Path(os.environ["FAKE_ROOT"]) / "calls", "a") as calls:
        calls.write("relay-build\n")
    revision = os.environ.get("FAKE_RELAY_COMMIT") or subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    output = Path(args[args.index("-o") + 1])
    output.write_text(f"#!/bin/sh\n# revision={revision}\n")
    output.chmod(0o755)
else:
    raise SystemExit(f"fake go: unexpected {args}")
'''

PREVIOUS = "2026.12.19-aaaaaaa"
OLD_COMMIT = "a" * 40
COPY_IMPACT = {"consumers": [{"repo": "app", "owner": "app-plan", "schema_changed": [{"id": "urn:ply:x", "copy": "x.json"}]}]}


def write(path, text, mode=0o644):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)
    path.chmod(mode)


class DeliveryInstallTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(tempfile.mkdtemp(prefix="delivery-install-")).resolve()
        self.addCleanup(shutil.rmtree, self.root)
        self.fake = self.root / "fake"
        self.repo = self.root / "work" / "repo"
        self.releases = self.root / "work" / "releases"
        self.tmp = self.root / "tmp"
        self.tmp.mkdir()
        self.home = self.root / "home"
        self.destination = self.home / "go" / "bin" / "ply"
        self.relay = self.home / "go" / "bin" / "claude-statusline-relay"
        write(self.root / "gitconfig", "")
        write(self.fake / "ply.template", FAKE_PLY)
        write(self.fake / "ply-install", FAKE_PLY_INSTALL, 0o755)
        write(self.fake / "bin" / "go", FAKE_GO, 0o755)
        write(self.repo / "scripts" / "delivery-install", SCRIPT.read_text(), 0o755)
        write(self.repo / "scripts" / "with-go", '#!/bin/sh\nexec "$@"\n', 0o755)
        write(self.repo / "scripts" / "package-cli", FAKE_PACKAGE_CLI, 0o755)
        write(self.repo / "scripts" / "consumer-impact", FAKE_IMPACT, 0o755)
        write(self.repo / "test" / "cb01a_acceptance.sh", FAKE_ACCEPTANCE, 0o755)
        self.git("init", "-q", "-b", "main")
        self.git("add", ".")
        self.git("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "fixture")
        self.commit = self.git("rev-parse", "HEAD")
        write(self.destination, FAKE_PLY.replace("{version}", PREVIOUS).replace("{commit}", OLD_COMMIT), 0o755)
        (self.releases / ("ply-" + PREVIOUS)).mkdir(parents=True)
        # Another ply earlier on PATH must not be the one installed or asked.
        write(self.root / "path" / "ply", FAKE_PLY.replace("{version}", "other").replace("{commit}", "b" * 40), 0o755)

    def environment(self):
        """The caller's environment without Git or delivery settings, with the
        fake HOME and an empty global Git configuration."""
        env = {k: v for k, v in os.environ.items() if not k.startswith(("GIT_", "PLY_DELIVERY_"))}
        env.update(HOME=str(self.home), XDG_CONFIG_HOME=str(self.home / ".config"), GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=str(self.root / "gitconfig"))
        return env

    def git(self, *args):
        return subprocess.check_output(["git", "-C", str(self.repo), *args], env=self.environment(), text=True).strip()

    def run_script(self, *args, **env):
        """Run the script; a setting given as None is left out."""
        environment = dict(self.environment(), FAKE_ROOT=str(self.fake), PATH=os.pathsep.join([str(self.root / "path"), str(self.fake / "bin"), os.environ["PATH"]]),
                           TMPDIR=str(self.tmp), PLY_DELIVERY_COMMIT=self.commit, PLY_DELIVERY_BASIS="approval", PLY_DELIVERY_OPERATION="accept")
        environment.update(env)
        environment = {k: v for k, v in environment.items() if v is not None}
        return subprocess.run([str(self.repo / "scripts" / "delivery-install"), *args], env=environment, capture_output=True, text=True)

    def installed_commit(self):
        result = self.run_script("--installed-commit")
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout.strip()

    def package_calls(self):
        calls = self.fake / "calls"
        return [c for c in calls.read_text().split() if c == "package-cli"] if calls.exists() else []

    def relay_builds(self):
        calls = self.fake / "calls"
        return [c for c in calls.read_text().split() if c == "relay-build"] if calls.exists() else []

    def relay_revision(self):
        return self.relay.read_text().split("revision=")[1].split()[0]

    def installer_runs(self):
        return [Path(p) for p in (self.fake / "installer-runs").read_text().split()]

    def test_installs_the_global_ply_from_a_package_under_tmpdir_and_leaves_releases_alone(self):
        before = sorted(self.releases.rglob("*"))
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.installed_commit(), self.commit)
        [package] = self.installer_runs()
        self.assertTrue(package.is_relative_to(self.tmp), package)
        self.assertEqual(sorted(self.releases.rglob("*")), before)

    def test_a_retry_builds_a_new_package_in_a_new_directory(self):
        write(self.fake / "acceptance-fails", "")
        self.assertNotEqual(self.run_script().returncode, 0)
        self.assertEqual(self.installed_commit(), OLD_COMMIT)
        (self.fake / "acceptance-fails").unlink()
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.installed_commit(), self.commit)
        self.assertEqual(self.package_calls(), ["package-cli", "package-cli"])
        self.assertEqual(len(list(self.tmp.iterdir())), 2)

    def test_stops_without_tmpdir(self):
        result = self.run_script(TMPDIR=None)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("TMPDIR", result.stderr)
        self.assertEqual(self.package_calls(), [])
        self.assertEqual(self.installed_commit(), OLD_COMMIT)

    def test_refuses_a_package_of_another_commit(self):
        result = self.run_script(FAKE_PACKAGE_COMMIT=self.commit[:7] + "c" * 33)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("not", result.stderr)
        self.assertEqual(self.installed_commit(), OLD_COMMIT)

    def test_a_changed_schema_with_a_copy_waits_for_a_new_card(self):
        write(self.fake / "impact.json", json.dumps(COPY_IMPACT))
        for env in ({}, {"PLY_DELIVERY_BASIS": "mandate", "PLY_DELIVERY_REAPPROVED": "1"}):
            result = self.run_script(**env)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("app-plan", result.stderr)
            self.assertEqual(self.installed_commit(), OLD_COMMIT)
        result = self.run_script(PLY_DELIVERY_REAPPROVED="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.installed_commit(), self.commit)

    def test_a_revert_stops_at_a_changed_schema_with_a_copy(self):
        write(self.fake / "impact.json", json.dumps(COPY_IMPACT))
        result = self.run_script(PLY_DELIVERY_OPERATION="revert", PLY_DELIVERY_REAPPROVED="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("revert by hand", result.stderr)
        self.assertEqual(self.installed_commit(), OLD_COMMIT)

    def test_installs_the_relay_from_the_delivered_commit_where_the_machine_has_one(self):
        write(self.relay, f"#!/bin/sh\n# revision={OLD_COMMIT}\n", 0o755)
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.relay_revision(), self.commit)
        self.assertEqual(self.relay_builds(), ["relay-build"])
        self.assertEqual(self.installed_commit(), self.commit)

    def test_a_machine_without_the_relay_gets_none(self):
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(self.relay.exists())
        self.assertEqual(self.relay_builds(), [])
        self.assertEqual(self.installed_commit(), self.commit)

    def test_a_relay_not_from_the_delivered_commit_stops_the_install(self):
        write(self.relay, f"#!/bin/sh\n# revision={OLD_COMMIT}\n", 0o755)
        result = self.run_script(FAKE_RELAY_COMMIT="c" * 40)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("claude-statusline-relay", result.stderr)
        self.assertEqual(self.relay_revision(), OLD_COMMIT)
        self.assertEqual(self.installed_commit(), OLD_COMMIT)

    def test_a_failed_acceptance_leaves_the_relay_alone(self):
        write(self.relay, f"#!/bin/sh\n# revision={OLD_COMMIT}\n", 0o755)
        write(self.fake / "acceptance-fails", "")
        self.assertNotEqual(self.run_script().returncode, 0)
        self.assertEqual(self.relay_revision(), OLD_COMMIT)


if __name__ == "__main__":
    unittest.main()
