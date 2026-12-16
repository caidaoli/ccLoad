"""Behavioral tests for the local-only release profile updater CLI."""

import os
from pathlib import Path
import stat
import struct
import subprocess
import sys
import tempfile
import unittest


HELPER = Path(__file__).with_name("claude_profile.py")
BASELINE = b'''package app
const (
    anthropicCLIVersion = "2.1.313"
    anthropicStainlessPackageVersion = "0.127.0"
    anthropicStainlessRuntimeVersion = "v26.11.0"
    platformOS = "Windows"
    platformArch = "x64"
)
// Preserve all unrelated bytes.\n'''


def native_fixture(cli="2.1.314", sdk="0.128.0", node="26.12.1"):
    return b"\xcf\xfa\xed\xfe" + b"\0" * 60 + (
        'PACKAGE_URL:"@anthropic-ai/claude-code",'
        'README_URL:"https://code.claude.com/docs/en/overview",'
        f'VERSION:"{cli}"\0'
        f'var sdkVersion="{sdk}";function headers(){{return {{'
        '"X-Stainless-Lang":"js","X-Stainless-Package-Version":sdkVersion,'
        '"X-Stainless-OS":getOS(),"X-Stainless-Arch":getArch(),'
        '"X-Stainless-Runtime":"node",'
        '"X-Stainless-Runtime-Version":globalThis.process.version??"unknown"}}\0'
        f'nodejsVersion\0{node}\0wordSize\0'
        f'bun/1.3.0 npm/? node/v{node} darwin arm64\0'
        f'headersUrl\0https://nodejs.org/download/release/v{node}/node-v{node}-headers.tar.gz\0'
    ).encode()


def aot_fixture(sdk=b"0.128.0", extra_literals=(), *, split=False, code=None):
    """Minimal arm64 Bun image with independent string, literal, name and shape tables."""
    header = bytearray(0x240)
    header[:8] = b"BUNAOT01"
    strings = bytearray(b"unreferenced 1.2.3")

    def descriptor(value, bits):
        ref = (len(strings) << bits) | len(value)
        strings.extend(value)
        return struct.pack("<I", ref)

    if split:
        values = [
            b"2.1.347 (Claude Code)", b"0.111.0", sdk, b"env-login", b"Anthropic/JS ",
            b"browser:", b"other:", b"OpenBSD", b"Other:", b"FreeBSD", b"x32",
            b"claude-cli/2.1.347 (external, ", b"other_request_refused", *([b"config"] * 16),
            b"anthropic-sdk-typescript/", b"node_version:26.12.1", b"9.9.9",
        ]
        if code is None:
            code = sdk_code()
    else:
        values = [
            b"2.1.346 (Claude Code)", b"claude-cli/2.1.346 (external, ", b"node_version:26.12.1",
            b"0.111.0", b"other_request_refused", sdk, b"browser:", b"other:", b"x32",
            b"OpenBSD", b"MacOS", b"Other:", b"FreeBSD", *([b"config"] * 17),
            b"anthropic-sdk-typescript/",
        ]
    values.extend(extra_literals)
    refs = [descriptor(value, 7) for value in reversed(values)]
    literals = b"".join(reversed(refs))
    keys = (b"Arch", b"Lang", b"OS", b"Package-Version", b"Runtime", b"Runtime-Version")
    names = b"".join(descriptor(b"X-Stainless-" + key, 8) + bytes(4) for key in reversed(keys))
    shape = struct.pack("<II8x", 6, 1) + b"".join(
        struct.pack("<I8x", 0x20000000 | index) for index in reversed(range(6))
    )
    if split:
        # Allocation 2 refers to class 1, whose template precedes the six keys.
        table = bytearray(0xC0)
        table[:4] = b"CYPD"
        struct.pack_into("<II", table, 0x54, 0x80, 2)
        struct.pack_into("<II", table, 0x6C, 0x90, 3)
        struct.pack_into("<I", table, 0x84, 0xB0)
        table[0x90 + 2 * 6] = 1
        table.extend(shape)
        struct.pack_into("<I", table, 0xC0 + 16 + 3 * 12 + 8, 0x18)
        shape = table
    struct.pack_into("<I", header, 0x23C, len(values))
    for field, table in ((0xD8, strings), (0xE8, literals), (0xF8, names), (0x120, shape)):
        struct.pack_into("<II", header, field, len(header), len(table))
        header.extend(table)
    struct.pack_into("<Q", header, 0x28, len(header))
    if code:
        struct.pack_into("<Q", header, 0x40, len(code))
        header.extend(code)
    return (b"\xcf\xfa\xed\xfe\x0c\x00\x00\x01" + bytes(56)
            + b"nodejsVersion\x0026.12.1\x00wordSize\x00"
            + b"headersUrl\x00https://nodejs.org/download/release/v26.12.1/node-v26.12.1-headers.tar.gz\x00"
            + header)


def sdk_code(version=2, slot=0x80, allocation=2):
    """Arm64 fixture with a literal initializer and a Stainless header constructor."""
    words = [
        0x91418351, 0xB8607A30, 0x34000070, 0x8B100F20,  # string lookup
        0xF951DF4B, 0xB8A9596C, 0x8B0C016B, 0xF85F016C,  # object allocation
        0xD2800000 | version << 5, 0xF2A00000, 0x97FFFFF6,  # load literal into x0
        0xD1400F51, 0xF9004220,  # str x0, [x17, #0x80]
        0xD1400F40, 0xF9400000 | (slot // 8) << 10,  # read global into x0
        0xD2800009 | allocation << 5, 0xF2A00009, 0xAA0003E1, 0x97FFFFF2,
        0xD2800062, 0xF2A00002, 0x94000004, 0xD343FC42,
        0xB8010002, 0xF8018001,  # store Lang and Package-Version
        0x91418351, 0xB8627A30, 0x34000070, 0x8B100F22,  # Lang lookup via x2
    ]
    return struct.pack(f"<{len(words)}I", *words)


class ClaudeProfileCLITest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.source = self.root / "internal/app/anthropic_wire.go"
        self.source.parent.mkdir(parents=True)
        self.source.write_bytes(BASELINE)
        self.source.chmod(0o640)
        self.binary = self.root / "native-claude"
        self.binary.write_bytes(native_fixture())
        self.binary.chmod(0o755)

    def run_cli(self, *args, explicit=True, env=None):
        command = [sys.executable, str(HELPER), "--repo-root", str(self.root)]
        if explicit:
            command.extend(["--claude", str(self.binary)])
        return subprocess.run(command + list(args), capture_output=True, text=True, env=env, timeout=15)

    def assert_kept(self, result, code=0):
        self.assertEqual(result.returncode, code, result.stdout + result.stderr)
        self.assertEqual(self.source.read_bytes(), BASELINE)
        self.assertEqual(list(self.source.parent.glob(".claude-profile-*")), [])

    def test_default_and_check_are_read_only(self):
        for args in ((), ("--check",)):
            with self.subTest(args=args):
                before = self.source.stat().st_mtime_ns
                result = self.run_cli(*args)
                self.assert_kept(result)
                self.assertIn("2.1.313 -> 2.1.314", result.stdout)
                self.assertIn("Check only", result.stdout)
                self.assertEqual(self.source.stat().st_mtime_ns, before)

    def test_apply_updates_exact_complete_tuple_preserving_platform_and_permissions(self):
        result = self.run_cli("--apply")
        self.assertEqual(result.returncode, 0, result.stderr)
        expected = BASELINE.replace(b'"2.1.313"', b'"2.1.314"').replace(
            b'"0.127.0"', b'"0.128.0"'
        ).replace(b'"v26.11.0"', b'"v26.12.1"')
        self.assertEqual(self.source.read_bytes(), expected)
        self.assertEqual(stat.S_IMODE(self.source.stat().st_mode), 0o640)
        self.assertEqual(list(self.source.parent.glob(".claude-profile-*")), [])

    def test_equal_older_and_other_major_do_not_write(self):
        for version in ("2.1.313", "2.1.9", "1.99.999", "3.0.0"):
            with self.subTest(version=version):
                self.binary.write_bytes(native_fixture(cli=version))
                self.assert_kept(self.run_cli("--apply"))

    def test_aot_check_and_apply_use_indexed_sdk_version(self):
        self.binary.write_bytes(aot_fixture(sdk=b"0.129.1"))
        result = self.run_cli("--check")
        self.assert_kept(result)
        self.assertIn("Extracted: CLI 2.1.346, SDK 0.129.1, Node v26.12.1", result.stdout)
        result = self.run_cli("--apply")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.source.read_bytes(), BASELINE.replace(
            b"2.1.313", b"2.1.346").replace(b"0.127.0", b"0.129.1").replace(b"v26.11.0", b"v26.12.1"))

    def test_aot_incomplete_or_ambiguous_images_keep_entire_baseline(self):
        complete = aot_fixture()
        start = complete.index(b"BUNAOT01")
        bad_section = bytearray(complete)
        struct.pack_into("<I", bad_section, start + 0xE8, 0xFFFFFFFF)
        bad_literal = bytearray(complete)
        literal_offset, = struct.unpack_from("<I", complete, start + 0xE8)
        struct.pack_into("<I", bad_literal, start + literal_offset, 0xFFFFFFFF)
        variants = {
            "short header": complete[:start + 32],
            "truncated": complete[:-1],
            "bad section": bad_section,
            "bad literal": bad_literal,
            "mixed": complete + native_fixture(),
            "mixed SDK": complete + native_fixture(sdk="0.999.0").split(b"var sdkVersion", 1)[1],
            "mixed node": complete + b"bun/1.3.0 npm/? node/v23.1.1 darwin arm64\x00",
            "multiple images": complete + complete,
            "CLI mismatch": complete.replace(b"claude-cli/2.1.346", b"claude-cli/2.1.344"),
            "conflicting banner": aot_fixture(extra_literals=[b"2.1.347 (Claude Code)"]),
            "node mismatch": complete.replace(b"node_version:26.12.1", b"node_version:26.12.2"),
            "missing SDK": aot_fixture(sdk=b"unknown"),
            "second SDK": aot_fixture(extra_literals=[b"other_request_refused", b"0.130.0"]),
            "wrong platform sequence": complete.replace(b"OpenBSD", b"changed"),
            "missing SDK identity": complete.replace(b"anthropic-sdk-typescript/", b"x" * 25),
            "missing header": complete.replace(b"X-Stainless-Package-Version", b"X-Stainless-Unknown-Version"),
            "unreferenced header names": complete[:-72] + bytes(72),
        }
        for name, data in variants.items():
            with self.subTest(name=name):
                self.binary.write_bytes(data)
                result = self.run_cli("--apply")
                self.assert_kept(result)
                self.assertIn("WARNING", result.stderr)
                self.assertNotIn("Traceback", result.stderr)

    def test_ordered_aot_can_also_contain_the_js_prefix(self):
        self.binary.write_bytes(aot_fixture(extra_literals=[b"Anthropic/JS "]))
        result = self.run_cli("--check")
        self.assert_kept(result)
        self.assertIn("Extracted: CLI 2.1.346, SDK 0.128.0, Node v26.12.1", result.stdout)

    def test_split_aot_uses_the_version_assigned_to_the_stainless_header(self):
        for index, expected in [(2, "0.139.2"), (1, "0.111.0")]:
            with self.subTest(index=index):
                self.binary.write_bytes(aot_fixture(b"0.139.2", split=True, code=sdk_code(index)))
                result = self.run_cli("--check")
                self.assert_kept(result)
                self.assertIn(f"Extracted: CLI 2.1.347, SDK {expected}, Node v26.12.1", result.stdout)
        result = self.run_cli("--apply")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.source.read_bytes(), BASELINE.replace(
            b"2.1.313", b"2.1.347").replace(b"0.127.0", b"0.111.0").replace(b"v26.11.0", b"v26.12.1"))

    def test_split_aot_unproven_sdk_keeps_entire_baseline(self):
        complete = aot_fixture(split=True)

        def change_word(old, new):
            return complete.replace(struct.pack("<I", old), struct.pack("<I", new))

        variants = {
            "missing code": aot_fixture(split=True, code=b""),
            "truncated code": complete[:-1],
            "unrelated code outside section": aot_fixture(split=True, code=b"") + sdk_code(),
            "different globals": aot_fixture(split=True, code=sdk_code(slot=0x88)),
            "wrong class": aot_fixture(split=True, code=sdk_code(allocation=1)),
            "invalid shape": aot_fixture(split=True, code=sdk_code(allocation=3)),
            "truncated classes": complete.replace(struct.pack("<II", 0x80, 2), struct.pack("<II", 0x80, 999)),
            "wrong field": change_word(0xF8018001, 0xF8020001),
            "second store x0": aot_fixture(
                split=True, code=sdk_code() + struct.pack("<II", 0xD1400F51, 0xF9004220)),
            "second store x1": aot_fixture(
                split=True, code=sdk_code() + struct.pack("<II", 0xD1400F51, 0xF9004221)),
            "invalid branch": change_word(0x97FFFFF6, 0x97FFFF00),
            "invalid Lang branch": change_word(0x94000004, 0x97FFFF00),
            "wrong Lang loader": change_word(0xB8627A30, 0xB8607A30),
            "not a version": aot_fixture(split=True, code=sdk_code(version=3)),
            "invalid index": aot_fixture(split=True, code=sdk_code(version=65535)),
            "missing prefix": complete.replace(b"Anthropic/JS ", b"x" * 13),
            "ambiguous prefix": aot_fixture(split=True, extra_literals=[b"Anthropic/JS "]),
            "wrong loader": change_word(0xB8607A30, 0),
            "missing header": complete.replace(b"X-Stainless-Package-Version", b"X-Stainless-Unknown-Version"),
        }
        for name, data in variants.items():
            with self.subTest(name=name):
                self.binary.write_bytes(data)
                result = self.run_cli("--apply")
                self.assert_kept(result)
                self.assertIn("WARNING", result.stderr)
                self.assertNotIn("Traceback", result.stderr)

    def test_semantic_version_order(self):
        self.binary.write_bytes(native_fixture(cli="2.1.1000"))
        result = self.run_cli("--apply")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(b'"2.1.1000"', self.source.read_bytes())

    def test_resolves_symlink_and_discovers_path_without_running_tools(self):
        marker = self.root / "executed"
        # Trap commands catch accidental attempts to execute, install or download.
        for name in ("curl", "wget", "npm", "node", "brew", "claude"):
            tool = self.root / name
            tool.write_text(f'#!/bin/sh\nprintf invoked > "{marker}"\nexit 99\n')
            tool.chmod(0o755)
        (self.root / "claude").unlink()
        (self.root / "claude").symlink_to(self.binary)
        result = self.run_cli("--apply", explicit=False, env={**os.environ, "PATH": str(self.root)})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(str(self.binary), result.stdout)
        self.assertFalse(marker.exists())
        self.assertIn(b'"2.1.314"', self.source.read_bytes())

    def test_missing_autodiscovery_warns(self):
        result = self.run_cli("--apply", explicit=False, env={**os.environ, "PATH": str(self.root)})
        self.assert_kept(result)
        self.assertIn("WARNING", result.stderr)

    def test_unknown_incomplete_and_conflicting_profiles_warn_and_keep_baseline(self):
        complete = native_fixture()
        variants = {
            "unknown": complete[:64] + b"different layout",
            "incomplete": complete.split(b"headersUrl")[0],
            "CLI conflict": complete + native_fixture(cli="2.1.315"),
            "SDK conflict": complete + native_fixture(sdk="0.129.0"),
            "runtime mismatch": complete.replace(b"nodejsVersion\00026.12.1", b"nodejsVersion\00026.12.2"),
            "URL mismatch": complete.replace(b"node-v26.12.1-headers", b"node-v26.12.2-headers"),
            "runtime expression": complete.replace(b'globalThis.process.version??"unknown"', b'"v26.12.1"'),
            "SDK literal": complete.replace(b'Version":sdkVersion', b'Version":"0.128.0"'),
            "SDK reassign": complete.replace(b"function headers", b'sdkVersion="0.129.0";function headers'),
            "SDK ambiguous": complete.replace(b"function headers", b'var sdkVersion="0.128.0";function headers'),
            "SDK missing": complete.replace(b'var sdkVersion="0.128.0";', b""),
            "SDK NUL boundary": complete.replace(b"function headers", b"\0function headers"),
            "SDK wrong identifier": complete.replace(b"var sdkVersion=", b"var othersdkVersion="),
        }
        for name, data in variants.items():
            with self.subTest(name=name):
                self.binary.write_bytes(data)
                result = self.run_cli("--apply")
                self.assert_kept(result)
                self.assertIn("WARNING", result.stderr)

    def test_invalid_local_sources_warn_without_execution_or_changes(self):
        marker = self.root / "executed"
        self.binary.write_text(f'#!/bin/sh\nprintf invoked > "{marker}"\n')
        result = self.run_cli("--apply")
        self.assert_kept(result)
        self.assertIn("WARNING", result.stderr)
        self.assertIn("native executable", result.stderr)
        self.assertFalse(marker.exists())
        self.binary.unlink()
        self.assert_kept(self.run_cli("--apply"))
        self.binary.touch()
        self.binary.chmod(0o755)
        self.assert_kept(self.run_cli("--apply"))
        self.binary.unlink()
        self.binary.mkdir()
        self.assert_kept(self.run_cli("--apply"))

    def test_nonexecutable_local_source_warns(self):
        self.binary.chmod(0o644)
        self.assert_kept(self.run_cli("--apply"))

    def test_broken_and_looping_local_symlinks_warn(self):
        for target in (self.root / "missing-claude", self.binary):
            with self.subTest(target=target):
                self.binary.unlink()
                self.binary.symlink_to(target)
                result = self.run_cli("--apply")
                self.assert_kept(result)
                self.assertIn("WARNING", result.stderr)
                self.assertNotIn("Traceback", result.stderr)

    @unittest.skipUnless(hasattr(os, "mkfifo"), "requires POSIX special files")
    def test_special_file_warns_without_blocking(self):
        self.binary.unlink()
        os.mkfifo(self.binary, 0o755)
        self.assert_kept(self.run_cli("--apply"))

    @unittest.skipIf(hasattr(os, "geteuid") and os.geteuid() == 0, "root bypasses directory permissions")
    def test_unwritable_destination_keeps_complete_baseline(self):
        self.source.parent.chmod(0o500)
        try:
            self.assert_kept(self.run_cli("--apply"), code=1)
        finally:
            self.source.parent.chmod(0o700)

    def test_invalid_baseline_fails_before_any_update(self):
        for invalid in (
            BASELINE.replace(b"anthropicCLIVersion", b"missingVersion"),
            BASELINE.replace(b'"2.1.313"', b'"unknown"'),
            BASELINE + b'\nanthropicCLIVersion = "2.1.313"\n',
        ):
            with self.subTest(invalid=invalid):
                self.source.write_bytes(invalid)
                result = self.run_cli("--apply")
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertEqual(self.source.read_bytes(), invalid)
                self.assertEqual(list(self.source.parent.glob(".claude-profile-*")), [])


if __name__ == "__main__":
    unittest.main()
