package getdata

import (
	"testing"
)

func TestNextDiscoveryCursor(t *testing.T) {
	id := func(value string) *string { return &value }
	// pageSize 是本次发现实际使用的 count；响应过大时它可能小于请求值。
	discover := func(pageSize int, newIDs []string, lastID, endID *string) *Response {
		return &Response{Kind: KindDiscover, PageSize: pageSize, NewIDs: newIDs, LastID: lastID, EndID: endID}
	}
	cases := []struct {
		name      string
		input     DiscoveryCursorInput
		want      string
		advanced  bool
		wantError string
		reason    Reason
	}{
		{
			name:     "unfiltered page advances to last id",
			input:    DiscoveryCursorInput{CurrentCursor: "0", RequestedCount: 3, Response: discover(3, []string{"1-a", "1-b", "1-c"}, id("1-c"), id("1-z"))},
			want:     "1-c",
			advanced: true,
		},
		{
			name:     "unfiltered short page still advances to last id",
			input:    DiscoveryCursorInput{CurrentCursor: "1-c", RequestedCount: 3, Response: discover(3, []string{"1-d"}, id("1-d"), id("1-d"))},
			want:     "1-d",
			advanced: true,
		},
		{
			name:     "unfiltered at tail keeps cursor",
			input:    DiscoveryCursorInput{CurrentCursor: "1-d", RequestedCount: 3, Response: discover(3, nil, nil, id("1-d"))},
			want:     "1-d",
			advanced: false,
		},
		{
			name:     "unfiltered empty cache keeps cursor",
			input:    DiscoveryCursorInput{CurrentCursor: "0", RequestedCount: 3, Response: discover(3, nil, nil, nil)},
			want:     "0",
			advanced: false,
		},
		{
			name:     "filtered full page advances to last hit not end id",
			input:    DiscoveryCursorInput{CurrentCursor: "0", RequestedCount: 2, Filtered: true, Response: discover(2, []string{"1-a", "1-c"}, id("1-c"), id("1-z"))},
			want:     "1-c",
			advanced: true,
		},
		{
			name:     "filtered short page advances to end id",
			input:    DiscoveryCursorInput{CurrentCursor: "1-c", RequestedCount: 5, Filtered: true, Response: discover(5, []string{"1-h"}, id("1-h"), id("1-z"))},
			want:     "1-z",
			advanced: true,
		},
		{
			name:     "filtered no hits advances to end id",
			input:    DiscoveryCursorInput{CurrentCursor: "0", RequestedCount: 5, Filtered: true, Response: discover(5, nil, nil, id("1-z"))},
			want:     "1-z",
			advanced: true,
		},
		{
			name:     "filtered no hits empty cache keeps cursor",
			input:    DiscoveryCursorInput{CurrentCursor: "0", RequestedCount: 5, Filtered: true, Response: discover(5, nil, nil, nil)},
			want:     "0",
			advanced: false,
		},
		{
			name:     "filtered no hits at same end id keeps cursor",
			input:    DiscoveryCursorInput{CurrentCursor: "1-z", RequestedCount: 5, Filtered: true, Response: discover(5, nil, nil, id("1-z"))},
			want:     "1-z",
			advanced: false,
		},
		{
			name:      "filtered hit but end id missing",
			input:     DiscoveryCursorInput{CurrentCursor: "0", RequestedCount: 5, Filtered: true, Response: discover(5, []string{"1-a"}, id("1-a"), nil)},
			wantError: "$.data.endId",
		},
		{
			name:      "filtered full page but last id missing",
			input:     DiscoveryCursorInput{CurrentCursor: "0", RequestedCount: 1, Filtered: true, Response: discover(1, []string{"1-a"}, nil, id("1-z"))},
			wantError: "$.data.lastId",
		},
		{
			name:      "unfiltered page but last id missing",
			input:     DiscoveryCursorInput{CurrentCursor: "0", RequestedCount: 1, Response: discover(1, []string{"1-a"}, nil, id("1-a"))},
			wantError: "$.data.lastId",
		},
		{
			name:      "more hits than requested count",
			input:     DiscoveryCursorInput{CurrentCursor: "0", RequestedCount: 1, Filtered: true, Response: discover(1, []string{"1-a", "1-b"}, id("1-b"), id("1-z"))},
			wantError: "$.data.newIds",
		},
		{
			name:      "nil response",
			input:     DiscoveryCursorInput{CurrentCursor: "0", RequestedCount: 1},
			wantError: "$.response",
			reason:    ReasonRequestInvalid,
		},
		{
			name:      "wrong response kind",
			input:     DiscoveryCursorInput{CurrentCursor: "0", RequestedCount: 1, Response: &Response{Kind: KindRefresh}},
			wantError: "$.response",
			reason:    ReasonRequestInvalid,
		},
		{
			name:      "invalid cursor",
			input:     DiscoveryCursorInput{CurrentCursor: "", RequestedCount: 1, Response: discover(1, nil, nil, nil)},
			wantError: "$.currentCursor",
			reason:    ReasonRequestInvalid,
		},
		{
			name: "reduced page size stays a full page",
			input: DiscoveryCursorInput{
				CurrentCursor:  "0",
				RequestedCount: 100,
				Filtered:       true,
				// 响应过大时适配器把页大小减到 2：命中数等于实际页大小，Whistle 在最后一条命中后
				// 就停下了，不能按“扫到缓存末尾”推进到 endId。
				Response: discover(2, []string{"1-a", "1-b"}, id("1-b"), id("1-z")),
			},
			want:     "1-b",
			advanced: true,
		},
		{
			name: "reduced page size below hits is a shape error",
			input: DiscoveryCursorInput{
				CurrentCursor:  "0",
				RequestedCount: 100,
				Filtered:       true,
				Response:       discover(1, []string{"1-a", "1-b"}, id("1-b"), id("1-z")),
			},
			wantError: "$.data.newIds",
		},
		{
			name: "page size above requested count is a shape error",
			input: DiscoveryCursorInput{
				CurrentCursor:  "0",
				RequestedCount: 2,
				Filtered:       true,
				Response:       discover(5, []string{"1-a"}, id("1-a"), id("1-z")),
			},
			wantError: "$.response",
		},
		{
			name:      "invalid count",
			input:     DiscoveryCursorInput{CurrentCursor: "0", RequestedCount: 0, Response: discover(0, nil, nil, nil)},
			wantError: "$.requestedCount",
			reason:    ReasonRequestInvalid,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			next, advanced, err := NextDiscoveryCursor(testCase.input)
			if testCase.wantError != "" {
				reason := testCase.reason
				if reason == "" {
					reason = ReasonResponseInvalid
				}
				assertError(t, err, reason, testCase.wantError)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if next != testCase.want {
				t.Fatalf("cursor = %q, want %q", next, testCase.want)
			}
			if advanced != testCase.advanced {
				t.Fatalf("advanced = %v, want %v", advanced, testCase.advanced)
			}
		})
	}
}

// TestNextDiscoveryCursorKeepsOpaqueIDs 证明游标不被转换成数字或重新排序：
// 返回的字符串必须逐字节等于上游锚点，即使它的字典序与数值序不一致。
func TestNextDiscoveryCursorKeepsOpaqueIDs(t *testing.T) {
	last := "9-z"
	end := "10-a"
	response := &Response{Kind: KindDiscover, PageSize: 5, NewIDs: []string{"9-z"}, LastID: &last, EndID: &end}
	next, advanced, err := NextDiscoveryCursor(DiscoveryCursorInput{
		CurrentCursor:  "previous-cursor",
		RequestedCount: 5,
		Filtered:       true,
		Response:       response,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if next != end || !advanced {
		t.Fatalf("cursor = %q advanced=%v, want %q", next, advanced, end)
	}
}

// TestNextDiscoveryCursorWithAnchor 证明带锚点核对的发现页仍按普通发现推进游标。
//
// 锚点核对（Response.Anchor）只是同一响应里的额外事实，不改变 newIds/lastId/endId 的语义，
// 也不允许因为“锚点不在”就停在原地：边界判断由调用方按契约 §15.11 单独做。
func TestNextDiscoveryCursorWithAnchor(t *testing.T) {
	lastID, endID := "100-002", "100-009"
	page := &Response{
		Kind:     KindDiscover,
		PageSize: 2,
		NewIDs:   []string{"100-001", "100-002"},
		LastID:   &lastID,
		EndID:    &endID,
		Anchor:   &AnchorCheck{ID: "100-001", Present: false},
	}
	cursor, advanced, err := NextDiscoveryCursor(DiscoveryCursorInput{
		CurrentCursor:  "100-001",
		RequestedCount: 2,
		Response:       page,
	})
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	if cursor != lastID || !advanced {
		t.Fatalf("cursor = %q advanced=%v, want %q", cursor, advanced, lastID)
	}
}
