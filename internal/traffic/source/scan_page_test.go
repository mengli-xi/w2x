package source

import (
	"context"
	"fmt"
	"testing"

	"w2x/internal/whistle/getdata"
)

// sizeLimitedGetData 是模拟适配器“单次响应字节上限 + 按页大小减半重试”的假 get-data 端口。
//
// 与 `getdata.Client` 的区别只有一处：减半重试在这里同步完成并记录每一次尝试的 count，方便断言
// “这一页从哪个页大小开始缩”。响应字节数按 `count × perRecord` 记账，不真的分配正文。
type sizeLimitedGetData struct {
	// records 是缓存里的全部记录（旧→新）；ID 同时是这一页的游标。
	records []getdata.Record
	// boundary 是扫描开始时固定的 endId。
	boundary string
	// perRecord 是每条记录的响应字节数（模拟 base64 正文）。
	perRecord int64
	// limit 是单次响应字节上限。
	limit int64
	// counts 记录每次发现尝试实际请求的 count，按发生顺序。
	counts []int
}

// Do 实现 GetData。
func (f *sizeLimitedGetData) Do(ctx context.Context, request getdata.Request) (*getdata.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch request.Kind() {
	case getdata.KindEndProbe:
		boundary := f.boundary
		return &getdata.Response{Kind: getdata.KindEndProbe, EndID: &boundary, BodyBytes: 64}, nil
	case getdata.KindComposerTime:
		return &getdata.Response{Kind: getdata.KindComposerTime, ComposerTime: &getdata.ComposerTime{StartTime: 1}, BodyBytes: 64}, nil
	case getdata.KindDiscover:
		return f.discover(request), nil
	default:
		return nil, fmt.Errorf("unexpected get-data request kind %s", request.Kind())
	}
}

// discover 按游标返回一页，并在响应超过上限时按适配器语义减半重试同一个窗口。
func (f *sizeLimitedGetData) discover(request getdata.Request) *getdata.Response {
	start := 0
	if cursor := request.Cursor(); cursor != getdata.InitialCursor {
		for index, record := range f.records {
			if record.ID == cursor {
				start = index + 1
				break
			}
		}
	}
	count := request.Count()
	for {
		f.counts = append(f.counts, count)
		window := f.records[start:]
		if len(window) > count {
			window = window[:count]
		}
		size := int64(len(window)) * f.perRecord
		if size > f.limit && count > getdata.MinDiscoverCount {
			count /= 2
			continue
		}
		response := &getdata.Response{
			Kind:      getdata.KindDiscover,
			NewIDs:    make([]string, 0, len(window)),
			Records:   make(map[string]getdata.Record, len(window)),
			PageSize:  count,
			BodyBytes: int(size),
		}
		for _, record := range window {
			response.NewIDs = append(response.NewIDs, record.ID)
			response.Records[record.ID] = record
		}
		if last := len(response.NewIDs); last > 0 {
			lastID := response.NewIDs[last-1]
			response.LastID = &lastID
		}
		return response
	}
}

// TestScanKeepsEstimatedPageSizeAcrossPages 锁住“发现页超限缩页后，下一页从估算值开始”。
//
// 场景取检查点 5：每条记录约 1.4 MB（base64 正文），单次响应上限 64 MiB。第一页仍按配置页大小 100
// 请求，适配器减半两次后 25 条成功；之后每页直接按估算值 23 请求，不再重新从 100 缩一遍。记录本身
// 仍然一条不漏、顺序不变。
func TestScanKeepsEstimatedPageSizeAcrossPages(t *testing.T) {
	const (
		perRecord   = 1_400_000
		recordCount = 120
	)
	records := make([]getdata.Record, 0, recordCount)
	for index := 1; index <= recordCount; index++ {
		records = append(records, record(fmt.Sprintf("r%d", index),
			"https://example.test/"+fmt.Sprint(index), float64(index*1000)))
	}
	client := &sizeLimitedGetData{
		records:   records,
		boundary:  records[recordCount-1].ID,
		perRecord: perRecord,
		limit:     getdata.DefaultMaxResponseBytes,
	}
	state := runningFixture(fixtureIncarnation, 3000)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client,
		Limits{})
	visitor := &visitIDs{}
	result, err := reader.Scan(context.Background(), ScanOptions{Visit: visitor.visit})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	// 只有第一页需要减半（100 → 50 → 25）；之后每页的 count 直接是上一页算出的 23。
	wantCounts := []int{100, 50, 25, 23, 23, 23, 23, 23}
	if len(client.counts) != len(wantCounts) {
		t.Fatalf("discovery attempt counts = %v, want %v", client.counts, wantCounts)
	}
	for index, want := range wantCounts {
		if client.counts[index] != want {
			t.Fatalf("discovery attempt counts = %v, want %v", client.counts, wantCounts)
		}
	}
	// 记录不跳过、不重复、顺序不变。
	if len(visitor.ids) != recordCount {
		t.Fatalf("visited %d records, want %d", len(visitor.ids), recordCount)
	}
	for index, id := range visitor.ids {
		if id != records[index].ID {
			t.Fatalf("visited[%d] = %s, want %s", index, id, records[index].ID)
		}
	}
	if result.Pages != 6 || result.Evaluated != recordCount || result.Skipped != 0 {
		t.Fatalf("result = %+v", result)
	}
	if result.StopReason != StopEndBoundary {
		t.Fatalf("stop reason = %s", result.StopReason)
	}
}
