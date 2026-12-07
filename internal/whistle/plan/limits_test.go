package plan

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/storage"
)

// paddedMainEntry 返回一个可精确控制长度的 absolute main 入口。
//
// 填充字符用 'a'：它不会被 encodeURIComponent 改写，因此每增加 1 个字符，派生文件名正好增加
// 1 字节，便于测试 255/256 的边界。
func paddedMainEntry(padding int) string {
	return "/" + strings.Repeat("a", padding) + "/whistle/index.js"
}

// encodedMainLength 返回 legacy metadata 文件名（encodeURIComponent(expectedMain)）的字节数。
func encodedMainLength(mainEntry, encodedStorage string) int {
	return len(EncodeURIComponent(mainEntry + "#" + encodedStorage + "#"))
}

// optionsWithMainEntryBytes 返回一个 legacy metadata 文件名恰好为 targetBytes 字节的合法输入。
func optionsWithMainEntryBytes(t *testing.T, targetBytes int) Options {
	t.Helper()
	options := testOptions(t)
	encodedStorage := EncodeURIComponent(StoragePrefix + options.SessionID + "-" + options.StorageSuffix)
	padding := targetBytes - encodedMainLength(paddedMainEntry(0), encodedStorage)
	if padding < 0 {
		t.Fatalf("target %d is shorter than the base name", targetBytes)
	}
	mainEntry := paddedMainEntry(padding)
	if got := encodedMainLength(mainEntry, encodedStorage); got != targetBytes {
		t.Fatalf("encoded main length = %d, want %d", got, targetBytes)
	}
	options.Installation.MainEntry = mainEntry
	options.Installation.CliEntry = mainEntry
	options.Installation.PackageRoot = filepath.Dir(mainEntry)
	return options
}

// TestBuildRejectsArtifactFileNameOverLimit 断言 HOME 过长导致的派生文件名超限在生成计划时就被拒绝。
//
// 该检查必须发生在任何副作用之前：否则 spawn 前的 lstat 只会返回 ENAMETOOLONG，既不能证明
// artifact 不存在，也不该被报成“文件已存在”。这里用一个不存在的长 HOME，顺便断言 Build 不写文件。
func TestBuildRejectsArtifactFileNameOverLimit(t *testing.T) {
	longHome := "/" + strings.Repeat("h", 250)
	paths, err := storage.NewPaths(longHome)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	options := testOptions(t)
	options.Paths = paths
	// 私有安装把 Whistle 包根放在 <HOME>/.w2x/go-v1/runtime 下，因此长 HOME 会直接拉长
	// expectedMain，进而拉长两个 encodeURIComponent 派生文件名。
	packageRoot := filepath.Join(longHome, ".w2x", "go-v1", "runtime", "whistle", "2.10.9", "node_modules", "whistle")
	options.Installation.MainEntry = filepath.Join(packageRoot, "index.js")
	options.Installation.CliEntry = filepath.Join(packageRoot, "bin", "whistle.js")
	options.Installation.PackageRoot = packageRoot

	_, buildErr := Build(options)
	var tooLong *ArtifactNameTooLongError
	if !errors.As(buildErr, &tooLong) {
		t.Fatalf("Build error = %v, want *ArtifactNameTooLongError", buildErr)
	}
	byName := map[string]ArtifactNameLength{}
	for _, artifact := range tooLong.Artifacts {
		byName[artifact.Name] = artifact
	}
	for _, name := range []string{"legacy-metadata", "starting-error"} {
		artifact, ok := byName[name]
		if !ok {
			t.Fatalf("%s must be reported: %+v", name, tooLong.Artifacts)
		}
		if artifact.Bytes <= MaxArtifactFileNameBytes || artifact.Limit != MaxArtifactFileNameBytes {
			t.Fatalf("%s bytes=%d limit=%d", name, artifact.Bytes, artifact.Limit)
		}
	}
	if _, reported := byName["canonical-metadata"]; reported {
		t.Fatalf("canonical metadata is short enough at this HOME length: %+v", tooLong.Artifacts)
	}
	// 生成计划本身零副作用：HOME 下的 w2x 根目录不允许被创建。
	if _, statErr := os.Lstat(paths.Root()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("plan.Build touched the runtime root: %v", statErr)
	}
}

// TestBuildAcceptsArtifactFileNamesAtLimit 断言上限本身仍然可用，且边界判断没有被放宽。
//
// error file 名比 legacy metadata 多 6 字节（"error." 前缀），因此 249 字节是二者都合规的最大
// legacy 长度；再长 1 字节就必须拒绝。
func TestBuildAcceptsArtifactFileNamesAtLimit(t *testing.T) {
	atLimit, err := Build(optionsWithMainEntryBytes(t, MaxArtifactFileNameBytes-6))
	if err != nil {
		t.Fatalf("Build at limit: %v", err)
	}
	if got := len(filepath.Base(atLimit.LegacyMetadataFallbackFile)); got != MaxArtifactFileNameBytes-6 {
		t.Fatalf("legacy metadata name = %d bytes", got)
	}
	if got := len(filepath.Base(atLimit.ErrorFile)); got != MaxArtifactFileNameBytes {
		t.Fatalf("error file name = %d bytes", got)
	}

	_, overErr := Build(optionsWithMainEntryBytes(t, MaxArtifactFileNameBytes-5))
	var tooLong *ArtifactNameTooLongError
	if !errors.As(overErr, &tooLong) {
		t.Fatalf("Build error = %v, want *ArtifactNameTooLongError", overErr)
	}
	if len(tooLong.Artifacts) != 1 || tooLong.Artifacts[0].Name != "starting-error" ||
		tooLong.Artifacts[0].Bytes != MaxArtifactFileNameBytes+1 {
		t.Fatalf("artifacts = %+v", tooLong.Artifacts)
	}
}
