//go:build integration && unix

package getdata_test

// 本文件实现检查点 4 契约探针 C5（缓存清理、被淘汰锚点与二分回退）与
// C6（清理各分支对“在途记录”的处理）。
//
// 两个探针都使用 Whistle 2.10.9 允许的最小 reqCacheSize=600：lib/util/data-server.js:10-12
// 在模块加载时把更小的值钳到 600，所以不存在“更小的测试缓存”。C5 的第二个阶段必须等
// 最后一条记录的 endTime 超过 2 分钟，实测耗时写在日志与契约文档里。

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

// probeWaitSendMany 通过代理发 count 条不同路径的请求。
func probeWaitSendMany(t *testing.T, proxy *http.Client, fixtureURL, prefix string, from, to int) {
	t.Helper()
	for index := from; index < to; index++ {
		target := fmt.Sprintf("%s%s/%04d?%s", fixtureURL, prefix, index, probeMarker("fill"))
		status, _, err := probeSend(t, proxy, http.MethodGet, target, nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("填充请求 %s/%04d 失败: status=%d err=%v", prefix, index, status, err)
		}
	}
}

// TestProbeWaitCacheEviction 验证 C5：缓存清理、被淘汰锚点续读与二分回退。
//
// 源码依据（lib/util/data-server.js:90-200、223-241）：
//   - 只有 ids.length > MAX_LENGTH 时才检查；len >= 3×MAX_LENGTH 时前缀强制截断到
//     2×MAX_LENGTH，否则只删“已结束且结束时间超过 2 分钟”的记录；
//   - 清理是前缀截断（ids.splice 的等价实现），被淘汰区间不会重复出现；
//   - 锚点不存在且长度 > 6 时走 getIndex 二分回退，而 ID 形如 <startTime>-<count>，
//     count 不补零，因此字典序与到达顺序在同一毫秒内并不一致，回退位置不能假设连续。
func TestProbeWaitCacheEviction(t *testing.T) {
	const cacheSize = 600
	instance := startWhistleWithOptions(t, whistleOptions{requestCacheSize: cacheSize})
	proxy := probeWaitClient(t, instance)
	fixture := startBodyFixture(t)
	controlURL := instance.controlURL

	probeWaitSendMany(t, proxy, fixture.URL, "/c5/a", 0, 700)
	idsA := probeWaitAllIDs(t, controlURL)
	if len(idsA) != 700 {
		t.Fatalf("第一批缓存可见 ID=%d，期望 700", len(idsA))
	}
	anchor := idsA[300]
	t.Logf("选定的 anchor=%q（第 301 条）", anchor)

	probeWaitSendMany(t, proxy, fixture.URL, "/c5/b", 0, 1100)
	total := 1800
	truncated := false
	deadline := time.Now().Add(60 * time.Second)
	var retained []string
	for time.Now().Before(deadline) {
		retained = probeWaitAllIDs(t, controlURL)
		if len(retained) < total {
			truncated = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !truncated {
		t.Fatalf("60s 内缓存没有触发 3N 截断（仍可见 %d 条）", len(retained))
	}
	t.Logf("截断后缓存可见 ID=%d（灌入 %d 条，MAX_CACHE_SIZE=%d）", len(retained), total, 2*cacheSize)

	inRetained := make(map[string]struct{}, len(retained))
	for _, id := range retained {
		inRetained[id] = struct{}{}
	}
	if _, ok := inRetained[anchor]; ok {
		t.Fatalf("anchor %q 仍在保留窗口里，场景不成立", anchor)
	}
	// 保留窗口是 ids 的后缀：拼出清理前的完整顺序，才能判断续读是否返回了“起点之前”的记录。
	idsASet := mapOf(idsA)
	keptFromA := 0
	for _, id := range retained {
		if _, ok := idsASet[id]; ok {
			keptFromA++
			continue
		}
		break
	}
	if keptFromA == 0 || keptFromA == len(idsA) {
		t.Fatalf("保留窗口与第一批 ID 的重叠=%d，无法重建清理前顺序", keptFromA)
	}
	order := append(append([]string{}, idsA...), retained[keptFromA:]...)
	t.Logf("清理前顺序重建：idsA=%d 条 + 第二批 %d 条", len(idsA), len(order)-len(idsA))
	anchorIndex := probeWaitIndex(order, anchor)
	if anchorIndex < 0 {
		t.Fatalf("anchor 不在重建的清理前顺序里")
	}

	t.Run("evicted cursor continuation", func(t *testing.T) {
		envelope := probeGetData(t, controlURL,
			"startSvrLogTime=-3&count=100&startTime="+url.QueryEscape(anchor))
		ids := probeEnvelopeIDs(t, envelope, "newIds")
		lastID := probeEnvelopeString(t, envelope, "lastId")
		endID := probeEnvelopeString(t, envelope, "endId")
		t.Logf("用被淘汰的 anchor 续读：newIds=%d 条 首条=%q lastId=%q endId=%q",
			len(ids), firstOrEmpty(ids), lastID, endID)
		// 源码：getIds 只从当前 ids 切片取值，不可能返回已经被删掉的 ID。
		for _, id := range ids {
			if _, ok := inRetained[id]; !ok {
				t.Fatalf("续读返回了不在当前缓存里的 ID %q", id)
			}
		}
		if len(ids) > 0 && lastID != ids[len(ids)-1] {
			t.Fatalf("回退续读的 lastId=%q，期望最后一条 %q", lastID, ids[len(ids)-1])
		}
		// 关键观察：回退是否把 anchor 之前的记录又返回了一遍（重复）。
		duplicates := 0
		for _, id := range ids {
			if position := probeWaitIndex(order, id); position >= 0 && position <= anchorIndex {
				duplicates++
			}
		}
		if duplicates > 0 {
			t.Logf("被淘汰 anchor 的二分回退返回了 %d 条 anchor 之前（已读过）的记录：%v", duplicates, ids)
			t.Logf("这说明“被淘汰 cursor 不会重复”不能作为观察层的连续性前提")
		} else {
			t.Logf("本次回退没有返回 anchor 之前的记录（返回 %d 条，均晚于 anchor）", len(ids))
		}
		// count 不补零导致的字典序与到达顺序不一致，是这条回退不可信的原因。
		t.Logf("anchor=%q 的计数位长度=%d；同毫秒 ID 的字典序与到达顺序可能相反", anchor, len(anchor))
	})

	t.Run("two minute aging deletes the newest record too", func(t *testing.T) {
		// 缓存仍在 601..1799 之间时，清理只删 endTime 超过 CACHE_TIME(2min) 的记录；
		// 所有记录都老化后 len 会掉到 0，最后一条（最新一条）同样被删
		// （lib/util/data-server.js:181-199）。
		lastSend := time.Now()
		newest := order[len(order)-1]
		t.Logf("最后一条记录的 ID=%q；开始等待 2 分钟老化窗口", newest)
		waitStart := time.Now()
		for time.Since(lastSend) < 125*time.Second {
			time.Sleep(time.Second)
		}
		emptied := false
		emptyDeadline := time.Now().Add(90 * time.Second)
		var lastVisible []string
		for time.Now().Before(emptyDeadline) {
			lastVisible = probeWaitAllIDs(t, controlURL)
			if len(lastVisible) == 0 {
				emptied = true
				break
			}
			time.Sleep(2 * time.Second)
		}
		if !emptied {
			t.Fatalf("老化 %s 后缓存仍有 %d 条记录（最新 ID=%q）",
				time.Since(waitStart), len(lastVisible), firstOrEmpty(lastVisible))
		}
		t.Logf("老化阶段实际耗时=%s；缓存被清空，最新一条 %q 也被删除", time.Since(waitStart), newest)

		// 缓存空后 getIds 返回空切片，endId 来自 ids[ids.length-1]（undefined，键被省略）。
		envelope := probeGetData(t, controlURL,
			"startSvrLogTime=-3&count=0&startTime="+url.QueryEscape(newest)+"&composerReqId="+url.QueryEscape(newest))
		probeWaitLogPage(t, "清空后的 count=0 探针", envelope)
		if ids := probeEnvelopeIDs(t, envelope, "newIds"); len(ids) != 0 {
			t.Fatalf("清空后 count=0 仍返回 newIds=%v", ids)
		}
		for _, key := range []string{"lastId", "endId"} {
			if _, ok := probeDataObject(t, envelope)[key]; ok {
				t.Fatalf("清空后 %s 应省略，实际=%v", key, probeDataObject(t, envelope)[key])
			}
		}
		if probeWaitComposerTime(envelope) != nil {
			t.Fatalf("已被删除的 anchor 仍返回 composerTime")
		}

		page := probeGetData(t, controlURL,
			"startSvrLogTime=-3&count=2&startTime="+url.QueryEscape(newest))
		probeWaitLogPage(t, "清空后的续读", page)
		if ids := probeEnvelopeIDs(t, page, "newIds"); len(ids) != 0 {
			t.Fatalf("清空后续读返回了 %v", ids)
		}
		if _, ok := probeDataObject(t, page)["endId"]; ok {
			t.Fatalf("清空后 endId 应省略")
		}
	})
}

// TestProbeWaitCleanupInFlight 验证 C6：清理各分支对在途记录的处理。
//
// 源码依据（lib/util/data-server.js:181-199）：
//   - len > MAX_LENGTH 但 < 3×MAX_LENGTH 时，isTimeout 要求 curData.endTime 存在，
//     在途记录没有 endTime，因此不会被删；
//   - len >= 3×MAX_LENGTH 时 i < overflow 直接返回 true，在途记录同样被删（记录消失，
//     之后写回的数据落在已脱离 reqData 的对象上，不会再出现在缓存里）；
//   - 保留分支里“在途超过 MAX_CACHE_TIME(6min) 的请求会调用 abort(true)”，
//     它只清空捕获数据、不取消 HTTP 请求（lib/inspectors/data.js:176-184）。
//     等待 6 分钟成本过高，这条只写源码依据，标为未实测。
func TestProbeWaitCleanupInFlight(t *testing.T) {
	const cacheSize = 600
	instance := startWhistleWithOptions(t, whistleOptions{requestCacheSize: cacheSize})
	proxy := probeWaitClient(t, instance)
	controlURL := instance.controlURL

	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	hold := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedOnce.Do(func() { close(started) })
		<-release
		_, _ = w.Write([]byte("held-response"))
	}))
	t.Cleanup(func() {
		unblock()
		hold.Close()
	})

	marker := probeMarker("c6-inflight")
	done := make(chan error, 1)
	go func() {
		request, err := http.NewRequest(http.MethodGet, formURL(hold.URL, "/c6/hold", marker), nil)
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
	case <-started:
	case <-time.After(probeRecordTimeout):
		t.Fatalf("fixture 没有收到在途请求")
	}
	records := probeWaitRecords(t, controlURL, marker, probeRecordTimeout, nil)
	id, _ := probeString(records[0], "id")
	if _, ok := probeNumber(records[0], "endTime"); ok {
		t.Fatalf("在途记录已经有 endTime")
	}
	t.Logf("在途记录 ID=%q（无 endTime）", id)

	// 第一步：缓存超过 N 但没到 3N，所有记录都很新，清理不应删除任何东西——包括在途记录。
	fillURL := fixturesForFilling(t)
	probeWaitSendMany(t, proxy, fillURL, "/c6/fill-a", 0, 650)
	tickStart := time.Now()
	minVisible := -1
	for time.Since(tickStart) < 9*time.Second {
		ids := probeWaitAllIDs(t, controlURL)
		if minVisible < 0 || len(ids) < minVisible {
			minVisible = len(ids)
		}
		if probeWaitIndex(ids, id) < 0 {
			t.Fatalf("len>N 分支删掉了在途记录 %q（%s 内）", id, time.Since(tickStart))
		}
		time.Sleep(time.Second)
	}
	t.Logf("超过 N 后经过 %s（至少一个 6s 清理 tick）：缓存可见 ID 最少 %d 条，在途记录仍在",
		time.Since(tickStart), minVisible)
	if minVisible < 651 {
		t.Fatalf("新鲜记录被删除：可见 ID 最少 %d 条，期望 651（在途 1 + 填充 650）", minVisible)
	}

	// 第二步：灌到 3N 以上，强制截断保留最后 1200 条，第一条（在途记录）落在被删前缀里。
	probeWaitSendMany(t, proxy, fillURL, "/c6/fill-b", 0, 1200)
	dropped := false
	deadline := time.Now().Add(60 * time.Second)
	var after []string
	for time.Now().Before(deadline) {
		after = probeWaitAllIDs(t, controlURL)
		if len(after) < 1300 && probeWaitIndex(after, id) < 0 {
			dropped = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !dropped {
		t.Fatalf("3N 截断没有删除在途记录 %q（当前可见 %d 条，仍在=%t）",
			id, len(after), probeWaitIndex(after, id) >= 0)
	}
	t.Logf("3N 截断后可见 ID=%d 条，在途记录 %q 已被删除（请求仍未结束）", len(after), id)
	probe := probeGetData(t, controlURL, "startSvrLogTime=-3&startTime=-1&composerReqId="+url.QueryEscape(id))
	if probeWaitComposerTime(probe) != nil {
		t.Fatalf("被截断的在途记录仍能通过 composerReqId 找到")
	}

	// 第三步：放行请求，确认被删记录不会因为后续写入重新出现。
	unblock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("在途请求失败: %v", err)
		}
	case <-time.After(probeRecordTimeout):
		t.Fatalf("在途请求没有结束")
	}
	time.Sleep(1 * time.Second)
	// 用不致命的查询：记录被 abort(true) 清空后继续写入属于未定义路径，可能让源端返回错误，
	// 探针要把“源端还能不能应答”与“记录是否复活”分开记录。
	final, err := probeWaitRawQuery(controlURL, "startSvrLogTime=-3&count=100&startTime=0", 5*time.Second)
	if err != nil {
		t.Logf("放行后在途记录被删的请求结束后 get-data 不可用：%v", err)
		return
	}
	if probeWaitIndex(probeEnvelopeIDs(t, final, "newIds"), id) >= 0 {
		t.Fatalf("被截断的记录在请求结束后重新出现在缓存里")
	}
	composer, err := probeWaitRawQuery(controlURL,
		"startSvrLogTime=-3&startTime=-1&composerReqId="+url.QueryEscape(id), 5*time.Second)
	if err != nil {
		t.Logf("放行后 composerReqId 查询失败：%v", err)
		return
	}
	if probeWaitComposerTime(composer) != nil {
		t.Fatalf("请求结束后被删记录又出现 composerTime")
	}
	t.Logf("放行后在途记录仍不在缓存里（记录被删后不会重新注册）")

	t.Logf("未实测：在途超过 6 分钟的记录会被 clearCache 调用 abort(true)" +
		"（lib/util/data-server.js:196），该分支等待成本过高，契约文档只记源码依据")
}

// fixturesForFilling 返回 C6 用来灌缓存的简单 fixture。
func fixturesForFilling(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = w.Write([]byte("fill-ok"))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// mapOf 把 ID 切片转成集合，用于判断某个 ID 是否属于某一批。
func mapOf(ids []string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// firstOrEmpty 返回切片首项或空串，便于日志。
func firstOrEmpty(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}
