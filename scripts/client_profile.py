"""Capture version headers from a signed macOS client using a loopback-only sandbox."""

import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import stat
import subprocess
import sys
import tempfile
import threading


VERSION = r"[0-9]+\.[0-9]+\.[0-9]+"
SANDBOX = """
(version 1)
(deny default)
(import "system.sb")
(deny network*)
(allow file-read-metadata (literal "/" "/private" "/private/tmp" "/tmp"))
(allow process-exec (literal (param "BIN")))
(allow file-read* file-map-executable (literal (param "BIN")))
(allow file-read* file-write* (subpath (param "WORK")))
(allow network-outbound (remote tcp (param "ENDPOINT")))
"""


def verified_copy(source, directory, identifier, team):
    if sys.platform != "darwin":
        raise ValueError("local probe requires macOS sandbox-exec and codesign")
    # The original can be replaced by an auto-update between verification and exec.
    binary = Path(directory).resolve() / source.name
    shutil.copyfile(source, binary)
    binary.chmod(0o500)
    requirement = (f'anchor apple generic and identifier "{identifier}" '
                   f'and certificate leaf[subject.OU] = "{team}"')
    result = subprocess.run(
        ["/usr/bin/codesign", "--verify", "--strict", "-R=" + requirement, binary],
        env={}, stdin=subprocess.DEVNULL, capture_output=True, timeout=15,
    )
    if result.returncode:
        raise ValueError("client signature verification failed")
    return binary


def header(headers, name):
    values = headers.get_all(name, [])
    if len(values) != 1:
        raise ValueError(f"missing or duplicate {name}")
    return values[0]


class ProbeHandler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass  # Never log client requests.

    def setup(self):
        self.request.settimeout(2)
        super().setup()

    def do_GET(self):
        # Codex tries a WebSocket upgrade before using HTTP.
        self.send_error(426)

    def do_POST(self):
        server = self.server
        if self.path.partition("?")[0] != server.endpoint:
            self.send_error(404)
            return
        name, expected = server.auth
        if self.headers.get_all(name) != [expected]:
            self.send_error(403)
            return
        length = self.headers.get("Content-Length", "")
        if not re.fullmatch(r"[0-9]{1,7}", length) or int(length) > 4 * 1024 * 1024:
            self.send_error(413)
            return
        if len(self.rfile.read(int(length))) != int(length):
            self.send_error(400)
            return
        server.requests.append(self.headers)
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Content-Length", str(len(server.reply)))
        self.end_headers()
        self.wfile.write(server.reply)


def capture(binary, signature, version_pattern, configure, endpoint, events, extract):
    binary = binary.resolve(strict=True)
    if not binary.is_file() or not os.access(binary, os.X_OK):
        raise ValueError("expected a regular executable")
    with tempfile.TemporaryDirectory() as directory:
        verified = verified_copy(binary, directory, *signature)
        return probe_request(verified, version_pattern, configure, endpoint, events, extract)


def probe_request(binary, version_pattern, configure, endpoint, events, extract):
    with tempfile.TemporaryDirectory(dir="/private/tmp" if sys.platform == "darwin" else None) as work, \
            ThreadingHTTPServer(("127.0.0.1", 0), ProbeHandler) as server:
        env = dict(HOME=work, TMPDIR=work, PATH="/usr/bin:/bin", LANG="en_US.UTF-8", TERM="dumb")
        url = f"http://127.0.0.1:{server.server_port}"
        args, server.auth = configure(env, url, "sk-test-" + secrets.token_hex(24))
        server.endpoint = endpoint
        server.requests = []
        server.reply = "".join(
            f"event: {kind}\ndata: {json.dumps(dict(payload, type=kind))}\n\n"
            for kind, payload in events
        ).encode()
        command = [
            "/usr/bin/sandbox-exec", "-D", f"BIN={binary}", "-D", f"WORK={work}",
            "-D", f"ENDPOINT=localhost:{server.server_port}", "-p", SANDBOX, binary,
        ]

        def invoke(options):
            result = subprocess.run(command + options, cwd=work, env=env, stdin=subprocess.DEVNULL,
                                    capture_output=True, timeout=15)
            if result.returncode:
                if result.stderr.startswith(b"sandbox-exec:"):
                    raise ValueError("sandbox-exec failed to start client")
                raise ValueError(f"client exited with status {result.returncode}")
            return result.stdout

        version = re.fullmatch(version_pattern, invoke(["--version"]).decode().strip())
        if not version:
            raise ValueError("unrecognized --version output")
        thread = threading.Thread(target=server.serve_forever, args=(0.05,))
        thread.start()
        try:
            invoke(args)
        finally:
            server.shutdown()
            thread.join()
        profiles = {extract(headers) for headers in server.requests}
        if len(profiles) != 1:
            raise ValueError("missing or conflicting authenticated requests")
        profile = profiles.pop()
        if profile[0] != version[1]:
            raise ValueError("User-Agent differs from --version")
        return profile


def read_baseline(source, constants):
    profile = []
    matches = []
    for name, pattern in constants.items():
        found = list(re.finditer(
            rb'(?m)^[ \t]*' + name.encode("ascii") + rb'[ \t]*=[ \t]*"([^"\r\n]+)"', source
        ))
        if len(found) != 1:
            raise ValueError("expected exactly one Go constant " + name)
        value = found[0][1].decode("ascii")
        if not re.fullmatch(pattern, value):
            raise ValueError("invalid baseline version in " + name)
        profile.append(value)
        matches.append(found[0].span(1))
    return tuple(profile), matches


def version_tuple(value):
    return tuple(int(part) for part in value.split("."))


def atomic_update(path, original, updated):
    temporary = None
    try:
        with tempfile.NamedTemporaryFile(dir=path.parent, prefix=".client-profile-", delete=False) as output:
            temporary = Path(output.name)
            os.fchmod(output.fileno(), stat.S_IMODE(path.stat().st_mode))
            output.write(updated)
            output.flush()
            os.fsync(output.fileno())
        if path.read_bytes() != original:
            raise ValueError("baseline changed during extraction; refusing to overwrite it")
        os.replace(temporary, path)
        temporary = None
    finally:
        if temporary is not None:
            temporary.unlink(missing_ok=True)


def run(client, path, constants, probe, argv):
    parser = argparse.ArgumentParser(description=f"Probe signed {client} in a local macOS sandbox.")
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--check", action="store_true", help="report changes without writing (default)")
    modes.add_argument("--apply", action="store_true", help="atomically update a newer same-major profile")
    parser.add_argument("--repo-root", type=Path, default=Path(__file__).resolve().parent.parent)
    parser.add_argument("--" + client.lower(), dest="binary", type=Path, help="local native executable")
    args = parser.parse_args(argv)
    try:
        baseline_path = args.repo_root / path
        original = baseline_path.read_bytes()
        baseline, spans = read_baseline(original, constants)
        try:
            binary = args.binary or shutil.which(client.lower())
            if not binary:
                raise ValueError(f"local {client} executable not found")
            profile = probe(Path(binary))
            for (name, pattern), value in zip(constants.items(), profile):
                if not re.fullmatch(pattern, value):
                    raise ValueError("invalid version for " + name)
        except subprocess.TimeoutExpired:
            print(f"WARNING: {client} probe timed out; keeping baseline", file=sys.stderr)
            return 0
        except (OSError, RuntimeError, ValueError) as error:
            print(f"WARNING: {error}; keeping baseline", file=sys.stderr)
            return 0
        print(f"Local {client}: {binary}")
        print("Baseline: " + ", ".join(baseline))
        print("Extracted: " + ", ".join(profile))
        current, candidate = version_tuple(baseline[0]), version_tuple(profile[0])
        if current[0] != candidate[0]:
            print(f"WARNING: unsupported {client} major version; keeping baseline", file=sys.stderr)
            return 0
        if candidate <= current:
            print(f"No update: local {client} is equal to or older than the baseline.")
            return 0
        for name, previous, following in zip(constants, baseline, profile):
            print(f"{name}: {previous} -> {following}")
        if not args.apply:
            print("Check only: no files changed.")
            return 0
        updated = original
        for (start, end), value in sorted(zip(spans, profile), reverse=True):
            updated = updated[:start] + value.encode("ascii") + updated[end:]
        atomic_update(baseline_path, original, updated)
        print(f"Updated {path}.")
        return 0
    except (OSError, ValueError) as error:
        print(f"ERROR: {error}; baseline not updated", file=sys.stderr)
        return 1
