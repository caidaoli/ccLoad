#!/usr/bin/env python3
"""Read a local native Claude installation without executing it or using the network.

Recognizes the bundled JavaScript and Bun AOT layouts verified on darwin-arm64.
Changed or ambiguous layouts keep the existing complete software baseline.
"""

import argparse
import contextlib
import mmap
import os
from pathlib import Path
import re
import shutil
import stat
import struct
import sys
import tempfile


VERSION = rb"[0-9]+\.[0-9]+\.[0-9]+"
IDENTIFIER = rb"[A-Za-z_$][A-Za-z0-9_$]*"
CONSTANTS = (
    "anthropicCLIVersion",
    "anthropicStainlessPackageVersion",
    "anthropicStainlessRuntimeVersion",
)
PATTERNS = {
    "CLI": re.compile(
        rb'PACKAGE_URL:"@anthropic-ai/claude-code",'
        rb'README_URL:"https://code\.claude\.com/docs/en/overview",VERSION:"('
        + VERSION + rb')"'
    ),
    "SDK": re.compile(rb'"X-Stainless-Package-Version":([^,}\x00]{1,128})[,}]'),
    "node header": re.compile(
        rb'"X-Stainless-Lang":"js","X-Stainless-Package-Version":('
        + IDENTIFIER + rb'),"X-Stainless-OS":[^{}\x00]{1,512}'
        rb'"X-Stainless-Runtime":"node","X-Stainless-Runtime-Version":([^}\x00]{1,128})}'
    ),
    "node agent": re.compile(
        rb"bun/" + VERSION + rb" npm/\? node/v(" + VERSION + rb") darwin arm64\x00"
    ),
}
NODE_PATTERNS = {
    "node report": re.compile(rb"nodejsVersion\x00(" + VERSION + rb")\x00wordSize\x00"),
    "node headers URL": re.compile(
        rb"headersUrl\x00https://nodejs\.org/download/release/v("
        + VERSION + rb")/node-v(" + VERSION + rb")-headers\.tar\.gz\x00"
    ),
}


class UnknownProfile(Exception):
    """A valid local executable has an unrecognized or inconsistent layout."""


def sdk_binding(data, position, identifier):
    if not re.fullmatch(IDENTIFIER, identifier):
        raise UnknownProfile("unsupported SDK package version expression")
    prefix = data[max(0, position - 4096):position].rsplit(b"\0", 1)[-1]
    name = re.escape(identifier)
    declarations = re.findall(
        rb'(?:^|[^A-Za-z0-9_$])var ' + name + rb'="(' + VERSION + rb')";', prefix
    )
    assignments = re.findall(rb"(?:^|[^A-Za-z0-9_$])" + name + rb"=", prefix)
    if len(declarations) != 1 or len(assignments) != 1:
        raise UnknownProfile("missing or ambiguous SDK package version binding")
    return declarations[0]


def native_header(data):
    if data[:4] in (
        b"\x7fELF", b"\xfe\xed\xfa\xce", b"\xce\xfa\xed\xfe",
        b"\xfe\xed\xfa\xcf", b"\xcf\xfa\xed\xfe",
        b"\xca\xfe\xba\xbe", b"\xbe\xba\xfe\xca",
        b"\xca\xfe\xba\xbf", b"\xbf\xba\xfe\xca",
    ):
        return True
    if data[:2] == b"MZ" and len(data) >= 64:
        offset = int.from_bytes(data[60:64], "little")
        return data[offset:offset + 4] == b"PE\0\0"
    return False


@contextlib.contextmanager
def native_image(path, product):
    """Map a regular native executable read-only; scripts and special files are rejected."""
    if not stat.S_ISREG(path.stat().st_mode) or not os.access(path, os.X_OK):
        raise ValueError(product + " source must be a regular executable file")
    with path.open("rb") as source:
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode) or not os.access(path, os.X_OK):
            raise ValueError(product + " source must be a regular executable file")
        if info.st_size < 4 or info.st_size > 512 * 1024 * 1024:
            raise ValueError(product + " executable size is outside the supported range")
        with mmap.mmap(source.fileno(), 0, access=mmap.ACCESS_READ) as data:
            if not native_header(data):
                raise ValueError(product + " source is not a native executable; scripts are unsupported")
            yield data


def aot_profile(data, start):
    """Read the Bun AOT literal pool and object shapes verified in Claude Code 2.1.346."""
    if (data[:8] != b"\xcf\xfa\xed\xfe\x0c\x00\x00\x01" or start + 0x240 > len(data)
            or data.find(b"BUNAOT01", start + 8) != -1
            or any(pattern.search(data) for pattern in PATTERNS.values())):
        raise UnknownProfile("unsupported or ambiguous Claude AOT image")
    size, = struct.unpack_from("<Q", data, start + 0x28)
    if size < 0x240 or start + size > len(data):
        raise UnknownProfile("invalid Bun AOT metadata size")

    def section(field):
        offset, length = struct.unpack_from("<II", data, start + field)
        if offset < 0x240 or offset + length > size:
            raise UnknownProfile("invalid Bun AOT section")
        return start + offset, length

    strings, string_size = section(0xD8)
    literals, literal_size = section(0xE8)
    names, name_size = section(0xF8)
    shapes, shape_size = section(0x120)
    count, = struct.unpack_from("<I", data, start + 0x23C)
    if count * 4 > literal_size:
        raise UnknownProfile("truncated Bun AOT literal table")

    # Literal descriptors reserve 7 low bits for length. Property names use
    # 8 bits and have an additional hash word. Both offsets use the same pool.
    def read_string(position, bits):
        entry, = struct.unpack_from("<I", data, position)
        offset, length = entry >> bits, entry & ((1 << bits) - 1)
        if offset + length > string_size:
            raise UnknownProfile("invalid Bun AOT string offset")
        return data[strings + offset:strings + offset + length]

    def literal(index):
        return read_string(literals + index * 4, 7)

    # Match the SDK's ordered platform constants, not neighboring bytes in
    # the deduplicated pool, which also contains versions of unrelated packages.
    platforms = (b"browser:", b"other:", b"x32", b"OpenBSD", b"MacOS", b"Other:", b"FreeBSD")
    anchors = {
        "CLI": re.compile(rb"(" + VERSION + rb") \(Claude Code\)"),
        "CLI UA": re.compile(rb"claude-cli/(" + VERSION + rb") \(external, "),
        "node agent": re.compile(rb"node_version:(" + VERSION + rb")"),
    }
    seen = {}
    for i in range(count):
        value = literal(i)
        for name, pattern in anchors.items():
            match = pattern.fullmatch(value)
            if match and seen.setdefault(name, match[1]) != match[1]:
                raise UnknownProfile("conflicting AOT " + name + " versions")
        if value != b"other_request_refused":
            continue
        # In this layout the SDK version precedes the platform labels and
        # 17 config/identity literals, followed by the SDK's User-Agent prefix.
        if i + 26 >= count or "SDK" in seen:
            raise UnknownProfile("incomplete or ambiguous AOT SDK constants")
        sdk = literal(i + 1)
        if (not re.fullmatch(VERSION, sdk)
                or tuple(literal(i + j) for j in range(2, 9)) != platforms
                or literal(i + 26) != b"anthropic-sdk-typescript/"):
            raise UnknownProfile("unrecognized AOT SDK constants")
        seen["SDK"] = sdk
    if "SDK" not in seen or not anchors.keys() <= seen.keys():
        raise UnknownProfile("missing Claude AOT version anchors")
    if seen["CLI"] != seen["CLI UA"]:
        raise UnknownProfile("inconsistent AOT CLI and User-Agent versions")

    # The six sorted properties of the Stainless header object reference
    # name IDs, not offsets into the string pool.
    headers = [b"X-Stainless-" + key for key in (
        b"Arch", b"Lang", b"OS", b"Package-Version", b"Runtime", b"Runtime-Version"
    )]
    shape = re.compile(rb"\x06\0\0\0\x01\0\0\0.{8}((?:...\x20.{8}){6})", re.DOTALL)
    for match in shape.finditer(data, shapes, shapes + shape_size):
        ids = [key & 0xFFFFFF for key, in struct.iter_unpack("<I8x", match[1])]
        if max(ids) < name_size // 8 and [read_string(names + i * 8, 8) for i in ids] == headers:
            return seen
    raise UnknownProfile("missing AOT Stainless header object")


def extract_profile(path):
    with native_image(path, "Claude") as data:
        start = data.find(b"BUNAOT01")
        seen = aot_profile(data, start) if start >= 0 else {}
        patterns = NODE_PATTERNS if start >= 0 else {**PATTERNS, **NODE_PATTERNS}
        for name, pattern in patterns.items():
            for match in pattern.finditer(data):
                value = match[1]
                if name in ("SDK", "node header"):
                    if name == "node header" and match[2] != b'globalThis.process.version??"unknown"':
                        raise UnknownProfile("unsupported SDK node runtime expression")
                    value = sdk_binding(data, match.start(), value)
                elif name == "node headers URL" and value != match[2]:
                    raise UnknownProfile("inconsistent node headers URL versions")
                if name in seen and seen[name] != value:
                    raise UnknownProfile("conflicting " + name + " versions")
                seen[name] = value
            if name not in seen:
                raise UnknownProfile("missing recognized " + name + " anchor")
        if "node header" in seen and seen["SDK"] != seen["node header"]:
            raise UnknownProfile("SDK node header differs from package version bindings")
        if len({seen["node report"], seen["node agent"], seen["node headers URL"]}) != 1:
            raise UnknownProfile("inconsistent embedded node compatibility versions")
        return tuple(value.decode("ascii") for value in (
            seen["CLI"], seen["SDK"], b"v" + seen["node report"]
        ))


def read_baseline(source):
    profile = []
    matches = []
    for name in CONSTANTS:
        found = list(re.finditer(
            rb'(?m)^[ \t]*' + name.encode("ascii") + rb'[ \t]*=[ \t]*"([^"\r\n]+)"', source
        ))
        if len(found) != 1:
            raise ValueError("expected exactly one Go constant " + name)
        value = found[0][1]
        pattern = rb"v" + VERSION if name == CONSTANTS[2] else VERSION
        if not re.fullmatch(pattern, value):
            raise ValueError("invalid baseline version in " + name)
        profile.append(value.decode("ascii"))
        matches.append(found[0].span(1))
    return tuple(profile), matches


def version_tuple(value):
    return tuple(int(part) for part in value.split("."))


def atomic_update(path, original, updated):
    temporary = None
    try:
        with tempfile.NamedTemporaryFile(dir=path.parent, prefix=".claude-profile-", delete=False) as output:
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


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--check", action="store_true", help="report changes without writing (default)")
    modes.add_argument("--apply", action="store_true", help="atomically update a strictly newer same-major profile")
    parser.add_argument("--repo-root", type=Path, default=Path(__file__).resolve().parent.parent)
    parser.add_argument("--claude", type=Path, help="local native executable (default: claude on PATH)")
    args = parser.parse_args(argv)
    try:
        baseline_path = args.repo_root / "internal/app/anthropic_wire.go"
        original = baseline_path.read_bytes()
        baseline, spans = read_baseline(original)
        discovered = args.claude if args.claude is not None else shutil.which("claude")
        if discovered is None:
            print("WARNING: local Claude executable not found; keeping baseline", file=sys.stderr)
            return 0
        try:
            binary = Path(discovered).resolve(strict=True)
            profile = extract_profile(binary)
        except (UnknownProfile, OSError, ValueError, RuntimeError) as error:
            print(f"WARNING: {error}; keeping baseline", file=sys.stderr)
            return 0
        print(f"Local Claude: {binary}")
        print(f"Baseline: CLI {baseline[0]}, SDK {baseline[1]}, Node {baseline[2]}")
        print(f"Extracted: CLI {profile[0]}, SDK {profile[1]}, Node {profile[2]}")
        current, candidate = version_tuple(baseline[0]), version_tuple(profile[0])
        if current[0] != candidate[0]:
            print("WARNING: unsupported Claude major version; keeping baseline", file=sys.stderr)
            return 0
        if candidate <= current:
            print("No update: local Claude is equal to or older than the baseline.")
            return 0
        for name, previous, following in zip(CONSTANTS, baseline, profile):
            print(f"{name}: {previous} -> {following}")
        if not args.apply:
            print("Check only: no files changed.")
            return 0
        updated = original
        for (start, end), value in sorted(zip(spans, profile), reverse=True):
            updated = updated[:start] + value.encode("ascii") + updated[end:]
        atomic_update(baseline_path, original, updated)
        print("Updated internal/app/anthropic_wire.go (three software version constants only).")
        return 0
    except (OSError, ValueError) as error:
        print(f"ERROR: {error}; baseline not updated", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
