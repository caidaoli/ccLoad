import io
import os
import unittest
from unittest.mock import patch

import claude_profile
from test_client_profile import ProfileCases


BASELINE = b'''package app
const (
    anthropicCLIVersion = "2.1.313"
    anthropicStainlessPackageVersion = "0.127.0"
    anthropicStainlessRuntimeVersion = "v26.11.0"
    anthropicNativeCLIMinVersion = "2.1.310"
    platformOS = "Windows"
    platformArch = "x64"
)
// Preserve all unrelated bytes.\n'''
HEADERS = [
    ("X-Stainless-Package-Version", "0.128.0"),
    ("X-Stainless-Runtime-Version", "v26.12.1"),
    ("X-Stainless-Runtime", "node"),
    ("X-Stainless-Lang", "js"),
]


class ClaudeProfileCLITest(ProfileCases, unittest.TestCase):
    name = "claude"
    main = staticmethod(claude_profile.main)
    path = "internal/app/anthropic_wire.go"
    baseline = BASELINE
    updated = (BASELINE.replace(b"2.1.313", b"2.1.352").replace(b"0.127.0", b"0.128.0")
               .replace(b"v26.11.0", b"v26.12.1").replace(b"2.1.310", b"2.1.350"))
    change = "2.1.313 -> 2.1.352"
    skipped = ("2.1.313", "2.1.99", "3.0.0")
    final_event = "message_stop"
    version = "2.1.352"
    headers = HEADERS
    stable = b"2.1.350\n"

    def setUp(self):
        super().setUp()
        stable = patch("claude_profile.urlopen", side_effect=lambda *args, **kwargs: io.BytesIO(self.stable))
        self.urlopen = stable.start()
        self.addCleanup(stable.stop)

    def version_output(self):
        return f"{self.version} (Claude Code)\n"

    def send_requests(self, env):
        url = env["ANTHROPIC_BASE_URL"] + "/v1/messages"
        headers = [("x-api-key", env["ANTHROPIC_API_KEY"]),
                   ("User-Agent", f"claude-cli/{self.version} (external, sdk-cli)")]
        self.request(url, headers + self.headers)

    def test_incomplete_duplicate_or_invalid_headers_keep_entire_baseline(self):
        for self.headers in (HEADERS[1:], HEADERS[:-1], HEADERS + [HEADERS[0]],
                             [("X-Stainless-Package-Version", "0.129.0-beta")] + HEADERS[1:],
                             [HEADERS[0], ("X-Stainless-Runtime-Version", "26.12.1")] + HEADERS[2:],
                             HEADERS[:2] + [("X-Stainless-Runtime", "bun"), HEADERS[3]]):
            with self.subTest(headers=self.headers):
                self.assert_kept("--apply")

    def test_stable_channel_ahead_of_local_client_is_capped(self):
        self.stable = b"2.1.353"
        code, output = self.invoke("--apply")
        self.assertEqual(code, 0, output)
        self.assertEqual(self.source.read_bytes(), self.updated.replace(b"2.1.350", b"2.1.352"))

    def test_unavailable_or_invalid_stable_channel_keeps_entire_baseline(self):
        for self.stable in (b"", b"<html>blocked</html>", b"2.1.350-beta.1"):
            with self.subTest(stable=self.stable):
                self.assert_kept("--apply", message="stable channel")
        self.urlopen.side_effect = OSError("network unreachable")
        self.assert_kept("--apply")

    def test_disagreement_with_version_command_keeps_baseline(self):
        self.version_output = lambda: "2.1.351 (Claude Code)"
        self.assert_kept("--apply", message="differs from --version")

    def test_invalid_local_sources_warn_without_execution(self):
        self.binary.chmod(0o644)
        self.assert_kept("--apply")
        self.binary.unlink()
        self.binary.symlink_to(self.binary)
        self.assert_kept("--apply")
        self.binary.unlink()
        self.binary.symlink_to(self.root / "missing")
        self.assert_kept("--apply")
        self.binary.unlink()
        os.mkfifo(self.binary, 0o755)
        self.assert_kept("--apply")

    @unittest.skipIf(os.geteuid() == 0, "root bypasses directory permissions")
    def test_unwritable_destination_keeps_complete_baseline(self):
        self.source.parent.chmod(0o500)
        try:
            self.assert_kept("--apply", message="ERROR:", code=1)
        finally:
            self.source.parent.chmod(0o700)


if __name__ == "__main__":
    unittest.main()
