package getdata

import "testing"

// TestNextDiscoveryCount 覆盖发现页 count 估算的边界：零条记录、平均值大于目标、平均值很小、
// 恰好整除与配置页大小小于 100。
func TestNextDiscoveryCount(t *testing.T) {
	// discover 构造一页发现响应；records 用占位 ID 表示条数，BodyBytes 是整页实体字节数。
	discover := func(records int, bodyBytes int) *Response {
		response := &Response{Kind: KindDiscover, BodyBytes: bodyBytes}
		for index := 0; index < records; index++ {
			response.NewIDs = append(response.NewIDs, "1-"+string(rune('a'+index)))
		}
		return response
	}
	const target = int(DefaultMaxResponseBytes / 2)
	cases := []struct {
		name  string
		input DiscoveryCountInput
		want  int
	}{
		{
			name:  "zero records keeps current count",
			input: DiscoveryCountInput{PreviousCount: 40, MaxCount: 100, Response: discover(0, 1024)},
			want:  40,
		},
		{
			name:  "nil response keeps current count",
			input: DiscoveryCountInput{PreviousCount: 40, MaxCount: 100},
			want:  40,
		},
		{
			name:  "zero body bytes clamps to the page size upper bound",
			input: DiscoveryCountInput{PreviousCount: 40, MaxCount: 100, Response: discover(2, 0)},
			want:  100,
		},
		{
			name:  "average above target yields one record",
			input: DiscoveryCountInput{PreviousCount: 100, MaxCount: 100, Response: discover(2, 2*target+2)},
			want:  1,
		},
		{
			name:  "average equal to target yields one record",
			input: DiscoveryCountInput{PreviousCount: 100, MaxCount: 100, Response: discover(2, 2*target)},
			want:  1,
		},
		{
			name:  "tiny records clamp to the page size upper bound",
			input: DiscoveryCountInput{PreviousCount: 100, MaxCount: 100, Response: discover(50, 500)},
			want:  100,
		},
		{
			name:  "exact division rounds up per record and down for the count",
			input: DiscoveryCountInput{PreviousCount: 100, MaxCount: 100, Response: discover(100, 100*(target/25))},
			want:  25,
		},
		{
			name:  "average bytes round up so the estimate stays under the target",
			input: DiscoveryCountInput{PreviousCount: 100, MaxCount: 100, Response: discover(3, 3*(target/25)+1)},
			want:  24,
		},
		{
			name:  "configured page size below 100 caps the estimate",
			input: DiscoveryCountInput{PreviousCount: 2, MaxCount: 2, Response: discover(2, 2048)},
			want:  2,
		},
		{
			name:  "estimate below configured page size wins",
			input: DiscoveryCountInput{PreviousCount: 2, MaxCount: 2, Response: discover(2, 4*target)},
			want:  1,
		},
		{
			name: "explicit byte limit overrides the default",
			input: DiscoveryCountInput{
				PreviousCount:    100,
				MaxCount:         100,
				MaxResponseBytes: 10 * 1024,
				Response:         discover(4, 4096),
			},
			want: 5,
		},
		{
			name:  "previous count below the minimum is treated as one",
			input: DiscoveryCountInput{PreviousCount: 0, MaxCount: 100, Response: discover(0, 0)},
			want:  1,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := NextDiscoveryCount(testCase.input); got != testCase.want {
				t.Fatalf("NextDiscoveryCount(%+v) = %d, want %d", testCase.input, got, testCase.want)
			}
		})
	}
}

// TestNextDiscoveryCountRecoversPageSize 锁住“正文变小以后页大小自己涨回来”。
//
// 估算只看上一页，没有额外的放大状态：同一份输入序列必须先去到 1、再直接回到配置页大小。
func TestNextDiscoveryCountRecoversPageSize(t *testing.T) {
	const target = int(DefaultMaxResponseBytes / 2)
	large := &Response{Kind: KindDiscover, NewIDs: []string{"1-a"}, BodyBytes: 2 * target}
	if got := NextDiscoveryCount(DiscoveryCountInput{PreviousCount: 100, MaxCount: 100, Response: large}); got != 1 {
		t.Fatalf("count after a heavy page = %d, want 1", got)
	}
	small := &Response{Kind: KindDiscover, NewIDs: []string{"1-b", "1-c"}, BodyBytes: 200}
	if got := NextDiscoveryCount(DiscoveryCountInput{PreviousCount: 1, MaxCount: 100, Response: small}); got != 100 {
		t.Fatalf("count after a light page = %d, want 100", got)
	}
}
