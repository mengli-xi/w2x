//go:build personal

package buildinfo

// Flavor 是当前产物的 flavor。只有 -tags personal 构建才是 personal。
const Flavor = FlavorPersonal

// flavorVersionSuffix 标记 personal 产物；`--version` 因此打印 `<version> (personal)`。
const flavorVersionSuffix = " (personal)"
