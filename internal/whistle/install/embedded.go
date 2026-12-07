package install

import _ "embed"

// runtimePackageJSON 与 runtimePackageLock 是安装 w2x 私有 Whistle 运行时的 npm 工程。
//
// 两者一起内嵌，安装时原样写入临时目录再跑 npm ci：Whistle 版本固定为 2.10.9，starting 通过 overrides
// 固定为 8.0.3，其余传递依赖全部由 lockfile 钉死，升级时只改这两个文件。
//
//go:embed data/package.json
var runtimePackageJSON []byte

//go:embed data/package-lock.json
var runtimePackageLock []byte
