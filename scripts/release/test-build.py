#!/usr/bin/env python3
"""检查已构建的发布包，并经实际入口验证非法版本与输出目录保护。不下载依赖。"""
import hashlib
import os
from pathlib import Path
import platform
import subprocess
import sys
import tarfile
import tempfile

ROOT = Path(__file__).resolve().parents[2]
DIST = Path(sys.argv[1] if len(sys.argv) > 1 else ROOT / "dist").resolve()
VERSION = sys.argv[2] if len(sys.argv) > 2 else "0.0.0-test"


def run(*args, **kwargs):
    return subprocess.run(args, check=True, text=True, capture_output=True, **kwargs)


with tempfile.TemporaryDirectory(prefix="w2x-release-test-") as tmp:
    work = Path(tmp)
    env = {**os.environ, "DIST_DIR": str(work / "output")}
    for invalid in ("", "v0.1.0", "0.1", "01.1.0", "../0.1.0", "0.1.0\nbad"):
        result = subprocess.run(["sh", str(ROOT / "scripts/release/build.sh"), invalid], env=env, capture_output=True)
        assert result.returncode == 2, (invalid, result.returncode)
    assert not (work / "output").exists(), "invalid version created output"
    output = work / "output"
    output.mkdir()
    (output / "keep").write_text("unrelated")
    (output / "w2x_old.tar.gz").write_text("old")
    result = subprocess.run(["sh", str(ROOT / "scripts/release/build.sh"), VERSION], env=env, capture_output=True)
    assert result.returncode != 0
    assert (output / "keep").read_text() == "unrelated"
    assert (output / "w2x_old.tar.gz").read_text() == "old", "cleanup began before directory validation"

    lines = (DIST / "checksums.txt").read_text().splitlines()
    hashes = dict(line.split("  ", 1)[::-1] for line in lines)
    expected_names = {f"w2x_{VERSION}_{system}_{arch}.tar.gz" for system in ("darwin", "linux") for arch in ("arm64", "amd64")}
    assert len(lines) == 4 and set(hashes) == expected_names
    native_os = platform.system().lower()
    native_arch = {"aarch64": "arm64", "x86_64": "amd64"}.get(platform.machine(), platform.machine())
    for name in sorted(expected_names):
        archive = DIST / name
        assert hashlib.sha256(archive.read_bytes()).hexdigest() == hashes[name], name
        with tarfile.open(archive) as tar:
            members = tar.getmembers()
            assert [m.name for m in members] == ["w2x", "LICENSE", "README.md"], name
            assert all(m.isfile() and m.uid == m.gid == 0 and m.uname == m.gname == "" for m in members), name
            assert tar.extractfile("LICENSE").read() == (ROOT / "LICENSE").read_bytes()
            assert tar.extractfile("README.md").read() == (ROOT / "README.md").read_bytes()
            binary = work / "w2x"
            binary.write_bytes(tar.extractfile("w2x").read())
        binary.chmod(0o755)
        run("sh", str(ROOT / "scripts/verify-flavor.sh"), str(binary), "distribution")
        metadata = run(os.environ.get("GO", "go"), "version", "-m", str(binary)).stdout
        assert "-trimpath=true" in metadata and "CGO_ENABLED=0" in metadata, metadata
        assert "/Users/" not in run("strings", str(binary)).stdout, name
        # trimpath 下 build info 不记录 ldflags，直接查调试段名：Mach-O 的 __DWARF，ELF 的 .debug_*/.zdebug_*。
        content = binary.read_bytes()
        assert not any(marker in content for marker in (b"__DWARF", b".debug_info", b".zdebug_info")), name
        if name == f"w2x_{VERSION}_{native_os}_{native_arch}.tar.gz":
            assert run(str(binary), "--version").stdout == VERSION + "\n"
print("PASS: four archives, ownership, checksums, flavor, trimpath, stripped debug info, native version and failure boundaries")
