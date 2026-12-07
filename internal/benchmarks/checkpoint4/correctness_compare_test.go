package checkpoint4

// 本文件覆盖比较器的正向与负向用例：篡改一个字段、漏一条、重复一条都必须被报出来。

import (
	"net/http"
	"testing"
	"time"
)

// TestCompareDetailCasesMatchLedger 覆盖完整语料的正向对账。
func TestCompareDetailCasesMatchLedger(t *testing.T) {
	for _, item := range correctnessTestCorpus() {
		check := &CorrectnessCheck{Kind: "detail"}
		CompareDetailCase("test", item, correctnessTestDetail(item), check)
		if len(check.Diffs) != 0 {
			t.Fatalf("%s produced unexpected diffs: %+v", item.Shape, check.Diffs)
		}
		if check.Compared != 1 {
			t.Fatalf("%s compared = %d", item.Shape, check.Compared)
		}
	}
}

// TestCompareDetailReportsTamperedFields 覆盖逐个字段篡改。
func TestCompareDetailReportsTamperedFields(t *testing.T) {
	item := findTestShape(t, string(shapePostText))
	base := correctnessTestDetail(item)
	table := []struct {
		name   string
		field  string
		mutate func(*correctnessDetailView)
	}{
		{name: "method", field: "summary.method", mutate: func(view *correctnessDetailView) {
			view.Selected.Summary.Method = stringPointerIfNotEmpty("PUT")
		}},
		{name: "url", field: "summary.url", mutate: func(view *correctnessDetailView) {
			view.Selected.Summary.URL = stringPointerIfNotEmpty("http://wrong.test/x")
		}},
		{name: "status", field: "summary.status", mutate: func(view *correctnessDetailView) {
			view.Selected.Summary.Status = intPointer(500)
		}},
		{name: "request header", field: "request.headers.x-w2xc-case", mutate: func(view *correctnessDetailView) {
			view.Selected.Request.Headers.Headers.Entries[0].Value = "tampered"
		}},
		{name: "request body", field: "request.body.sha256", mutate: func(view *correctnessDetailView) {
			tampered := *view.Selected.Request.Body.Data + "!"
			view.Selected.Request.Body.Data = &tampered
		}},
		{name: "response body", field: "response.body.sha256", mutate: func(view *correctnessDetailView) {
			tampered := *view.Selected.Response.Body.Data
			tampered = tampered[:len(tampered)-1]
			view.Selected.Response.Body.Data = &tampered
		}},
		{name: "state", field: "state", mutate: func(view *correctnessDetailView) {
			view.State = "incomplete"
			view.Completeness.Complete = false
		}},
		{name: "completeness", field: "completeness.reasons", mutate: func(view *correctnessDetailView) {
			view.Completeness.Reasons = []string{"body-missing"}
			view.Completeness.Complete = false
		}},
		{name: "missing request body", field: "request.body", mutate: func(view *correctnessDetailView) {
			view.Selected.Request.Body = nil
		}},
		{name: "unavailable headers", field: "request.headers.state", mutate: func(view *correctnessDetailView) {
			view.Selected.Request.Headers.Headers.State = "unavailable"
		}},
		{name: "request trailers available", field: "request.trailers.state",
			mutate: func(view *correctnessDetailView) {
				view.Selected.Request.Headers.Trailers = correctnessHeaderBlockView{State: "available"}
			}},
		{name: "response trailers available", field: "response.trailers.state",
			mutate: func(view *correctnessDetailView) {
				view.Selected.Response.Headers.Trailers = correctnessHeaderBlockView{State: "available"}
			}},
		{name: "metadata issues", field: "metadataIssues", mutate: func(view *correctnessDetailView) {
			view.MetadataIssues = []jsonRawMessage{jsonRaw(`{"field":"url","reason":"invalid-value"}`)}
		}},
	}
	for _, test := range table {
		t.Run(test.name, func(t *testing.T) {
			view := base
			// 深拷贝可变指针，避免子测试互相污染。
			view = cloneTestDetail(view)
			test.mutate(&view)
			check := &CorrectnessCheck{Kind: "detail"}
			CompareDetailCase("test", item, view, check)
			if len(check.Diffs) == 0 {
				t.Fatalf("tampering %s produced no diff", test.name)
			}
			found := false
			for _, diff := range check.Diffs {
				if diff.Field == test.field {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("tampering %s did not report field %q; diffs=%+v", test.name, test.field, check.Diffs)
			}
		})
	}
}

// TestCompareDetailAcceptsDeclaredDifferences 覆盖契约声明的合法差异。
func TestCompareDetailAcceptsDeclaredDifferences(t *testing.T) {
	head := findTestShape(t, string(shapeHeadText))
	check := &CorrectnessCheck{Kind: "detail"}
	CompareDetailCase("test", head, correctnessTestDetail(head), check)
	if len(check.Diffs) != 0 {
		t.Fatalf("HEAD case diffs = %+v", check.Diffs)
	}
	// HEAD 声称有响应正文就不能通过。
	tampered := cloneTestDetail(correctnessTestDetail(head))
	body := []byte("not expected")
	encoding := "utf8"
	data := string(body)
	total := len(body)
	tampered.Selected.Response.Body = &correctnessBodyView{
		State: "available", Encoding: &encoding, Data: &data, StoredBytes: len(body), TotalBytes: &total,
	}
	check = &CorrectnessCheck{Kind: "detail"}
	CompareDetailCase("test", head, tampered, check)
	if len(check.Diffs) == 0 || check.Diffs[0].Field != "response.body.state" {
		t.Fatalf("HEAD with a body must be a diff, got %+v", check.Diffs)
	}

	over := findTestShape(t, string(shapeGetResponseOver))
	check = &CorrectnessCheck{Kind: "detail"}
	CompareDetailCase("test", over, correctnessTestDetail(over), check)
	if len(check.Diffs) != 0 {
		t.Fatalf("over-limit response diffs = %+v", check.Diffs)
	}

	aborted := findTestShape(t, string(shapeGetAborted))
	check = &CorrectnessCheck{Kind: "detail"}
	CompareDetailCase("test", aborted, correctnessTestDetail(aborted), check)
	if len(check.Diffs) != 0 {
		t.Fatalf("aborted shape diffs = %+v", check.Diffs)
	}
}

// TestCompareDetailRejectsNonEmptyZeroLengthBranches 覆盖零长正文只接受 empty + complete。
//
// 宿主机实测 Whistle 写 body:false + size:0、w2x 误判 unavailable + incomplete；这已判定为产品
// 缺陷（cp5-emptybody）。修复后 empty + complete 通过；unavailable 分支必须成为差异，不能再用
// “两种分支都接受”掩盖。
func TestCompareDetailRejectsNonEmptyZeroLengthBranches(t *testing.T) {
	item := findTestShape(t, string(shapePostEmpty))
	check := &CorrectnessCheck{Kind: "detail"}
	CompareDetailCase("test", item, correctnessTestDetail(item), check)
	if len(check.Diffs) != 0 {
		t.Fatalf("empty branch diffs = %+v", check.Diffs)
	}
	if len(BuildCorrectnessOpenQuestions(check.ExpectedDifferences)) != 0 {
		t.Fatalf("zero-length shape must not produce open questions: %+v", check.ExpectedDifferences)
	}

	view := cloneTestDetail(correctnessTestDetail(item))
	view.Selected.Request.Body = &correctnessBodyView{State: "unavailable"}
	view.State = "incomplete"
	view.Completeness.Reasons = []string{"body-missing"}
	view.Completeness.Complete = false
	check = &CorrectnessCheck{Kind: "detail"}
	CompareDetailCase("test", item, view, check)
	if len(check.Diffs) == 0 {
		t.Fatal("unavailable zero-length branch must be a difference until the product fix lands")
	}
	fields := map[string]bool{}
	for _, diff := range check.Diffs {
		fields[diff.Field] = true
	}
	for _, want := range []string{"request.body.state", "state", "completeness.reasons"} {
		if !fields[want] {
			t.Fatalf("missing diff for %q: %+v", want, check.Diffs)
		}
	}
	if len(BuildCorrectnessOpenQuestions(check.ExpectedDifferences)) != 0 {
		t.Fatal("rejected zero-length branch must not be reported as an open question")
	}
}

// TestCompareSearchBatchDetectsMissingAndDuplicate 覆盖批次 search 的漏条/重复/多余。
func TestCompareSearchBatchDetectsMissingAndDuplicate(t *testing.T) {
	cases := correctnessTestBatch("c1", 6)
	view := correctnessTestSearchView(cases, 500)
	check := &CorrectnessCheck{Kind: "search-batch"}
	CompareSearchBatch("test", "c1", cases, view, 500, "session-1", check)
	if len(check.Diffs) != 0 {
		t.Fatalf("positive batch diffs = %+v", check.Diffs)
	}

	missing := correctnessTestSearchView(cases, 500)
	missing.Items = missing.Items[1:]
	missing.Summary.ReturnedCount--
	check = &CorrectnessCheck{Kind: "search-batch"}
	CompareSearchBatch("test", "c1", cases, missing, 500, "session-1", check)
	if len(check.Diffs) == 0 {
		t.Fatal("a dropped item must be reported")
	}

	duplicated := correctnessTestSearchView(cases, 500)
	duplicated.Items = append(duplicated.Items, duplicated.Items[0])
	duplicated.Summary.ReturnedCount++
	check = &CorrectnessCheck{Kind: "search-batch"}
	CompareSearchBatch("test", "c1", cases, duplicated, 500, "session-1", check)
	if len(check.Diffs) == 0 {
		t.Fatal("a duplicated item must be reported")
	}

	extra := correctnessTestSearchView(cases, 500)
	extra.Items[0].Summary.URL = stringPointerIfNotEmpty("http://wrong.test/x")
	check = &CorrectnessCheck{Kind: "search-batch"}
	CompareSearchBatch("test", "c1", cases, extra, 500, "session-1", check)
	if len(check.Diffs) == 0 {
		t.Fatal("an item outside the ledger must be reported")
	}
}

// TestCompareSearchSingleDetectsWrongCount 覆盖按 ID 搜索必须恰好一条。
func TestCompareSearchSingleDetectsWrongCount(t *testing.T) {
	item := findTestShape(t, string(shapeGetText))
	view := correctnessTestSingleSearch(item)
	check := &CorrectnessCheck{Kind: "search-single"}
	CompareSearchSingle("test", item, view, "session-1", check)
	if len(check.Diffs) != 0 {
		t.Fatalf("positive single search diffs = %+v", check.Diffs)
	}
	empty := correctnessSearchView{Summary: view.Summary}
	empty.Summary.MatchedCount = 0
	empty.Summary.ReturnedCount = 0
	check = &CorrectnessCheck{Kind: "search-single"}
	CompareSearchSingle("test", item, empty, "session-1", check)
	if len(check.Diffs) == 0 {
		t.Fatal("zero matches must be reported")
	}
}

// TestCompareWaitRunDetectsLeaksAndLosses 覆盖 wait 的漏交付、重复交付、pre-ready 与噪声误匹配。
func TestCompareWaitRunDetectsLeaksAndLosses(t *testing.T) {
	targets := correctnessTestBatch("wb", 2)
	ideal := correctnessTestSearchView(targets, 10)
	run := CorrectnessWaitRun{
		Label: "wait-b", Filter: "m:PUT", Count: 2, ExitCode: intPointer(0), Ready: true,
		Matched: true, MatchedCount: 2, Items: ideal.Items,
	}
	check := &CorrectnessCheck{Kind: "wait"}
	CompareWaitRun("test", run, targets, map[string]bool{}, check)
	if len(check.Diffs) != 0 {
		t.Fatalf("positive wait diffs = %+v", check.Diffs)
	}

	missing := run
	missing.Items = ideal.Items[:1]
	missing.MatchedCount = 1
	check = &CorrectnessCheck{Kind: "wait"}
	CompareWaitRun("test", missing, targets, map[string]bool{}, check)
	if len(check.Diffs) == 0 {
		t.Fatal("a missing target must be reported")
	}

	duplicated := run
	duplicated.Items = append(append([]correctnessSearchItemView{}, ideal.Items...), ideal.Items[0])
	check = &CorrectnessCheck{Kind: "wait"}
	CompareWaitRun("test", duplicated, targets, map[string]bool{}, check)
	if len(check.Diffs) == 0 {
		t.Fatal("a duplicated delivery must be reported")
	}

	preReady := correctnessTestBatch("wa", 1)
	forbidden := map[string]bool{preReady[0].Absolute: true}
	leaked := run
	leaked.Items = append(append([]correctnessSearchItemView{}, ideal.Items...), correctnessSearchItemView{
		TrafficID: "pre",
		Summary:   &correctnessSummaryView{URL: stringPointerIfNotEmpty(preReady[0].Absolute)},
	})
	check = &CorrectnessCheck{Kind: "wait"}
	CompareWaitRun("test", leaked, targets, forbidden, check)
	if len(check.Diffs) == 0 {
		t.Fatal("a pre-ready delivery must be reported")
	}

	noise := run
	noise.Items = append(append([]correctnessSearchItemView{}, ideal.Items...), correctnessSearchItemView{
		TrafficID: "noise",
		Summary:   &correctnessSummaryView{URL: stringPointerIfNotEmpty("http://127.0.0.1:9999/w2xc-noise/run01/1/noise")},
	})
	check = &CorrectnessCheck{Kind: "wait"}
	CompareWaitRun("test", noise, targets, forbidden, check)
	if len(check.Diffs) == 0 {
		t.Fatal("a noise delivery must be reported")
	}
}

// TestCompareCleanupBeforeAgingSuffix 覆盖老化前“只删最旧的前缀”的正向用例。
func TestCompareCleanupBeforeAgingSuffix(t *testing.T) {
	// 2000 条、reqCacheSize=600：强制截断保留 2N=1200..total-N=1400 条，这里取 1400（index 600..1999）。
	view := testCleanupViewOf(testCleanupPresentRange(2000, 600, 2000), 600, 500, testCleanupWindow(10*time.Second))
	check := &CorrectnessCheck{Kind: "cleanup"}
	CompareCleanup("test", view, "session-1", check)
	if len(check.Diffs) != 0 {
		t.Fatalf("positive cleanup diffs = %+v", check.Diffs)
	}
	if len(check.Notes) == 0 {
		t.Fatal("cleanup check must explain the retained-set shape")
	}
}

// TestCompareCleanupAgingModeAcceptsGaps 覆盖老化阶段的判定：保留集可以任意位置缺口、最新一条也可能被删。
//
// 依据 lib/util/data-server.js:184-187：老化看 endTime 而不是 id 顺序，所以只要 count 与条目一致、
// 保留量不超过 total-reqCacheSize，就不能因为“不是连续后缀”“最新一条不在了”报差异。
func TestCompareCleanupAgingModeAcceptsGaps(t *testing.T) {
	present := testCleanupPresentRange(2000, 1100, 2000)
	present[1500] = false
	present[1999] = false
	view := testCleanupViewOf(present, 600, 500, testCleanupWindow(3*time.Minute))
	check := &CorrectnessCheck{Kind: "cleanup"}
	CompareCleanup("test", view, "session-1", check)
	if len(check.Diffs) != 0 {
		t.Fatalf("aging-mode cleanup diffs = %+v", check.Diffs)
	}
}

// TestCompareCleanupBeforeAgingRequiresNewestBucket 覆盖“新记录被删、老记录还在”的检出。
func TestCompareCleanupBeforeAgingRequiresNewestBucket(t *testing.T) {
	present := testCleanupPresentRange(2000, 600, 2000)
	present[1950] = false
	view := testCleanupViewOf(present, 600, 500, testCleanupWindow(10*time.Second))
	check := &CorrectnessCheck{Kind: "cleanup"}
	CompareCleanup("test", view, "session-1", check)
	if !hasCleanupDiff(check, "retained.newest") {
		t.Fatalf("a missing newest-bucket record must be reported; diffs=%+v", check.Diffs)
	}
}

// TestCompareCleanupFlagsOverEviction 覆盖老化前保留量低于 2N（多删了）的检出。
func TestCompareCleanupFlagsOverEviction(t *testing.T) {
	view := testCleanupViewOf(testCleanupPresentRange(2000, 900, 2000), 600, 500,
		testCleanupWindow(10*time.Second))
	check := &CorrectnessCheck{Kind: "cleanup"}
	CompareCleanup("test", view, "session-1", check)
	if !hasCleanupDiff(check, "retained.min") {
		t.Fatalf("retained < 2x reqCacheSize before aging must be reported; diffs=%+v", check.Diffs)
	}
}

// TestCompareCleanupFlagsNoCleanup 覆盖“什么都没删”的检出。
func TestCompareCleanupFlagsNoCleanup(t *testing.T) {
	view := testCleanupViewOf(testCleanupPresentRange(2000, 0, 2000), 600, 500,
		testCleanupWindow(10*time.Second))
	check := &CorrectnessCheck{Kind: "cleanup"}
	CompareCleanup("test", view, "session-1", check)
	if !hasCleanupDiff(check, "cleanup") || !hasCleanupDiff(check, "retained.max") {
		t.Fatalf("no cleanup at all must be reported; diffs=%+v", check.Diffs)
	}
}

// TestCompareCleanupFlagsSnapshotInconsistency 覆盖同一快照内计数与条目不一致的检出。
func TestCompareCleanupFlagsSnapshotInconsistency(t *testing.T) {
	base := testCleanupViewOf(testCleanupPresentRange(2000, 600, 2000), 600, 500,
		testCleanupWindow(10*time.Second))

	itemMismatch := base
	itemMismatch.Present = append([]bool(nil), base.Present...)
	itemMismatch.Present[700] = false // 桶 7 的 matchedCount 仍是 100，但条目少了一条
	check := &CorrectnessCheck{Kind: "cleanup"}
	CompareCleanup("test", itemMismatch, "session-1", check)
	if !hasCleanupDiff(check, "bucket.0007.items") {
		t.Fatalf("matchedCount without a matching item must be reported; diffs=%+v", check.Diffs)
	}

	overCapacity := base
	overCapacity.BucketCounts = append([]int(nil), base.BucketCounts...)
	overCapacity.BucketCounts[0] = 101
	overCapacity.Summary = testCleanupSummary(1401, 500)
	check = &CorrectnessCheck{Kind: "cleanup"}
	CompareCleanup("test", overCapacity, "session-1", check)
	if !hasCleanupDiff(check, "bucket.0000.count") {
		t.Fatalf("a bucket above its ledger capacity must be reported; diffs=%+v", check.Diffs)
	}
}

// TestCompareCleanupFlagsInflatedSummary 覆盖 summary 夸大（matchedCount/returnedCount）的检出。
func TestCompareCleanupFlagsInflatedSummary(t *testing.T) {
	view := testCleanupViewOf(testCleanupPresentRange(2000, 600, 2000), 600, 500,
		testCleanupWindow(10*time.Second))
	view.Summary = testCleanupSummary(1450, 500)
	check := &CorrectnessCheck{Kind: "cleanup"}
	CompareCleanup("test", view, "session-1", check)
	if !hasCleanupDiff(check, "summary.matchedCount") {
		t.Fatalf("an inflated matchedCount must be reported; diffs=%+v", check.Diffs)
	}

	view = testCleanupViewOf(testCleanupPresentRange(2000, 600, 2000), 600, 500,
		testCleanupWindow(10*time.Second))
	view.Summary.ReturnedCount = 400
	check = &CorrectnessCheck{Kind: "cleanup"}
	CompareCleanup("test", view, "session-1", check)
	if !hasCleanupDiff(check, "summary.returnedCount") {
		t.Fatalf("a returnedCount that disagrees with --limit must be reported; diffs=%+v", check.Diffs)
	}
}

// TestCorrectnessCleanupSettled 覆盖“强制截断已发生且计数稳定”的判定。
func TestCorrectnessCleanupSettled(t *testing.T) {
	const total, cacheSize = 2000, 600
	table := []struct {
		name    string
		samples []int
		settled bool
	}{
		{name: "no samples", samples: nil, settled: false},
		{name: "single sample", samples: []int{2000}, settled: false},
		{name: "no eviction", samples: []int{2000, 2000}, settled: false},
		{name: "eviction just happened", samples: []int{2000, 1400}, settled: false},
		{name: "stable after eviction", samples: []int{2000, 1400, 1400}, settled: true},
		{name: "already stable at first sample", samples: []int{1300, 1300}, settled: true},
		{name: "still above ceiling", samples: []int{1800, 1800}, settled: false},
		{name: "aging in progress", samples: []int{1400, 1300}, settled: false},
	}
	for _, test := range table {
		t.Run(test.name, func(t *testing.T) {
			samples := make([]correctnessCleanupSample, 0, len(test.samples))
			for index, matched := range test.samples {
				samples = append(samples, correctnessCleanupSample{
					Elapsed: time.Duration(index) * 2 * time.Second, MatchedCount: matched,
				})
			}
			settled, reason := correctnessCleanupSettled(samples, total, cacheSize)
			if settled != test.settled {
				t.Fatalf("settled = %t, want %t (reason %q)", settled, test.settled, reason)
			}
			if !settled && reason == "" {
				t.Fatal("an unsettled observation must explain why")
			}
		})
	}
	if observed := correctnessCleanupTruncationObserved([]correctnessCleanupSample{{MatchedCount: 2000},
		{MatchedCount: 1400}}, cacheSize); !observed {
		t.Fatal("a >=reqCacheSize drop in one step must be reported as a truncation signature")
	}
	if observed := correctnessCleanupTruncationObserved([]correctnessCleanupSample{{MatchedCount: 1300},
		{MatchedCount: 1250}}, cacheSize); observed {
		t.Fatal("a small stepwise drop must not be reported as a truncation signature")
	}
}

// TestCorrectnessCleanupSnapshotConsistent 覆盖快照自洽判定。
func TestCorrectnessCleanupSnapshotConsistent(t *testing.T) {
	counts := []int{0, 0, 0, 0, 0, 0, 100, 100, 100, 100}
	items := []int{0, 0, 0, 0, 0, 0, 100, 100, 100, 100}
	if !correctnessCleanupSnapshotConsistent(counts, items, 1000, 100, 400) {
		t.Fatal("matching bucket counts, item counts and whole matchedCount must be consistent")
	}
	if correctnessCleanupSnapshotConsistent(counts, items, 1000, 100, 401) {
		t.Fatal("a whole matchedCount above the bucket sum must be inconsistent")
	}
	short := append([]int(nil), items...)
	short[9] = 99
	if correctnessCleanupSnapshotConsistent(counts, short, 1000, 100, 400) {
		t.Fatal("a bucket with fewer items than matchedCount must be inconsistent")
	}
	overflow := append([]int(nil), counts...)
	overflow[0] = 1
	if correctnessCleanupSnapshotConsistent(overflow, items, 1000, 100, 401) {
		t.Fatal("a bucket count above its ledger capacity must be inconsistent")
	}
}

// TestCorrectnessCleanupIndexFromURL 覆盖条目 URL 到账本下标的映射。
func TestCorrectnessCleanupIndexFromURL(t *testing.T) {
	rawURL := "http://127.0.0.1:1/w2xc/crun01/e/0007/23/get-text?x=1"
	index, reason := correctnessCleanupIndexFromURL(rawURL, "e", 100, 2000)
	if reason != "" || index != 723 {
		t.Fatalf("index = %d, reason = %q, want 723", index, reason)
	}
	table := []struct {
		name  string
		url   string
		batch string
	}{
		{name: "other batch", url: "http://127.0.0.1:1/w2xc/crun01/c8/0007/23/get-text", batch: "e"},
		{name: "not a ledger path", url: "http://127.0.0.1:1/health", batch: "e"},
		{name: "unparsable", url: "http://[::1", batch: "e"},
		{name: "slot out of bucket", url: "http://127.0.0.1:1/w2xc/crun01/e/0007/100/get-text", batch: "e"},
		{name: "index beyond total", url: "http://127.0.0.1:1/w2xc/crun01/e/0020/00/get-text", batch: "e"},
	}
	for _, test := range table {
		t.Run(test.name, func(t *testing.T) {
			if _, reason := correctnessCleanupIndexFromURL(test.url, test.batch, 100, 2000); reason == "" {
				t.Fatal("an unmappable item must give a reason")
			}
		})
	}
}

// TestCorrectnessCleanupWindowBeforeAging 覆盖窗口口径：只有整次测量都在老化起点之前才算“老化前”。
func TestCorrectnessCleanupWindowBeforeAging(t *testing.T) {
	before := testCleanupWindow(10 * time.Second)
	if !before.BeforeAging() {
		t.Fatal("a measurement finishing 10s after the send started must be before aging")
	}
	across := testCleanupWindow(correctnessWhistleCacheTime + time.Second)
	if across.BeforeAging() {
		t.Fatal("a measurement finishing after sendStarted+CACHE_TIME must not count as before aging")
	}
	if (CorrectnessCleanupWindow{}).BeforeAging() {
		t.Fatal("a zero window must not count as before aging")
	}
	if !before.AgingStartsAt().Equal(before.SendStartedAt.Add(correctnessWhistleCacheTime)) {
		t.Fatal("aging must start at sendStarted+CACHE_TIME")
	}
}

// hasCleanupDiff 判断检查里是否有指定字段的差异。
func hasCleanupDiff(check *CorrectnessCheck, field string) bool {
	for _, diff := range check.Diffs {
		if diff.Field == field {
			return true
		}
	}
	return false
}

// testCleanupWindow 构造相对发送开始的清理窗口。
func testCleanupWindow(measureEndAfter time.Duration) CorrectnessCleanupWindow {
	send := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return CorrectnessCleanupWindow{
		SendStartedAt:     send,
		SendFinishedAt:    send.Add(3 * time.Second),
		SettledAt:         send.Add(8 * time.Second),
		MeasureStartedAt:  send.Add(8 * time.Second),
		MeasureFinishedAt: send.Add(measureEndAfter),
	}
}

// testCleanupPresentRange 构造 [from, to) 连续保留、其余淘汰的 present。
func testCleanupPresentRange(total, from, to int) []bool {
	present := make([]bool, total)
	for index := from; index < to && index < total; index++ {
		if index >= 0 {
			present[index] = true
		}
	}
	return present
}

// testCleanupBucketCounts 按桶统计 present。
func testCleanupBucketCounts(present []bool, bucketSize int) []int {
	counts := make([]int, (len(present)+bucketSize-1)/bucketSize)
	for index, exists := range present {
		if exists {
			counts[index/bucketSize]++
		}
	}
	return counts
}

// testCleanupSummary 构造与保留条数一致的整批 search summary。
func testCleanupSummary(matched, limit int) correctnessSearchSummaryView {
	summary := correctnessTestSearchView(nil, limit).Summary
	summary.MatchedCount = matched
	summary.ScannedCount = matched
	summary.ReturnedCount = matched
	if summary.ReturnedCount > limit {
		summary.ReturnedCount = limit
	}
	summary.Truncated = matched > limit
	return summary
}

// testCleanupViewOf 按 present 构造清理对账输入。
func testCleanupViewOf(present []bool, cacheSize, limit int,
	window CorrectnessCleanupWindow,
) CorrectnessCleanupView {
	const bucketSize = 100
	counts := testCleanupBucketCounts(present, bucketSize)
	retained := 0
	for _, count := range counts {
		retained += count
	}
	return CorrectnessCleanupView{
		Total: len(present), BucketSize: bucketSize, CacheSize: cacheSize,
		BucketCounts: counts, Present: present, Limit: limit,
		Summary: testCleanupSummary(retained, limit), Window: window,
	}
}

// TestCompareReplayTransitions 覆盖 replay 的可重放与拒绝分支。
func TestCompareReplayTransitions(t *testing.T) {
	item := findTestShape(t, string(shapePostText))
	decision := item.ReplayDecision("available")
	if !decision.Supported {
		t.Fatalf("post-text must be replayable: %+v", decision)
	}
	receipt := CorrectnessReceipt{
		ID: item.ID, Method: item.Method, Path: item.Path, Query: item.Query,
		Headers:    testReceiptHeaders(item),
		BodySHA256: sha256Hex(item.RecordedRequestBody), BodyBytes: len(item.RecordedRequestBody),
	}
	ideal := correctnessTestDetail(item)
	body := ideal.Selected.Response.Body
	view := CorrectnessReplayView{
		ExitCode: 0, Mode: "wait", Dispatched: true, SourceTrafficID: "tid-1",
		RequestMethod: item.Method, RequestURL: item.IDURL(), StatusCode: intPointer(item.ExpectStatus),
		ResponseHeaders: ideal.Selected.Response.Headers, ResponseBody: body,
		ReceiptsBefore: 1, ReceiptsAfter: 2, NewReceipt: &receipt,
	}
	check := &CorrectnessCheck{Kind: "replay"}
	CompareReplay("test", item, decision, "tid-1", view, check)
	if len(check.Diffs) != 0 {
		t.Fatalf("positive replay diffs = %+v", check.Diffs)
	}

	tampered := receipt
	tampered.BodySHA256 = sha256Hex([]byte("tampered"))
	view.NewReceipt = &tampered
	check = &CorrectnessCheck{Kind: "replay"}
	CompareReplay("test", item, decision, "tid-1", view, check)
	if len(check.Diffs) == 0 {
		t.Fatal("a tampered replay body must be reported")
	}

	noReceipt := view
	noReceipt.NewReceipt = nil
	noReceipt.ReceiptsAfter = 1
	check = &CorrectnessCheck{Kind: "replay"}
	CompareReplay("test", item, decision, "tid-1", noReceipt, check)
	if len(check.Diffs) == 0 {
		t.Fatal("a replay that never reached the fixture must be reported")
	}

	gzip := findTestShape(t, string(shapePostGzipRequest))
	reject := gzip.ReplayDecision("available")
	if reject.Supported || reject.RejectReason != "request-content-encoded" {
		t.Fatalf("gzip request decision = %+v", reject)
	}
	rejectView := CorrectnessReplayView{
		ExitCode: 1, ErrorCode: "TRAFFIC_SOURCE_INCOMPLETE", RejectReason: "request-content-encoded",
		ReceiptsBefore: 1, ReceiptsAfter: 1,
	}
	check = &CorrectnessCheck{Kind: "replay"}
	CompareReplay("test", gzip, reject, "tid-2", rejectView, check)
	if len(check.Diffs) != 0 {
		t.Fatalf("rejected replay diffs = %+v", check.Diffs)
	}
	rejectView.ReceiptsAfter = 2
	check = &CorrectnessCheck{Kind: "replay"}
	CompareReplay("test", gzip, reject, "tid-2", rejectView, check)
	if len(check.Diffs) == 0 {
		t.Fatal("a rejected replay that still reached the fixture must be reported")
	}
}

// TestCompareTransport 覆盖“账本声称发出的请求”与 fixture 实际到达的核对。
func TestCompareTransport(t *testing.T) {
	item := findTestShape(t, string(shapeHeaderVariants))
	receipt := CorrectnessReceipt{
		ID: item.ID, Method: item.Method, Path: item.Path, Query: item.Query,
		Headers: testReceiptHeaders(item), BodySHA256: sha256Hex(item.WireBody), BodyBytes: len(item.WireBody),
	}
	check := &CorrectnessCheck{Kind: "transport"}
	CompareTransport("test", item, []CorrectnessReceipt{receipt}, check)
	if len(check.Diffs) != 0 {
		t.Fatalf("positive transport diffs = %+v", check.Diffs)
	}
	// 同名多值头被 Node 连接成单值时，只记录一条已声明差异，不判失败。
	joined := receipt
	joined.Headers = map[string][]string{
		"X-W2xc-Case":      {item.ID},
		"X-W2xc-Multi":     {"one, two"},
		"X-W2xc-Orig-Case": {"MixedValue"},
	}
	check = &CorrectnessCheck{Kind: "transport"}
	CompareTransport("test", item, []CorrectnessReceipt{joined}, check)
	if len(check.Diffs) != 0 {
		t.Fatalf("joined duplicate header diffs = %+v", check.Diffs)
	}
	if len(check.ExpectedDifferences) == 0 {
		t.Fatal("joined duplicate header must be recorded as an expected difference")
	}
	tampered := receipt
	tampered.BodySHA256 = sha256Hex([]byte("other"))
	check = &CorrectnessCheck{Kind: "transport"}
	CompareTransport("test", item, []CorrectnessReceipt{tampered}, check)
	if len(check.Diffs) == 0 {
		t.Fatal("a tampered transport body must be reported")
	}

	// GET 带正文：fixture 收到 0 字节是 Whistle hasRequestBody 的源码事实，列为已声明差异。
	getBody := findTestShape(t, string(shapeGetWithBody))
	empty := CorrectnessReceipt{
		ID: getBody.ID, Method: getBody.Method, Path: getBody.Path, Query: getBody.Query,
		Headers: testReceiptHeaders(getBody), BodySHA256: sha256Hex(nil), BodyBytes: 0,
	}
	check = &CorrectnessCheck{Kind: "transport"}
	CompareTransport("test", getBody, []CorrectnessReceipt{empty}, check)
	if len(check.Diffs) != 0 {
		t.Fatalf("get-with-body transport diffs = %+v", check.Diffs)
	}
	found := false
	for _, difference := range check.ExpectedDifferences {
		if difference.ID == "get-body-not-forwarded" {
			found = true
		}
	}
	if !found {
		t.Fatalf("get-with-body transport expected differences = %+v", check.ExpectedDifferences)
	}
	forwarded := empty
	forwarded.BodySHA256 = sha256Hex(getBody.WireBody)
	forwarded.BodyBytes = len(getBody.WireBody)
	check = &CorrectnessCheck{Kind: "transport"}
	CompareTransport("test", getBody, []CorrectnessReceipt{forwarded}, check)
	if len(check.Diffs) == 0 {
		t.Fatal("a GET body that did reach the fixture must be reported")
	}
}

// testReceiptHeaders 把账本头转换成 fixture 侧的收据头。
func testReceiptHeaders(item CorrectnessCase) map[string][]string {
	headers := map[string][]string{}
	for _, header := range item.RequestHeaders {
		// Go http server 把到达的头名规范化后归并；同名不同大小写的值会落在同一个键下。
		key := http.CanonicalHeaderKey(header.Name)
		headers[key] = append(headers[key], header.Value)
	}
	return headers
}

// TestEvaluateCorrectnessInvariants 覆盖硬门槛的通过与失败分支。
func TestEvaluateCorrectnessInvariants(t *testing.T) {
	cleanup := CleanupReport{SessionKillOK: true, IdentityVerified: true}
	facts := CorrectnessScenarioFacts{
		ID: "search-fidelity", Measured: true, Sent: 3, FixtureKnown: 3, Compared: 4, Cleanup: cleanup,
	}
	invariants := EvaluateCorrectnessInvariants(facts)
	for _, invariant := range invariants {
		if invariant.Status != InvariantStatusPass {
			t.Fatalf("invariant %s = %s (%s)", invariant.ID, invariant.Status, invariant.Evidence)
		}
	}

	failed := facts
	failed.Diffs = []CorrectnessDiff{{CaseID: "x", Field: "state", Expected: "complete", Actual: "incomplete"}}
	invariants = EvaluateCorrectnessInvariants(failed)
	if invariants[0].ID != InvariantCorrectnessReconciliation || invariants[0].Status != InvariantStatusFail {
		t.Fatalf("reconciliation invariant = %+v", invariants[0])
	}

	missing := facts
	missing.FixtureKnown = 2
	invariants = EvaluateCorrectnessInvariants(missing)
	if invariants[1].ID != InvariantCorrectnessFixtureLedger || invariants[1].Status != InvariantStatusFail {
		t.Fatalf("fixture ledger invariant = %+v", invariants[1])
	}

	empty := facts
	empty.Compared = 0
	invariants = EvaluateCorrectnessInvariants(empty)
	if invariants[0].Status != InvariantStatusFail {
		t.Fatalf("empty reconciliation must fail: %+v", invariants[0])
	}
}

// findTestShape 返回语料里的一个形状。
func findTestShape(t *testing.T, shape string) CorrectnessCase {
	t.Helper()
	for _, item := range correctnessTestCorpus() {
		if item.Shape == shape {
			return item
		}
	}
	t.Fatalf("shape %q is missing from the corpus", shape)
	return CorrectnessCase{}
}

// cloneTestDetail 深拷贝 detail 视图里会被负向用例改动的指针。
func cloneTestDetail(view correctnessDetailView) correctnessDetailView {
	clone := view
	if view.Selected.Summary != nil {
		summary := *view.Selected.Summary
		if summary.Method != nil {
			value := *summary.Method
			summary.Method = &value
		}
		if summary.URL != nil {
			value := *summary.URL
			summary.URL = &value
		}
		if summary.Status != nil {
			value := *summary.Status
			summary.Status = &value
		}
		clone.Selected.Summary = &summary
	}
	clone.Selected.Request = cloneMessage(view.Selected.Request)
	clone.Selected.Response = cloneMessage(view.Selected.Response)
	clone.Completeness.Reasons = append([]string(nil), view.Completeness.Reasons...)
	clone.MetadataIssues = append([]jsonRawMessage(nil), view.MetadataIssues...)
	return clone
}

// cloneMessage 深拷贝一侧投影。
func cloneMessage(message *correctnessMessageView) *correctnessMessageView {
	if message == nil {
		return nil
	}
	clone := &correctnessMessageView{Headers: cloneHeaderView(message.Headers), Body: cloneBodyView(message.Body)}
	return clone
}

// cloneHeaderView 深拷贝 header 块。
func cloneHeaderView(view *correctnessHeadersView) *correctnessHeadersView {
	if view == nil {
		return nil
	}
	clone := &correctnessHeadersView{
		Headers:  correctnessHeaderBlockView{State: view.Headers.State, Truncated: view.Headers.Truncated},
		Trailers: correctnessHeaderBlockView{State: view.Trailers.State, Truncated: view.Trailers.Truncated},
	}
	for _, entry := range view.Headers.Entries {
		clone.Headers.Entries = append(clone.Headers.Entries, entry)
	}
	for _, entry := range view.Trailers.Entries {
		clone.Trailers.Entries = append(clone.Trailers.Entries, entry)
	}
	return clone
}

// cloneBodyView 深拷贝正文投影。
func cloneBodyView(view *correctnessBodyView) *correctnessBodyView {
	if view == nil {
		return nil
	}
	clone := *view
	if view.Encoding != nil {
		value := *view.Encoding
		clone.Encoding = &value
	}
	if view.Data != nil {
		value := *view.Data
		clone.Data = &value
	}
	if view.TotalBytes != nil {
		value := *view.TotalBytes
		clone.TotalBytes = &value
	}
	return &clone
}
