#!/usr/bin/env python3
"""用临时 Go overlay 计数真实 attachment 生命周期命令的写入与同步，不修改源码/GOROOT。

需预装 Go/Node/Whistle；W2X_TEST_NODE、W2X_TEST_WHISTLE_CLI 指向已有安装。
只运行内部隔离 HOME/WHISTLE_PATH/workspace 的集成用例，不下载依赖或操作用户实例。
"""

import collections
import json
import os
from pathlib import Path
import subprocess
import tempfile


def replace_once(source, old, new):
    """插桩点变化就失败，不能静默漏计。"""
    if source.count(old) != 1:
        raise RuntimeError(f"插桩点已变化：{old}")
    return source.replace(old, new, 1)


def main():
    root = Path(__file__).resolve().parents[2]
    env = dict(os.environ, TMPDIR="/tmp", GOPROXY="off", GOFLAGS="")
    goroot = Path(subprocess.check_output(["go", "env", "GOROOT"], env=env, text=True).strip())
    with tempfile.TemporaryDirectory(prefix="wio-", dir="/tmp") as directory:
        replacements = {}

        def overlay(path, source):
            target = Path(directory) / f"{len(replacements)}.go"
            target.write_text(source)
            replacements[str(path)] = str(target)

        path = goroot / "src/os/file.go"
        source = replace_once(path.read_text(),
            "func (f *File) Write(b []byte) (n int, err error) {",
            'func (f *File) Write(b []byte) (n int, err error) {\nprintln("W2X_IO W")')
        source = replace_once(source, "func Rename(oldpath, newpath string) error {",
            'func Rename(oldpath, newpath string) error {\nprintln("W2X_IO R")')
        overlay(path, source)
        path = goroot / "src/os/file_posix.go"
        source = replace_once(path.read_text(), "func (f *File) Sync() error {", '''func (f *File) Sync() error {
if info, err := f.Stat(); err == nil && info.IsDir() { println("W2X_IO D") } else { println("W2X_IO F") }''')
        overlay(path, source)
        # 排他 rename 不经过 os.Rename；两种平台都要单独计数，不能漏掉新增提交点。
        for platform, call in [("darwin", "unix.RenamexNp"), ("linux", "unix.Renameat2")]:
            path = root / f"internal/storage/rename_{platform}.go"
            if path.exists():
                source = replace_once(path.read_text(), f"err := {call}",
                    f'println("W2X_IO R")\nerr := {call}')
                overlay(path, source)
        path = root / "internal/commands/session/integration_test.go"
        signature = "func runCLIWith(ctx context.Context, deps Deps, args ...string) (int, string, string) {"
        source = replace_once(path.read_text(), signature,
            signature + '\nprintln("W2X_BEGIN", strings.Join(args," ")); defer println("W2X_END")')
        overlay(path, source)
        config = Path(directory) / "overlay.json"
        config.write_text(json.dumps({"Replace": replacements}))
        result = subprocess.run(["go", "test", "-overlay", str(config), "-tags", "integration",
            "-p", "1", "-count=1", "-v", "./internal/commands/session",
            "-run", "^TestIntegrationWorkspaceAttachmentLifecycle$"],
            cwd=root, env=env, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        counts = None
        command = None
        samples = []
        for line in result.stdout.splitlines():
            if line.startswith("W2X_BEGIN "):
                command = line.removeprefix("W2X_BEGIN ")
                counts = collections.Counter()
            elif line == "W2X_END":
                if command and (command.startswith("session new ") or
                        command.startswith("session kill ") and "--force" not in command):
                    samples.append({"command": " ".join(command.split()[:2]),
                        "dataWrites": counts["W"], "fileSyncs": counts["F"],
                        "renames": counts["R"], "directorySyncs": counts["D"]})
                counts = None
            elif line.startswith("W2X_IO ") and counts is not None:
                counts[line.split()[1]] += 1
            elif line.startswith(("--- ", "PASS", "FAIL", "ok\t")):
                print(line)
        if result.returncode or len(samples) != 2:
            raise SystemExit("集成失败或跳过，不能交付计数；请单独运行该集成用例查看诊断")
        print(json.dumps(samples, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
