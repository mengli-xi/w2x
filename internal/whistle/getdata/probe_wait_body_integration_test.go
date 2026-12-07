//go:build integration && unix

package getdata_test

// 本文件实现检查点 4 契约探针 C4（压缩正文晚于 endTime 可见的延迟分布）与
// C10（SSE / 长流式响应在 endTime 之前正文是否随轮询增长）。
//
// 断言只覆盖能从 Whistle 2.10.9 源码直接确定的行为；延迟分布本身是宿主机实测数据，
// 只做有界断言（3s 内必须出现）并打印 p50/p99/max。

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// probeWaitDeflateEncode 返回 zlib（deflate）编码后的字节。
//
// Whistle 对 content-encoding: deflate 先试 zlib 的 inflate，失败再试 inflateRaw
// （lib/util/zlib.js:82-95），所以这里用标准 zlib 包装即可。
func probeWaitDeflateEncode(data []byte) []byte {
	var buffer bytes.Buffer
	writer := zlib.NewWriter(&buffer)
	_, _ = writer.Write(data)
	_ = writer.Close()
	return buffer.Bytes()
}

// probeWaitWriteChunked 分两段写出正文并 flush，制造 chunked（无 content-length）响应。
//
// 中间让出 3ms：既保证 Whistle 至少收到两个 chunk（res.size 累计、正文分阶段可写），
// 又不至于把单轮探针拖慢到影响 200 轮统计。
func probeWaitWriteChunked(w http.ResponseWriter, body []byte) {
	half := len(body) / 2
	_, _ = w.Write(body[:half])
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	time.Sleep(3 * time.Millisecond)
	_, _ = w.Write(body[half:])
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

// probeWaitCompressedFixture 提供 C4 需要的压缩响应形态。
//
// 正文由 size 参数确定性地生成（probeWaitCompressibleFill），测试侧能重算出同一份
// 明文来核对解压结果，不需要把正文写进日志。
func probeWaitCompressedFixture(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size, err := strconv.Atoi(r.URL.Query().Get("size"))
		if err != nil || size <= 0 {
			http.Error(w, "bad size", http.StatusBadRequest)
			return
		}
		payload := probeWaitCompressibleFill(size, int64(size))
		w.Header().Set("content-type", "application/octet-stream")
		// 精确匹配路径：用前缀匹配会把 /c4/gzip-nomagic 误当成 /c4/gzip，
		// 探针就测不到“声明 gzip 但正文不是 gzip”的分支。
		switch r.URL.Path {
		case "/c4/gzip-cl":
			encoded := gzipEncode(payload)
			w.Header().Set("content-encoding", "gzip")
			w.Header().Set("content-length", strconv.Itoa(len(encoded)))
			_, _ = w.Write(encoded)
		case "/c4/gzip":
			w.Header().Set("content-encoding", "gzip")
			probeWaitWriteChunked(w, gzipEncode(payload))
		case "/c4/deflate-cl":
			encoded := probeWaitDeflateEncode(payload)
			w.Header().Set("content-encoding", "deflate")
			w.Header().Set("content-length", strconv.Itoa(len(encoded)))
			_, _ = w.Write(encoded)
		case "/c4/deflate":
			w.Header().Set("content-encoding", "deflate")
			probeWaitWriteChunked(w, probeWaitDeflateEncode(payload))
		case "/c4/gzip-nomagic":
			// 声明 gzip 但正文不是 gzip：zlib.unzip 检查魔数后直接 return true，
			// 回调同步执行（lib/util/zlib.js:57-63），因此 res.hasGzipError 为 true。
			w.Header().Set("content-encoding", "gzip")
			w.Header().Set("content-type", "text/plain")
			_, _ = w.Write([]byte("plain-bytes-with-gzip-header"))
		case "/c4/br":
			// 声明 br 但正文不是 brotli：若运行时有 BrotliDecompress，解压失败会把
			// 错误栈写进 res.body（lib/inspectors/data.js:395-410）；没有则走 noop。
			w.Header().Set("content-encoding", "br")
			w.Header().Set("content-type", "text/plain")
			_, _ = w.Write([]byte("not-a-brotli-body"))
		default:
			http.Error(w, "unknown path", http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// TestProbeWaitBodyArrival 验证 C4：压缩正文晚于 endTime 可见的延迟分布。
//
// 源码依据：
//   - endTime 由 res 'finish' 事件先写（lib/inspectors/data.js:400-411 的 setEndTime）；
//   - 解压是异步的（lib/util/zlib.js:4-6 的 async-limiter，并发 10），
//     正文与 unzipSize 在解压回调里才写入（data.js:395-410）；
//   - 正文一旦被整段丢弃（resBody=false），后续 chunk 不再累加（data.js:366-380），
//     之后不会重新出现 base64。
func TestProbeWaitBodyArrival(t *testing.T) {
	instance := startWhistle(t)
	proxy := probeWaitClient(t, instance)
	controlURL := instance.controlURL
	fixture := probeWaitCompressedFixture(t)

	type variant struct {
		name      string
		path      string
		exactSize bool
	}
	variants := []variant{
		{name: "gzip-chunked", path: "/c4/gzip"},
		{name: "gzip-content-length", path: "/c4/gzip-cl", exactSize: true},
		{name: "deflate-chunked", path: "/c4/deflate"},
		{name: "deflate-content-length", path: "/c4/deflate-cl", exactSize: true},
	}
	sizes := []int{1024, 32 * 1024, 256 * 1024, 1024 * 1024}
	const roundsPerCombo = 13

	latencies := map[string][]time.Duration{}
	lateRounds := map[string]int{}
	unzipSizeMissing := map[string]int{}
	totalRounds := 0

	for _, item := range variants {
		for _, size := range sizes {
			want := probeWaitCompressibleFill(size, int64(size))
			for round := 0; round < roundsPerCombo; round++ {
				totalRounds++
				marker := probeMarker(fmt.Sprintf("c4-%s-%d", item.name, size))
				target := fmt.Sprintf("%s%s?%s&size=%d", fixture.URL, item.path, marker, size)
				status, _, err := probeSend(t, proxy, http.MethodGet, target, nil, nil)
				if err != nil || status != http.StatusOK {
					t.Fatalf("第 %d 轮 %s 请求失败: status=%d err=%v", round, item.name, status, err)
				}
				firstReadAt := time.Now()
				envelope := probeGetData(t, controlURL,
					"startSvrLogTime=-3&count=100&startTime=0&url="+url.QueryEscape(marker))
				records := probeDataRecords(t, envelope)
				if len(records) != 1 {
					t.Fatalf("第 %d 轮 %s 的记录数=%d", round, item.name, len(records))
				}
				record := records[0]
				id, _ := probeString(record, "id")
				endTime, hasEnd := probeNumber(record, "endTime")
				if !hasEnd {
					t.Fatalf("第 %d 轮 %s 读取时没有 endTime", round, item.name)
				}
				resSize, _ := probeSideNumber(record, "res", "size")
				state := probeWaitBodyState(record, "res")
				if item.exactSize {
					// res.size 是上游写出的（压缩后）字节数，不是解压后的长度。
					encodedLen := int64(len(gzipEncode(want)))
					if strings.HasPrefix(item.path, "/c4/deflate") {
						encodedLen = int64(len(probeWaitDeflateEncode(want)))
					}
					if resSize != encodedLen {
						t.Fatalf("第 %d 轮 %s res.size=%d，期望压缩后 %d 字节", round, item.name, resSize, encodedLen)
					}
				}
				bodySeenAt := firstReadAt
				if state == "missing" {
					lateRounds[item.name]++
					deadline := time.Now().Add(3 * time.Second)
					for {
						again := probeWaitRefreshIDs(t, controlURL, []string{id}, nil)
						candidate, ok := probeWaitRecordInEnvelope(again, id)
						if ok {
							if probeWaitBodyState(candidate, "res") != "missing" {
								record = candidate
								bodySeenAt = time.Now()
								break
							}
						}
						if time.Now().After(deadline) {
							t.Fatalf("第 %d 轮 %s：endTime 已出现但 3s 内正文没有出现（记录 %s）", round, item.name, id)
						}
						time.Sleep(5 * time.Millisecond)
					}
				}
				finalState := probeWaitBodyState(record, "res")
				if strings.HasPrefix(finalState, "bool(false)") || finalState == "null" {
					t.Fatalf("第 %d 轮 %s 的 res.body 是 %s（%d 字节正文在上限内，不应被丢弃）",
						round, item.name, finalState, size)
				}
				decoded, ok := probeDecodeBase64(t, record, "res", "base64")
				if !ok {
					t.Fatalf("第 %d 轮 %s 没有 base64（状态 %s）", round, item.name, finalState)
				}
				if !probeWaitBytesEqual(t, decoded, want) {
					t.Fatalf("第 %d 轮 %s 解压结果与原文不一致", round, item.name)
				}
				latency := bodySeenAt.Sub(time.UnixMilli(endTime))
				if latency < 0 {
					latency = 0
				}
				latencies[item.name] = append(latencies[item.name], latency)
				if _, ok := probeSideField(record, "res", "unzipSize"); !ok {
					unzipSizeMissing[item.name]++
				}
			}
		}
	}

	if totalRounds < 200 {
		t.Fatalf("总轮数=%d，探针要求至少 200 轮", totalRounds)
	}
	for _, item := range variants {
		sorted := probeWaitSortedDurations(latencies[item.name])
		if len(sorted) == 0 {
			t.Fatalf("%s 没有采集到延迟样本", item.name)
		}
		t.Logf("%s：%d 轮，其中首读即见正文 %d 轮、晚到 %d 轮，无 unzipSize %d 轮；"+
			"endTime→正文可见 p50=%s p99=%s max=%s",
			item.name, len(sorted), len(sorted)-lateRounds[item.name], lateRounds[item.name],
			unzipSizeMissing[item.name],
			probeWaitPercentile(sorted, 0.50), probeWaitPercentile(sorted, 0.99), sorted[len(sorted)-1])
	}

	t.Run("gzip header without gzip magic sets hasGzipError", func(t *testing.T) {
		marker := probeMarker("c4-nomagic")
		status, _, err := probeSend(t, proxy, http.MethodGet,
			fmt.Sprintf("%s/c4/gzip-nomagic?%s&size=1024", fixture.URL, marker), nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("gzip-nomagic 请求失败: status=%d err=%v", status, err)
		}
		records := probeWaitRecords(t, controlURL, marker, probeRecordTimeout, nil)
		id, _ := probeString(records[0], "id")
		record := probeWaitBodySettled(t, controlURL, id, 3*time.Second)
		probeLog(t, "gzip 魔数不匹配的记录摘要", probeWaitDescribeRecord(record))
		// lib/util/zlib.js:57-63：魔数不匹配时 callback(null, 原body) 后 return true，
		// 这个返回值被赋给 res.hasGzipError（lib/inspectors/data.js:395）。
		hasError, ok := probeSideField(record, "res", "hasGzipError")
		if !ok {
			t.Fatalf("gzip 魔数不匹配却没有 res.hasGzipError")
		}
		if flag, isBool := hasError.(bool); !isBool || !flag {
			t.Fatalf("res.hasGzipError=%v，期望 true", hasError)
		}
		decoded, ok := probeDecodeBase64(t, record, "res", "base64")
		if !ok {
			t.Fatalf("gzip 魔数不匹配时正文应保留为原始字节的 base64（状态 %s）",
				probeWaitBodyState(record, "res"))
		}
		if string(decoded) != "plain-bytes-with-gzip-header" {
			t.Fatalf("gzip 魔数不匹配的正文=%q，期望原始字节", string(decoded))
		}
		// setUnzipSize 只在解压后长度与 res.size 不同时才写（lib/inspectors/data.js:211-215）。
		if _, ok := probeSideField(record, "res", "unzipSize"); ok {
			t.Fatalf("魔数不匹配时没有解压，却出现了 unzipSize")
		}
	})

	t.Run("br body without brotli payload", func(t *testing.T) {
		marker := probeMarker("c4-br")
		status, _, err := probeSend(t, proxy, http.MethodGet,
			fmt.Sprintf("%s/c4/br?%s&size=1024", fixture.URL, marker), nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("br 请求失败: status=%d err=%v", status, err)
		}
		records := probeWaitRecords(t, controlURL, marker, probeRecordTimeout, nil)
		id, _ := probeString(records[0], "id")
		record := probeWaitBodySettled(t, controlURL, id, 3*time.Second)
		probeLog(t, "声明 br 但正文不是 brotli 的记录摘要", probeWaitDescribeRecord(record))
		state := probeWaitBodyState(record, "res")
		switch {
		case strings.HasPrefix(state, "string("):
			// 走到了解压失败分支：正文是错误栈字符串，没有 base64；unzip 走 limiter.push，
			// 返回值是 undefined，所以也没有 hasGzipError。
			if _, ok := probeSideField(record, "res", "base64"); ok {
				t.Fatalf("br 解压失败的记录不应有 base64")
			}
			if _, ok := probeSideField(record, "res", "hasGzipError"); ok {
				t.Fatalf("br 解压失败却写了 hasGzipError（只有 gzip 魔数不匹配才返回 true）")
			}
			t.Logf("br 解压被尝试并失败（运行时有 BrotliDecompress），正文为错误栈字符串：%s", state)
		case strings.HasPrefix(state, "base64("):
			t.Logf("br 没有走解压（BrotliDecompress 不可用的 noop 分支），正文是原始字节：%s", state)
		default:
			t.Logf("br 记录的 res.body 状态=%s", state)
		}
	})

	t.Run("dropped body stays dropped", func(t *testing.T) {
		// 3 MiB 未压缩响应超过 MAX_SIZE=1 MiB（非 strict），Whistle 把 resBody 置为 false
		// 后不再累加（lib/inspectors/data.js:366-380），事后再读也不会变成 base64。
		big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body := probeFill(3*1024*1024, 7)
			w.Header().Set("content-type", "application/octet-stream")
			_, _ = w.Write(body)
		}))
		t.Cleanup(big.Close)
		marker := probeMarker("c4-dropped")
		status, _, err := probeSend(t, proxy, http.MethodGet, formURL(big.URL, "/c4/big", marker), nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("大正文请求失败: status=%d err=%v", status, err)
		}
		records := probeWaitRecords(t, controlURL, marker, probeRecordTimeout, nil)
		record := records[0]
		id, _ := probeString(record, "id")
		probeLog(t, "3MiB 响应记录摘要", probeWaitDescribeRecord(record))
		state := probeWaitBodyState(record, "res")
		if state != "bool(false)" {
			t.Fatalf("3MiB 响应的 res.body 状态=%s，期望 false", state)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			again := probeWaitRefreshIDs(t, controlURL, []string{id}, nil)
			candidate, ok := probeWaitRecordInEnvelope(again, id)
			if !ok {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			if next := probeWaitBodyState(candidate, "res"); next != state {
				t.Fatalf("body:false 之后状态变成了 %s（源码不会再写回正文）", next)
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Logf("2s 内 body:false 没有变成 base64")
	})
}

// probeWaitSSESample 是 SSE 记录的一次轮询快照。
type probeWaitSSESample struct {
	at         time.Duration
	size       int64
	hasEnd     bool
	hasStatus  bool
	bodyState  string
	bodyLength int
}

// TestProbeWaitSSEStreaming 验证 C10：SSE 记录在 endTime 之前正文是否随轮询增长。
//
// 源码依据（lib/inspectors/data.js:98-133、339-380）：
//   - content-type 为 text/event-stream 时 captureStream 被强制打开，res.size 每个 chunk 累加；
//   - isSse 为 true 时 resBody 交给 parseFrame：完整事件（以空行分隔）被切走，
//     只把最后一个不完整事件的残余留在 res.body，所以 base64 不是累计正文；
//   - endTime 只在流结束（res 'end'/'finish'）或出错时才写。
func TestProbeWaitSSEStreaming(t *testing.T) {
	instance := startWhistle(t)
	controlURL := instance.controlURL

	stop := make(chan struct{})
	stopOnce := sync.OnceFunc(func() { close(stop) })
	sse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.Header().Set("cache-control", "no-cache")
		flusher, _ := w.(http.Flusher)
		for index := 0; ; index++ {
			select {
			case <-r.Context().Done():
				return
			case <-stop:
				return
			default:
			}
			_, _ = fmt.Fprintf(w, "data: event-%03d\n\n", index)
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(30 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(func() {
		stopOnce()
		sse.Close()
	})

	marker := probeMarker("c10-sse")
	// 直接用 http.NewRequest 拼真实 URL，走 Whistle 代理读取流。
	streamDone := make(chan error, 1)
	client := &http.Client{Transport: probeTransport(t, instance), Timeout: 0}
	go func() {
		req, err := http.NewRequest(http.MethodGet, sse.URL+"/c10/sse?"+marker, nil)
		if err != nil {
			streamDone <- err
			return
		}
		response, err := client.Do(req)
		if err != nil {
			streamDone <- err
			return
		}
		defer response.Body.Close()
		_, err = io.Copy(io.Discard, response.Body)
		streamDone <- err
	}()

	// 等到记录出现（最多 10s）：SSE 的请求在途时记录已经可见。
	var id string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && id == "" {
		envelope := probeGetData(t, controlURL,
			"startSvrLogTime=-3&count=100&startTime=0&url="+url.QueryEscape(marker))
		for _, record := range probeDataRecords(t, envelope) {
			if value, ok := probeString(record, "id"); ok {
				id = value
			}
		}
		if id == "" {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if id == "" {
		t.Fatalf("10s 内没有出现 SSE 记录")
	}

	samples := make([]probeWaitSSESample, 0, 8)
	start := time.Now()
	for round := 0; round < 8; round++ {
		time.Sleep(120 * time.Millisecond)
		envelope := probeWaitRefreshIDs(t, controlURL, []string{id}, nil)
		record, ok := probeWaitRecordInEnvelope(envelope, id)
		if !ok {
			t.Fatalf("第 %d 次轮询读不到 SSE 记录 %s", round, id)
		}
		size, _ := probeSideNumber(record, "res", "size")
		_, hasEnd := probeNumber(record, "endTime")
		_, hasStatus := probeSideField(record, "res", "statusCode")
		bodyLength := probeWaitBodyBytes(t, record, "res")
		sample := probeWaitSSESample{
			at:         time.Since(start),
			size:       size,
			hasEnd:     hasEnd,
			hasStatus:  hasStatus,
			bodyState:  probeWaitBodyState(record, "res"),
			bodyLength: bodyLength,
		}
		samples = append(samples, sample)
		if round == 0 {
			probeLog(t, "SSE 首次轮询摘要", probeWaitDescribeRecord(record))
		}
	}
	probeLog(t, "SSE 轮询快照", samples)

	for index, sample := range samples {
		if sample.hasEnd {
			t.Fatalf("流式 SSE 在 endTime 之前就出现了 endTime（第 %d 次轮询）", index)
		}
		if sample.size <= 0 {
			t.Fatalf("第 %d 次轮询 res.size=%d，期望随事件增长", index, sample.size)
		}
		if index > 0 && sample.size < samples[index-1].size {
			t.Fatalf("res.size 回退：%d -> %d", samples[index-1].size, sample.size)
		}
		// 源码（lib/inspectors/data.js:344-351、395-407）：isSse 时 setResBody 只把残余
		// 交给 parseFrame，从不写 resData.body，所以 SSE 记录永远没有 body/base64，
		// 完整事件在 framesCache（get-data 的 frames 字段）。
		if sample.bodyState != "missing" {
			t.Fatalf("SSE 记录的 res.body 状态=%s，期望 missing", sample.bodyState)
		}
	}
	first := samples[0]
	last := samples[len(samples)-1]
	if last.size <= first.size {
		t.Fatalf("8 次轮询中 res.size 没有增长：%d -> %d", first.size, last.size)
	}
	t.Logf("SSE：res.size %d -> %d（%s 内），endTime 始终缺失，最后一次正文状态=%s",
		first.size, last.size, last.at-first.at, last.bodyState)

	// status -0 刷新：响应侧完整保留，请求侧删 headers。
	refreshBytes, refreshEnvelope := probeGetDataBytes(t, controlURL,
		"startSvrLogTime=-3&startTime=-1&ids="+url.QueryEscape(id)+"&status="+url.QueryEscape("-0"))
	record, ok := probeWaitRecordInEnvelope(refreshEnvelope, id)
	if !ok {
		t.Fatalf("-0 刷新没有返回 SSE 记录")
	}
	probeLog(t, "SSE 的 -0 刷新摘要", probeWaitDescribeRecord(record))
	// 对照：不带任何记录的空闲轮询只含固定元信息。SSE 的 -0 刷新若接近这个基线，
	// 说明刷新响应里没有累计的流式正文（parseFrame 把完整事件切走了）。
	baselineBytes := probeWaitResponseBytes(t, controlURL, "startSvrLogTime=-3&count=0&startTime=0")
	t.Logf("SSE 记录一次 -0 刷新的响应字节数=%d；空轮询基线=%d", refreshBytes, baselineBytes)
	if _, ok := probeSideField(record, "res", "headers"); !ok {
		t.Fatalf("-0 刷新删掉了 SSE 的响应 headers")
	}
	if _, ok := probeSideField(record, "req", "headers"); ok {
		t.Fatalf("-0 刷新没有删除 SSE 的请求 headers")
	}
	if state := probeWaitBodyState(record, "res"); state != "missing" {
		t.Fatalf("SSE 记录的 -0 刷新里出现了正文：%s（源码从不写这块正文）", state)
	}
	size, _ := probeSideNumber(record, "res", "size")
	if size != last.size && size < last.size {
		t.Logf("-0 刷新的 res.size=%d 小于上一轮 %d（刷新与轮询之间没有新的写入）", size, last.size)
	}
	if refreshBytes > baselineBytes+16384 {
		t.Fatalf("一次 SSE 记录的 -0 刷新响应=%d 字节，比空轮询基线 %d 多出 16KiB 以上",
			refreshBytes, baselineBytes)
	}

	// 完整 SSE 事件落在 framesCache：用 curReqId 读 frames，确认正文确实不在记录本身。
	framesEnvelope := probeGetData(t, controlURL,
		"startSvrLogTime=-3&startTime=-1&curReqId="+url.QueryEscape(id))
	pages := probeDataObject(t, framesEnvelope)
	rawFrames, ok := pages["frames"].([]any)
	if !ok || len(rawFrames) == 0 {
		t.Fatalf("SSE 记录读不到 frames（%s）", probeJSON(t, probeKeys(pages)))
	}
	totalFrameBytes := 0
	for index, raw := range rawFrames {
		frame, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("frames[%d] 不是对象", index)
		}
		base64Value, _ := frame["base64"].(string)
		if base64Value == "" {
			t.Fatalf("frames[%d] 没有 base64（字段=%s）", index, probeJSON(t, probeKeys(frame)))
		}
		decoded, err := base64.StdEncoding.DecodeString(base64Value)
		if err != nil {
			t.Fatalf("解码 frames[%d]: %v", index, err)
		}
		totalFrameBytes += len(decoded)
		if index == 0 {
			probeLog(t, "frames[0] 字段", probeKeys(frame))
		}
	}
	t.Logf("SSE 记录：frames=%d 条、解压后合计 %d 字节；res 里始终没有 body/base64", len(rawFrames), totalFrameBytes)

	// 结束流，观察终态字段。
	stopOnce()
	select {
	case err := <-streamDone:
		if err != nil {
			t.Logf("客户端结束 SSE 流时的错误=%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("关闭 SSE 上游后客户端没有退出")
	}
	terminalDeadline := time.Now().Add(10 * time.Second)
	var terminal map[string]any
	for time.Now().Before(terminalDeadline) {
		envelope := probeWaitRefreshIDs(t, controlURL, []string{id}, nil)
		candidate, ok := probeWaitRecordInEnvelope(envelope, id)
		if ok {
			if _, hasEnd := probeNumber(candidate, "endTime"); hasEnd {
				terminal = candidate
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if terminal == nil {
		t.Fatalf("SSE 流结束后 10s 内没有出现 endTime")
	}
	probeLog(t, "SSE 终态摘要", probeWaitDescribeRecord(terminal))
	if state := probeWaitBodyState(terminal, "res"); state != "missing" {
		t.Fatalf("SSE 终态的 res.body 状态=%s，期望 missing（源码从不写这块正文）", state)
	}
	t.Logf("SSE 终态依然是 missing：正文只能从 frames 取，不能从 res.base64 取")
}

// TestProbeWaitStreamingNonSSE 验证 C10 的对照组：非 SSE 的持续写出长响应。
//
// captureStream 只在 requestTime 尚未确定或显式 enable://captureStream 时打开
// （lib/inspectors/data.js:331-340），所以普通长响应在结束前 w2x 可能读不到累计正文。
// 这里只记录事实：res.size 是否增长、正文键是否缺失。
func TestProbeWaitStreamingNonSSE(t *testing.T) {
	instance := startWhistle(t)
	controlURL := instance.controlURL

	stop := make(chan struct{})
	stopOnce := sync.OnceFunc(func() { close(stop) })
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		flusher, _ := w.(http.Flusher)
		for index := 0; ; index++ {
			select {
			case <-r.Context().Done():
				return
			case <-stop:
				return
			default:
			}
			_, _ = fmt.Fprintf(w, "chunk-%03d;", index)
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(30 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(func() {
		stopOnce()
		fixture.Close()
	})

	marker := probeMarker("c10-plain")
	streamDone := make(chan error, 1)
	client := &http.Client{Transport: probeTransport(t, instance), Timeout: 0}
	go func() {
		request, err := http.NewRequest(http.MethodGet, fixture.URL+"/c10/plain?"+marker, nil)
		if err != nil {
			streamDone <- err
			return
		}
		response, err := client.Do(request)
		if err != nil {
			streamDone <- err
			return
		}
		defer response.Body.Close()
		_, err = io.Copy(io.Discard, response.Body)
		streamDone <- err
	}()

	var id string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && id == "" {
		envelope := probeGetData(t, controlURL,
			"startSvrLogTime=-3&count=100&startTime=0&url="+url.QueryEscape(marker))
		for _, record := range probeDataRecords(t, envelope) {
			if value, ok := probeString(record, "id"); ok {
				id = value
			}
		}
		if id == "" {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if id == "" {
		t.Fatalf("10s 内没有出现持续写出的记录")
	}

	states := make([]probeWaitSSESample, 0, 5)
	start := time.Now()
	for round := 0; round < 5; round++ {
		time.Sleep(120 * time.Millisecond)
		envelope := probeWaitRefreshIDs(t, controlURL, []string{id}, nil)
		record, ok := probeWaitRecordInEnvelope(envelope, id)
		if !ok {
			t.Fatalf("第 %d 次轮询读不到记录 %s", round, id)
		}
		size, _ := probeSideNumber(record, "res", "size")
		_, hasEnd := probeNumber(record, "endTime")
		states = append(states, probeWaitSSESample{
			at:         time.Since(start),
			size:       size,
			hasEnd:     hasEnd,
			bodyState:  probeWaitBodyState(record, "res"),
			bodyLength: probeWaitBodyBytes(t, record, "res"),
		})
	}
	probeLog(t, "非 SSE 持续写出的轮询快照", states)
	if states[len(states)-1].size <= states[0].size {
		t.Fatalf("非 SSE 长响应的 res.size 没有增长：%d -> %d",
			states[0].size, states[len(states)-1].size)
	}
	if states[0].hasEnd {
		t.Fatalf("流未结束时已经有 endTime")
	}
	stopOnce()
	select {
	case <-streamDone:
	case <-time.After(10 * time.Second):
		t.Fatalf("关闭上游后客户端没有退出")
	}
}
