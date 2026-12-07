#!/usr/bin/env python3
"""用已有 dist、本地 HTTP fixture 和临时 HOME 测试真实安装入口；不访问 GitHub。"""
import functools
import http.server
import os
from pathlib import Path
import platform
import shutil
import subprocess
import sys
import tempfile
import threading
import unittest

ROOT = Path(__file__).resolve().parents[2]
DIST = Path(sys.argv[1] if len(sys.argv) > 1 else ROOT / "dist").resolve()
VERSION = sys.argv[2] if len(sys.argv) > 2 else "0.0.0-test"
SYSTEM = platform.system()
MACHINE = platform.machine()
ARCH = {"aarch64": "arm64", "x86_64": "amd64"}.get(MACHINE, MACHINE)
ARCHIVE = f"w2x_{VERSION}_{SYSTEM.lower()}_{ARCH}.tar.gz"


class InstallerTest(unittest.TestCase):
    """每例独立 HTTP 根、HOME、下载临时目录和安装目录；退出后关闭并回收服务线程。"""

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="w2x-install-test-")
        self.addCleanup(self.temp.cleanup)
        self.work = Path(self.temp.name).resolve()
        release = self.work / "site" / f"v{VERSION}"
        release.mkdir(parents=True)
        for name in (ARCHIVE, "checksums.txt"):
            shutil.copyfile(DIST / name, release / name)
        self.release = release
        self.bin = self.work / "tools"
        self.bin.mkdir()
        # 只暴露白名单工具，能实际覆盖 curl/wget 与两个校验工具的选择和缺失分支。
        for name in ("curl", "wget", "sha256sum", "shasum", "awk", "grep", "sed", "tr", "mktemp", "rm", "mkdir", "tar", "gzip", "chmod", "cp", "mv"):
            found = shutil.which(name)
            if found:
                (self.bin / name).symlink_to(found)
        self.uname(SYSTEM, MACHINE)
        (self.work / "home").mkdir()
        (self.work / "tmp").mkdir()
        # 路径包含空格和单引号，同时检查 PATH 提示可直接在 sh 执行。
        self.install_dir = self.work / "install dir's bin"
        self.env = {"HOME": str(self.work / "home"), "TMPDIR": str(self.work / "tmp"), "PATH": str(self.bin),
                    "W2X_VERSION": VERSION, "W2X_INSTALL_DIR": str(self.install_dir),
                    "NO_PROXY": "127.0.0.1", "no_proxy": "127.0.0.1"}
        self.log = (self.work / "http.log").open("w")
        self.addCleanup(self.log.close)
        log = self.log

        class Handler(http.server.SimpleHTTPRequestHandler):
            def log_message(self, fmt, *args):
                print(fmt % args, file=log, flush=True)

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(Handler, directory=str(self.work / "site")))
        self.thread = threading.Thread(target=self.server.serve_forever)
        self.thread.start()
        self.addCleanup(self.stop_server)
        self.env["W2X_DOWNLOAD_BASE"] = f"http://127.0.0.1:{self.server.server_port}"

    def stop_server(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join()

    def uname(self, system, arch):
        path = self.bin / "uname"
        path.write_text(f'#!/bin/sh\ncase "$1" in -s) echo {system};; -m) echo {arch};; esac\n')
        path.chmod(0o755)

    def invoke(self, success=True):
        result = subprocess.run(["/bin/sh", str(ROOT / "install.sh")], env=self.env, text=True, capture_output=True, timeout=90)
        self.assertEqual(result.stdout, "", result.stdout)
        self.assertEqual(result.returncode == 0, success, result.stderr)
        self.assertEqual(list((self.work / "tmp").iterdir()), [], "download temp leaked")
        if self.install_dir.exists():
            self.assertEqual([p.name for p in self.install_dir.iterdir()], ["w2x"], "partial install leaked")
        return result

    def assert_installed(self, result):
        binary = self.install_dir / "w2x"
        self.assertEqual(binary.stat().st_mode & 0o777, 0o755)
        self.assertEqual(subprocess.check_output([str(binary), "--version"], text=True), VERSION + "\n")
        self.assertIn(f"Installed w2x {VERSION}", result.stderr)
        self.assertIn("w2x setup", result.stderr)
        self.assertIn("Node.js >= 22.20", result.stderr)
        export = next(line.removeprefix("Add to PATH: ") for line in result.stderr.splitlines() if line.startswith("Add to PATH: "))
        value = subprocess.check_output(["/bin/sh", "-c", export + '; printf "%s" "$PATH"'], env=self.env, text=True)
        self.assertEqual(value, str(self.install_dir) + ":" + str(self.bin))

    def test_truncated_script_has_no_side_effects(self):
        effects = self.work / "effects.log"
        self.env["W2X_TEST_EFFECT_LOG"] = str(effects)
        # 记录下载及本地暂存的尝试，避免 trap 清理后掩盖已经执行过的副作用。
        for name in ("curl", "wget", "mktemp", "mkdir", "cp", "mv", "chmod", "tar"):
            tool = self.bin / name
            if not tool.exists():
                continue
            real = str(tool.resolve())
            tool.unlink()
            tool.write_text('#!/bin/sh\n' + f'printf "%s\\n" {name} >> "$W2X_TEST_EFFECT_LOG"\n'
                            + f'exec "{real}" "$@"\n')
            tool.chmod(0o755)
        lines = (ROOT / "install.sh").read_text().splitlines(keepends=True)
        # 半份脚本和缺少最后调用行的脚本均从 stdin 交给 sh，模拟管道中断。
        for end in (len(lines) // 2, len(lines) - 1):
            with self.subTest(lines=end):
                result = subprocess.run(["/bin/sh"], input="".join(lines[:end]), env=self.env,
                                        text=True, capture_output=True, timeout=90)
                self.assertEqual(result.stdout, "")
                self.assertFalse(effects.exists(), "truncated script attempted download or file mutation")
                self.assertFalse(self.install_dir.exists())
                self.assertEqual(list((self.work / "tmp").iterdir()), [])
                self.assertEqual(list((self.work / "home").iterdir()), [])
                self.assertEqual((self.work / "http.log").read_text(), "", "truncated script made HTTP requests")

    def test_version_without_v(self):
        self.assert_installed(self.invoke())

    def test_version_with_v_and_atomic_replace(self):
        self.env["W2X_VERSION"] = "v" + VERSION
        self.install_dir.mkdir()
        (self.install_dir / "w2x").write_text("old binary")
        self.assert_installed(self.invoke())

    def test_checksum_mismatch_leaves_no_install(self):
        (self.release / ARCHIVE).write_bytes(b"corrupt archive")
        self.assertIn("checksum mismatch", self.invoke(False).stderr)
        self.assertFalse(self.install_dir.exists())

    def test_checksum_failure_preserves_old_binary(self):
        self.install_dir.mkdir()
        (self.install_dir / "w2x").write_text("old binary")
        (self.release / "checksums.txt").write_text(f'{"0" * 64}  {ARCHIVE}\n')
        self.invoke(False)
        self.assertEqual((self.install_dir / "w2x").read_text(), "old binary")

    def test_missing_or_duplicate_checksum(self):
        for content in ("", (f'{"0" * 64}  {ARCHIVE}\n') * 2):
            (self.release / "checksums.txt").write_text(content)
            self.assertIn("missing or duplicate", self.invoke(False).stderr)
            self.assertFalse(self.install_dir.exists())

    def test_unknown_platform_and_architecture(self):
        for system, arch in (("FreeBSD", MACHINE), (SYSTEM, "riscv64")):
            self.uname(system, arch)
            self.assertIn("unsupported", self.invoke(False).stderr)
            self.assertFalse(self.install_dir.exists())

    def test_invalid_version(self):
        for version in ("", "../bad", "0.1.0\nbad", "vv0.1.0"):
            self.env["W2X_VERSION"] = version
            self.assertIn("invalid W2X_VERSION", self.invoke(False).stderr)

    def test_no_checksum_tool(self):
        for name in ("sha256sum", "shasum"):
            (self.bin / name).unlink(missing_ok=True)
        self.assertIn("verification cannot be skipped", self.invoke(False).stderr)
        self.assertFalse(self.install_dir.exists())

    def test_no_downloader(self):
        for name in ("curl", "wget"):
            (self.bin / name).unlink(missing_ok=True)
        self.assertIn("curl or wget is required", self.invoke(False).stderr)

    def test_wget_fallback(self):
        if not (self.bin / "wget").exists():
            self.skipTest("wget not installed")
        (self.bin / "curl").unlink(missing_ok=True)
        self.assert_installed(self.invoke())

    def test_shasum_fallback(self):
        if not (self.bin / "shasum").exists():
            self.skipTest("shasum not installed")
        (self.bin / "sha256sum").unlink(missing_ok=True)
        self.assert_installed(self.invoke())

    def test_latest_redirect_resolution(self):
        # 只替换外部 latest 请求的重定向结果；压缩包仍由真实下载器从本地 HTTP 下载。
        del self.env["W2X_VERSION"]
        for downloader in ("curl", "wget"):
            with self.subTest(downloader=downloader):
                tool = self.bin / downloader
                if not tool.exists():
                    continue
                real = str(tool.resolve())
                tool.unlink()
                output = (f"https://github.com/mengli-xi/w2x/releases/tag/v{VERSION}" if downloader == "curl"
                          else f"  Location: https://github.com/mengli-xi/w2x/releases/tag/v{VERSION} [following]")
                redirect = "" if downloader == "curl" else " >&2"
                tool.write_text('#!/bin/sh\nfor arg in "$@"; do\n'
                                '  if [ "$arg" = https://github.com/mengli-xi/w2x/releases/latest ]; then\n'
                                f"    printf '%s\\n' '{output}'{redirect}; exit 0\n"
                                '  fi\ndone\n' + f'exec "{real}" "$@"\n')
                tool.chmod(0o755)
                if downloader == "wget":
                    (self.bin / "curl").unlink(missing_ok=True)
                self.assert_installed(self.invoke())

    def test_download_failure(self):
        (self.release / ARCHIVE).unlink()
        self.invoke(False)
        self.assertFalse(self.install_dir.exists())


if __name__ == "__main__":
    unittest.main(argv=[sys.argv[0]], verbosity=2)
