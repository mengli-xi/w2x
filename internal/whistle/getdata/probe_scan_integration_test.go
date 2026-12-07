//go:build integration && unix

package getdata_test

// 本文件是 WP0 探针 4（扫描边界）的实现：缓存清理期间的 cursor 行为、URL 过滤翻页在
// 扫描中插入新请求后是否漏项，以及 startTime+composerReqId 能否在一次请求里兼作锚点存在性检查。

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// probeAllIDs 用分页读取当前缓存里的全部 ID。
func probeAllIDs(t *testing.T, controlURL string) []string {
	t.Helper()
	var all []string
	cursor := "0"
	for page := 0; page < 50; page++ {
		envelope := probeGetData(t, controlURL,
			"count=100&startTime="+url.QueryEscape(cursor))
		ids := probeEnvelopeIDs(t, envelope, "newIds")
		if len(ids) == 0 {
			return all
		}
		all = append(all, ids...)
		cursor = ids[len(ids)-1]
	}
	t.Fatalf("分页没有收敛，超过 50 页")
	return nil
}

// TestProbeScanBoundary 观察缓存清理与锚点语义。
func TestProbeScanBoundary(t *testing.T) {
	// Whistle 2.10.9 自己在 lib/util/data-server.js:10-12 把 reqCacheSize 下限钳到 600，
	// 因此不存在“比 600 更小的测试缓存”；清理阈值是 3×容量（1800 条），保留 2×容量。
	const cacheSize = 600
	instance := startWhistleWithOptions(t, whistleOptions{requestCacheSize: cacheSize})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = w.Write([]byte("scan-ok:" + r.URL.Path))
	}))
	t.Cleanup(fixture.Close)

	controlURL := instance.controlURL
	send := func(path string) {
		t.Helper()
		status, _, err := probeSend(t, proxy, http.MethodGet, fixture.URL+path, nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("发送 %s 失败: status=%d err=%v", path, status, err)
		}
	}
	sendMany := func(prefix string, from, to int) {
		t.Helper()
		for index := from; index < to; index++ {
			send(fmt.Sprintf("%s/%04d", prefix, index))
		}
	}

	t.Run("url filtered paging covers requests inserted mid scan", func(t *testing.T) {
		send("/probe/hit/1")
		send("/probe/miss/1")
		send("/probe/hit/2")
		send("/probe/miss/2")
		send("/probe/hit/3")
		send("/probe/miss/3")

		page1 := probeGetData(t, controlURL, "count=2&startTime=0&url="+url.QueryEscape("/probe/hit/"))
		page1IDs := probeEnvelopeIDs(t, page1, "newIds")
		lastID := probeEnvelopeString(t, page1, "lastId")
		t.Logf("第一页 ids=%v lastId=%q endId=%q", page1IDs, lastID, probeEnvelopeString(t, page1, "endId"))
		if len(page1IDs) != 2 || lastID != page1IDs[1] {
			t.Fatalf("第一页形状异常: ids=%v lastId=%q", page1IDs, lastID)
		}

		send("/probe/miss/4")
		send("/probe/hit/4")

		page2 := probeGetData(t, controlURL,
			"count=2&startTime="+url.QueryEscape(lastID)+"&url="+url.QueryEscape("/probe/hit/"))
		page2IDs := probeEnvelopeIDs(t, page2, "newIds")
		t.Logf("插入新请求后的第二页 ids=%v lastId=%q", page2IDs, probeEnvelopeString(t, page2, "lastId"))
		if len(page2IDs) != 2 {
			t.Fatalf("第二页应覆盖 hit3 与扫描期间插入的 hit4，实际 %v", page2IDs)
		}

		// 覆盖性核对：全量过滤读取得到的命中集合与分页集合一致。
		full := probeGetData(t, controlURL, "count=100&startTime=0&url="+url.QueryEscape("/probe/hit/"))
		fullIDs := probeEnvelopeIDs(t, full, "newIds")
		seen := append(append([]string{}, page1IDs...), page2IDs...)
		if len(fullIDs) != len(seen) {
			t.Fatalf("分页命中 %v 与全量命中 %v 数量不同", seen, fullIDs)
		}
		for index := range fullIDs {
			if fullIDs[index] != seen[index] {
				t.Fatalf("分页与全量命中顺序不同: %v vs %v", seen, fullIDs)
			}
		}
	})

	// 把缓存灌到 3× 容量以上，触发 clearCache 的强制截断（保留 2× 容量）。
	fillTarget := 3*cacheSize + 1
	sendMany("/probe/fill", 0, fillTarget)

	allIDs := probeAllIDs(t, controlURL)
	t.Logf("截断前缓存可见 ID 数=%d（灌入 %d 条）", len(allIDs), fillTarget+8)
	if len(allIDs) < 3*cacheSize {
		t.Fatalf("截断前可见 ID 只有 %d 条，未达到触发条件", len(allIDs))
	}
	anchor := allIDs[10]
	firstID := allIDs[0]
	t.Logf("选定 anchor=%q（第一个 ID=%q）", anchor, firstID)

	deadline := time.Now().Add(60 * time.Second)
	evicted := false
	for time.Now().Before(deadline) {
		probe := probeGetData(t, controlURL, "startTime=-1&composerReqId="+url.QueryEscape(anchor))
		// composerTime 在 data 对象内部（proxy.getData 的返回值），不是信封顶层。
		if _, present := probeDataObject(t, probe)["composerTime"].(map[string]any); !present {
			evicted = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !evicted {
		t.Fatalf("60s 内缓存没有被清理（anchor=%q 仍可见）", anchor)
	}
	retained := probeAllIDs(t, controlURL)
	t.Logf("截断后缓存可见 ID 数=%d，第一个 ID=%q", len(retained), retained[0])
	if len(retained) >= len(allIDs) {
		t.Fatalf("清理后可见 ID 数没有下降: %d -> %d", len(allIDs), len(retained))
	}
	for _, id := range retained {
		if id == anchor {
			t.Fatalf("anchor 仍在缓存里，清理没有覆盖它")
		}
	}
	if retained[0] <= anchor {
		t.Fatalf("保留窗口的起点 %q 不大于被淘汰的 anchor %q", retained[0], anchor)
	}
	// 被淘汰区间里有多少条请求在缓存中彻底消失：这正是没有账本时无法补偿的缺口。
	lost := 0
	for _, id := range allIDs {
		if id <= anchor {
			continue
		}
		if id < retained[0] {
			lost++
		}
	}
	t.Logf("anchor 与保留窗口起点之间消失的已观察请求数=%d（Whistle 不提供缺口字段）", lost)
	if lost == 0 {
		t.Fatalf("清理没有造成可观察的缺口，场景不成立")
	}
	if len(retained) >= 3*cacheSize {
		t.Fatalf("清理后仍有 %d 条，未降到 2×容量附近", len(retained))
	}

	t.Run("evicted cursor restarts at retained window", func(t *testing.T) {
		envelope := probeGetData(t, controlURL,
			"count=2&startTime="+url.QueryEscape(anchor)+"&url="+url.QueryEscape("/probe/fill/"))
		ids := probeEnvelopeIDs(t, envelope, "newIds")
		t.Logf("用被淘汰的 cursor 读一页：ids=%v lastId=%q endId=%q",
			ids, probeEnvelopeString(t, envelope, "lastId"), probeEnvelopeString(t, envelope, "endId"))
		if len(ids) == 0 {
			t.Fatalf("被淘汰 cursor 返回空页；源码 getIds 会从缓存开头重启")
		}
		for _, id := range ids {
			if id <= anchor {
				t.Fatalf("返回了不晚于 anchor 的记录 %q（重复或回退）", id)
			}
		}
		if ids[0] != retained[0] {
			t.Logf("返回的起点 %q 与保留窗口起点 %q 不同", ids[0], retained[0])
		}
	})

	t.Run("combined cursor and composerReqId anchor", func(t *testing.T) {
		alive := retained[0]
		envelope := probeGetData(t, controlURL, "count=2&startTime="+url.QueryEscape(alive)+
			"&composerReqId="+url.QueryEscape(alive))
		ids := probeEnvelopeIDs(t, envelope, "newIds")
		composerTime, present := probeDataObject(t, envelope)["composerTime"].(map[string]any)
		t.Logf("存活锚点同请求：newIds=%v composerTime=%v", ids, composerTime)
		if !present {
			t.Fatalf("同一次请求没有返回存活锚点的 composerTime")
		}
		if len(ids) != 2 {
			t.Fatalf("同一次请求没有正常翻页: %v", ids)
		}
		if _, ok := composerTime["startTime"]; !ok {
			t.Fatalf("composerTime 缺少 startTime: %v", composerTime)
		}

		evictedEnvelope := probeGetData(t, controlURL, "count=2&startTime="+url.QueryEscape(anchor)+
			"&composerReqId="+url.QueryEscape(anchor))
		evictedIDs := probeEnvelopeIDs(t, evictedEnvelope, "newIds")
		_, evictedPresent := probeDataObject(t, evictedEnvelope)["composerTime"].(map[string]any)
		t.Logf("被淘汰锚点同请求：newIds=%v composerTime 出现=%t", evictedIDs, evictedPresent)
		if evictedPresent {
			t.Fatalf("被淘汰锚点仍返回 composerTime，不能当作存在性检查")
		}
		if len(evictedIDs) == 0 {
			t.Fatalf("被淘汰锚点没有翻页结果，与 getIds 的重启行为不符")
		}
	})
}
