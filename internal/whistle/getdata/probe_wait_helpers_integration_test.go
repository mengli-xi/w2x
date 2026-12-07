//go:build integration && unix

package getdata_test

// 本文件是检查点 4 契约探针（CP4-WP0：traffic wait 的新请求观察）的公共 helper。
//
// 探针在真实 Whistle 2.10.9 上直接读 get-data 的原始 JSON 信封，不经过
// internal/whistle/getdata 的严格解析：WP0 只记录上游事实，不改适配器、不实现 wait。
// 所有启动方式复用 integration_test.go 的 startWhistle 与临时 HOME/WHISTLE_PATH。

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// probeWaitBodyStates 把 req/res 的正文事实压成可安全打印的标签。
//
// 探针日志绝不能打印整段 base64：一条 1 MiB 正文的 base64 会撑爆测试输出。
// 这里只保留“键是否缺失 / false / null / 字符串 / base64 及其长度”这几种观察事实。
func probeWaitBodyState(record map[string]any, side string) string {
	nested, ok := record[side].(map[string]any)
	if !ok {
		return "no-" + side
	}
	body, present := nested["body"]
	base64Value, hasBase64 := nested["base64"]
	_, hasBase64 = base64Value.(string)
	if !present && !hasBase64 {
		return "missing"
	}
	if hasBase64 {
		if text, ok := base64Value.(string); ok {
			return fmt.Sprintf("base64(len=%d)", len(text))
		}
		return "base64(non-string)"
	}
	if body == nil {
		return "null"
	}
	if value, ok := body.(bool); ok {
		return fmt.Sprintf("bool(%t)", value)
	}
	if text, ok := body.(string); ok {
		// 中断占位符与解压错误栈都是字符串；只打印长度与是否等于已知占位符。
		switch text {
		case "":
			return "string(empty)"
		case "aborted":
			return "string(aborted)"
		default:
			return fmt.Sprintf("string(len=%d)", len(text))
		}
	}
	return fmt.Sprintf("other(%T)", body)
}

// probeWaitDescribeRecord 生成一条不含正文的字段摘要，用于 t.Logf。
func probeWaitDescribeRecord(record map[string]any) map[string]any {
	summary := map[string]any{
		"$": probeKeys(record),
	}
	for _, key := range []string{"id", "url", "startTime", "endTime", "statusCode", "reqError", "resError", "captureError", "isHttps", "isSse", "fc"} {
		if value, ok := record[key]; ok {
			summary[key] = value
		}
	}
	for _, side := range []string{"req", "res"} {
		nested, ok := record[side].(map[string]any)
		if !ok {
			summary[side] = "<非对象>"
			continue
		}
		sideSummary := map[string]any{
			"$":    probeKeys(nested),
			"body": probeWaitBodyState(record, side),
		}
		for _, key := range []string{"method", "statusCode", "size", "unzipSize", "hasGzipError", "preLen"} {
			if value, ok := nested[key]; ok {
				sideSummary[key] = value
			}
		}
		if headers, ok := nested["headers"].(map[string]any); ok {
			sideSummary["headers"] = probeKeys(headers)
		}
		summary[side] = sideSummary
	}
	return summary
}

// probeWaitClient 返回走测试实例代理的客户端：禁用自动解压，探针才能看到上游原始压缩字节。
func probeWaitClient(t *testing.T, instance *whistleInstance) *http.Client {
	t.Helper()
	return &http.Client{Transport: probeTransport(t, instance), Timeout: 60 * time.Second}
}

// probeWaitRecordInEnvelope 从信封的 data.data 里按 ID 取记录；缺失时返回 nil,false。
func probeWaitRecordInEnvelope(envelope map[string]any, id string) (map[string]any, bool) {
	inner, ok := envelope["data"].(map[string]any)
	if !ok {
		return nil, false
	}
	records, ok := inner["data"].(map[string]any)
	if !ok {
		return nil, false
	}
	record, ok := records[id].(map[string]any)
	return record, ok
}

// probeWaitRefreshIDs 用 ids 刷新（可带 status）读取若干记录，返回信封。
//
// 固定带 startTime=-1：不带游标时 getIds 缺省会返回末尾 count 条记录及其完整正文
// （lib/util/data-server.js:228-231），在 1 MiB 正文的探针里会让每次刷新变成几十 MB。
// 这也正是适配器 KindRefresh 的形状（internal/whistle/getdata/request.go）。
func probeWaitRefreshIDs(t *testing.T, controlURL string, ids []string, statuses []string) map[string]any {
	t.Helper()
	query := "startSvrLogTime=-3&startTime=-1&ids=" + url.QueryEscape(strings.Join(ids, ","))
	if len(statuses) > 0 {
		query += "&status=" + url.QueryEscape(strings.Join(statuses, ","))
	}
	return probeGetData(t, controlURL, query)
}

// probeWaitBodySettled 轮询一条记录，直到 res 的正文状态不再是 missing 或者超时。
//
// 正文是分阶段写入的：res 'finish' 先写 endTime，正文要等 unzip 回调。探针必须按
// 明确条件等待，不能用固定 sleep 猜。
func probeWaitBodySettled(t *testing.T, controlURL, id string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last map[string]any
	for {
		envelope := probeWaitRefreshIDs(t, controlURL, []string{id}, nil)
		record, ok := probeWaitRecordInEnvelope(envelope, id)
		if ok {
			last = record
			if probeWaitBodyState(record, "res") != "missing" {
				return record
			}
		}
		if time.Now().After(deadline) {
			if last == nil {
				t.Fatalf("%s 在 %s 内读不到记录", id, timeout)
			}
			t.Logf("%s 在 %s 内 res 正文一直是 missing", id, timeout)
			return last
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// probeWaitIdentity 提取 get-data 信封里可用于绑定源实例身份的服务端字段。
//
// 2.10.9 的身份信息在信封顶层 `server` 对象（biz/webui/cgi-bin/util.js 的 getServerInfo）
// 与顶层 version/wName；pid 是处理该请求的 node 进程。
func probeWaitIdentity(t *testing.T, envelope map[string]any) map[string]any {
	t.Helper()
	identity := map[string]any{}
	if version, ok := envelope["version"]; ok {
		identity["version"] = version
	}
	if name, ok := envelope["wName"]; ok {
		identity["wName"] = name
	}
	server, ok := envelope["server"].(map[string]any)
	if !ok {
		identity["server"] = "<非对象>"
		return identity
	}
	identity["server.keys"] = probeKeys(server)
	for _, key := range []string{"pid", "port", "realPort", "httpPort", "httpsPort", "whistleId", "nodeVersion", "baseDir", "mac", "host"} {
		if value, ok := server[key]; ok {
			identity[key] = value
		}
	}
	return identity
}

// probeWaitPercentile 返回已排序切片的 p 分位值（p 取 0..1）；空切片返回 0。
func probeWaitPercentile(sorted []time.Duration, fraction float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	index := int(float64(len(sorted)-1) * fraction)
	if index < 0 {
		index = 0
	}
	if index >= len(sorted) {
		index = len(sorted) - 1
	}
	return sorted[index]
}

// probeWaitCompressibleFill 生成“一半随机、一半全零”的正文。
//
// 全随机数据压缩后不会变小：1 MiB 随机正文的 gzip 结果会略超 1 MiB，触发 Whistle 的
// 正文上限（lib/inspectors/data.js:8-10）导致 body:false，测不到“正文晚到”。
// 一半零一半随机让压缩后稳定落在上限以内，同时仍远大于单次写入的块大小。
func probeWaitCompressibleFill(size int, seed int64) []byte {
	source := rand.New(rand.NewSource(seed))
	payload := make([]byte, size)
	for offset := 0; offset < size; offset += 8192 {
		randomEnd := offset + 4096
		if randomEnd > size {
			randomEnd = size
		}
		_, _ = source.Read(payload[offset:randomEnd])
	}
	return payload
}

// probeWaitCPUTime 读取指定 PID 的累计 CPU 时间。
//
// 只用测试实例自己记录的 PID（cmd.Process.Pid），不做任何命令行模式匹配：宿主机上
// 常驻着用户自己的 Whistle。ps 不可执行时返回 ok=false，由调用方 skip 并写明原因，
// 不换成“测试专用”的身份/CPU 实现。
func probeWaitCPUTime(pid int) (time.Duration, bool, error) {
	output, err := exec.Command("ps", "-o", "cputime=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, false, err
	}
	text := strings.TrimSpace(string(output))
	if text == "" {
		return 0, false, fmt.Errorf("ps 对 PID %d 输出为空", pid)
	}
	parts := strings.Split(text, ":")
	seconds := 0.0
	for _, part := range parts {
		value, parseErr := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if parseErr != nil {
			return 0, false, fmt.Errorf("无法解析 ps cputime=%q: %v", text, parseErr)
		}
		seconds = seconds*60 + value
	}
	return time.Duration(seconds * float64(time.Second)), true, nil
}

// probeWaitRawQuery 发一次 get-data 并把失败原样返回给调用方（用于源实例不可用时的观测）。
func probeWaitRawQuery(controlURL, rawQuery string, timeout time.Duration) (map[string]any, error) {
	client := &http.Client{Timeout: timeout}
	response, err := client.Get(controlURL + "/cgi-bin/get-data?" + rawQuery)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	decoder := json.NewDecoder(response.Body)
	decoder.UseNumber()
	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		return nil, err
	}
	return body, nil
}

// probeWaitAllIDs 用分页读出当前缓存里的全部 ID（顺序即缓存顺序）。
func probeWaitAllIDs(t *testing.T, controlURL string) []string {
	t.Helper()
	return probeAllIDs(t, controlURL)
}

// probeWaitIndex 返回 ID 在顺序切片里的下标，缺失返回 -1。
func probeWaitIndex(order []string, id string) int {
	for index, item := range order {
		if item == id {
			return index
		}
	}
	return -1
}

// probeWaitSortedDurations 返回按升序副本，便于算分位数。
func probeWaitSortedDurations(values []time.Duration) []time.Duration {
	sorted := append([]time.Duration(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted
}

// probeWaitResponseBytes 读取一次 get-data 的实体字节数（identity 编码）。
func probeWaitResponseBytes(t *testing.T, controlURL, rawQuery string) int64 {
	t.Helper()
	size, _ := probeGetDataBytes(t, controlURL, rawQuery)
	return size
}

// probeWaitBodyBytes 解码记录某一侧的 base64，返回字节长度；没有 base64 时返回 -1。
func probeWaitBodyBytes(t *testing.T, record map[string]any, side string) int {
	t.Helper()
	decoded, ok := probeDecodeBase64(t, record, side, "base64")
	if !ok {
		return -1
	}
	return len(decoded)
}

// probeWaitSha 用 sha256 摘要正文，避免在日志里打印正文内容。
func probeWaitSha(t *testing.T, data []byte) string {
	t.Helper()
	return fmt.Sprintf("len=%d sha256=%x", len(data), sha256Sum(data))
}

// sha256Sum 返回正文的 sha256 摘要。
func sha256Sum(data []byte) [32]byte {
	return sha256.Sum256(data)
}

// probeWaitBytesEqual 比较两段正文（用于核对解压结果），失败时只报告长度与摘要。
func probeWaitBytesEqual(t *testing.T, got, want []byte) bool {
	t.Helper()
	if bytes.Equal(got, want) {
		return true
	}
	t.Logf("正文不一致：期望 %s，实际 %s", probeWaitSha(t, want), probeWaitSha(t, got))
	return false
}
