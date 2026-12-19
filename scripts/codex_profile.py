#!/usr/bin/env python3
"""Refresh the Codex version from the built-in OpenAI provider's request."""

import re
import sys

from client_profile import VERSION, capture, header, run


ITEM = {
    "id": "msg_probe", "type": "message", "role": "assistant", "status": "completed",
    "content": [{"type": "output_text", "text": "OK", "annotations": []}],
}
EVENTS = [
    ("response.created", {"response": {"id": "resp_probe", "status": "in_progress"}}),
    ("response.output_item.done", {"output_index": 0, "item": ITEM}),
    ("response.completed", {"response": {
        "id": "resp_probe", "status": "completed", "output": [ITEM],
        "usage": {"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
    }}),
]


def configure(env, url, key):
    env.update(CODEX_HOME=env["HOME"], CODEX_API_KEY=key, OPENAI_BASE_URL=url + "/v1")
    args = ["exec", "--skip-git-repo-check", "--ephemeral", "--ignore-user-config",
            "--sandbox", "read-only", "-m", "gpt-5.4", "-c", f'openai_base_url="{url}/v1"',
            "-c", "analytics.enabled=false", "Reply OK."]
    return args, ("Authorization", "Bearer " + key)


def extract(headers):
    ua = re.match(rf"codex_exec/({VERSION})(?:\s|$)", header(headers, "User-Agent"))
    if not ua or ua[1] != header(headers, "Version"):
        raise ValueError("unexpected Codex User-Agent or Version")
    return (ua[1],)


def probe(binary):
    return capture(binary, ("codex", "2DC432GLL2"), rf"codex-cli ({VERSION})",
                   configure, "/v1/responses", EVENTS, extract)


def main(argv=None):
    return run("Codex", "internal/codexauth/service.go", {"DefaultClientVersion": VERSION}, probe, argv)


if __name__ == "__main__":
    sys.exit(main())
