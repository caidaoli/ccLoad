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


def aot_sdk_index(data, begin, size, shapes, shape_size, header):
    """Trace the arm64 Stainless Package-Version assignment back to a literal ID."""
    end = begin + size
    if not size or size % 4 or end > len(data):
        raise UnknownProfile("invalid Bun AOT code section")
    if shape_size < 0x74 or data[shapes:shapes + 4] != b"CYPD":
        raise UnknownProfile("unsupported AOT object table")

    # CYPD maps each six-byte allocation record to a class (low 24 bits),
    # then to a template with a 16-byte prefix before the property list.
    classes, class_count = struct.unpack_from("<II", data, shapes + 0x54)
    records, record_count = struct.unpack_from("<II", data, shapes + 0x6C)
    if classes + class_count * 4 > shape_size or records + record_count * 6 > shape_size:
        raise UnknownProfile("truncated AOT object table")
    package_offset, = struct.unpack_from("<I", data, header + 16 + 3 * 12 + 8)
    if package_offset != 0x18:
        raise UnknownProfile("unsupported AOT Package-Version field")

    def immediate(pc, register):
        """Decode a MOVZ/MOVK pair loading a 32-bit ID into xN."""
        low, high = struct.unpack_from("<II", data, pc)
        if low & 0xFFE0001F != 0xD2800000 | register or high & 0xFFE0001F != 0xF2A00000 | register:
            return None
        return (low >> 5 & 0xFFFF) | (high >> 5 & 0xFFFF) << 16

    def call_target(pc):
        # BL encodes a signed 26-bit displacement in instruction words.
        call, = struct.unpack_from("<I", data, pc)
        target = pc + ((call & 0x1FFFFFF) - (call & 0x2000000)) * 4
        if call >> 26 != 0b100101 or target < begin or target + 16 > end:
            raise UnknownProfile("invalid AOT SDK call")
        return struct.unpack_from("<4I", data, target)

    def literal_cache(pc, register):
        """Check the lookup via xN and return the cache page relative to x26."""
        page, load, miss, expand = call_target(pc)
        if (page & 0xFFC003FF != 0x91400351 or load != 0xB8607A30 | (register << 16)
                or miss & 0xFF00001F != 0x34000010 or expand != 0x8B100F20 | register):
            raise UnknownProfile("unrecognized AOT SDK literal loader")
        return page

    # The header constructor passes the shape ID in x9 and preserves the
    # global value in x1 across allocation. It writes Lang and Package-Version
    # with stur w2, [x0, #0x10] and stur x1, [x0, #0x18], respectively.
    tail = struct.pack("<3I", 0xD343FC42, 0xB8010002, 0xF8018001)
    slots = set()
    for match in re.compile(re.escape(tail)).finditer(data, begin, end):
        pos = match.start() - 36
        if pos < begin or (pos - begin) % 4:
            continue
        index = immediate(pos + 8, 9)
        if index is None or index >= record_count:
            continue
        entry = shapes + records + index * 6
        class_id = int.from_bytes(data[entry:entry + 3], "little")
        if class_id >= class_count:
            continue
        template, = struct.unpack_from("<I", data, shapes + classes + class_id * 4)
        if shapes + template + 16 != header:
            continue
        sub, load, move = struct.unpack_from("<II8xI", data, pos)
        if (sub & 0xFFC003FF != 0xD1400340 or load & 0xFFC003FF != 0xF9400000
                or move != 0xAA0003E1 or immediate(pos + 24, 2) is None
                or call_target(pos + 20) != (0xF951DF4B, 0xB8A9596C, 0x8B0C016B, 0xF85F016C)):
            raise UnknownProfile("unrecognized AOT Stainless constructor")
        slots.add((sub & 0x3FFC00, load & 0x3FFC00, literal_cache(pos + 32, 2)))
    if len(slots) != 1:
        raise UnknownProfile("missing or ambiguous AOT Package-Version assignment")

    # Match sub x17, x26, #page / str xN, [x17, #offset] for any source
    # register. Only one initializer is allowed and it must store x0.
    page, offset, cache = slots.pop()
    base = struct.pack("<I", 0xD1400351 | page)
    pos = None
    for match in re.compile(re.escape(base)).finditer(data, begin, end - 4):
        store, = struct.unpack_from("<I", data, match.end())
        if (match.start() - begin) % 4 or store & 0xFFFFFFE0 != 0xF9000220 | offset:
            continue
        if pos is not None or store & 31:
            raise UnknownProfile("ambiguous or unsupported AOT SDK initializer")
        pos = match.start()
    if pos is None or pos - 12 < begin:
        raise UnknownProfile("missing AOT SDK initializer")
    index = immediate(pos - 12, 0)
    if index is None or literal_cache(pos - 4, 0) != cache:
        raise UnknownProfile("unrecognized AOT SDK initializer")
    return index


def aot_profile(data, start):
    """Read the Bun AOT layouts verified in Claude Code 2.1.346 and 2.1.347."""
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

    anchors = {
        "CLI": re.compile(rb"(" + VERSION + rb") \(Claude Code\)"),
        "CLI UA": re.compile(rb"claude-cli/(" + VERSION + rb") \(external, "),
        "node agent": re.compile(rb"node_version:(" + VERSION + rb")"),
    }
    seen = {}
    markers = {}
    for i in range(count):
        value = literal(i)
        for name, pattern in anchors.items():
            match = pattern.fullmatch(value)
            if match and seen.setdefault(name, match[1]) != match[1]:
                raise UnknownProfile("conflicting AOT " + name + " versions")
        if value in (b"other_request_refused", b"Anthropic/JS ", b"anthropic-sdk-typescript/"):
            if value in markers:
                raise UnknownProfile("ambiguous AOT SDK constants")
            markers[value] = i
    if not anchors.keys() <= seen.keys():
        raise UnknownProfile("missing Claude AOT version anchors")
    if seen["CLI"] != seen["CLI UA"]:
        raise UnknownProfile("inconsistent AOT CLI and User-Agent versions")

    # The six sorted properties of the Stainless header object reference
    # name IDs, not offsets into the string pool.
    headers = [b"X-Stainless-" + key for key in (
        b"Arch", b"Lang", b"OS", b"Package-Version", b"Runtime", b"Runtime-Version"
    )]
    shape = re.compile(rb"\x06\0\0\0\x01\0\0\0.{8}((?:...\x20.{8}){6})", re.DOTALL)
    header = None
    for match in shape.finditer(data, shapes, shapes + shape_size):
        ids = [key & 0xFFFFFF for key, in struct.iter_unpack("<I8x", match[1])]
        if max(ids) < name_size // 8 and [read_string(names + i * 8, 8) for i in ids] == headers:
            if header is not None:
                raise UnknownProfile("ambiguous AOT Stainless header object")
            header = match.start()
    if header is None:
        raise UnknownProfile("missing AOT Stainless header object")

    refused = markers.get(b"other_request_refused")
    typescript = markers.get(b"anthropic-sdk-typescript/")
    if refused is None or typescript is None:
        raise UnknownProfile("missing AOT SDK constants")
    platforms = (b"browser:", b"other:", b"x32", b"OpenBSD", b"MacOS", b"Other:", b"FreeBSD")
    if typescript == refused + 26 and tuple(literal(refused + j) for j in range(2, 9)) == platforms:
        # 2.1.346 stores the SDK version and platform labels together.
        index = refused + 1
    elif b"Anthropic/JS " in markers:
        # 2.1.347 deduplicates literals across modules. The arm64 code
        # immediately after the metadata binds the version to the header.
        code_size, = struct.unpack_from("<Q", data, start + 0x40)
        index = aot_sdk_index(data, start + size, code_size, shapes, shape_size, header)
    else:
        raise UnknownProfile("unrecognized AOT SDK constants")
    if index >= count:
        raise UnknownProfile("invalid AOT SDK literal index")
    seen["SDK"] = literal(index)
    if not re.fullmatch(VERSION, seen["SDK"]):
        raise UnknownProfile("invalid AOT SDK version")
    return seen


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
