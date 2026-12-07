//go:build integration && unix

package getdata_test

// 本文件实现检查点 4 契约探针 C1（发现请求 + composerReqId 锚点同请求）、
// C2（发现/刷新/锚点同时出现在一次请求里时 data 映射的覆盖关系）与
// C3（status=-0 刷新在各记录形态下保留哪些字段）。
//
// 断言只覆盖能从 Whistle 2.10.9 源码直接确定的行为（见各断言的源码依据），
// 其余取值用 t.Logf 原样打印，由契约文档按宿主机输出回填。探针不修改适配器，也不实现 wait。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// probeWaitLogPage 打印一页响应的关键形状（不含正文）。
func probeWaitLogPage(t *testing.T, label string, envelope map[string]any) {
	t.Helper()
	inner := probeDataObject(t, envelope)
	summary := map[string]any{"newIds": probeEnvelopeIDs(t, envelope, "newIds")}
	for _, key := range []string{"ids", "lastId", "endId", "hasNew", "composerTime"} {
		if value, ok := inner[key]; ok {
			summary[key] = value
		}
	}
	if records, ok := inner["data"].(map[string]any); ok {
		summary["data.keys"] = probeKeys(records)
	}
	t.Logf("%s: %s", label, probeJSON(t, summary))
}

// probeWaitPageQuery 拼一次发现页请求；composerAnchor 非空时同请求附带 composerReqId。
//
// 显式写 startSvrLogTime=-3，与适配器一致：否则每页会捎带服务端日志，字节数没有可比性。
func probeWaitPageQuery(cursor string, count int, urlFilter, composerAnchor string) string {
	params := url.Values{}
	params.Set("startSvrLogTime", "-3")
	params.Set("startTime", cursor)
	params.Set("count", fmt.Sprint(count))
	if urlFilter != "" {
		params.Set("url", urlFilter)
	}
	if composerAnchor != "" {
		params.Set("composerReqId", composerAnchor)
	}
	return params.Encode()
}

// probeWaitComposerTime 取出 data 对象里的 composerTime；缺失返回 nil。
//
// composerTime 在分页结果对象内部（proxy.getData 的返回值），不是信封顶层。
func probeWaitComposerTime(envelope map[string]any) map[string]any {
	inner, ok := envelope["data"].(map[string]any)
	if !ok {
		return nil
	}
	value, ok := inner["composerTime"].(map[string]any)
	if !ok {
		return nil
	}
	return value
}

// TestProbeWaitDiscoveryAnchor 验证 C1：带 url= 下推的发现请求与 composerReqId=<cursor> 同请求。
//
// 三处源码依据：
//   - newIds 由 getIds(startTime, count, lastRowId) 得到，过滤扫描只在这段候选上继续
//     （lib/util/data-server.js:228-241、919-937）；
//   - lastId 是 newIds 的最后一条（clearNetwork 时为 endId），所以没有命中时省略
//     （lib/util/data-server.js:986-987）；
//   - composerTime 是 getNetworkTime(options.composerReqId) 的独立查询，与 newIds 无关
//     （lib/util/data-server.js:864-873、977）。
func TestProbeWaitDiscoveryAnchor(t *testing.T) {
	instance := startWhistle(t)
	proxy := probeWaitClient(t, instance)
	fixture := startBodyFixture(t)
	controlURL := instance.controlURL

	send := func(path string) {
		t.Helper()
		status, _, err := probeSend(t, proxy, http.MethodGet, formURL(fixture.URL, path, probeMarker("c1")), nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("发送 %s 失败: status=%d err=%v", path, status, err)
		}
	}

	send("/c1/start/0")
	allIDs := probeWaitAllIDs(t, controlURL)
	if len(allIDs) != 1 {
		t.Fatalf("起点记录数=%d，期望 1", len(allIDs))
	}
	anchor := allIDs[len(allIDs)-1]
	t.Logf("起点 anchor=%q", anchor)

	// 刻意让缓存尾是一条不命中的记录：这样“命中但未满页”时 endId 晚于 lastId，
	// 才能同时观察 hasNew 与“推进只到 lastId、不跳到 endId”这两个事实。
	send("/c1/hit/1")
	send("/c1/miss/1")
	send("/c1/hit/2")
	send("/c1/miss/2")

	t.Run("hit with anchor in the same request", func(t *testing.T) {
		envelope := probeGetData(t, controlURL, probeWaitPageQuery(anchor, 10, "/c1/hit/", anchor))
		probeWaitLogPage(t, "命中", envelope)
		newIDs := probeEnvelopeIDs(t, envelope, "newIds")
		if len(newIDs) != 2 {
			t.Fatalf("命中数=%d，期望 2", len(newIDs))
		}
		// 过滤后 newIds 只含命中条目（lib/util/data-server.js:919-931）。
		for _, id := range newIDs {
			record, ok := probeWaitRecordInEnvelope(envelope, id)
			if !ok {
				t.Fatalf("data 里缺少 newIds 中的 %s", id)
			}
			recordURL, _ := probeString(record, "url")
			if !strings.Contains(recordURL, "/c1/hit/") {
				t.Fatalf("命中页返回了不匹配的记录 %s: %s", id, recordURL)
			}
		}
		if lastID := probeEnvelopeString(t, envelope, "lastId"); lastID != newIDs[len(newIDs)-1] {
			t.Fatalf("lastId=%q，期望最后一条命中 %q", lastID, newIDs[len(newIDs)-1])
		}
		endID := probeEnvelopeString(t, envelope, "endId")
		if endID == "" || endID == probeEnvelopeString(t, envelope, "lastId") {
			t.Fatalf("endId=%q 应存在且晚于 lastId（缓存尾是 miss 记录）", endID)
		}
		// hasNew = (lastNewId && endId !== lastNewId)（lib/util/data-server.js:968-970）。
		if value, ok := probeDataObject(t, envelope)["hasNew"].(bool); !ok || !value {
			t.Fatalf("hasNew=%v，期望 true（缓存尾是不命中的 miss2）", probeDataObject(t, envelope)["hasNew"])
		}
		composer := probeWaitComposerTime(envelope)
		if composer == nil {
			t.Fatalf("存活 anchor 没有返回 composerTime")
		}
		if _, ok := composer["startTime"]; !ok {
			t.Fatalf("composerTime 缺少 startTime: %s", probeJSON(t, composer))
		}
		if _, ok := composer["endTime"]; !ok {
			t.Fatalf("已终态 anchor 的 composerTime 缺少 endTime: %s", probeJSON(t, composer))
		}
		records, _ := probeDataObject(t, envelope)["data"].(map[string]any)
		if len(records) != len(newIDs) {
			t.Fatalf("data 里有 %d 条记录，newIds 有 %d 条", len(records), len(newIDs))
		}
	})

	t.Run("full page with anchor in the same request", func(t *testing.T) {
		send("/c1/hit/3")
		envelope := probeGetData(t, controlURL, probeWaitPageQuery(anchor, 2, "/c1/hit/", anchor))
		probeWaitLogPage(t, "满页第一页", envelope)
		newIDs := probeEnvelopeIDs(t, envelope, "newIds")
		if len(newIDs) != 2 {
			t.Fatalf("满页命中数=%d，期望 2", len(newIDs))
		}
		lastID := probeEnvelopeString(t, envelope, "lastId")
		if lastID != newIDs[len(newIDs)-1] {
			t.Fatalf("lastId=%q，期望 %q", lastID, newIDs[len(newIDs)-1])
		}
		if endID := probeEnvelopeString(t, envelope, "endId"); endID == "" || endID == lastID {
			t.Fatalf("endId=%q 应存在且不同于 lastId（本页还有未扫到的命中）", endID)
		}
		// 满页仍能同时拿到锚点存在性：这是 WP2 想用一次请求完成“续读 + 锚点核对”的前提。
		if probeWaitComposerTime(envelope) == nil {
			t.Fatalf("满页请求没有返回 composerTime")
		}

		// 续读：cursor 用 lastId，同时把它作为新的锚点。
		next := probeGetData(t, controlURL, probeWaitPageQuery(lastID, 2, "/c1/hit/", lastID))
		probeWaitLogPage(t, "满页续读", next)
		nextIDs := probeEnvelopeIDs(t, next, "newIds")
		if len(nextIDs) != 1 {
			t.Fatalf("续读命中数=%d，期望 1（hit3）", len(nextIDs))
		}
		nextLastID := probeEnvelopeString(t, next, "lastId")
		if nextLastID != nextIDs[0] {
			t.Fatalf("续读 lastId=%q，期望 %q", nextLastID, nextIDs[0])
		}
		if endID := probeEnvelopeString(t, next, "endId"); endID != nextIDs[0] {
			t.Fatalf("续读 endId=%q，期望等于 %q", endID, nextIDs[0])
		}
		if _, ok := probeDataObject(t, next)["hasNew"]; ok {
			t.Fatalf("续读 hasNew 应省略（lastId == endId），实际=%v", probeDataObject(t, next)["hasNew"])
		}
		if probeWaitComposerTime(next) == nil {
			t.Fatalf("续读没有返回 composerTime（lastId 是存活记录）")
		}
	})

	t.Run("no hit with anchor in the same request", func(t *testing.T) {
		envelope := probeGetData(t, controlURL, probeWaitPageQuery(anchor, 2, "/c1/nothing/", anchor))
		probeWaitLogPage(t, "无命中", envelope)
		if ids := probeEnvelopeIDs(t, envelope, "newIds"); len(ids) != 0 {
			t.Fatalf("无命中却返回了 %v", ids)
		}
		if _, ok := probeDataObject(t, envelope)["lastId"]; ok {
			t.Fatalf("无命中时 lastId 应省略，实际=%v", probeDataObject(t, envelope)["lastId"])
		}
		if probeEnvelopeString(t, envelope, "endId") == "" {
			t.Fatalf("无命中时 endId 仍应存在")
		}
		if _, ok := probeDataObject(t, envelope)["hasNew"]; ok {
			t.Fatalf("无命中时 hasNew 应省略，实际=%v", probeDataObject(t, envelope)["hasNew"])
		}
		composer := probeWaitComposerTime(envelope)
		if composer == nil {
			t.Fatalf("无命中请求没有返回 composerTime，说明锚点存在性与发现结果被上游耦合")
		}
		t.Logf("无命中时的 composerTime=%s", probeJSON(t, composer))
	})

	t.Run("at tail with anchor", func(t *testing.T) {
		allIDs := probeWaitAllIDs(t, controlURL)
		newest := allIDs[len(allIDs)-1]
		envelope := probeGetData(t, controlURL, probeWaitPageQuery(newest, 5, "", newest))
		probeWaitLogPage(t, "尾部", envelope)
		if ids := probeEnvelopeIDs(t, envelope, "newIds"); len(ids) != 0 {
			t.Fatalf("尾部之后仍有新 ID: %v", ids)
		}
		if _, ok := probeDataObject(t, envelope)["lastId"]; ok {
			t.Fatalf("尾部时 lastId 应省略")
		}
		if endID := probeEnvelopeString(t, envelope, "endId"); endID != newest {
			t.Fatalf("尾部时 endId=%q，期望 %q", endID, newest)
		}
		if probeWaitComposerTime(envelope) == nil {
			t.Fatalf("尾部请求没有返回 composerTime")
		}
	})

	t.Run("unknown anchor is distinguishable", func(t *testing.T) {
		// 与真实 ID 等长的未知游标：getIds 走二分回退（lib/util/data-server.js:229-241），
		// 但 composerTime 来自 reqData 精确查找（lib/util/data-server.js:864），必须缺失。
		unknown := anchor + "0"
		envelope := probeGetData(t, controlURL, probeWaitPageQuery(unknown, 2, "/c1/hit/", unknown))
		probeWaitLogPage(t, "未知 anchor", envelope)
		if probeWaitComposerTime(envelope) != nil {
			t.Fatalf("未知 anchor 返回了 composerTime，不能当存在性检查")
		}
		if ids := probeEnvelopeIDs(t, envelope, "newIds"); len(ids) == 0 {
			t.Logf("未知 anchor 的发现结果为空（可能落在缓存尾之后）")
		} else {
			t.Logf("未知 anchor 仍然翻出了 %d 条记录（getIds 静默回退），不能当成连续证据", len(ids))
		}
	})
}

// TestProbeWaitRefreshOverwrite 验证 C2：一次请求同时带发现 cursor、ids+status 与 composerReqId。
//
// 源码依据（lib/util/data-server.js:886-937）：发现结果先写进 `data[item.id]`，随后
// `getList(options.ids, options.status)` 用 status 版本再写同一个 `data[id]`，因此同一 ID
// 的响应版本被 status 版本覆盖；`newIds` 仍包含该 ID，调用方只能靠“这个 ID 在 newIds 里且
// data[id] 少了 url/headers”判断自己拿到的是被裁过的版本。
func TestProbeWaitRefreshOverwrite(t *testing.T) {
	instance := startWhistle(t)
	proxy := probeWaitClient(t, instance)
	fixture := startBodyFixture(t)
	controlURL := instance.controlURL

	send := func(method, path string, body []byte) {
		t.Helper()
		status, _, err := probeSend(t, proxy, method, formURL(fixture.URL, path, probeMarker("c2")), body, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("发送 %s %s 失败: status=%d err=%v", method, path, status, err)
		}
	}

	send(http.MethodGet, "/c2/cursor", nil)
	anchor := probeWaitAllIDs(t, controlURL)[0]
	send(http.MethodPost, "/c2/post-a", []byte("request-body-for-c2"))
	send(http.MethodGet, "/c2/get-b", nil)

	idFor := func(path string) string {
		t.Helper()
		envelope := probeGetData(t, controlURL, "startSvrLogTime=-3&count=100&startTime=0&url="+url.QueryEscape(path))
		ids := probeEnvelopeIDs(t, envelope, "newIds")
		if len(ids) != 1 {
			t.Fatalf("%s 的发现结果=%v，期望 1 条", path, ids)
		}
		return ids[0]
	}
	idA := idFor("/c2/post-a")
	idB := idFor("/c2/get-b")
	t.Logf("anchor=%q a=%q b=%q", anchor, idA, idB)

	// 基线：不带 status 的 ids 刷新保留完整记录。
	// 故意不传 startTime：观察“缺省游标会顺带返回末尾记录”的上游行为。
	plain := probeGetData(t, controlURL, "startSvrLogTime=-3&ids="+url.QueryEscape(idA+","+idB))
	probeWaitLogPage(t, "ids 刷新（无 status，无 startTime）", plain)
	plainA, ok := probeWaitRecordInEnvelope(plain, idA)
	if !ok {
		t.Fatalf("无 status 刷新缺少 %s", idA)
	}
	if _, ok := probeString(plainA, "url"); !ok {
		t.Fatalf("无 status 刷新丢了 url")
	}
	plainNewIDs := probeEnvelopeIDs(t, plain, "newIds")
	t.Logf("不带 startTime 的 ids 刷新同时把最近 %d 条记录当成 newIds（getIds 缺省取尾部）", len(plainNewIDs))

	t.Run("discovery plus status refresh overwrites the record", func(t *testing.T) {
		params := url.Values{}
		params.Set("startSvrLogTime", "-3")
		params.Set("startTime", anchor)
		params.Set("count", "10")
		params.Set("ids", idA+","+idB)
		params.Set("status", "0-0,0-0")
		params.Set("composerReqId", anchor)
		envelope := probeGetData(t, controlURL, params.Encode())
		probeWaitLogPage(t, "发现+刷新+锚点", envelope)
		newIDs := probeEnvelopeIDs(t, envelope, "newIds")
		if len(newIDs) != 2 {
			t.Fatalf("发现结果=%v，期望 a 与 b", newIDs)
		}
		if probeWaitComposerTime(envelope) == nil {
			t.Fatalf("同请求没有返回 composerTime")
		}
		// ids 原样回显（biz/webui/cgi-bin/get-data.js 把 ids 拆成数组，响应里回显同一数组）。
		echoed := probeEnvelopeIDs(t, envelope, "ids")
		if strings.Join(echoed, ",") != idA+","+idB {
			t.Fatalf("ids 回显=%v，期望 [%s %s]", echoed, idA, idB)
		}
		record, ok := probeWaitRecordInEnvelope(envelope, idA)
		if !ok {
			t.Fatalf("data 里缺少 %s", idA)
		}
		// status=0-0 会删掉 url/rulesHeaders（lib/util/data-server.js:295-297），
		// 即使同一条 ID 也在 newIds 里也不会恢复成完整版本。
		if _, ok := probeString(record, "url"); ok {
			t.Fatalf("newIds 里的 ID 仍是完整记录，未复现 status 版本覆盖")
		}
		t.Logf("newIds 含 %s，但 data[%s] 是被 status 裁过的版本：字段=%s",
			idA, idA, probeJSON(t, probeKeys(record)))
		if _, ok := record["rulesHeaders"]; ok {
			t.Fatalf("status 刷新后 rulesHeaders 应被删除")
		}
		req := mustObject(t, record, "req")
		res := mustObject(t, record, "res")
		if _, ok := req["headers"]; !ok {
			t.Fatalf("status=0-0 应保留请求 headers")
		}
		if _, ok := res["base64"]; !ok {
			t.Fatalf("status=0-0 应保留响应正文")
		}
		if _, ok := res["headers"]; !ok {
			t.Fatalf("status=0-0 应保留响应 headers")
		}
	})

	t.Run("count=0 plus status refresh and anchor", func(t *testing.T) {
		params := url.Values{}
		params.Set("startSvrLogTime", "-3")
		params.Set("startTime", anchor)
		params.Set("count", "0")
		params.Set("ids", idA+","+idB)
		params.Set("status", "-0,-0")
		params.Set("composerReqId", anchor)
		envelope := probeGetData(t, controlURL, params.Encode())
		probeWaitLogPage(t, "count=0+刷新+锚点", envelope)
		if ids := probeEnvelopeIDs(t, envelope, "newIds"); len(ids) != 0 {
			t.Fatalf("count=0 仍返回 newIds=%v", ids)
		}
		lastID := probeEnvelopeString(t, envelope, "lastId")
		if lastID == "" || lastID != probeEnvelopeString(t, envelope, "endId") {
			t.Fatalf("count=0 时 lastId=%q 应等于 endId=%q", lastID, probeEnvelopeString(t, envelope, "endId"))
		}
		if probeWaitComposerTime(envelope) == nil {
			t.Fatalf("count=0 同请求没有返回 composerTime")
		}
		record, ok := probeWaitRecordInEnvelope(envelope, idA)
		if !ok {
			t.Fatalf("data 里缺少 %s", idA)
		}
		// status=-0：请求侧删 headers/base64，响应侧完整保留（lib/util/data-server.js:299-305）。
		req := mustObject(t, record, "req")
		res := mustObject(t, record, "res")
		if _, ok := req["headers"]; ok {
			t.Fatalf("-0 没有删除请求 headers")
		}
		if _, ok := res["base64"]; !ok {
			t.Fatalf("-0 删掉了响应正文")
		}
		if _, ok := res["headers"]; !ok {
			t.Fatalf("-0 删掉了响应 headers")
		}
		if _, ok := probeString(record, "url"); ok {
			t.Fatalf("status 刷新应删除 url")
		}
	})

	t.Run("status shorter than ids leaves later records intact", func(t *testing.T) {
		// getList 按下标取 status[i]；缺项时 opts 不是字符串，直接返回原记录
		// （lib/util/data-server.js:276-283）。批量刷新可以只给一部分 ID 传 status。
		envelope := probeGetData(t, controlURL, "startSvrLogTime=-3&startTime=-1&ids="+
			url.QueryEscape(idA+","+idB)+"&status="+url.QueryEscape("0-0"))
		probeWaitLogPage(t, "status 少于 ids", envelope)
		recordA, ok := probeWaitRecordInEnvelope(envelope, idA)
		if !ok {
			t.Fatalf("data 里缺少 %s", idA)
		}
		recordB, ok := probeWaitRecordInEnvelope(envelope, idB)
		if !ok {
			t.Fatalf("data 里缺少 %s", idB)
		}
		if _, ok := probeString(recordA, "url"); ok {
			t.Fatalf("第一项有 status，url 应被删除")
		}
		if _, ok := probeString(recordB, "url"); !ok {
			t.Fatalf("第二项没有 status，应保留完整记录（含 url）")
		}
	})

	t.Run("ids refresh ignores the discovery filter", func(t *testing.T) {
		// 过滤只作用于发现扫描；getList(options.ids) 不看 filter
		// （lib/util/data-server.js:919-935 与 268-310 是两条独立路径）。
		params := url.Values{}
		params.Set("startSvrLogTime", "-3")
		params.Set("startTime", anchor)
		params.Set("count", "5")
		params.Set("url", "/c2/never-matches-this/")
		params.Set("ids", idA)
		envelope := probeGetData(t, controlURL, params.Encode())
		probeWaitLogPage(t, "发现过滤 + ids 刷新", envelope)
		if ids := probeEnvelopeIDs(t, envelope, "newIds"); len(ids) != 0 {
			t.Fatalf("过滤无命中却返回 newIds=%v", ids)
		}
		if _, ok := probeWaitRecordInEnvelope(envelope, idA); !ok {
			t.Fatalf("ids 刷新被 url 过滤条件误伤了")
		}
	})
}

// TestProbeWaitStatusMinusZero 验证 C3：status=-0 对各类记录保留哪些字段。
//
// 源码依据（lib/util/data-server.js:268-310）：
//   - 只要带 status，顶层 url 与 rulesHeaders 一定被删除；rules 仅在响应段为 "0" 时保留；
//   - 请求段为 "-"（falsy）时 removeBase64 删除 headers/base64/rawHeaderNames，其他字段保留；
//   - 响应段为 "0" 时 setBody 直接返回原对象，响应侧（headers/base64/body/statusCode）全部保留。
func TestProbeWaitStatusMinusZero(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{rulesEnabled: true})
	proxy := probeWaitClient(t, instance)
	controlURL := instance.controlURL

	t.Run("terminal record", func(t *testing.T) {
		fixture := startBodyFixture(t)
		marker := probeMarker("c3-terminal")
		status, _, err := probeSend(t, proxy, http.MethodPost,
			formURL(fixture.URL, "/c3/terminal", marker), []byte("request-body-c3"),
			map[string]string{"content-type": "text/plain", "x-c3": "1"})
		if err != nil || status != http.StatusOK {
			t.Fatalf("终态请求失败: status=%d err=%v", status, err)
		}
		records := probeWaitRecords(t, controlURL, marker, probeRecordTimeout, func(list []map[string]any) bool {
			_, ok := probeNumber(list[0], "endTime")
			return ok
		})
		full := records[0]
		id, _ := probeString(full, "id")
		probeLog(t, "终态完整记录摘要", probeWaitDescribeRecord(full))
		hasRules := false
		if _, ok := full["rules"]; ok {
			hasRules = true
		}
		fullResBody := probeWaitBodyBytes(t, full, "res")
		if fullResBody <= 0 {
			t.Fatalf("终态记录的响应正文长度=%d", fullResBody)
		}

		envelope := probeWaitRefreshIDs(t, controlURL, []string{id}, []string{"-0"})
		record, ok := probeWaitRecordInEnvelope(envelope, id)
		if !ok {
			t.Fatalf("-0 刷新缺少记录 %s", id)
		}
		probeLog(t, "-0 刷新摘要", probeWaitDescribeRecord(record))
		if _, ok := probeString(record, "url"); ok {
			t.Fatalf("-0 刷新保留了 url（源码无条件删除）")
		}
		if _, ok := record["rulesHeaders"]; ok {
			t.Fatalf("-0 刷新保留了 rulesHeaders（源码无条件删除）")
		}
		if _, ok := record["rules"]; ok != hasRules {
			t.Fatalf("响应段为 0 时 rules 应保留：完整记录有=%t，刷新后有=%t", hasRules, ok)
		}
		req := mustObject(t, record, "req")
		res := mustObject(t, record, "res")
		for _, key := range []string{"headers", "base64", "rawHeaderNames"} {
			if _, ok := req[key]; ok {
				t.Fatalf("-0 没有删除请求侧 %s", key)
			}
		}
		for _, key := range []string{"method", "size", "ip", "httpVersion"} {
			if _, ok := req[key]; !ok {
				t.Fatalf("-0 误删了请求侧 %s（removeBase64 只删三个键）", key)
			}
		}
		for _, key := range []string{"headers", "base64", "statusCode", "size"} {
			if _, ok := res[key]; !ok {
				t.Fatalf("-0 删掉了响应侧 %s（响应段为 0 时整侧保留）", key)
			}
		}
		if got := probeWaitBodyBytes(t, record, "res"); got != fullResBody {
			t.Fatalf("-0 刷新后响应正文长度=%d，完整读取=%d", got, fullResBody)
		}
		for _, key := range []string{"id", "startTime", "endTime"} {
			if _, ok := record[key]; !ok {
				t.Fatalf("-0 刷新丢了顶层 %s", key)
			}
		}
	})

	t.Run("in-flight record", func(t *testing.T) {
		holdStarted := make(chan struct{})
		holdRelease := make(chan struct{})
		var startedOnce sync.Once
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(holdRelease) }) }
		hold := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			startedOnce.Do(func() { close(holdStarted) })
			<-holdRelease
			_, _ = w.Write([]byte("held-c3"))
		}))
		t.Cleanup(func() {
			release()
			hold.Close()
		})
		marker := probeMarker("c3-inflight")
		done := make(chan error, 1)
		go func() {
			request, err := http.NewRequest(http.MethodGet, formURL(hold.URL, "/c3/hold", marker), nil)
			if err != nil {
				done <- err
				return
			}
			response, err := proxy.Do(request)
			if err != nil {
				done <- err
				return
			}
			_, _ = io.Copy(io.Discard, response.Body)
			done <- response.Body.Close()
		}()
		select {
		case <-holdStarted:
		case <-time.After(probeRecordTimeout):
			t.Fatalf("fixture 没有收到在途请求")
		}
		records := probeWaitRecords(t, controlURL, marker, probeRecordTimeout, nil)
		id, _ := probeString(records[0], "id")
		probeLog(t, "在途完整记录摘要", probeWaitDescribeRecord(records[0]))
		if _, ok := probeNumber(records[0], "endTime"); ok {
			t.Fatalf("在途记录已经有 endTime")
		}
		envelope := probeWaitRefreshIDs(t, controlURL, []string{id}, []string{"-0"})
		record, ok := probeWaitRecordInEnvelope(envelope, id)
		if !ok {
			t.Fatalf("-0 刷新缺少在途记录 %s", id)
		}
		probeLog(t, "在途 -0 刷新摘要", probeWaitDescribeRecord(record))
		if _, ok := probeNumber(record, "endTime"); ok {
			t.Fatalf("在途记录刷新后出现了 endTime")
		}
		if _, ok := record["res"].(map[string]any); !ok {
			t.Fatalf("在途记录没有 res 对象")
		}
		if _, ok := probeSideField(record, "res", "statusCode"); ok {
			t.Logf("在途记录的 res 在 -0 刷新时已有 statusCode（上游已回响应头）")
		}
		release()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("在途请求失败: %v", err)
			}
		case <-time.After(probeRecordTimeout):
			t.Fatalf("在途请求没有结束")
		}
	})

	t.Run("interrupted record", func(t *testing.T) {
		upstreamAbort := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, buffered, err := hijacker.Hijack()
			if err != nil {
				return
			}
			_, _ = buffered.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 8192\r\n\r\nupstream-partial")
			_ = buffered.Flush()
			_ = conn.Close()
		}))
		t.Cleanup(upstreamAbort.Close)
		marker := probeMarker("c3-abort")
		status, _, err := probeSend(t, proxy, http.MethodGet, formURL(upstreamAbort.URL, "/c3/abort", marker), nil, nil)
		t.Logf("中断请求的客户端观察: status=%d err=%v", status, err)
		records := probeWaitRecords(t, controlURL, marker, probeRecordTimeout, nil)
		full := records[0]
		id, _ := probeString(full, "id")
		probeLog(t, "中断完整记录摘要", probeWaitDescribeRecord(full))
		envelope := probeWaitRefreshIDs(t, controlURL, []string{id}, []string{"-0"})
		record, ok := probeWaitRecordInEnvelope(envelope, id)
		if !ok {
			t.Fatalf("-0 刷新缺少中断记录 %s", id)
		}
		probeLog(t, "中断 -0 刷新摘要", probeWaitDescribeRecord(record))
		if flag, ok := record["reqError"].(bool); !ok || !flag {
			t.Fatalf("中断记录没有 reqError: %v", record["reqError"])
		}
		if body, ok := probeSideField(record, "req", "body"); !ok || body != "aborted" {
			t.Fatalf("中断记录 req.body=%v，期望字符串 aborted（-0 不删 body）", body)
		}
		// 源码：中断时 res.statusCode 是真实状态码数字，唯一信号是 reqError（契约 §8）。
		statusValue, ok := probeSideField(record, "res", "statusCode")
		if !ok {
			t.Fatalf("中断记录没有 res.statusCode")
		}
		if _, isNumber := statusValue.(json.Number); !isNumber {
			t.Logf("中断记录 res.statusCode 是 %T（%v）", statusValue, statusValue)
		}
		if _, ok := probeSideField(record, "res", "headers"); !ok {
			t.Fatalf("-0 删掉了中断记录的响应 headers")
		}
		if _, ok := probeSideField(record, "res", "base64"); ok {
			t.Fatalf("中断记录居然有完整响应正文")
		}
	})

	t.Run("connect record", func(t *testing.T) {
		tlsFixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("tls-ok"))
		}))
		t.Cleanup(tlsFixture.Close)
		parsed, err := url.Parse(tlsFixture.URL)
		if err != nil {
			t.Fatalf("解析 TLS fixture URL: %v", err)
		}
		target := "https://127.0.0.1:" + parsed.Port() + "/c3/tls"
		status, _, err := probeSend(t, proxy, http.MethodGet, target, nil, nil)
		t.Logf("HTTPS 隧道请求的客户端观察: status=%d err=%v（客户端不信任自签证书）", status, err)
		if err == nil {
			t.Fatalf("客户端居然信任了自签证书，场景不成立")
		}
		var connect map[string]any
		var connectID string
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) && connect == nil {
			for _, record := range probeDiscover(t, controlURL, "") {
				if isHTTPS, ok := record["isHttps"].(bool); !ok || !isHTTPS {
					continue
				}
				recordURL, _ := probeString(record, "url")
				if recordURL == "127.0.0.1:"+parsed.Port() {
					connect = record
					connectID, _ = probeString(record, "id")
					break
				}
			}
			if connect == nil {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if connect == nil {
			t.Fatalf("10s 内没有出现 CONNECT 记录")
		}
		probeLog(t, "CONNECT 完整记录摘要", probeWaitDescribeRecord(connect))
		envelope := probeWaitRefreshIDs(t, controlURL, []string{connectID}, []string{"-0"})
		record, ok := probeWaitRecordInEnvelope(envelope, connectID)
		if !ok {
			t.Fatalf("-0 刷新缺少 CONNECT 记录 %s", connectID)
		}
		probeLog(t, "CONNECT -0 刷新摘要", probeWaitDescribeRecord(record))
		if _, ok := probeString(record, "url"); ok {
			t.Fatalf("-0 刷新保留了 CONNECT 的 url（源码无条件删除）")
		}
		if isHTTPS, ok := record["isHttps"].(bool); !ok || !isHTTPS {
			t.Fatalf("CONNECT 记录丢了 isHttps")
		}
		if method, ok := probeSideField(record, "req", "method"); !ok || method != "CONNECT" {
			t.Fatalf("CONNECT 记录 req.method=%v", method)
		}
		if _, ok := probeSideField(record, "req", "headers"); ok {
			t.Fatalf("-0 没有删除 CONNECT 的请求 headers")
		}
		if _, ok := probeSideField(record, "req", "size"); ok {
			t.Logf("CONNECT 记录带 req.size（与 HTTP 记录不同）")
		}
		headers, ok := probeSideField(record, "res", "headers")
		if !ok {
			t.Fatalf("-0 删掉了 CONNECT 的响应 headers")
		}
		probeLog(t, "CONNECT 响应 headers", headers)
		statusValue, ok := probeSideField(record, "res", "statusCode")
		if !ok {
			t.Fatalf("CONNECT 记录没有 res.statusCode")
		}
		if number, isNumber := statusValue.(json.Number); !isNumber || number.String() != "200" {
			t.Logf("CONNECT res.statusCode=%v（源码 lib/tunnel.js:807 写 code||200）", statusValue)
		}
		if _, ok := probeSideField(record, "res", "base64"); ok {
			t.Fatalf("CONNECT 记录有响应正文")
		}
	})

	t.Run("gzip body late window", func(t *testing.T) {
		// 用 1 MiB 可压缩正文拉宽解压窗口：正文在 stream.end 之后的异步 unzip 回调里才写入
		// （lib/inspectors/data.js:395-410），而 endTime 由 res 'finish' 先写（同文件 400-411）。
		fixture := probeWaitCompressedFixture(t)
		const bodySize = 1024 * 1024
		want := probeWaitCompressibleFill(bodySize, int64(bodySize))
		marker := probeMarker("c3-gzip-late")
		target := fmt.Sprintf("%s/c4/gzip?%s&size=%d", fixture.URL, marker, bodySize)

		// 请求放在 goroutine 里：记录在请求开始时就出现在缓存里，所以能在响应还没结束时
		// 拿到 ID，并在“正文尚未写入”的窗口里用 -0 刷新采样。
		done := make(chan error, 1)
		go func() {
			status, _, err := probeSend(t, proxy, http.MethodGet, target, nil, nil)
			if err == nil && status != http.StatusOK {
				err = fmt.Errorf("status=%d", status)
			}
			done <- err
		}()

		var id string
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) && id == "" {
			for _, record := range probeDiscover(t, controlURL, marker) {
				if value, ok := probeString(record, "id"); ok {
					id = value
				}
			}
			if id == "" {
				time.Sleep(2 * time.Millisecond)
			}
		}
		if id == "" {
			t.Fatalf("10s 内没有出现 gzip 记录")
		}

		type transition struct {
			At     time.Duration
			State  string
			Size   int64
			HasEnd bool
		}
		startedAt := time.Now()
		transitions := make([]transition, 0, 16)
		sawMissing := false
		missingWithHeaders := 0
		var ready map[string]any
		for time.Since(startedAt) < 3*time.Second {
			envelope := probeWaitRefreshIDs(t, controlURL, []string{id}, []string{"-0"})
			record, ok := probeWaitRecordInEnvelope(envelope, id)
			if !ok {
				time.Sleep(2 * time.Millisecond)
				continue
			}
			state := probeWaitBodyState(record, "res")
			size, _ := probeSideNumber(record, "res", "size")
			_, hasEnd := probeNumber(record, "endTime")
			transitions = append(transitions, transition{At: time.Since(startedAt), State: state, Size: size, HasEnd: hasEnd})
			if state == "missing" {
				sawMissing = true
				// 源码：-0 的响应段走 setBody(len=0)，原样返回，不删 headers/正文状态。
				if _, ok := probeSideField(record, "res", "headers"); ok {
					missingWithHeaders++
				}
				if _, ok := probeSideField(record, "req", "headers"); ok {
					t.Fatalf("-0 刷新没有删除请求 headers")
				}
			} else {
				ready = record
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		shown := transitions
		if len(shown) > 12 {
			shown = shown[:12]
		}
		probeLog(t, "gzip 正文到达前后的 -0 刷新状态迁移（最多 12 条）", shown)
		if err := <-done; err != nil {
			t.Fatalf("gzip 请求失败: %v", err)
		}
		if ready == nil {
			t.Fatalf("3s 内 -0 刷新一直读不到正文（源码：解压成功一定写正文）")
		}
		if !sawMissing {
			t.Logf("没有采样到 missing 窗口：1 MiB 正文在 2ms 轮询间隔内就已解压完成")
		} else if missingWithHeaders == 0 {
			t.Fatalf("正文未就绪的所有采样都没有 res.headers（源码在响应到达时就写 headers）")
		}
		compressedLen := int64(len(gzipEncode(want)))
		if size, _ := probeSideNumber(ready, "res", "size"); size != compressedLen {
			t.Fatalf("正文就绪后 res.size=%d，期望压缩后 %d 字节", size, compressedLen)
		}
		decoded, ok := probeDecodeBase64(t, ready, "res", "base64")
		if !ok {
			t.Fatalf("正文就绪后没有 base64")
		}
		if !probeWaitBytesEqual(t, decoded, want) {
			t.Fatalf("解压结果与原文不一致")
		}
		if _, ok := probeSideField(ready, "res", "unzipSize"); !ok {
			t.Fatalf("1 MiB 正文解压后应出现 unzipSize（与 res.size 不同）")
		}
		// 就绪后连续刷新不应回退成 missing/false。
		for round := 0; round < 3; round++ {
			time.Sleep(2 * time.Millisecond)
			again := probeWaitRefreshIDs(t, controlURL, []string{id}, []string{"-0"})
			record, ok := probeWaitRecordInEnvelope(again, id)
			if !ok {
				t.Fatalf("就绪后第 %d 次刷新读不到记录", round)
			}
			if got := probeWaitBodyBytes(t, record, "res"); got != bodySize {
				t.Fatalf("就绪后第 %d 次刷新的正文长度=%d，期望 %d（状态 %s）",
					round, got, bodySize, probeWaitBodyState(record, "res"))
			}
		}
	})
}
