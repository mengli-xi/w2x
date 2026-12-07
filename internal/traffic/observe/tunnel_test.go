package observe

import (
	"testing"
	"time"

	"w2x/internal/traffic/warnings"
)

// TestConnectRecordsAreSkippedWithOneWarningPerHost 覆盖 R28：CONNECT 记录不参与候选与锁定，
// 只有 host 命中过滤式 host 条件时告警，同一 host 只告警一次。
func TestConnectRecordsAreSkippedWithOneWarningPerHost(t *testing.T) {
	h := newHarness(t, "d:api.example.com", func(o *Options) { o.Count = 2 })
	events := h.discoveryRound(true,
		[]string{"T1", "T2", "R1"},
		tunnelRecord("T1", "api.example.com", testReadyAt, true),
		tunnelRecord("T2", "other.example.com", testReadyAt, false),
		pendingRecord("R1", testReadyAt.Add(time.Second)),
	)
	if h.obs.stats.TunnelsSkipped != 2 {
		t.Fatalf("tunnelsSkipped = %d, want 2", h.obs.stats.TunnelsSkipped)
	}
	if _, ok := h.obs.entries["T1"]; ok {
		t.Fatal("CONNECT record must not become a candidate or target")
	}
	if h.obs.stats.SelectedTargets != 1 {
		t.Fatalf("selectedTargets = %d, want 1 (only the decrypted request)", h.obs.stats.SelectedTargets)
	}
	found := warningsOf(events)
	if len(found) != 1 {
		t.Fatalf("warnings = %+v, want one", found)
	}
	if found[0].Code != warnings.CodeHTTPSNotDecrypted {
		t.Fatalf("warning code = %q, want %q", found[0].Code, warnings.CodeHTTPSNotDecrypted)
	}
	if found[0].Details["host"] != "api.example.com" {
		t.Fatalf("warning host = %v, want api.example.com", found[0].Details["host"])
	}
	if found[0].Details["recordType"] != "capture-error" {
		t.Fatalf("warning recordType = %v, want capture-error", found[0].Details["recordType"])
	}

	// 第二轮：同一 host 的纯隧道记录不再告警；无关 host 也不告警。
	events = h.nextDiscoveryRound(true,
		[]string{"T3", "T4", "R2"},
		tunnelRecord("T3", "api.example.com", testReadyAt.Add(2*time.Second), false),
		tunnelRecord("T4", "other.example.com", testReadyAt.Add(2*time.Second), true),
		pendingRecord("R2", testReadyAt.Add(3*time.Second)),
	)
	if found := warningsOf(events); len(found) != 0 {
		t.Fatalf("warnings = %+v, want none for a repeated host", found)
	}
	if h.obs.stats.TunnelsSkipped != 4 {
		t.Fatalf("tunnelsSkipped = %d, want 4", h.obs.stats.TunnelsSkipped)
	}
	if h.obs.stats.SelectedTargets != 2 {
		t.Fatalf("selectedTargets = %d, want 2", h.obs.stats.SelectedTargets)
	}
	// tunnel 计数进 summary.stats（这是 Agent 判断“有没有被 CONNECT 挡住”的唯一事实）。
	summary := summaryOf(t, h.tick(30*time.Second))
	if summary.Stats.TunnelsSkipped != 4 {
		t.Fatalf("summary tunnelsSkipped = %d, want 4", summary.Stats.TunnelsSkipped)
	}
	if summary.Reason != SummaryTimeout || summary.MatchedCount != 0 {
		t.Fatalf("summary = %+v, want timeout with nothing delivered", summary)
	}
}

// TestTunnelWarningRecordTypeForPureTunnel 覆盖纯隧道记录的 recordType 归因。
func TestTunnelWarningRecordTypeForPureTunnel(t *testing.T) {
	h := newHarness(t, "d:api.example.com")
	events := h.discoveryRound(true, []string{"T1"}, tunnelRecord("T1", "api.example.com", testReadyAt, false))
	found := warningsOf(events)
	if len(found) != 1 {
		t.Fatalf("warnings = %+v, want one", found)
	}
	if found[0].Details["recordType"] != "tunnel" {
		t.Fatalf("recordType = %v, want tunnel", found[0].Details["recordType"])
	}
}

// TestExplicitTunnelFilterCanLockConnectRecord 覆盖“显式 m:CONNECT 时可锁定”。
func TestExplicitTunnelFilterCanLockConnectRecord(t *testing.T) {
	h := newHarness(t, "m:CONNECT")
	events := h.discoveryRound(true,
		[]string{"T1", "R1"},
		tunnelRecord("T1", "api.example.com", testReadyAt, false),
		pendingRecord("R1", testReadyAt.Add(time.Second)),
	)
	if h.obs.stats.TunnelsSkipped != 0 {
		t.Fatalf("tunnelsSkipped = %d, want 0 when the filter asks for CONNECT", h.obs.stats.TunnelsSkipped)
	}
	if found := warningsOf(events); len(found) != 0 {
		t.Fatalf("warnings = %+v, want none", found)
	}
	items := itemsOf(events)
	if len(items) != 1 || items[0].Capture.TrafficID != "T1" {
		t.Fatalf("items = %+v, want the CONNECT record delivered", items)
	}
	if !items[0].Capture.Tunnel {
		t.Fatal("delivered item must keep the tunnel fact")
	}
	// 纯隧道记录没有 HTTP 事实：已解密的 GET 记录不满足 m:CONNECT，不能误锁定。
	if _, ok := h.obs.entries["R1"]; ok {
		t.Fatal("a decoded GET record must not match m:CONNECT")
	}
}

// TestTunnelWarningNeedsHostCondition 覆盖“取不到 host 条件就不告警”。
func TestTunnelWarningNeedsHostCondition(t *testing.T) {
	h := newHarness(t, "m:GET")
	events := h.discoveryRound(true, []string{"T1"}, tunnelRecord("T1", "api.example.com", testReadyAt, true))
	if found := warningsOf(events); len(found) != 0 {
		t.Fatalf("warnings = %+v, want none without a host condition", found)
	}
	if h.obs.stats.TunnelsSkipped != 1 {
		t.Fatalf("tunnelsSkipped = %d, want 1", h.obs.stats.TunnelsSkipped)
	}
	// 裸 url 子串 `localhost` 不含点，仍不当 host 条件：路径片段与单标签主机名在语法上无法区分。
	bare := newHarness(t, "localhost")
	events = bare.discoveryRound(true, []string{"T1"}, tunnelRecord("T1", "localhost", testReadyAt, true))
	if found := warningsOf(events); len(found) != 0 {
		t.Fatalf("warnings = %+v, want none for a bare url needle", found)
	}
	if bare.obs.stats.TunnelsSkipped != 1 {
		t.Fatalf("tunnelsSkipped = %d, want 1", bare.obs.stats.TunnelsSkipped)
	}
}

// TestTunnelWarningForBareHostCondition 覆盖 `d:localhost`：`d:` 的子串本身就是主机名，不含点也
// 是 host 条件，CONNECT 记录命中时发一次 TRAFFIC_HTTPS_NOT_DECRYPTED。
//
// 宿主机的验收场景是客户端不信任根证书时对 `https://localhost:<port>` 握手失败：Whistle 写下
// url 为 `localhost:443` 的 captureError 记录（契约 §8），过滤式 `d:localhost` 必须能对上它。
func TestTunnelWarningForBareHostCondition(t *testing.T) {
	h := newHarness(t, "d:localhost")
	events := h.discoveryRound(true, []string{"T1"},
		tunnelRecord("T1", "localhost", testReadyAt, true))
	if h.obs.stats.TunnelsSkipped != 1 {
		t.Fatalf("tunnelsSkipped = %d, want 1", h.obs.stats.TunnelsSkipped)
	}
	found := warningsOf(events)
	if len(found) != 1 {
		t.Fatalf("warnings = %+v, want exactly one", found)
	}
	if found[0].Code != warnings.CodeHTTPSNotDecrypted {
		t.Fatalf("warning code = %q, want %q", found[0].Code, warnings.CodeHTTPSNotDecrypted)
	}
	if found[0].Details["host"] != "localhost" {
		t.Fatalf("warning host = %v, want localhost", found[0].Details["host"])
	}
	if found[0].Details["recordType"] != "capture-error" {
		t.Fatalf("warning recordType = %v, want capture-error", found[0].Details["recordType"])
	}
	// 同一 host 的后续隧道记录继续计数但不重复告警。
	events = h.nextDiscoveryRound(true, []string{"T2"},
		tunnelRecord("T2", "localhost", testReadyAt.Add(2*time.Second), false))
	if found := warningsOf(events); len(found) != 0 {
		t.Fatalf("warnings = %+v, want none for a repeated host", found)
	}
	if h.obs.stats.TunnelsSkipped != 2 {
		t.Fatalf("tunnelsSkipped = %d, want 2", h.obs.stats.TunnelsSkipped)
	}
}
