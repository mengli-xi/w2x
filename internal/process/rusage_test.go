package process

import (
	"math"
	"runtime"
	"testing"
)

// TestMaxRSSBytesForOS 覆盖不同平台的 ru_maxrss 单位折算与非法值拒绝。
func TestMaxRSSBytesForOS(t *testing.T) {
	darwin := maxRSSBytesForOS("darwin", 4096)
	if darwin == nil || *darwin != 4096 {
		t.Fatalf("darwin maxrss = %v, want 4096", darwin)
	}
	linux := maxRSSBytesForOS("linux", 4096)
	if linux == nil || *linux != 4096*1024 {
		t.Fatalf("linux maxrss = %v, want %d", linux, 4096*1024)
	}
	if got := maxRSSBytesForOS("freebsd", 4096); got != nil {
		t.Fatalf("unknown OS maxrss = %v, want nil", *got)
	}
	if got := maxRSSBytesForOS("darwin", -1); got != nil {
		t.Fatalf("negative darwin maxrss = %v, want nil", *got)
	}
	if got := maxRSSBytesForOS("linux", -1); got != nil {
		t.Fatalf("negative linux maxrss = %v, want nil", *got)
	}
	if got := maxRSSBytesForOS("linux", math.MaxInt64/1024+1); got != nil {
		t.Fatalf("overflow linux maxrss = %v, want nil", *got)
	}
}

// TestSelfUsageReturnsNonNegativeOnSupportedUnix 覆盖本机 getrusage 返回真实非负值。
func TestSelfUsageReturnsNonNegativeOnSupportedUnix(t *testing.T) {
	usage := SelfUsage()
	switch runtime.GOOS {
	case "darwin", "linux":
		if usage.CPUMs == nil || *usage.CPUMs < 0 {
			t.Fatalf("cpuMs = %v, want non-negative", usage.CPUMs)
		}
		if usage.MaxRSSBytes == nil || *usage.MaxRSSBytes <= 0 {
			t.Fatalf("maxRssBytes = %v, want > 0", usage.MaxRSSBytes)
		}
	}
}
