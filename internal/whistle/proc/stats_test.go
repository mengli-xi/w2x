package proc

import (
	"context"
	"os"
	"os/exec"
	"testing"
)

// TestParsePSTimeMs 覆盖 ps TIME 文本的解析（darwin 与 procps 两种写法）。
func TestParsePSTimeMs(t *testing.T) {
	cases := map[string]int64{
		"0:00.00":    0,
		"0:00.05":    50,
		"1:23.45":    83450,
		"00:00:00":   0,
		"1:02:03":    3723000,
		"1:02:03.45": 3723450,
		"2-01:02:03": (2*24*3600 + 3723) * 1000,
		"12":         12000,
	}
	for value, want := range cases {
		got, err := parsePSTimeMs(value)
		if err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		if got != want {
			t.Fatalf("%q = %d, want %d", value, got, want)
		}
	}
	for _, malformed := range []string{"", "abc", "::", "1:2:3:4", "1:.", "-1:00", "1:2a"} {
		if _, err := parsePSTimeMs(malformed); err == nil {
			t.Fatalf("%q must be rejected", malformed)
		}
	}
}

// TestParseProcessStatRows 覆盖四列 snapshot 的解析与非法行拒绝。
func TestParseProcessStatRows(t *testing.T) {
	rows, err := parseProcessStatRows([]byte("  4242     1  1024  0:00.12\n  5000  4242   512  1:23.45\n"))
	if err != nil {
		t.Fatalf("parseProcessStatRows: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d", len(rows))
	}
	if rows[0].PID != 4242 || rows[0].PPID != 1 || rows[0].RSSBytes != 1024*1024 || rows[0].CPUTimeMs != 120 {
		t.Fatalf("row[0] = %+v", rows[0])
	}
	if rows[1].PID != 5000 || rows[1].PPID != 4242 || rows[1].RSSBytes != 512*1024 ||
		rows[1].CPUTimeMs != 83450 {
		t.Fatalf("row[1] = %+v", rows[1])
	}
	for _, malformed := range []string{
		"4242 1 1024\n",       // 少一列
		"4242 1 1024 0:0 9\n", // 多一列
		"0 1 1024 0:00.00\n",  // 非法 PID
		"4242 -1 1024 0:00.00\n",
		"4242 1 x 0:00.00\n",
		"4242 1 1024 nope\n",
	} {
		if _, err := parseProcessStatRows([]byte(malformed)); err == nil {
			t.Fatalf("%q must be rejected", malformed)
		}
	}
}

// TestPSSamplerReportsFailure 覆盖 ps 不可执行时返回 error（不是空 snapshot）。
func TestPSSamplerReportsFailure(t *testing.T) {
	sampler := PSSampler{Path: "/nonexistent/w2x-ps"}
	if _, err := sampler.Sample(context.Background()); err == nil {
		t.Fatalf("a missing ps binary must be an error")
	}
}

// TestPSSamplerReadsRealProcessTable 用真实 ps 读取本进程。
//
// 受限沙箱里 `/bin/ps` 不可执行：按项目通用规则跳过，而不是改用测试专用的进程表实现。
func TestPSSamplerReadsRealProcessTable(t *testing.T) {
	if err := exec.Command("/bin/ps", "-p", itoa(os.Getpid())).Run(); err != nil {
		t.Skipf("sandbox forbids /bin/ps (setuid exec): %v", err)
	}
	rows, err := (&PSSampler{}).Sample(context.Background())
	if err != nil {
		t.Fatalf("Sample: %v", err)
	}
	var found bool
	for _, row := range rows {
		if row.PID != os.Getpid() {
			continue
		}
		found = true
		if row.RSSBytes <= 0 {
			t.Fatalf("rss = %d", row.RSSBytes)
		}
	}
	if !found {
		t.Fatalf("own pid is missing from the ps snapshot (%d rows)", len(rows))
	}
}

// itoa 是 strconv.Itoa 的本地别名，避免测试文件再引一个导入。
func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	digits := []byte{}
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}
