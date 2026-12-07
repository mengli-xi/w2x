package checkpoint4

// 本文件覆盖真值账本的离线单测：形状覆盖、ID/过滤式唯一性、正文与期望事实、replay 判定。

import (
	"bytes"
	"compress/gzip"
	"io"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestCorrectnessCorpusCoversRequiredShapes 覆盖语料必须覆盖的方法、正文、状态与行为。
func TestCorrectnessCorpusCoversRequiredShapes(t *testing.T) {
	cases := correctnessTestCorpus()
	methods := map[string]bool{}
	shapes := map[string]CorrectnessCase{}
	for _, item := range cases {
		methods[item.Method] = true
		shapes[item.Shape] = item
	}
	for _, method := range []string{"GET", "POST", "PUT", "DELETE", "HEAD", "OPTIONS"} {
		if !methods[method] {
			t.Fatalf("corpus has no %s request", method)
		}
	}
	for _, shape := range CorrectnessCorpusShapes() {
		item, ok := shapes[shape]
		if !ok {
			t.Fatalf("shape %q is missing from the corpus", shape)
		}
		if item.Path == "" || item.Absolute == "" {
			t.Fatalf("shape %q has no path/url: %+v", shape, item)
		}
	}
	// 正文大小必须是契约里的边界事实，而不是“差不多”。
	if got := len(shapes[string(shapePut64KiB)].WireBody); got != 64<<10 {
		t.Fatalf("put-64k body = %d bytes, want 65536", got)
	}
	if got := len(shapes[string(shapePost1MiB)].WireBody); got != (1<<20)-1024 {
		t.Fatalf("post-1m body = %d bytes, want %d", got, (1<<20)-1024)
	}
	if got := len(shapes[string(shapePostOverLimit)].WireBody); got != 3<<20 {
		t.Fatalf("post-over-limit body = %d bytes, want 3 MiB", got)
	}
	if got := len(shapes[string(shapeGetResponseNear)].Response.WireBody); got != (1<<20)-1024 {
		t.Fatalf("response near limit = %d bytes, want %d", got, (1<<20)-1024)
	}
	if got := len(shapes[string(shapeGetResponseOver)].Response.WireBody); got != (1<<20)+1024 {
		t.Fatalf("response over limit = %d bytes, want %d", got, (1<<20)+1024)
	}
	binary := shapes[string(shapePostBinary)].WireBody
	if !bytes.Contains(binary, []byte{0x00}) {
		t.Fatal("binary request body must contain a 0x00 byte")
	}
	if utf8.Valid(binary) {
		t.Fatal("binary request body must contain non-UTF-8 bytes")
	}
}

// TestCorrectnessGzipBodies 覆盖 gzip 请求与响应：线上字节与记录字节必须不同且可逆。
func TestCorrectnessGzipBodies(t *testing.T) {
	item := correctnessTestCorpus()[indexOfShape(t, correctnessTestCorpus(), string(shapePostGzipRequest))]
	if bytes.Equal(item.WireBody, item.RecordedRequestBody) {
		t.Fatal("gzip request wire body must differ from the recorded (decompressed) body")
	}
	reader, err := gzip.NewReader(bytes.NewReader(item.WireBody))
	if err != nil {
		t.Fatalf("gzip request body: %v", err)
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read gzip request body: %v", err)
	}
	_ = reader.Close()
	if !bytes.Equal(decoded, item.RecordedRequestBody) {
		t.Fatalf("recorded request body = %q, want decompressed %q", item.RecordedRequestBody, decoded)
	}
	if bytes.Equal(item.Response.WireBody, item.Response.RecordedBody) {
		t.Fatal("gzip response wire body must differ from the recorded (decompressed) body")
	}
	if item.ExpectRequest.Contract == "" || !strings.Contains(item.ExpectRequest.Contract, "composer.md") {
		t.Fatalf("gzip request expectation must cite the composer contract: %q", item.ExpectRequest.Contract)
	}
	if !strings.Contains(item.ExpectResponse.Contract, "get-data.md") {
		t.Fatalf("gzip response expectation must cite the get-data contract: %q", item.ExpectResponse.Contract)
	}
}

// indexOfShape 返回形状在语料里的下标。
func indexOfShape(t *testing.T, cases []CorrectnessCase, shape string) int {
	t.Helper()
	for index, item := range cases {
		if item.Shape == shape {
			return index
		}
	}
	t.Fatalf("shape %q is missing", shape)
	return -1
}

// TestCorrectnessCaseIDsAndFiltersAreUnique 覆盖唯一 ID 与过滤式：每个过滤式只能命中账本里的那一条。
func TestCorrectnessCaseIDsAndFiltersAreUnique(t *testing.T) {
	cases := correctnessTestCorpus()
	cases = append(cases, correctnessTestBatch("c1", 250)...)
	cases = append(cases, correctnessTestBatch("c32", 120)...)
	ids := map[string]bool{}
	paths := make([]string, 0, len(cases))
	for _, item := range cases {
		if ids[item.ID] {
			t.Fatalf("duplicate ledger id %q", item.ID)
		}
		ids[item.ID] = true
		paths = append(paths, item.Path)
	}
	for _, item := range cases {
		filter := item.Filter()
		matches := 0
		for _, path := range paths {
			if strings.Contains(path, filter) {
				matches++
			}
		}
		if matches != 1 {
			t.Fatalf("filter %q matches %d paths, want exactly 1", filter, matches)
		}
	}
	// 批次与桶过滤式命中的集合必须与账本一致。
	batchFilter := correctnessBatchFilter("run01", "c1")
	matched := 0
	for _, path := range paths {
		if strings.Contains(path, batchFilter) {
			matched++
		}
	}
	if matched != 250 {
		t.Fatalf("batch filter matched %d paths, want 250", matched)
	}
	bucketFilter := correctnessBucketFilter("run01", "c1", 1)
	matched = 0
	for _, path := range paths {
		if strings.Contains(path, bucketFilter) {
			matched++
		}
	}
	if matched != 100 {
		t.Fatalf("bucket 1 filter matched %d paths, want 100", matched)
	}
}

// TestCorrectnessCaseIDFromPath 覆盖 fixture 从路径还原 ID。
func TestCorrectnessCaseIDFromPath(t *testing.T) {
	valid := correctnessCasePath("run01", "c8", 2, 7, shapePostText)
	id, ok := correctnessCaseIDFromPath(valid)
	if !ok || id != "run01/c8/0002/07" {
		t.Fatalf("id = %q ok=%t", id, ok)
	}
	for _, path := range []string{
		"/w2xc-noise/run01/000001/noise",
		"/w2xc/run01/c8/0002",
		"/w2xc/run01/c8/0002/07",
		"/w2xc/run01//0002/07/shape",
		"/",
	} {
		if _, ok := correctnessCaseIDFromPath(path); ok {
			t.Fatalf("path %q must not yield a ledger id", path)
		}
	}
}

// TestCorrectnessReplayDecisions 覆盖 replay 的发送前复核顺序。
func TestCorrectnessReplayDecisions(t *testing.T) {
	cases := correctnessTestCorpus()
	byShape := map[string]CorrectnessCase{}
	for _, item := range cases {
		byShape[item.Shape] = item
	}
	table := []struct {
		shape        string
		observed     string
		supported    bool
		rejectReason string
	}{
		{shape: string(shapePostText), observed: "available", supported: true},
		{shape: string(shapePut64KiB), observed: "available", supported: true},
		{shape: string(shapeGetText), observed: "absent", supported: true},
		{shape: string(shapePostEmpty), observed: "empty", supported: true},
		{shape: string(shapePostEmpty), observed: "unavailable", supported: false, rejectReason: "request.body"},
		{shape: string(shapePostGzipRequest), observed: "available", supported: false,
			rejectReason: "request-content-encoded"},
		{shape: string(shapePostOverLimit), observed: "unavailable", supported: false,
			rejectReason: "request.body"},
		{shape: string(shapeGetWithBody), observed: "available", supported: false,
			rejectReason: "composer-method-body-unsupported"},
		{shape: string(shapeGetWithBody), observed: "unavailable", supported: false,
			rejectReason: "request.body"},
	}
	for _, test := range table {
		item, ok := byShape[test.shape]
		if !ok {
			t.Fatalf("shape %q is missing", test.shape)
		}
		decision := item.ReplayDecision(test.observed)
		if decision.Supported != test.supported {
			t.Fatalf("%s/%s supported = %t, want %t", test.shape, test.observed,
				decision.Supported, test.supported)
		}
		if decision.RejectReason != test.rejectReason {
			t.Fatalf("%s/%s reject reason = %q, want %q", test.shape, test.observed,
				decision.RejectReason, test.rejectReason)
		}
		if decision.Contract == "" {
			t.Fatalf("%s/%s decision has no contract reference", test.shape, test.observed)
		}
	}
}

// TestCorrectnessBodyExpectationsFollowContract 覆盖关键形状的期望分支与契约引用。
func TestCorrectnessBodyExpectationsFollowContract(t *testing.T) {
	cases := correctnessTestCorpus()
	byShape := map[string]CorrectnessCase{}
	for _, item := range cases {
		byShape[item.Shape] = item
	}
	// HEAD/204 的响应正文按 RFC 可以证明不存在。
	for _, shape := range []string{string(shapeHeadText), string(shapeDeleteEmpty), string(shapeOptionsEmpty)} {
		item := byShape[shape]
		if len(item.ExpectResponse.Alternatives) != 1 ||
			item.ExpectResponse.Alternatives[0].State != "absent" {
			t.Fatalf("%s response expectation = %+v, want absent", shape, item.ExpectResponse)
		}
		if item.ExpectResponse.Uncertain {
			t.Fatalf("%s must not be uncertain", shape)
		}
	}
	// 上游中途断开：aborted + body-missing。
	aborted := byShape[string(shapeGetAborted)]
	if aborted.ExpectState.State != "aborted" ||
		!containsString(aborted.ExpectState.RequiredReasons, "body-missing") {
		t.Fatalf("aborted expectation = %+v", aborted.ExpectState)
	}
	// 超过 Whistle 1 MiB 上限：unavailable + body-missing。
	for _, shape := range []string{string(shapePostOverLimit), string(shapeGetResponseOver)} {
		item := byShape[shape]
		expectation := item.ExpectRequest
		if shape == string(shapeGetResponseOver) {
			expectation = item.ExpectResponse
		}
		if len(expectation.Alternatives) != 1 || expectation.Alternatives[0].State != "unavailable" ||
			expectation.Alternatives[0].Reason != "body-missing" {
			t.Fatalf("%s expectation = %+v", shape, expectation)
		}
		if !strings.Contains(expectation.Contract, "§10") {
			t.Fatalf("%s contract = %q, want get-data §10", shape, expectation.Contract)
		}
	}
	// 所有无正文的 GET/HEAD/OPTIONS 形状都必须按 §3.6 第 4 条期望 absent：
	// 只看四个显式形状会让其余 GET 形状落到 default，被误期望成 available(0 bytes)。
	withoutBody := 0
	for _, item := range cases {
		if methodRejectsBody(item.Method) && len(item.WireBody) == 0 {
			withoutBody++
			if len(item.ExpectRequest.Alternatives) != 1 ||
				item.ExpectRequest.Alternatives[0].State != "absent" {
				t.Fatalf("%s request expectation = %+v, want absent", item.Shape, item.ExpectRequest)
			}
		}
	}
	if withoutBody < 10 {
		t.Fatalf("corpus has only %d bodyless GET/HEAD/OPTIONS shapes", withoutBody)
	}
	// GET 带正文：Whistle 不转发也不记录（hasRequestBody），w2x 如实标 incomplete。
	getWithBody := byShape[string(shapeGetWithBody)]
	if len(getWithBody.ExpectRequest.Alternatives) != 1 ||
		getWithBody.ExpectRequest.Alternatives[0].State != "unavailable" ||
		getWithBody.ExpectRequest.Alternatives[0].Reason != "body-missing" ||
		getWithBody.ExpectState.State != "incomplete" {
		t.Fatalf("get-with-body expectation = %+v / %+v", getWithBody.ExpectRequest, getWithBody.ExpectState)
	}
	if len(getWithBody.ForwardedBody()) != 0 || len(getWithBody.WireBody) == 0 {
		t.Fatalf("get-with-body forwarded=%d wire=%d, want 0 forwarded",
			len(getWithBody.ForwardedBody()), len(getWithBody.WireBody))
	}
	if !strings.Contains(getWithBody.ExpectRequest.Contract, "common.js:1647-1660") {
		t.Fatalf("get-with-body contract = %q", getWithBody.ExpectRequest.Contract)
	}
	// 零长正文：产品修复（cp5-emptybody）后只接受 empty + complete；修复合入前 harness 会失败。
	for _, shape := range []string{
		string(shapePostEmpty), string(shapeDeleteEmpty),
		string(shapeGetEmptyResponse), string(shapeGetRedirect),
	} {
		item := byShape[shape]
		expectation := item.ExpectRequest
		if shape == string(shapeGetEmptyResponse) || shape == string(shapeGetRedirect) {
			expectation = item.ExpectResponse
		}
		if expectation.Uncertain || len(expectation.Alternatives) != 1 ||
			expectation.Alternatives[0].State != "empty" ||
			expectation.Alternatives[0].ExpectedState != "complete" {
			t.Fatalf("%s expectation = %+v, want only empty + complete", shape, expectation)
		}
		if item.ExpectState.State != "complete" {
			t.Fatalf("%s state = %q, want complete", shape, item.ExpectState.State)
		}
	}
}

// TestBuildCorrectnessBatchIsDeterministic 覆盖账本字节的确定性（同一输入同一 sha）。
func TestBuildCorrectnessBatchIsDeterministic(t *testing.T) {
	first := BuildCorrectnessBatch("run01", "c8", 40, correctnessBulkShapes())
	second := BuildCorrectnessBatch("run01", "c8", 40, correctnessBulkShapes())
	if len(first) != len(second) {
		t.Fatalf("batch sizes differ: %d vs %d", len(first), len(second))
	}
	for index := range first {
		if sha256Hex(first[index].WireBody) != sha256Hex(second[index].WireBody) {
			t.Fatalf("case %d wire body is not deterministic", index)
		}
		if first[index].ID != second[index].ID || first[index].Path != second[index].Path {
			t.Fatalf("case %d identity is not deterministic", index)
		}
	}
}
