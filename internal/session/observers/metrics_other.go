//go:build !unix

package observers

// selfCPUMs 在非 unix 平台没有 getrusage，因此写 null 而不是 0。
func selfCPUMs() *int64 { return nil }

// selfRSSBytes 在非 unix 平台没有可核对的 RSS 数据源，因此写 null 而不是 0。
func selfRSSBytes() *int64 { return nil }
