package process

import "math"

// SelfResourceUsage 是当前进程自身的累计 CPU 与峰值常驻内存。
//
// 两项分别独立可空：平台不支持、单位未核对或系统调用失败时为 nil，不写 0 冒充真实测量值。
type SelfResourceUsage struct {
	// CPUMs 是进程启动以来的 user+sys 累计 CPU 时间（毫秒）。
	CPUMs *int64
	// MaxRSSBytes 是进程启动以来的常驻内存峰值（字节）。
	MaxRSSBytes *int64
}

// maxRSSBytesForOS 把 getrusage.ru_maxrss 按平台单位折算成字节。
//
// darwin 的 ru_maxrss 本身是字节，linux 是 KiB；其他 unix 平台的单位未核对，一律返回 nil。
// 负值或乘法溢出按不可信处理，返回 nil 而不写 0。
func maxRSSBytesForOS(goos string, raw int64) *int64 {
	if raw < 0 {
		return nil
	}
	switch goos {
	case "darwin":
		bytes := raw
		return &bytes
	case "linux":
		if raw > math.MaxInt64/1024 {
			return nil
		}
		bytes := raw * 1024
		return &bytes
	default:
		return nil
	}
}
