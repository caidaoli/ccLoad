#!/usr/bin/env python3
"""Refresh the Claude Code software versions from one Messages request."""

import re
import sys
from urllib.request import urlopen

from client_profile import VERSION, capture, header, run, version_tuple


CONSTANTS = {
    "anthropicCLIVersion": VERSION,
    "anthropicStainlessPackageVersion": VERSION,
    "anthropicStainlessRuntimeVersion": "v" + VERSION,
    "anthropicNativeCLIMinVersion": VERSION,
}
STABLE_URL = "https://downloads.claude.ai/claude-code-releases/stable"
MODEL = "claude-sonnet-4-6"
EVENTS = [
    ("message_start", {"message": {
        "id": "msg_probe", "type": "message", "role": "assistant", "model": MODEL,
        "content": [], "usage": {"input_tokens": 1, "output_tokens": 0},
    }}),
    ("content_block_start", {"index": 0, "content_block": {"type": "text", "text": ""}}),
    ("content_block_delta", {"index": 0, "delta": {"type": "text_delta", "text": "OK"}}),
    ("content_block_stop", {"index": 0}),
    ("message_delta", {"delta": {"stop_reason": "end_turn"}, "usage": {"output_tokens": 1}}),
    ("message_stop", {}),
]


def configure(env, url, key):
    env.update(ANTHROPIC_API_KEY=key, ANTHROPIC_BASE_URL=url,
               CLAUDE_CONFIG_DIR=env["HOME"], CLAUDE_CODE_TMPDIR=env["HOME"],
               CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1", DISABLE_AUTOUPDATER="1")
    args = ["--bare", "-p", "Reply OK.", "--tools", "", "--no-session-persistence", "--model", MODEL]
    return args, ("X-Api-Key", key)


def extract(headers):
    ua = re.match(rf"claude-cli/({VERSION})(?:\s|$)", header(headers, "User-Agent"))
    if not ua or header(headers, "X-Stainless-Lang") != "js" or header(headers, "X-Stainless-Runtime") != "node":
        raise ValueError("unexpected Claude User-Agent, language or runtime")
    return ua[1], header(headers, "X-Stainless-Package-Version"), header(headers, "X-Stainless-Runtime-Version")


def stable_version():
    with urlopen(STABLE_URL, timeout=15) as response:
        version = response.read(64).decode("ascii").strip()
    if not re.fullmatch(VERSION, version):
        raise ValueError("unrecognized Claude stable channel version")
    return version


def probe(binary):
    profile = capture(binary, ("com.anthropic.claude-code", "Q6L2SF6YDW"), rf"({VERSION}) \(Claude Code\)",
                      configure, "/v1/messages", EVENTS, extract)
    # A floor above the baseline would downgrade native clients between the two.
    return profile + (min(stable_version(), profile[0], key=version_tuple),)


def main(argv=None):
    return run("Claude", "internal/app/anthropic_wire.go", CONSTANTS, probe, argv)


if __name__ == "__main__":
    sys.exit(main())
