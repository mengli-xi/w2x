package getdata

// DiscoveryCursorInput 是下推游标计算的输入。
//
// Response 必须是 KindDiscover 的严格解析结果；Filtered 表示本次查询是否把过滤
// 条件下推给了 Whistle。CurrentCursor 是上一页使用的 opaque 游标；RequestedCount 是调用方
// 请求的页大小，用于确认 Response.PageSize 没有超出请求范围。
type DiscoveryCursorInput struct {
	CurrentCursor  string
	RequestedCount int
	Filtered       bool
	Response       *Response
}

// NextDiscoveryCursor 计算下一页的发现游标。
//
// 规则来自 Whistle 2.10.9 的同步扫描语义：
//   - 无过滤：Whistle 返回 cursor 之后连续的一页；推进到最后一条返回记录即可。
//   - 有过滤且命中数达到实际页大小：Whistle 在最后一条命中后立即停止扫描，后续条目
//     尚未检查，只能推进到 LastID。
//   - 有过滤且命中数未达实际页大小：Whistle 已扫到当时缓存末尾，可以安全推进到 EndID。
//   - 空缓存：endId 在 JSON 中缺失。此时不能编造游标，原样返回当前游标并报告
//     advanced=false，由调用方保留 sentinel（通常是 "0"）。
//
// “实际页大小”取 Response.PageSize，而不是调用方请求的 count：响应过大时适配器会按页大小
// 减半重试，用请求值判断会把“Whistle 中途停下”当成“扫到缓存末尾”，从而跳过未检查的记录。
//
// 游标是 opaque 字符串，这里只做相等比较，不按数字或字典序推导新值。
// 返回的 advanced 仅表示字符串是否变化，不证明中间没有淘汰或缺口。
func NextDiscoveryCursor(input DiscoveryCursorInput) (cursor string, advanced bool, err *Error) {
	if input.Response == nil || input.Response.Kind != KindDiscover {
		return "", false, newError(ReasonRequestInvalid, "$.response")
	}
	if !identifierValid(input.CurrentCursor) {
		return "", false, newError(ReasonRequestInvalid, "$.currentCursor")
	}
	if input.RequestedCount < MinDiscoverCount || input.RequestedCount > MaxDiscoverCount {
		return "", false, newError(ReasonRequestInvalid, "$.requestedCount")
	}
	response := input.Response
	pageSize := response.PageSize
	if pageSize < MinDiscoverCount || pageSize > input.RequestedCount {
		// 页大小只能等于或小于请求值：比请求值大说明响应不是这次查询产生的。
		return "", false, responseInvalid("$.response")
	}
	if len(response.NewIDs) > pageSize {
		return "", false, responseInvalid("$.data.newIds")
	}
	if !input.Filtered {
		if len(response.NewIDs) > 0 {
			if response.LastID == nil {
				return "", false, responseInvalid("$.data.lastId")
			}
			return *response.LastID, *response.LastID != input.CurrentCursor, nil
		}
		// 已到当前缓存尾部（或空缓存）：没有可安全推进的锚点。
		return input.CurrentCursor, false, nil
	}
	switch {
	case len(response.NewIDs) == 0:
		if response.EndID == nil {
			// 空缓存：endId 缺失是正常事实，不当作错误，也不跳到虚构尾部。
			return input.CurrentCursor, false, nil
		}
		return *response.EndID, *response.EndID != input.CurrentCursor, nil
	case len(response.NewIDs) < pageSize:
		if response.EndID == nil {
			// 已命中但 endId 缺失只可能是响应形状异常（扫描与 endId 同一 tick 内产生）。
			return "", false, responseInvalid("$.data.endId")
		}
		return *response.EndID, *response.EndID != input.CurrentCursor, nil
	default:
		if response.LastID == nil {
			return "", false, responseInvalid("$.data.lastId")
		}
		return *response.LastID, *response.LastID != input.CurrentCursor, nil
	}
}
