package wait

import (
	"context"
	"fmt"
	"testing"
	"time"

	"w2x/internal/traffic/observe"
	"w2x/internal/whistle/getdata"
)

// discoveryCounts 返回已发生的发现请求的 count 序列（按发生顺序）。
func (f *fakeGetData) discoveryCounts() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	counts := make([]int, 0, len(f.requests))
	for _, request := range f.requests {
		if request.Kind() == getdata.KindDiscover {
			counts = append(counts, request.Count())
		}
	}
	return counts
}

// TestRunKeepsEstimatedDiscoveryCountAcrossPages 锁住 wait 内的发现页 count 估算。
//
// 场景取检查点 5：每条记录约 1.4 MB，单次响应上限 64 MiB。第一页仍按配置页大小 100 请求，适配器
// 减半两次后 25 条成功；同一次 wait 里第二页起直接按估算值 23 请求，不再从 100 重新缩。估算只影响
// 请求形状：命中数等于实际页大小的满页仍然立即续读（waits[1..] 为 0），不会因为 count 变小被误判成
// “已到末尾”。
func TestRunKeepsEstimatedDiscoveryCountAcrossPages(t *testing.T) {
	const (
		perRecord = 1_400_000
		// fullPages 是尾部空页之前的满页数。
		fullPages = 4
	)
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	prepared := options(t, "example.test", 1, 5*time.Second)
	prepared.PageSize = 100
	observation, err := h.entry.Prepare(context.Background(), prepared)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	pages := 0
	served := 0
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		switch request.Kind() {
		case getdata.KindDiscover:
			pages++
			if pages > fullPages {
				// 尾部：空页且没有可推进锚点，状态机回到空闲轮询直到 timeout。
				return reportAnchor(request, discoverResponse(nil, nil, nil, request.Count())), nil
			}
			// 模拟适配器：count × 每条字节数超过上限时按页大小减半，响应里带最终使用的页大小。
			count := request.Count()
			for count > getdata.MinDiscoverCount && int64(count)*perRecord > getdata.DefaultMaxResponseBytes {
				count /= 2
			}
			ids := make([]string, 0, count)
			records := make(map[string]getdata.Record, count)
			for index := 0; index < count; index++ {
				served++
				id := fmt.Sprintf("1780000000000-%d", served)
				ids = append(ids, id)
				// 全部不命中过滤式：观察只跑发现，不会进入候选/交付分支。
				records[id] = recordFixture(id, fmt.Sprintf("https://other.test/%d", served),
					fixtureStartedMS+float64(served), true)
			}
			last := ids[len(ids)-1]
			response := discoverResponse(ids, records, &last, count)
			response.BodyBytes = int(int64(count) * perRecord)
			return reportAnchor(request, response), nil
		default:
			return refreshResponse(nil, nil), nil
		}
	})
	sink := &eventSink{}
	if err := observation.Run(context.Background(), sink.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	counts := h.getdata.discoveryCounts()
	if len(counts) < fullPages+1 {
		t.Fatalf("discovery counts = %v, want at least %d requests", counts, fullPages+1)
	}
	// 第一页仍按配置页大小开始。
	if counts[0] != 100 {
		t.Fatalf("first discovery count = %d, want the configured 100", counts[0])
	}
	// 之后每页都是上一页响应算出的 23（含 tail 空页：没有记录时沿用当前 count）。
	for index := 1; index < len(counts); index++ {
		if counts[index] != 23 {
			t.Fatalf("discovery counts = %v, want 100 then 23", counts)
		}
	}
	// 满页立即续读：25/23 条都等于实际页大小，前几轮不能出现空闲等待。
	waits := h.clock.recordedWaits()
	if len(waits) < fullPages+1 {
		t.Fatalf("waits = %v, want at least %d entries", waits, fullPages+1)
	}
	for index := 0; index <= fullPages; index++ {
		if waits[index] != 0 {
			t.Fatalf("waits[%d] = %s, want 0（满页立即续读）", index, waits[index])
		}
	}
	summary := sink.summary()
	if summary == nil || summary.Reason != observe.SummaryTimeout {
		t.Fatalf("summary = %+v, want timeout", summary)
	}
}
