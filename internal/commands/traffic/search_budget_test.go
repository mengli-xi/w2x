package traffic

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/source"
)

// 本文件固定 search 过滤预算的口径：预算只计过滤器真正求值的时间，get-data 读取、JSON 解码、
// 规范化与投影都不计（traffic-filter.md §4、traffic-commands.md §3.3、ADR 0018 R26）。
//
// 修复前的实现是扫描开始时设的墙钟截止（context.WithTimeout），500 条 1 MiB 正文的读取就会把
// 5s 花光，于是连子串 search 都报 FILTER_EVALUATION_TIMEOUT。

// slowScanner 在每条记录被求值之前模拟一次 get-data 读取耗时。
//
// 真实源层的每页读取发生在回调之前；预算若从扫描开始按墙钟计时，这段耗时会被误算成求值时间。
type slowScanner struct {
	fakeScanner
	// perRead 是每条记录之前的读取耗时。
	perRead time.Duration
}

// Scan 复刻源层回调契约，并在每次回调之前睡 perRead。
func (s *slowScanner) Scan(ctx context.Context, options source.ScanOptions) (source.ScanResult, error) {
	s.calls++
	for _, record := range s.captures {
		if err := ctx.Err(); err != nil {
			return source.ScanResult{}, err
		}
		time.Sleep(s.perRead)
		if err := options.Visit(record); err != nil {
			return source.ScanResult{}, err
		}
	}
	result := s.result
	if result.Source.SessionID == "" {
		result.Source = fixtureSource()
	}
	return result, nil
}

// TestSearchFilterBudgetIgnoresReadTime 校验慢读取不会耗尽过滤预算。
//
// 预算 40ms 远小于 10 条 × 10ms 的累计读取耗时，而单条求值只有微秒级：修复前会在扫描中途
// 报 FILTER_EVALUATION_TIMEOUT，修复后应当 10 条全部求值并全部命中。总测试耗时约 100ms，
// 不会真等生产使用的 5s 预算。
func TestSearchFilterBudgetIgnoresReadTime(t *testing.T) {
	records := make([]capture.Capture, 0, 10)
	for index := 0; index < 10; index++ {
		record := newCapture(
			fmt.Sprintf("slow-%02d", index),
			fmt.Sprintf("2026-11-04T00:00:%02d.000Z", index),
			fmt.Sprintf("https://example.test/api?index=%d", index),
		)
		records = append(records, withResponseBody(record, "w2x-payload"))
	}
	scanner := &slowScanner{
		fakeScanner: fakeScanner{captures: records},
		perRead:     10 * time.Millisecond,
	}
	r := run(t, context.Background(),
		specWith(scanner, Limits{FilterBudget: 40 * time.Millisecond}),
		"traffic", "search", "resB:w2x-payload")
	if r.code != protocol.ExitOK || r.stderr != "" {
		t.Fatalf("search: %+v", r)
	}
	summary := summaryOf(t, r.stdout)
	if got := summaryNumber(t, summary, "scannedCount"); got != 10 {
		t.Fatalf("scannedCount = %d", got)
	}
	if got := summaryNumber(t, summary, "matchedCount"); got != 10 {
		t.Fatalf("matchedCount = %d", got)
	}
}

// TestSearchFilterBudgetStopsSlowEvaluation 校验求值本身累计超预算时仍然报超时。
//
// 预算取 1ns：任何可测量的求值耗时都会让下一个谓词在开始匹配之前被拒。正文是 3 MiB（单字段
// 匹配上限），表达式是 4 条不相交的正则谓词用 `||` 连接：析取里前面的 false 不会短路后面的
// 谓词，每条都要把 3 MiB 扫一遍，因此累计求值时间必然可测。这条用例防止把预算改成
// 「永不超时」来绕过慢读取问题。
func TestSearchFilterBudgetStopsSlowEvaluation(t *testing.T) {
	body := strings.Repeat("w2x-body-", (3*1024*1024)/len("w2x-body-"))
	record := withResponseBody(newCapture("slow-eval", "2026-11-04T00:00:01.000Z",
		"https://example.test/api"), body)
	scanner := &fakeScanner{captures: []capture.Capture{record}}
	expression := "resB:/w2xabsent1/ || resB:/w2xabsent2/ || " +
		"resB:/w2xabsent3/ || resB:/w2xabsent4/"
	r := run(t, context.Background(),
		specWith(scanner, Limits{FilterBudget: time.Nanosecond}),
		"traffic", "search", expression)
	if r.code != protocol.ExitFailure {
		t.Fatalf("search: %+v", r)
	}
	if code := errorCode(t, r); code != "FILTER_EVALUATION_TIMEOUT" {
		t.Fatalf("code = %s (%s)", code, r.stdout)
	}
	if strings.Contains(r.stdout, `"itemType":"traffic"`) {
		t.Fatalf("timed-out search must not emit traffic items: %s", r.stdout)
	}
}
