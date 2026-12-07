package workspace

import (
	"os"
	"testing"
)

// TestCheckpoint1EpochStillDecodes 用检查点 1 二进制（提交 1054aac）写出的 attachment-epoch.json
// 原始字节验证：已交付检查点写出的文件，当前 reader 必须能读。
func TestCheckpoint1EpochStillDecodes(t *testing.T) {
	data, err := os.ReadFile("testdata/attachment-epoch-from-checkpoint-1.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	epoch, err := DecodeEpoch(data)
	if err != nil {
		t.Fatalf("DecodeEpoch: %v", err)
	}
	if epoch != StableEpoch(8) {
		t.Fatalf("epoch = %#v, want stable 8", epoch)
	}
}
