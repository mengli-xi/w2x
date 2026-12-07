//go:build integration && unix

package getdata_test

// 本文件是 WP0 探针 7（大页）的实现：开启 BigData 后单侧正文可达 16 MiB，
// 一页 100 条的响应字节数可能远超适配器默认的 64 MiB 上限。
//
// 这里只测量“一页实际有多大”，为“响应超过 64 MiB 时页大小减半”的策略提供数据；
// 探针不修改适配器，也不把测量结论当成容量承诺。

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"w2x/internal/whistle/control"
)

// TestProbeLargePage 测量大正文一页 get-data 响应的实际字节数。
func TestProbeLargePage(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{allowMultipleChoice: true, rulesEnabled: true})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 120 * time.Second}

	const bigBody = 8 * 1024 * 1024
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/bigdata/sixteen"):
			body := probeFill(16*1024*1024, 31)
			w.Header().Set("content-type", "application/octet-stream")
			w.Header().Set("content-length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
		case strings.HasPrefix(r.URL.Path, "/bigdata/twenty"):
			body := probeFill(20*1024*1024, 33)
			w.Header().Set("content-type", "application/octet-stream")
			w.Header().Set("content-length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
		case strings.HasPrefix(r.URL.Path, "/bigdata/small"):
			w.Header().Set("content-type", "text/plain")
			_, _ = w.Write([]byte("small-body:" + r.URL.Path))
		case strings.HasPrefix(r.URL.Path, "/bigdata/eight"):
			body := probeFill(bigBody, 29)
			w.Header().Set("content-type", "application/octet-stream")
			w.Header().Set("content-length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
		default:
			w.Header().Set("content-type", "text/plain")
			_, _ = w.Write([]byte("ok"))
		}
	}))
	t.Cleanup(fixture.Close)
	host, port := probeRootURL(t, fixture.URL)

	// enable://bigData 把单侧正文字节上限从 1 MiB 提升到 16 MiB（lib/inspectors/data.js:194-196）。
	client := probeControlClient(t, instance)
	probeWriteList(t, client, control.ManagedSessionListName,
		control.HTTPSInterceptBaseline+host+":"+port+" enable://bigData\n", true)

	fetch := func(path string) []byte {
		t.Helper()
		status, payload, err := probeSend(t, proxy, http.MethodGet, fixture.URL+path, nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("获取 %s 失败: status=%d err=%v", path, status, err)
		}
		return payload
	}

	// 先测小正文满页，作为“固定开销 + 单条元信息”的基线。
	for index := 0; index < 100; index++ {
		fetch(fmt.Sprintf("/bigdata/small/%03d", index))
	}
	smallBytes, smallEnvelope := probeGetDataBytes(t, instance.controlURL,
		"count=100&startTime=0&url="+url.QueryEscape("/bigdata/small/"))
	smallRecords := probeDataRecords(t, smallEnvelope)
	t.Logf("100 条小正文一页：响应 %d 字节，记录 %d 条，每条约 %d 字节",
		smallBytes, len(smallRecords), smallBytes/maxInt64(int64(len(smallRecords)), 1))

	// 8 MiB × 4 条：BigData 打开后正文完整保留，这是大页的真实来源。
	for index := 0; index < 4; index++ {
		payload := fetch(fmt.Sprintf("/bigdata/eight/%03d", index))
		if len(payload) != bigBody {
			t.Fatalf("8 MiB fixture 返回 %d 字节", len(payload))
		}
	}
	bigBytes, bigEnvelope := probeGetDataBytes(t, instance.controlURL,
		"count=100&startTime=0&url="+url.QueryEscape("/bigdata/eight/"))
	bigRecords := probeDataRecords(t, bigEnvelope)
	var storedBodies int64
	for _, record := range bigRecords {
		if size, ok := probeSideNumber(record, "res", "size"); ok {
			storedBodies += size
		}
	}
	t.Logf("4 条 8 MiB 正文一页：响应 %d 字节，记录 %d 条，正文合计 %d 字节，放大系数 %.3f",
		bigBytes, len(bigRecords), storedBodies, float64(bigBytes)/float64(maxInt64(storedBodies, 1)))
	if len(bigRecords) != 4 {
		t.Fatalf("大页记录数=%d，期望 4", len(bigRecords))
	}
	for _, record := range bigRecords {
		if body, ok := probeDecodeBase64(t, record, "res", "base64"); !ok || len(body) != bigBody {
			t.Fatalf("BigData 打开后 8 MiB 正文没有完整保留: len=%d", len(body))
		}
	}
	// 推算策略参数：如果一页 100 条都是 16 MiB 正文，响应量级会是多大。
	perRecord := float64(bigBytes) / float64(len(bigRecords))
	t.Logf("按每条 %.1f MiB 推算：100 条一页约 %.1f MiB，超过 64 MiB 的记录数阈值约 %.1f 条",
		perRecord/(1024*1024), perRecord*100/(1024*1024), 64*1024*1024/perRecord)

	// 单条 16 MiB：正好在上限上，仍应保留（源码判断是 size > BIG_DATA_SIZE）。
	sixteen := fetch("/bigdata/sixteen/one")
	if len(sixteen) != 16*1024*1024 {
		t.Fatalf("16 MiB fixture 返回 %d 字节", len(sixteen))
	}
	sixteenRecords := probeWaitRecords(t, instance.controlURL, "/bigdata/sixteen/", probeRecordTimeout,
		func(records []map[string]any) bool {
			_, ok := probeSideNumber(records[0], "res", "size")
			return ok
		})
	// 16 MiB 正文的 base64 会撑出 22 MB 日志，这里只打印字段名与长度。
	sixteenRes := mustObject(t, sixteenRecords[0], "res")
	t.Logf("16 MiB 响应记录 res 字段=%v size=%v", probeKeys(sixteenRes), sixteenRes["size"])
	if body, ok := sixteenRes["base64"].(string); ok {
		t.Logf("16 MiB 记录 base64 长度=%d", len(body))
	}
	if body, ok := probeDecodeBase64(t, sixteenRecords[0], "res", "base64"); !ok || len(body) != 16*1024*1024 {
		t.Fatalf("16 MiB 正文没有保留: len=%d", len(body))
	}

	// 单条 20 MiB：超过 BIG_DATA_SIZE，必须整段丢弃。
	twenty := fetch("/bigdata/twenty/one")
	if len(twenty) != 20*1024*1024 {
		t.Fatalf("20 MiB fixture 返回 %d 字节", len(twenty))
	}
	twentyRecords := probeWaitRecords(t, instance.controlURL, "/bigdata/twenty/", probeRecordTimeout,
		func(records []map[string]any) bool {
			_, ok := probeSideNumber(records[0], "res", "size")
			return ok
		})
	probeLog(t, "20 MiB 响应记录 res", twentyRecords[0]["res"])
	if _, ok := probeDecodeBase64(t, twentyRecords[0], "res", "base64"); ok {
		t.Fatalf("20 MiB 正文超过了 BigData 上限却被保留")
	}
}

// maxInt64 返回两个 int64 中较大的那个。
func maxInt64(left, right int64) int64 {
	if left > right {
		return left
	}
	return right
}
