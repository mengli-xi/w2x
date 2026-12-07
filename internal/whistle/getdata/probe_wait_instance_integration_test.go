//go:build integration && unix

package getdata_test

// 本文件实现检查点 4 契约探针 C7（源实例身份与空闲轮询成本）、C8（HTTPS MITM 时
// CONNECT 与内层记录的先后，以及 url= 下推是否命中 CONNECT）、C9（外部 stop/kill 与
// 同端口换实例时 get-data 的表现）。
//
// 进程安全：所有信号都只发给测试实例自己记录的 pid/进程组，不做任何命令行模式匹配；
// 宿主机上可能有用户自己的 Whistle 实例。停止走 integration_test.go 里与
// internal/whistle/proc 同样的“记录 pid → 信号 → Wait → 确认消失”路径。

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"w2x/internal/whistle/control"
)

// probeWaitServerPID 读出 server.pid；缺失或类型不符时返回 0,false。
func probeWaitServerPID(envelope map[string]any) (int, bool) {
	server, ok := envelope["server"].(map[string]any)
	if !ok {
		return 0, false
	}
	number, ok := server["pid"].(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := strconv.Atoi(number.String())
	if err != nil {
		return 0, false
	}
	return parsed, true
}

// TestProbeWaitIdentityAndCost 验证 C7：身份字段可用性与空闲轮询成本。
//
// 身份字段来自 biz/webui/cgi-bin/util.js 的 getServerInfo（pid=process.pid、port、
// version、baseDir 等），每次 get-data 都会带上；这里只验证它们能否稳定绑定实例。
func TestProbeWaitIdentityAndCost(t *testing.T) {
	instance := startWhistle(t)
	proxy := probeWaitClient(t, instance)
	fixture := startBodyFixture(t)
	controlURL := instance.controlURL

	marker := probeMarker("c7")
	status, _, err := probeSend(t, proxy, http.MethodGet, formURL(fixture.URL, "/c7/idle", marker), nil, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("初始请求失败: status=%d err=%v", status, err)
	}
	ids := probeWaitAllIDs(t, controlURL)
	if len(ids) == 0 {
		t.Fatalf("没有记录可供读取 endId")
	}
	cursor := ids[len(ids)-1]
	query := "startSvrLogTime=-3&count=0&startTime=" + url.QueryEscape(cursor)

	envelope := probeGetData(t, controlURL, query)
	t.Logf("信封顶层字段=%v", probeKeys(envelope))
	identity := probeWaitIdentity(t, envelope)
	probeLog(t, "身份字段", identity)

	server, ok := envelope["server"].(map[string]any)
	if !ok {
		t.Fatalf("信封没有 server 对象")
	}
	pid, ok := probeWaitServerPID(envelope)
	if !ok || pid <= 0 {
		t.Fatalf("server.pid=%v 不是正整数", server["pid"])
	}
	parsed, err := url.Parse(instance.controlURL)
	if err != nil {
		t.Fatalf("解析 control URL: %v", err)
	}
	if port, ok := server["port"].(json.Number); !ok || port.String() != parsed.Port() {
		t.Fatalf("server.port=%v，期望 %s", server["port"], parsed.Port())
	}
	if version, ok := envelope["version"].(string); !ok || version != whistleVersion {
		t.Fatalf("信封 version=%v，期望 %q", envelope["version"], whistleVersion)
	}
	t.Logf("server.pid=%d，测试启动的进程 pid=%d，相同=%t",
		pid, instance.cmd.Process.Pid, pid == instance.cmd.Process.Pid)

	t.Run("idle round bytes", func(t *testing.T) {
		// 每轮只带 count=0：没有新请求时 newIds 为空，响应只有固定元信息。
		sizes := make([]int64, 0, 20)
		for round := 0; round < 20; round++ {
			sizes = append(sizes, probeWaitResponseBytes(t, controlURL, query))
		}
		minSize, maxSize := sizes[0], sizes[0]
		total := int64(0)
		for _, size := range sizes {
			if size < minSize {
				minSize = size
			}
			if size > maxSize {
				maxSize = size
			}
			total += size
		}
		t.Logf("空闲 count=0 轮询：%d 轮，字节 min=%d avg=%d max=%d", len(sizes), minSize, total/int64(len(sizes)), maxSize)
		if minSize <= 0 {
			t.Fatalf("空闲轮询返回 0 字节")
		}
		if maxSize-minSize > 512 {
			t.Logf("空闲轮询的响应字节波动 %d 字节（可能来自 server.mac/lastSvrLogId 等字段）", maxSize-minSize)
		}

		withoutSvrLog := probeWaitResponseBytes(t, controlURL, "count=0&startTime="+url.QueryEscape(cursor))
		withSvrLog := "startSvrLogTime=-3&count=0&startTime=" + url.QueryEscape(cursor)
		t.Logf("不带 startSvrLogTime=-3 的空闲轮询=%d 字节；带 -3=%d 字节",
			withoutSvrLog, probeWaitResponseBytes(t, controlURL, withSvrLog))
	})

	t.Run("sixty seconds of 500ms polling", func(t *testing.T) {
		before, psOK, psErr := probeWaitCPUTime(pid)
		if !psOK {
			// 沙箱禁止执行 /bin/ps：按要求 skip 并写明原因，不改成测试专用实现。
			t.Skipf("ps 不可用，无法读取 PID %d 的 CPU：%v", pid, psErr)
		}
		rounds := 0
		failures := 0
		pidChanges := 0
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			start := time.Now()
			round, err := probeWaitRawQuery(controlURL, query, 5*time.Second)
			if err != nil {
				failures++
				t.Logf("第 %d 轮失败：%v", rounds, err)
			} else {
				if roundPID, ok := probeWaitServerPID(round); ok && roundPID != pid {
					pidChanges++
				}
			}
			rounds++
			if remain := 500*time.Millisecond - time.Since(start); remain > 0 {
				time.Sleep(remain)
			}
		}
		after, psOK, psErr := probeWaitCPUTime(pid)
		if !psOK {
			t.Fatalf("第二轮 ps 读取失败：%v", psErr)
		}
		delta := after - before
		t.Logf("60s × 500ms 空闲轮询：%d 轮，失败 %d 轮，pid 变化 %d 次，Whistle(pid=%d) CPU 增量=%s（单核占比约 %.2f%%）",
			rounds, failures, pidChanges, pid, delta, float64(delta)/float64(60*time.Second)*100)
		if pidChanges != 0 {
			t.Fatalf("轮询期间 server.pid 变化 %d 次，实例身份不稳定", pidChanges)
		}
		if failures != 0 {
			t.Fatalf("空闲轮询失败 %d 轮", failures)
		}
	})
}

// TestProbeWaitHTTPSOrder 验证 C8：HTTPS 连接上 CONNECT 记录与内层 HTTPS 记录的关系。
//
// 第一轮宿主机实测推翻了这个探针原来的前提：MITM 成功的连接**没有** CONNECT 记录。
// 源码依据（lib/tunnel.js:255-282）：命中拦截时直接 `dispatch(...)` 并 return，
// 创建 CONNECT 数据记录的 `handleTunnel` 根本不会执行；只有未拦截的纯隧道才写那条
// `url: options.host` 的 isHttps 记录（lib/tunnel.js:317-330）。TLS 失败时另有
// captureError 记录（lib/tunnel.js:104-124，见契约 §8）。
//
// 另外 `enable://intercept` 会写 req._filters.intercept（lib/util/index.js:2023、2213-2217），
// 让 isCustomIntercept() 对所有 host 成立，包括 IP host。所以“纯隧道”子用例必须用
// 一个没有写规则的实例，否则 IP 连接也会走拦截 + captureError 路径。
//
// 三个要回答的问题：
//  1. MITM 成功：只有内层 https 记录，`url=tunnel://<domain>` 命中 0 条；
//  2. 纯隧道（IP host，不拦截）：只有 CONNECT 记录，没有任何内层记录；
//  3. url 下推：`d:` 推出的 host 子串会命中 CONNECT 记录，但那条记录没有内层请求事实。
func TestProbeWaitHTTPSOrder(t *testing.T) {
	t.Run("mitm leaves only the inner record", func(t *testing.T) {
		instance := startWhistleWithOptions(t, whistleOptions{rulesEnabled: true})
		controlURL := instance.controlURL

		tlsFixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "text/plain")
			_, _ = w.Write([]byte("tls-mitm-ok"))
		}))
		t.Cleanup(tlsFixture.Close)
		parsedFixture, err := url.Parse(tlsFixture.URL)
		if err != nil {
			t.Fatalf("解析 TLS fixture URL: %v", err)
		}
		domain := "w2x-probe-mitm.invalid"
		client := probeControlClient(t, instance)
		probeWriteList(t, client, control.ManagedSessionListName,
			control.HTTPSInterceptBaseline+domain+" 127.0.0.1:"+parsedFixture.Port()+"\n", true)

		// 客户端直接信任测试自签 CA（InsecureSkipVerify）：不修改系统证书，也不装 Whistle 根证书。
		transport := probeTransport(t, instance)
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // 探针只连本地 fixture
		proxy := &http.Client{Transport: transport, Timeout: 30 * time.Second}

		marker := probeMarker("c8-mitm")
		target := "https://" + domain + "/c8/inner?" + marker
		requestStartedAt := time.Now()
		status, payload, err := probeSend(t, proxy, http.MethodGet, target, nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("MITM HTTPS 请求失败: status=%d err=%v", status, err)
		}
		if string(payload) != "tls-mitm-ok" {
			t.Fatalf("内层响应正文=%q，期望 tls-mitm-ok", string(payload))
		}
		inner := probeWaitRecords(t, controlURL, marker, probeRecordTimeout, nil)[0]
		probeLog(t, "内层 HTTPS 记录摘要", probeWaitDescribeRecord(inner))
		innerURL, _ := probeString(inner, "url")
		if !strings.HasPrefix(innerURL, "https://"+domain+"/c8/inner") {
			t.Fatalf("内层记录 url=%q，期望完整 https URL", innerURL)
		}
		if _, ok := inner["isHttps"]; ok {
			t.Logf("内层 HTTPS 记录带 isHttps 字段（检查点 3 结论说通常没有）")
		}
		if got := probeWaitBodyBytes(t, inner, "res"); got != len("tls-mitm-ok") {
			t.Fatalf("内层记录响应正文长度=%d，期望 %d", got, len("tls-mitm-ok"))
		}
		innerStart, _ := probeNumber(inner, "startTime")
		innerEnd, _ := probeNumber(inner, "endTime")
		t.Logf("MITM 内层记录：请求发出到 startTime=%dms，startTime→endTime=%dms",
			innerStart-requestStartedAt.UnixMilli(), innerEnd-innerStart)

		// 关键事实：被拦截的连接不写 CONNECT 记录。
		tunnelEnvelope := probeGetData(t, controlURL,
			"startSvrLogTime=-3&count=100&startTime=0&url="+url.QueryEscape("tunnel://"+domain))
		if ids := probeEnvelopeIDs(t, tunnelEnvelope, "newIds"); len(ids) != 0 {
			probeLog(t, "意外出现的隧道记录", probeDataRecords(t, tunnelEnvelope))
			t.Fatalf("MITM 连接出现了 %d 条隧道记录（源码：拦截分支不写 CONNECT 记录）", len(ids))
		}
		t.Logf("MITM 连接没有 CONNECT 记录：url=tunnel://%s 命中 0 条", domain)

		// d: 下推的 host 子串在这个连接上只命中内层记录。
		matched := probeDiscover(t, controlURL, domain)
		if len(matched) != 1 {
			probeLog(t, "url=domain 的命中集合", matched)
			t.Fatalf("url=%s 命中 %d 条，期望只有内层 1 条", domain, len(matched))
		}
		if isHTTPS, ok := matched[0]["isHttps"].(bool); ok && isHTTPS {
			t.Fatalf("url=%s 命中了隧道记录", domain)
		}
		t.Logf("url=%s 只命中内层记录（d: 推出 host 子串在 MITM 下不会命中 CONNECT）", domain)
	})

	t.Run("plain tunnel leaves only the connect record", func(t *testing.T) {
		// 不写任何规则：IP host 不拦截（lib/tunnel.js:196-201），只建立纯隧道。
		// 客户端不信任自签证书，所以没有内层记录。
		instance := startWhistle(t)
		controlURL := instance.controlURL
		ipFixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("tunnel-ok"))
		}))
		t.Cleanup(ipFixture.Close)
		parsedIP, err := url.Parse(ipFixture.URL)
		if err != nil {
			t.Fatalf("解析 IP TLS fixture URL: %v", err)
		}
		proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
		marker := probeMarker("c8-tunnel")
		target := "https://127.0.0.1:" + parsedIP.Port() + "/c8/tunnel?" + marker
		requestStartedAt := time.Now()
		status, _, err := probeSend(t, proxy, http.MethodGet, target, nil, nil)
		if err == nil {
			t.Fatalf("客户端居然信任了自签证书，场景不成立: %d", status)
		}
		t.Logf("纯隧道请求的客户端错误=%v", err)

		var connect map[string]any
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) && connect == nil {
			for _, record := range probeDiscover(t, controlURL, "") {
				if isHTTPS, ok := record["isHttps"].(bool); !ok || !isHTTPS {
					continue
				}
				if recordURL, _ := probeString(record, "url"); recordURL == "127.0.0.1:"+parsedIP.Port() {
					connect = record
					break
				}
			}
			if connect == nil {
				time.Sleep(20 * time.Millisecond)
			}
		}
		if connect == nil {
			t.Fatalf("10s 内没有出现 CONNECT 记录")
		}
		probeLog(t, "纯隧道 CONNECT 记录摘要", probeWaitDescribeRecord(connect))
		connectID, _ := probeString(connect, "id")
		connectStart, _ := probeNumber(connect, "startTime")
		connectEnd, _ := probeNumber(connect, "endTime")
		t.Logf("纯隧道 CONNECT：请求发出到 startTime=%dms，startTime→endTime=%dms",
			connectStart-requestStartedAt.UnixMilli(), connectEnd-connectStart)

		// 没有任何内层记录：marker 只出现在客户端请求里。
		if inner := probeDiscover(t, controlURL, marker); len(inner) != 0 {
			probeLog(t, "意外出现的内层记录", inner)
			t.Fatalf("纯隧道出现了内层记录")
		}
		t.Logf("纯隧道没有内层记录：marker 命中 0 条")

		// url 下推 host 子串（模拟 d:）会命中 CONNECT 记录，但这条记录没有内层请求事实。
		matched := probeDiscover(t, controlURL, "127.0.0.1:"+parsedIP.Port())
		if len(matched) != 1 {
			t.Fatalf("url=127.0.0.1:%s 命中 %d 条，期望 1 条 CONNECT 记录", parsedIP.Port(), len(matched))
		}
		if isHTTPS, ok := matched[0]["isHttps"].(bool); !ok || !isHTTPS {
			t.Fatalf("url=host:port 命中的不是隧道记录")
		}
		if id, _ := probeString(matched[0], "id"); id != connectID {
			t.Fatalf("url=host:port 命中的记录 %q 不是 CONNECT 记录 %q", id, connectID)
		}
		if _, ok := probeSideField(matched[0], "req", "size"); ok {
			t.Logf("CONNECT 记录带 req.size（检查点 3 说没有，需回填）")
		}
		t.Logf("url=host:port（d: 的 host 子串）命中 CONNECT 记录 %q，该记录 req.method=CONNECT、无内层请求", connectID)
	})
}

// TestProbeWaitInstanceChange 验证 C9：外部 stop/kill 与同端口换实例时 get-data 的响应。
//
// 源码依据：缓存只在 node 进程内存里（lib/util/data-server.js 的模块级 ids/reqData），
// 所以换实例后 oldId 必然查不到；server.pid 是处理该请求的进程（biz/webui/cgi-bin/util.js:30），
// 可以作为“换实例”的第一手信号。
func TestProbeWaitInstanceChange(t *testing.T) {
	t.Run("same port restart", func(t *testing.T) {
		port := freePort(t)
		storage := "w2x-wait-restart-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		first := startWhistleWithOptions(t, whistleOptions{port: port, storage: storage})
		firstProxy := probeWaitClient(t, first)
		fixture := startBodyFixture(t)
		marker := probeMarker("c9-restart")
		if status, _, err := probeSend(t, firstProxy, http.MethodGet,
			formURL(fixture.URL, "/c9/restart", marker), nil, nil); err != nil || status != http.StatusOK {
			t.Fatalf("第一个实例的请求失败: status=%d err=%v", status, err)
		}
		ids := probeWaitAllIDs(t, first.controlURL)
		cursor := ids[len(ids)-1]
		before := probeGetData(t, first.controlURL, "startSvrLogTime=-3&count=0&startTime="+url.QueryEscape(cursor))
		identityBefore := probeWaitIdentity(t, before)
		pidBefore, _ := probeWaitServerPID(before)
		probeLog(t, "旧实例身份", identityBefore)

		first.stop(t)
		stoppedResponse, stoppedErr := probeWaitRawQuery(first.controlURL,
			"startSvrLogTime=-3&count=0&startTime=0", 2*time.Second)
		if stoppedErr != nil {
			t.Logf("旧实例被正常停止后 get-data 失败：%v", stoppedErr)
		} else {
			t.Logf("旧实例停止后 get-data 仍然返回：%s", probeJSON(t, probeWaitIdentity(t, stoppedResponse)))
		}

		second := startWhistleWithOptions(t, whistleOptions{port: port, storage: storage})
		after := probeGetData(t, second.controlURL, "startSvrLogTime=-3&count=0&startTime=0")
		identityAfter := probeWaitIdentity(t, after)
		pidAfter, _ := probeWaitServerPID(after)
		probeLog(t, "新实例身份", identityAfter)
		if pidBefore <= 0 || pidAfter <= 0 {
			t.Fatalf("身份里的 server.pid 不可用：before=%d after=%d", pidBefore, pidAfter)
		}
		if pidAfter == pidBefore {
			t.Fatalf("同一端口重启后 server.pid 没变（%d），无法识别换了实例", pidBefore)
		}
		t.Logf("同一端口重启：port 相同=%t，pid %d -> %d（不同）",
			identityBefore["port"] == identityAfter["port"], pidBefore, pidAfter)
		for _, key := range []string{"port", "version", "wName", "nodeVersion"} {
			if identityBefore[key] != identityAfter[key] {
				t.Logf("身份字段 %s 也变了：%v -> %v", key, identityBefore[key], identityAfter[key])
			}
		}
		// 空缓存：源码里 ids/reqData 都是进程内变量。
		if newIDs := probeEnvelopeIDs(t, after, "newIds"); len(newIDs) != 0 {
			t.Fatalf("新实例 count=0 返回了 newIds=%v", newIDs)
		}
		if _, ok := probeDataObject(t, after)["endId"]; ok {
			t.Fatalf("新实例空缓存却返回了 endId")
		}
		oldProbe := probeGetData(t, second.controlURL,
			"startSvrLogTime=-3&count=2&startTime="+url.QueryEscape(cursor))
		if ids := probeEnvelopeIDs(t, oldProbe, "newIds"); len(ids) != 0 {
			t.Fatalf("新实例读到了旧实例的 ID %v", ids)
		}
		if probeWaitComposerTime(oldProbe) != nil {
			t.Fatalf("新实例仍能通过 composerReqId 找到旧实例的记录")
		}
		t.Logf("新实例看不到旧实例的任何记录（%q 不在缓存里）", cursor)
	})

	t.Run("kill with recorded pid", func(t *testing.T) {
		instance := startWhistle(t)
		proxy := probeWaitClient(t, instance)
		fixture := startBodyFixture(t)
		marker := probeMarker("c9-kill")
		if status, _, err := probeSend(t, proxy, http.MethodGet,
			formURL(fixture.URL, "/c9/kill", marker), nil, nil); err != nil || status != http.StatusOK {
			t.Fatalf("kill 前请求失败: status=%d err=%v", status, err)
		}
		ids := probeWaitAllIDs(t, instance.controlURL)
		cursor := ids[len(ids)-1]
		envelope := probeGetData(t, instance.controlURL, "startSvrLogTime=-3&count=0&startTime="+url.QueryEscape(cursor))
		pid, ok := probeWaitServerPID(envelope)
		if !ok {
			server, _ := envelope["server"].(map[string]any)
			t.Fatalf("信封没有可用的 server.pid：%v", server["pid"])
		}
		t.Logf("准备对测试实例自己记录的 pid=%d 发 SIGKILL（不做命令行模式匹配）", pid)
		if err := syscall.Kill(instance.cmd.Process.Pid, syscall.SIGKILL); err != nil {
			t.Fatalf("向测试实例 pid=%d 发 SIGKILL: %v", instance.cmd.Process.Pid, err)
		}
		select {
		case <-instance.exited:
		case <-time.After(10 * time.Second):
			t.Fatalf("SIGKILL 后主进程没有退出")
		}
		response, err := probeWaitRawQuery(instance.controlURL,
			"startSvrLogTime=-3&count=0&startTime=0", 2*time.Second)
		if err != nil {
			t.Logf("kill 后 get-data 失败：%v", err)
			return
		}
		newPID, _ := probeWaitServerPID(response)
		t.Logf("kill 主进程后 get-data 仍有响应：server.pid=%d（原 %d），字段=%s",
			newPID, pid, probeJSON(t, probeWaitIdentity(t, response)))
		if newPID == pid {
			t.Fatalf("主进程已被 SIGKILL 却仍以同一 pid 应答")
		}
	})
}
