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
        self.home = self.root / "home"
        self.destination = self.home / "go" / "bin" / "ply"
        write(self.root / "gitconfig", "")
        write(self.fake / "ply.template", FAKE_PLY)
        write(self.fake / "ply-install", FAKE_PLY_INSTALL, 0o755)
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
        environment = dict(self.environment(), FAKE_ROOT=str(self.fake), PATH=f"{self.root / 'path'}{os.pathsep}{os.environ['PATH']}",
                           PLY_DELIVERY_COMMIT=self.commit, PLY_DELIVERY_BASIS="approval", PLY_DELIVERY_OPERATION="accept")
        environment.update(env)
        return subprocess.run([str(self.repo / "scripts" / "delivery-install"), *args], env=environment, capture_output=True, text=True)

    def installed_commit(self):
        result = self.run_script("--installed-commit")
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout.strip()

    def package_calls(self):
        calls = self.fake / "calls"
        return calls.read_text().split() if calls.exists() else []

    def test_installs_the_global_ply_and_keeps_the_previous_release(self):
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.installed_commit(), self.commit)
        self.assertTrue((self.releases / ("ply-" + PREVIOUS)).is_dir())

    def test_a_retry_reuses_the_package_of_a_failed_attempt(self):
        write(self.fake / "acceptance-fails", "")
        self.assertNotEqual(self.run_script().returncode, 0)
        self.assertEqual(self.installed_commit(), OLD_COMMIT)
        (self.fake / "acceptance-fails").unlink()
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.installed_commit(), self.commit)
        self.assertEqual(self.package_calls(), ["package-cli"])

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

    def test_a_retry_after_midnight_reuses_the_package_by_its_manifest(self):
        write(self.fake / "acceptance-fails", "")
        yesterday = self.releases / ("ply-2000.01.01-" + self.commit[:7])
        result = subprocess.run([str(self.repo / "scripts" / "with-go"), str(self.repo / "scripts" / "package-cli"), str(yesterday)], env=dict(self.environment(), FAKE_ROOT=str(self.fake)), capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        (self.fake / "acceptance-fails").unlink()
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.package_calls(), ["package-cli"])
        self.assertEqual((self.fake / "installer-runs").read_text().split(), [str(next(yesterday.glob("ply-*-darwin-arm64")))])

    def test_never_runs_an_installer_that_differs_from_its_manifest(self):
        write(self.fake / "acceptance-fails", "")
        self.assertNotEqual(self.run_script().returncode, 0)
        (self.fake / "acceptance-fails").unlink()
        installer = next(self.releases.glob("ply-*/ply-*-darwin-arm64/ply-install"))
        write(installer, "#!/bin/sh\ntouch \"$FAKE_ROOT/tampered-ran\"\n", 0o755)
        self.assertNotEqual(self.run_script().returncode, 0)
        self.assertFalse((self.fake / "tampered-ran").exists())
        self.assertEqual(self.installed_commit(), OLD_COMMIT)

    def test_a_revert_stops_at_a_changed_schema_with_a_copy(self):
        write(self.fake / "impact.json", json.dumps(COPY_IMPACT))
        result = self.run_script(PLY_DELIVERY_OPERATION="revert", PLY_DELIVERY_REAPPROVED="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("revert by hand", result.stderr)
        self.assertEqual(self.installed_commit(), OLD_COMMIT)

if __name__ == "__main__":
    unittest.main()
