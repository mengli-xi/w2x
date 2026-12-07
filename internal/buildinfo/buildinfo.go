// Package buildinfo 提供构建期确定的版本和 flavor，运行期不能修改。
package buildinfo

// Version 由构建脚本通过 -ldflags "-X w2x/internal/buildinfo.Version=..." 注入。
var Version = "0.0.0-dev"

// Flavor 区分两种产物。personal 额外编入本地 feedback 和正则专项统计。
//
// 取值只由 build tag 决定（见 flavor_*.go），不读环境变量、cwd 或用户名：
// 分发产物不能在运行期被切换成个人版。
type FlavorName string

const (
	FlavorDistribution FlavorName = "distribution"
	FlavorPersonal     FlavorName = "personal"
)

// DisplayVersion 返回 `--version` 打印的版本串。
//
// distribution 只打印版本号；personal 追加 ` (personal)`
// 后缀，让用户和 skill 的前置检查能分辨手上的产物。后缀同样是编译期常量（见 flavor_*.go），
// 分发产物不可能在运行期打印出 personal 标记。
func DisplayVersion() string { return Version + flavorVersionSuffix }
