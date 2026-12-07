package getdata

// DiscoveryCountInput 是“按上一页响应估算下一页发现 count”的输入。
//
// 发现请求的 count 是上限而不是承诺：一页响应可能因为正文过大而超过单次响应上限，适配器只能把页大小
// 减半重试。这个估算把“上一页实测的每条字节数”反馈给调用方，让下一轮直接请求放得下的页大小，而不是
// 每一页都从配置页大小重新减半一遍。
type DiscoveryCountInput struct {
	// PreviousCount 是上一页实际请求的 count（可能已经被估算调小过），1..MaxDiscoverCount。
	PreviousCount int
	// MaxCount 是配置的页大小上限，也是估算结果的上界。
	MaxCount int
	// MaxResponseBytes 是单次响应字节上限；0 表示 DefaultMaxResponseBytes。
	//
	// 生产装配（`trafficdeps.GetDataClient` / `ObservationClient`）都用适配器默认上限，因此这里不传
	// 也能与 Client 使用同一份配置；显式传入只给“自定义上限的 Client”和单测使用。
	MaxResponseBytes int64
	// Response 是上一页的发现响应；nil 表示没有可用的估算依据。
	Response *Response
}

// NextDiscoveryCount 返回下一页发现请求应使用的 count。
//
// 估算规则：
//   - 上一页有记录（`len(NewIDs) > 0`）时，每条平均字节数 = ⌈响应字节数 ÷ 记录条数⌉（向上取整，避免
//     一页略超上限）；下一页 count = ⌊目标字节数 ÷ 平均字节数⌋，目标字节数是单次响应上限的一半，
//     留出信封与单条记录超过平均值时的余量；
//   - 上一页没有记录（含 Response 为 nil）时沿用当前 count：没有实测样本时改小页大小只会让
//     “设备安静”的观察多跑几轮；
//   - 结果一律夹到 [MinDiscoverCount, MaxCount]。
//
// 估算偏小时由 Client 的“响应过大按页大小减半重试”兜底，所以这里宁可取整偏大（每页略超目标字节数），
// 也不额外留出安全系数。正文变小以后平均字节数随之变小，count 自然涨回 MaxCount，不需要单独的
// “逐步放大”状态。
//
// 纯函数：不读配置、不发请求、不改 Response；调用方负责在每一页之后用上一页的响应重新算一次。
func NextDiscoveryCount(input DiscoveryCountInput) int {
	upper := input.MaxCount
	if upper > MaxDiscoverCount {
		upper = MaxDiscoverCount
	}
	if upper < MinDiscoverCount {
		upper = MinDiscoverCount
	}
	previous := input.PreviousCount
	if previous < MinDiscoverCount {
		previous = MinDiscoverCount
	}
	if previous > upper {
		previous = upper
	}
	if input.Response == nil {
		return previous
	}
	records := int64(len(input.Response.NewIDs))
	if records <= 0 {
		return previous
	}
	bodyBytes := int64(input.Response.BodyBytes)
	if bodyBytes < 0 {
		bodyBytes = 0
	}
	// 向上取整：平均字节数宁可高估，否则“刚好整除”的下取整会让估算页大小反复略微超出上限。
	perRecord := (bodyBytes + records - 1) / records
	if perRecord < 1 {
		// 空正文页面（或测试里的零字节响应）：没有可测的字节量，按最小单位算，由上限夹住。
		perRecord = 1
	}
	target := input.MaxResponseBytes
	if target <= 0 {
		target = DefaultMaxResponseBytes
	}
	target /= 2
	count := target / perRecord
	if count < MinDiscoverCount {
		count = MinDiscoverCount
	}
	if count > int64(upper) {
		count = int64(upper)
	}
	return int(count)
}
