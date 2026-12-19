"""Exercise the updater CLI and real loopback HTTP without requiring macOS clients in CI."""

from contextlib import redirect_stderr, redirect_stdout
from http.client import HTTPConnection
import io
import json
import os
from pathlib import Path
import stat
import subprocess
import tempfile
from unittest.mock import patch
from urllib.parse import urlsplit


class ProfileCases:
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.source = self.root / self.path
        self.source.parent.mkdir(parents=True)
        self.source.write_bytes(self.baseline)
        self.source.chmod(0o640)
        self.binary = self.root / self.name
        self.binary.write_text("#!/bin/sh\nexit 1\n")
        self.binary.chmod(0o755)

    def request(self, url, headers, expected=200, method="POST"):
        parsed = urlsplit(url)
        self.assertEqual(parsed.hostname, "127.0.0.1")
        conn = HTTPConnection(parsed.hostname, parsed.port, timeout=3)
        try:
            conn.putrequest(method, parsed.path + "?probe=1")
            for key, value in headers:
                conn.putheader(key, value)
            conn.putheader("Content-Length", "2")
            conn.endheaders(b"{}")
            response = conn.getresponse()
            self.assertEqual(response.status, expected)
            if expected == 200:
                self.assertEqual(response.getheader("Content-Type"), "text/event-stream")
                events = [json.loads(line[5:]) for line in response.read().splitlines()
                          if line.startswith(b"data:")]
                self.assertEqual(events[-1]["type"], self.final_event)
        finally:
            conn.close()

    def client(self, command, *, env, cwd, **kwargs):
        self.assertNotIn("PROBE_PRIVATE", env)
        self.assertEqual(env["HOME"], cwd)
        self.assertNotEqual(Path(cwd), self.root)
        self.assertEqual(command[0], "/usr/bin/sandbox-exec")
        if command[-1] == "--version":
            return subprocess.CompletedProcess(command, 0, self.version_output().encode(), b"")
        self.send_requests(env)
        return subprocess.CompletedProcess(command, 0, b"OK", b"")

    def invoke(self, *args, discover=False, client=None):
        argv = ["--repo-root", str(self.root), *args]
        if not discover:
            argv.extend(["--" + self.name, str(self.binary)])
        output = io.StringIO()
        with patch.dict(os.environ, PROBE_PRIVATE="private", PATH=str(self.root)), \
                patch("client_profile.verified_copy", return_value=self.binary), \
                patch("subprocess.run", side_effect=client or self.client), \
                redirect_stderr(output), redirect_stdout(output):
            code = self.main(argv)
        self.assertNotIn("private credential", output.getvalue())
        return code, output.getvalue()

    def assert_kept(self, *args, message="WARNING:", code=0, **kwargs):
        before = self.source.read_bytes()
        mtime = self.source.stat().st_mtime_ns
        status, output = self.invoke(*args, **kwargs)
        self.assertEqual(status, code, output)
        self.assertIn(message, output)
        self.assertEqual(self.source.read_bytes(), before)
        self.assertEqual(self.source.stat().st_mtime_ns, mtime)
        self.assertEqual(list(self.source.parent.iterdir()), [self.source])

    def test_default_and_check_are_read_only(self):
        self.assert_kept(message="Check only")
        self.assert_kept("--check", message=self.change)

    def test_apply_changes_only_versions_preserving_permissions(self):
        code, output = self.invoke("--apply")
        self.assertEqual(code, 0, output)
        self.assertEqual(self.source.read_bytes(), self.updated)
        self.assertEqual(stat.S_IMODE(self.source.stat().st_mode), 0o640)

    def test_equal_older_and_other_major_keep_baseline(self):
        equal, older, major = self.skipped
        for self.version in (equal, older):
            with self.subTest(version=self.version):
                self.assert_kept("--apply", message="No update")
        self.version = major
        self.assert_kept("--apply", message="major version")

    def test_prerelease_keeps_baseline(self):
        self.version += "-beta.1"
        self.assert_kept("--apply", message="unrecognized --version")

    def test_concurrent_source_edit_is_preserved(self):
        changed = self.baseline + b"// concurrent change\n"

        def edit_during_probe(*args, **kwargs):
            self.source.write_bytes(changed)
            return self.client(*args, **kwargs)

        code, output = self.invoke("--apply", client=edit_during_probe)
        self.assertEqual(code, 1, output)
        self.assertIn("baseline changed", output)
        self.assertEqual(self.source.read_bytes(), changed)
        self.assertEqual(list(self.source.parent.iterdir()), [self.source])

    def test_discovers_symlink_and_warns_for_missing_client(self):
        target = self.binary.rename(self.root / "native")
        self.assert_kept("--apply", discover=True)
        self.binary.symlink_to(target)
        self.assert_kept("--check", discover=True, message=self.change)

    def test_invalid_baseline_fails(self):
        for invalid in (b"", self.baseline * 2, self.baseline.replace(self.skipped[0].encode(), b"unknown")):
            self.source.write_bytes(invalid)
            self.assert_kept("--apply", message="ERROR:", code=1)

    def test_client_failure_and_timeout_keep_baseline(self):
        for failure in (subprocess.TimeoutExpired(["private credential"], 15),
                        FileNotFoundError("sandbox-exec"),
                        subprocess.CompletedProcess([], 1, b"", b"sandbox-exec: private credential")):
            def fail(*args, **kwargs):
                if isinstance(failure, Exception):
                    raise failure
                return failure
            self.assert_kept("--apply", client=fail)

    def test_rejects_unsigned_wrapper_before_execution(self):
        output = io.StringIO()
        with patch("sys.platform", "darwin"), redirect_stderr(output), \
                patch("subprocess.run", return_value=subprocess.CompletedProcess([], 1)) as launch:
            code = self.main(["--repo-root", str(self.root), "--apply", "--" + self.name, str(self.binary)])
        self.assertEqual(code, 0)
        self.assertIn("signature verification failed", output.getvalue())
        self.assertEqual([call.args[0][0] for call in launch.call_args_list], ["/usr/bin/codesign"])
        self.assertEqual(self.source.read_bytes(), self.baseline)
