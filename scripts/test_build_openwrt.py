import os
from pathlib import Path
import shlex
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]
GO_HOST = "package/feeds/packages/golang/host/compile"
TOOLCHAIN = "package/toolchain/compile"
LUA_HOST = "package/feeds/base/lua/host/compile"
LUCI_HOST = "package/feeds/luci/luci-base/host/compile"
BACKEND = "package/updns/compile"
LUCI = "package/feeds/luci/luci-app-updns/compile"


class BuildOpenWrtTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        root = Path(self.temp.name)
        self.sdk = root / "sdk"
        self.bin = root / "bin"
        self.log = root / "make.log"
        self.bin.mkdir()
        (self.sdk / "scripts").mkdir(parents=True)
        (self.sdk / "feeds/packages/lang/golang").mkdir(parents=True)
        (self.sdk / "feeds/luci").mkdir(parents=True)
        (self.sdk / "bin/packages/x86_64").mkdir(parents=True)
        (self.sdk / "Makefile").touch()
        (self.sdk / "feeds/luci/luci.mk").touch()
        self.executable(self.sdk / "scripts/feeds", "exit 0\n")
        self.executable(
            self.bin / "make",
            'printf "%s\\n" "$*" >> "$MAKE_LOG"\n'
            'case " $* " in *" ${FAIL_MAKE_TARGET:-no-such-target} "*) exit 23 ;; esac\n',
        )
        self.executable(self.bin / "tar", ': > "$2"\n')
        self.env = os.environ.copy()
        self.env.update(
            PATH=f"{self.bin}{os.pathsep}{self.env.get('PATH', '')}",
            MAKE_LOG=str(self.log),
            NO_DEPS="1",
        )
        self.source = root / "source.tar.gz"
        self.source.write_bytes(b"source")
        self.env["UPDNS_SOURCE_ARCHIVE"] = str(self.source)

    def executable(self, path, body):
        path.write_text("#!/bin/sh\n" + body, encoding="utf-8")
        path.chmod(0o755)

    def run_script(self, script, *args):
        return subprocess.run(
            ["sh", str(ROOT / "scripts" / script), *map(str, args)],
            env=self.env,
            capture_output=True,
            text=True,
        )

    def commands(self):
        return [shlex.split(line) for line in self.log.read_text().splitlines()]

    def assert_prepared_before_build(self, commands, host_targets, package_targets):
        host_index = next(i for i, command in enumerate(commands) if host_targets[0] in command)
        package_index = next(i for i, command in enumerate(commands) if package_targets[0] in command)
        self.assertLess(host_index, package_index)
        self.assertIn("NO_DEPS=", commands[host_index])
        self.assertTrue(all(target in commands[host_index] for target in host_targets))
        self.assertIn("NO_DEPS=1", commands[package_index])
        self.assertTrue(all(target in commands[package_index] for target in package_targets))

    def test_ci_backend_prepares_toolchain_and_go_before_skipping_dependencies(self):
        result = self.run_script("build-openwrt-ci.sh", ROOT, self.sdk, "backend")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_prepared_before_build(self.commands(), [TOOLCHAIN, GO_HOST], [BACKEND])

    def test_ci_luci_prepares_tools_before_skipping_dependencies(self):
        result = self.run_script("build-openwrt-ci.sh", ROOT, self.sdk, "luci")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_prepared_before_build(self.commands(), [LUA_HOST, LUCI_HOST], [LUCI])

    def test_local_prepares_tools_before_building_both_packages(self):
        result = self.run_script("build-openwrt.sh", self.sdk)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_prepared_before_build(
            self.commands(), [TOOLCHAIN, GO_HOST, LUA_HOST, LUCI_HOST], [BACKEND, LUCI]
        )

    def test_host_preparation_failure_stops_package_build(self):
        self.env["FAIL_MAKE_TARGET"] = GO_HOST
        result = self.run_script("build-openwrt-ci.sh", ROOT, self.sdk, "backend")
        self.assertEqual(result.returncode, 23)
        self.assertFalse(any(BACKEND in command for command in self.commands()))

    def test_toolchain_preparation_failure_stops_package_build(self):
        self.env["FAIL_MAKE_TARGET"] = TOOLCHAIN
        result = self.run_script("build-openwrt-ci.sh", ROOT, self.sdk, "backend")
        self.assertEqual(result.returncode, 23)
        self.assertFalse(any(BACKEND in command for command in self.commands()))


if __name__ == "__main__":
    unittest.main()
