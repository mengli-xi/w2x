package traffic

import (
	"context"
	"strings"
	"testing"

	"w2x/internal/traffic/capture"
)

// TestSearchExactFilters 覆盖真实 search 命令的筛选结果，避免命令层旁路共用求值器。
func TestSearchExactFilters(t *testing.T) {
	post := newCapture("post", "2026-11-04T00:00:01.000Z", "https://example.test/post")
	post.Method = stringPtr("POST")
	post.Status = intPtr(500)
	partial := newCapture("partial", "2026-11-04T00:00:02.000Z", "https://example.test/partial")
	partial.Method = stringPtr("XPOST")
	partial.Status = intPtr(500)
	outside := newCapture("outside", "2026-11-04T00:00:03.000Z", "https://example.test/outside")
	outside.Method = stringPtr("POST")
	outside.Status = intPtr(600)
	pending := newCapture("pending", "2026-11-04T00:00:04.000Z", "https://example.test/pending")
	pending.Method = stringPtr("POST")
	pending.Status = nil
	scanner := &fakeScanner{captures: []capture.Capture{post, partial, outside, pending}}
	r := run(t, context.Background(), specWith(scanner, Limits{}), "traffic", "search", "m:get,post && s:5xx")
	if r.code != 0 {
		t.Fatalf("search: %+v", r)
	}
	summary := summaryOf(t, r.stdout)
	if got := summaryNumber(t, summary, "matchedCount"); got != 1 {
		t.Fatalf("matchedCount = %d, want 1", got)
	}
	if scanner.options.Pushdown.Applied {
		t.Fatal("method/status must not be pushed down")
	}
	if !strings.Contains(r.stdout, `"trafficId":"post"`) || strings.Contains(r.stdout, `"trafficId":"partial"`) || strings.Contains(r.stdout, `"trafficId":"outside"`) {
		t.Fatalf("unexpected items: %s", r.stdout)
	}
}

// TestExactFilterHelp 校验 search/wait 的真实帮助入口均公布新语义。
func TestExactFilterHelp(t *testing.T) {
	for _, command := range []string{"search", "wait"} {
		r := run(t, context.Background(), specFor(Deps{}), "traffic", command, "--help")
		if r.code != 0 {
			t.Fatalf("help: %+v", r)
		}
		for _, needle := range []string{"RFC 9110 tchar", "exactly", "case-insensitively", "m:get,post", "s:5xx", "s:4xx,500", "quoted patterns", "FILTER_SYNTAX_INVALID", "unknown", "/regex/"} {
			if !strings.Contains(r.stdout, needle) {
				t.Errorf("%s help lacks %q: %s", command, needle, r.stdout)
			}
		}
	}
}
