package install

import "path/filepath"

// SupportedVersion 是支持矩阵的一行：一个 Whistle 版本及必须与它配对的 starting 版本。
//
// starting 决定了 Whistle 启动与 data 目录契约，二者不能各自漂移；版本组合不符时明确失败。
type SupportedVersion struct {
	// Version 是 Whistle 版本。
	Version string
	// StartingVersion 是该 Whistle 版本要求的 starting 版本。
	StartingVersion string
}

// supportedVersions 是唯一的支持矩阵，顺序即 Resolve 在私有目录中的查找顺序，也即 Install 的固定版本。
//
// 新增支持版本只改这里：不要在别处写死 Whistle 或 starting 版本号。矩阵首版只有 2.10.9 / 8.0.3
// （见 docs/adr/0016-implementation-revisions.md）。
var supportedVersions = []SupportedVersion{
	{Version: "2.10.9", StartingVersion: "8.0.3"},
}

// supportedVersion 按 Whistle 版本查支持矩阵。
func supportedVersion(version string) (SupportedVersion, bool) {
	for _, spec := range supportedVersions {
		if spec.Version == version {
			return spec, true
		}
	}
	return SupportedVersion{}, false
}

// managedRoot 返回 w2x 私有 Whistle 安装目录：<home>/.w2x/go-v1/runtime/whistle/<version>。
//
// 它只管理自己的目录，不碰用户已有的 w2、~/.WhistleAppData 或安装目录之外的其他数据。
// 目录里是一份完整的 npm 工程：<root>/package.json + package-lock.json + node_modules/whistle。
func managedRoot(home, version string) string {
	return filepath.Join(home, ".w2x", "go-v1", "runtime", "whistle", version)
}

// managedPackageDir 返回私有安装里 whistle 包自身的目录。
//
// 安装用 npm ci 完成，whistle 与全部传递依赖都在 <root>/node_modules 下；解析时必须校验这个包，
// 而不是只看安装根目录是否存在，否则半个 node_modules 也会被当成可用安装。
func managedPackageDir(home, version string) string {
	return filepath.Join(managedRoot(home, version), "node_modules", "whistle")
}
