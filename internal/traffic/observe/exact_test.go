package observe

import (
	"testing"
	"time"

	"w2x/internal/traffic/filter"
)

// TestExactFilterDiscovery 保证 wait 使用共用求值器：子串 method 不锁定，未知 status 仍跟踪，列表命中可交付。
func TestExactFilterDiscovery(t *testing.T) {
	h := newHarness(t, "m:get,post && s:4xx,500", func(o *Options) { o.Count = 3 })
	partial := terminalRecord("partial", testReadyAt, 500, "no")
	method := "XPOST"
	partial.Capture.Method = &method
	events := h.discoveryRound(true, []string{"partial", "outside", "match", "pending"},
		partial,
		terminalRecord("outside", testReadyAt.Add(time.Second), 501, "no"),
		terminalRecord("match", testReadyAt.Add(2*time.Second), 404, "yes"),
		pendingRecord("pending", testReadyAt.Add(3*time.Second)),
	)
	items := itemsOf(events)
	if len(items) != 1 || items[0].Capture.TrafficID != "match" || items[0].Observation.FinalFilterResult != filter.TruthTrue {
		t.Fatalf("items = %+v, want only match", items)
	}
	for _, id := range []string{"partial", "outside"} {
		if _, ok := h.obs.entries[id]; ok {
			t.Fatalf("non-matching record %s must not be tracked", id)
		}
	}
	if _, ok := h.obs.entries["pending"]; !ok {
		t.Fatal("unknown status must remain a candidate")
	}
	if got := h.obs.diagnosticsSummary(); got.UnknownCount != 1 || got.UnknownByField[filter.FieldStatus] != 1 {
		t.Fatalf("diagnostics = %+v", got)
	}
}
