package checkpoint4

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newFakeWhistlePackage 建立最小 Whistle 包目录（只含插桩涉及的两个文件）。
func newFakeWhistlePackage(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "biz", "webui", "cgi-bin"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "package.json"),
		[]byte(`{"name":"whistle","version":"2.10.9"}`), 0o644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, getDataHandlerRelativePath),
		[]byte("module.exports = function(req, res) {};\n"), 0o644); err != nil {
		t.Fatalf("write handler: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, defaultMainEntry),
		[]byte("// main entry\n"), 0o644); err != nil {
		t.Fatalf("write main: %v", err)
	}
	return root
}

// TestApplyGetDataCounterPatch 覆盖插桩内容与幂等性。
func TestApplyGetDataCounterPatch(t *testing.T) {
	root := newFakeWhistlePackage(t)
	counterDir := filepath.Join(t.TempDir(), "counters")
	if err := ApplyGetDataCounterPatch(root, counterDir); err != nil {
		t.Fatalf("ApplyGetDataCounterPatch: %v", err)
	}
	handler, err := os.ReadFile(filepath.Join(root, getDataHandlerRelativePath))
	if err != nil {
		t.Fatalf("read handler: %v", err)
	}
	if !strings.Contains(string(handler), getDataCounterMarker) ||
		!strings.Contains(string(handler), "getdata-counter.js')(module)") {
		t.Fatalf("handler was not patched:\n%s", handler)
	}
	main, err := os.ReadFile(filepath.Join(root, defaultMainEntry))
	if err != nil {
		t.Fatalf("read main: %v", err)
	}
	if !strings.Contains(string(main), "./w2x-bench-getdata-counter.js').initialize()") {
		t.Fatalf("main entry was not patched:\n%s", main)
	}
	if strings.Contains(string(main), "cgi-bin/get-data.js") {
		t.Fatalf("main entry must not load get-data before configuration is initialized:\n%s", main)
	}
	module, err := os.ReadFile(filepath.Join(root, counterModuleName))
	if err != nil {
		t.Fatalf("read counter module: %v", err)
	}
	if !strings.Contains(string(module), counterDir) ||
		!strings.Contains(string(module), "getDataModule.exports = function") {
		t.Fatalf("counter module = %s", module)
	}
	// 第二次调用不能重复追加。
	before := len(handler)
	if err := ApplyGetDataCounterPatch(root, counterDir); err != nil {
		t.Fatalf("second patch: %v", err)
	}
	again, err := os.ReadFile(filepath.Join(root, getDataHandlerRelativePath))
	if err != nil {
		t.Fatalf("read handler: %v", err)
	}
	if len(again) != before {
		t.Fatalf("patch is not idempotent: %d -> %d bytes", before, len(again))
	}
}

// TestApplyGetDataCounterPatchRejectsWrongLayout 覆盖非 Whistle 目录的拒绝。
func TestApplyGetDataCounterPatchRejectsWrongLayout(t *testing.T) {
	if err := ApplyGetDataCounterPatch(t.TempDir(), t.TempDir()); err == nil {
		t.Fatal("a directory without get-data.js must be rejected")
	}
}

// TestReadGetDataCounters 覆盖计数文件求和、缺失目录与损坏文件。
func TestReadGetDataCounters(t *testing.T) {
	directory := t.TempDir()
	if _, err := os.Stat(filepath.Join(directory, "missing")); err == nil {
		t.Fatal("unexpected file")
	}
	missing, err := ReadGetDataCounters(filepath.Join(directory, "missing"))
	if err != nil || missing.Available || missing.Total != 0 {
		t.Fatalf("missing dir = %+v, %v", missing, err)
	}
	if err := os.WriteFile(filepath.Join(directory, "getdata-42.json"),
		[]byte(`{"pid":42,"count":7}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "getdata-43.json"),
		[]byte(`{"pid":43,"count":5}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	counters, err := ReadGetDataCounters(directory)
	if err != nil || !counters.Available || counters.Total != 12 {
		t.Fatalf("counters = %+v, %v", counters, err)
	}
	if counters.PIDs[42] != 7 || counters.PIDs[43] != 5 {
		t.Fatalf("pids = %v", counters.PIDs)
	}
	delta, pids, err := CounterDelta(GetDataCounter{Total: 3, PIDs: map[int]int64{42: 3}}, counters)
	if err != nil || delta != 9 || len(pids) != 2 {
		t.Fatalf("delta = %d pids=%v err=%v", delta, pids, err)
	}
	if _, _, err := CounterDelta(counters, GetDataCounter{Total: 1}); err == nil {
		t.Fatal("backwards counter must be rejected")
	}
	if err := os.WriteFile(filepath.Join(directory, "getdata-44.json"), []byte("nope"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := ReadGetDataCounters(directory); err == nil {
		t.Fatal("malformed counter must be rejected")
	}
}
