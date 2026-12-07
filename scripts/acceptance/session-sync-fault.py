#!/usr/bin/env python3
"""用 /tmp Go overlay 注入持久化边界故障；不向生产代码添加测试开关。

fixture 与普通测试共用真实仓库/用例、内存进程和锁。panic 模拟命令丢失内存，
随后重建仓库/用例并续接；这不是文件系统掉电模拟。
"""
import json
import os
from pathlib import Path
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[2]

def main():
    env = dict(os.environ, GOPROXY="off", GOFLAGS="", TMPDIR="/tmp")
    with tempfile.TemporaryDirectory(prefix="wsf-", dir="/tmp") as tmp:
        replacements = {}
        def overlay(path, text):
            target = Path(tmp) / (str(len(replacements)) + ".go")
            target.write_text(text)
            replacements[str(path)] = str(target)
        path = ROOT / "internal/storage/safefs.go"
        text = path.read_text()
        if os.environ.get("W2X_SYNC_BASELINE"):
            for name in ["internal/session/kill/kill.go", "internal/session/lifecycle/stop.go"]:
                original = subprocess.check_output(["git", "show", "733a070:" + name], cwd=ROOT, text=True)
                overlay(ROOT / name, original)
        text += '\n// SyncFault 仅存在于临时 overlay。\nvar SyncFault func(string, string)\nvar SyncFaultError func(string) error\nfunc syncFault(kind, path string) { if SyncFault != nil { SyncFault(kind, path) } }\n'
        text = text.replace('func SyncDirectory(directory string) error {', 'func SyncDirectory(directory string) error {\nsyncFault("before-directory", directory)\nif SyncFaultError != nil { if err := SyncFaultError(directory); err != nil { return err } }\ndefer syncFault("directory", directory)')
        # 原子 writer 不变；枚举正文屏障、提交与目录屏障之间的每个窗口。
        for call in ["handle.Sync()", "syncFile(handle)"]:
            text = text.replace('if err := ' + call + '; err != nil {', 'syncFault("before-file", target)\nif err := ' + call + '; err != nil {')
        text = text.replace('if err := handle.Close(); err != nil {', 'syncFault("file", target)\nif err := handle.Close(); err != nil {')
        text = text.replace('if err := rename(temporary, target); err != nil {', 'syncFault("before-rename", target)\nif err := rename(temporary, target); err != nil {')
        text = text.replace('renamed = true', 'renamed = true\nsyncFault("rename", target)')
        text = text.replace('os.Remove(', 'SyncFaultRemove(')
        text += '\nfunc SyncFaultRemove(path string) error { syncFault("before-remove", path); err := os.Remove(path); if err == nil { syncFault("remove", path) }; return err }\n'
        overlay(path, text)
        path = ROOT / "internal/storage/lock/sync_unix.go"
        text = path.read_text().replace('func syncLockFile(file *os.File) error {', 'func syncLockFile(file *os.File) error {\nif LockSyncFault != nil { if err := LockSyncFault(file); err != nil { return err } }')
        text += '\nvar LockSyncFault func(*os.File) error\n'
        overlay(path, text)
        for name in ["internal/session/repository.go", "internal/session/kill/delete.go", "internal/config/store/remove.go"]:
            path = ROOT / name
            overlay(path, path.read_text().replace('os.Remove(', 'storage.SyncFaultRemove('))
        path = ROOT / "internal/whistle/proc/artifacts.go"
        text = path.read_text()
        start = text.index('func WriteConfig(')
        end = text.index('// ReadStartingMetadata', start)
        body = text[start:end]
        body = body.replace('if err := file.Close(); err != nil {', 'if storage.SyncFault != nil { storage.SyncFault("config-written", p.ConfigPath) }\nif err := file.Close(); err != nil {')
        body = body.replace('removeOnFailure = false', 'removeOnFailure = false\nif storage.SyncFault != nil { storage.SyncFault("config-closed", p.ConfigPath) }')
        overlay(path, (text[:start] + body + text[end:]).replace("os.Remove(", "storage.SyncFaultRemove("))
        for fixture in sorted((ROOT / "scripts/acceptance/syncfault").glob("*.go.txt")):
            package = fixture.name.removesuffix(".go.txt")
            destination = ROOT / ("internal/" + package.replace("__", "/")) / "sync_fault_overlay_test.go"
            overlay(destination, fixture.read_text())
        config = Path(tmp) / "overlay.json"
        config.write_text(json.dumps({"Replace": replacements}))
        args = ["go", "test", "-overlay", str(config), "-p", "1", "-count=1", "-v", "-run", os.environ.get("W2X_SYNC_RUN", "SyncFault"), "./internal/session/...", "./internal/config/store", "./internal/whistle/proc", "./internal/storage/lock"]
        raise SystemExit(subprocess.run(args, cwd=ROOT, env=env).returncode)

if __name__ == "__main__":
    main()
