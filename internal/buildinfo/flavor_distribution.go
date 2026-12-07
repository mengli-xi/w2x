//go:build !personal

package buildinfo

// Flavor 是当前产物的 flavor。默认构建即 distribution。
const Flavor = FlavorDistribution

// flavorVersionSuffix 是 personal 才有的版本串后缀。distribution 不能带它：分发产物的
// `--version` 只输出版本号，不追加 flavor 标记。
const flavorVersionSuffix = ""
