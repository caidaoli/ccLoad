import unittest

import codex_profile
from test_client_profile import ProfileCases


BASELINE = b'''package codexauth
const (
    DefaultClientVersion    = "0.170.0"
    DefaultOriginator       = "codex-tui"
    DefaultUserAgent        = DefaultOriginator + "/" + DefaultClientVersion + " (Mac OS 27.2.1; arm64)"
)
// Preserve all unrelated bytes.\n'''


class CodexProfileCLITest(ProfileCases, unittest.TestCase):
    name = "codex"
    main = staticmethod(codex_profile.main)
    path = "internal/codexauth/service.go"
    baseline = BASELINE
    updated = BASELINE.replace(b"0.170.0", b"0.179.0")
    change = "0.170.0 -> 0.179.0"
    skipped = ("0.170.0", "0.99.9", "1.0.0")
    final_event = "response.completed"
    version = "0.179.0"

    def version_output(self):
        return f"codex-cli {self.version}\n"

    def send_requests(self, env):
        url = env["OPENAI_BASE_URL"] + "/responses"
        headers = [("Authorization", "Bearer " + env["CODEX_API_KEY"]),
                   ("User-Agent", f"codex_exec/{self.version} (Mac OS 27.3.0; arm64)")]
        self.request(url, headers, expected=426, method="GET")
        self.request(url, headers + [("Version", self.version)])

    def test_missing_or_mismatched_version_and_conflicting_requests(self):
        def send(env):
            url = env["OPENAI_BASE_URL"] + "/responses"
            for version, version_header in requests:
                headers = [("Authorization", "Bearer " + env["CODEX_API_KEY"]),
                           ("User-Agent", f"codex_exec/{version}")]
                self.request(url, headers + ([("Version", version_header)] if version_header else []))

        self.send_requests = send
        for requests in ([(self.version, None)], [(self.version, "0.180.0")],
                         [(self.version, self.version), ("0.180.0", "0.180.0")]):
            with self.subTest(requests=requests):
                self.assert_kept("--apply")

    def test_wrong_key_and_wrong_endpoint_are_ignored(self):
        def send(env):
            url = env["OPENAI_BASE_URL"]
            self.request(url + "/responses", [("Authorization", "Bearer wrong")], expected=403)
            self.request(url + "/other", [("Authorization", "Bearer " + env["CODEX_API_KEY"])], expected=404)

        self.send_requests = send
        self.assert_kept("--apply", message="missing or conflicting authenticated requests")


if __name__ == "__main__":
    unittest.main()
