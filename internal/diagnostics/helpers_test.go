package diagnostics

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// sha256Hex 返回 workspace 路径的 SHA-256 小写 hex（与 attachment 记录同一算法）。
func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// keysOf 返回事件 map 的排序键，用于断言字段集合封闭。
func keysOf(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// treeEntry 是只读快照里的一条路径事实。
type treeEntry struct {
	// mode 记录权限与类型位。
	mode os.FileMode
	// digest 是普通文件内容的 SHA-256；目录为空。
	digest string
	// modTime 是修改时间，用来发现“内容相同但被重写”。
	modTime int64
}

// snapshotTree 递归记录一棵目录树的路径、类型、内容摘要与修改时间。
//
// 只读解析的断言必须比较“整个 go-v1 树”而不是只看 session.json：attachment 修复、锁目录、name
// 索引都在诊断路径之外，任何一处被写都说明解析不再只读。
func snapshotTree(t *testing.T, root string) map[string]treeEntry {
	t.Helper()
	entries := map[string]treeEntry{}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relative, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		entry := treeEntry{mode: info.Mode(), modTime: info.ModTime().UnixNano()}
		if info.Mode().IsRegular() {
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			entry.digest = sha256Hex(string(data))
		}
		entries[relative] = entry
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return entries
}

// diffSnapshots 返回两份快照的第一处差异；完全相同返回空串。
func diffSnapshots(before, after map[string]treeEntry) string {
	changed := make([]string, 0, len(before)+len(after))
	for path := range before {
		changed = append(changed, path)
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			changed = append(changed, path)
		}
	}
	sort.Strings(changed)
	seen := map[string]struct{}{}
	for _, path := range changed {
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		left, inLeft := before[path]
		right, inRight := after[path]
		if !inLeft || !inRight || left != right {
			return fmt.Sprintf("%s: before=%+v(present=%v) after=%+v(present=%v)",
				path, left, inLeft, right, inRight)
		}
	}
	return ""
}

// hasFile 判断目录里是否已有给定后缀的文件，用于确认“没有创建诊断目录”。
func hasFile(t *testing.T, root, suffix string) bool {
	t.Helper()
	found := false
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && strings.HasSuffix(path, suffix) {
			found = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return found
}
