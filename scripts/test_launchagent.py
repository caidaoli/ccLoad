"""Exercise service targets without contacting launchd."""

import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class LaunchAgentTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.plist = self.root / "agent file.plist"
        self.plist.touch()
        stub = self.root / "launchctl"
        stub.write_text("""#!/bin/sh
case "$1" in
  list)
    [ "$MODE" != failed_query ] || exit 1
    echo '123 0 com.ccload.service.helper'
    echo '456 0 comXccloadYservice'
    if [ "$MODE" != absent ] && [ ! -f unloaded ]; then
      echo '- 0 com.ccload.service'
    fi ;;
  unload)
    [ -f "$2" ] || exit 1
    case "$MODE" in
      absent|failed_unload) exit 1 ;;
      still_loaded) exit 0 ;;
      *) touch unloaded ;;
    esac ;;
  *) exit 1 ;;
esac
""")
        stub.chmod(0o755)

    def make(self, target, mode):
        makefile = Path(__file__).resolve().parents[1] / "Makefile"
        return subprocess.run(
            ["make", "-f", str(makefile), f"TARGET_PLIST={self.plist}", target],
            cwd=self.root, text=True, capture_output=True,
            env=dict(os.environ, PATH=f"{self.root}:{os.environ['PATH']}", MODE=mode),
        )

    def test_status_matches_only_the_label(self):
        result = self.make("status", "loaded")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("- 0 com.ccload.service", result.stdout)
        self.assertNotIn("helper", result.stdout)
        self.assertNotIn("comXccloadYservice", result.stdout)
        self.assertIn("服务未运行", self.make("status", "absent").stdout)
        self.assertNotEqual(self.make("status", "failed_query").returncode, 0)

    def test_uninstall_removes_loaded_or_stale_plist(self):
        for mode in ("loaded", "absent"):
            self.plist.touch()
            result = self.make("uninstall-service", mode)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertFalse(self.plist.exists())
        self.assertIn("服务未安装", self.make("uninstall-service", "absent").stdout)

    def test_uninstall_preserves_plist_on_failure(self):
        for mode in ("failed_query", "failed_unload", "still_loaded"):
            with self.subTest(mode=mode):
                result = self.make("uninstall-service", mode)
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("服务已卸载", result.stdout)
                self.assertTrue(self.plist.exists())
