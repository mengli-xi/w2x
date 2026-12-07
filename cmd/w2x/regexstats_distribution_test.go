//go:build !personal

package main

import (
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/storage"
)

// 本文件证明 distribution 产物既没有正则专项统计入口，也不会在真实命令路径上产生任何统计文件。
//
// “personal 专属包没有链接进分发产物”由 flex 测试
// `TestDistributionBuildExcludesPersonalPackages` 从依赖图上证明；这里验证命令层的另一半：
// flavor 钩子不给 traffic 装配任何 RegexStats。

// TestDistributionTrafficDepsHaveNoRegexStats 断言 distribution 的 traffic 装配没有统计入口。
func TestDistributionTrafficDepsHaveNoRegexStats(t *testing.T) {
	deps := flavorTrafficDeps(statsSearchDeps(t))
	if deps.RegexStats != nil {
		t.Fatalf("distribution wired a regex stats factory: %+v", deps.RegexStats)
	}
}

// TestDistributionSearchCreatesNoStatsFile 断言带正则的 search 在 distribution 下不落盘。
//
// 走真实命令树与真实过滤求值，只把流量源换成夹具：只要命令层接上了 sink，这个用例就会失败。
func TestDistributionSearchCreatesNoStatsFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	deps := flavorTrafficDeps(statsSearchDeps(t))
	code, stdout, stderr := runStatsSearch(t, deps, "resB:/token/i")
	if code != protocol.ExitOK {
		t.Fatalf("search exit = %d (%s%s)", code, stdout, stderr)
	}
	if deps.RegexStats != nil {
		t.Fatal("distribution search was assembled with a regex stats factory")
	}

	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	if _, err := os.Lstat(paths.PersonalRoot()); err == nil {
		entries, readErr := os.ReadDir(paths.PersonalRoot())
		if readErr != nil {
			t.Fatalf("read personal root: %v", readErr)
		}
		if len(entries) != 0 {
			t.Fatalf("distribution created personal data: %v", entries)
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("lstat personal root: %v", err)
	}
	// 明确断言统计文件不存在：即便将来 personal 目录被别的功能创建，统计也不能出现在分发构建里。
	if _, err := os.Lstat(filepath.Join(paths.PersonalRegexDir(), "stats.ndjson")); !os.IsNotExist(err) {
		t.Fatalf("distribution wrote a stats file: %v", err)
	}
}
