//go:build !unix

package process

// SelfUsage 在非 unix 平台没有 getrusage，返回全 nil。
func SelfUsage() SelfResourceUsage { return SelfResourceUsage{} }

// SelfCPUMs 在非 unix 平台没有 getrusage，返回 nil 而不写 0。
func SelfCPUMs() *int64 { return nil }

// SelfMaxRSSBytes 在非 unix 平台没有可核对的峰值 RSS 来源，返回 nil 而不写 0。
func SelfMaxRSSBytes() *int64 { return nil }
