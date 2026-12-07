//go:build personal

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	trafficcmd "w2x/internal/commands/traffic"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/traffic/filter"
)

// 本文件证明 personal 产物真的接上了正则专项统计：flavor 钩子给出真实工厂，工厂在进程 HOME 之下
// 写出统计文件，并且真实 search 命令会写一行。
//
// 不注入任何假 sink：钩子 → DefaultFactory → os.UserHomeDir → storage.Paths → 文件写入都是生产代码，
// 只有 HOME 被指到临时目录，用户真实的 `~/.w2x` 不参与。

// TestPersonalTrafficDepsInstallRegexStats 校验 personal 的 flavor 钩子安装统计工厂并真的落盘。
func TestPersonalTrafficDepsInstallRegexStats(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// 其余字段不受影响由 TestFlavorTrafficDepsKeepsProductionWiring 断言，这里只关心新字段。
	deps := flavorTrafficDeps(statsSearchDeps(t))
	if deps.RegexStats == nil {
		t.Fatal("personal flavor hook did not install a regex stats factory")
	}
	recorder := deps.RegexStats(protocol.Descriptor{ID: "traffic.search", DataVersion: 2})
	if recorder == nil {
		t.Fatal("regex stats factory returned no recorder")
	}
	// 走到关键依赖第一次被调用的地方：真实 sink 在临时 HOME 下创建目录并写一行。
	recorder.ObserveRegexCompile(filter.RegexCompileEvent{
		Field: filter.FieldResBody, Flags: "i", Outcome: filter.RegexOutcomeCompiled,
	})
	recorder.Flush(flavorTerminalOK())

	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(paths.PersonalRegexDir(), "stats.ndjson"))
	if err != nil {
		t.Fatalf("read stats: %v", err)
	}
	if !strings.Contains(string(content), `"descriptor":"traffic.search/2"`) {
		t.Fatalf("stats file has no matching record:\n%s", content)
	}
	if !strings.Contains(string(content), `"field":"res.body"`) {
		t.Fatalf("stats file lost the regex event:\n%s", content)
	}
}

// TestPersonalSearchWritesStatsRecord 校验真实 search 命令在 personal 下写出统计记录。
func TestPersonalSearchWritesStatsRecord(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	deps := flavorTrafficDeps(statsSearchDeps(t))
	code, stdout, stderr := runStatsSearch(t, deps, "resB:/token/i")
	if code != protocol.ExitOK {
		t.Fatalf("search exit = %d (%s%s)", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "fixture-traffic") {
		t.Fatalf("search output lost the traffic item: %s", stdout)
	}

	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(paths.PersonalRegexDir(), "stats.ndjson"))
	if err != nil {
		t.Fatalf("read stats: %v", err)
	}
	text := string(content)
	for _, want := range []string{`"recordType":"meta"`, `"recordType":"command"`,
		`"descriptor":"traffic.search/2"`, `"regexCount":1`, `"outcome":"compiled"`,
		`"terminal":{"status":"ok"}`} {
		if !strings.Contains(text, want) {
			t.Fatalf("stats file misses %s:\n%s", want, text)
		}
	}
	// 反向断言：命令输出里有的 URL/trafficId 不能出现在统计文件里。
	for _, secret := range []string{"https://example.test/api/login", "fixture-traffic", "token-1"} {
		if strings.Contains(text, secret) {
			t.Fatalf("stats file contains %q:\n%s", secret, text)
		}
	}
}

// flavorTerminalOK 构造成功终态，避免用例里反复写包名。
func flavorTerminalOK() trafficcmd.RegexStatsTerminal {
	return trafficcmd.RegexStatsTerminal{OK: true}
}
