package proc

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestEnsureRuntimeDirsAndCheckArtifactsAbsent(t *testing.T) {
	p := newUnitPlan(t, 18899, nil)
	if err := EnsureRuntimeDirs(p); err != nil {
		t.Fatalf("EnsureRuntimeDirs: %v", err)
	}
	for _, directory := range []string{p.StartingDataDir, filepath.Join(p.StartingDataDir, ".startingAppData"), p.ConfigsRoot} {
		info, err := os.Lstat(directory)
		if err != nil || !info.IsDir() {
			t.Fatalf("%s: info=%v err=%v", directory, info, err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("%s mode = %v", directory, info.Mode().Perm())
		}
	}
	if err := CheckCandidateArtifactsAbsent(p); err != nil {
		t.Fatalf("CheckCandidateArtifactsAbsent: %v", err)
	}
	content, err := p.ConfigJSON()
	if err != nil {
		t.Fatalf("ConfigJSON: %v", err)
	}
	if err := os.WriteFile(p.ConfigPath, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := CheckCandidateArtifactsAbsent(p); err == nil || !strings.Contains(err.Error(), "config") {
		t.Fatalf("config must be detected: %v", err)
	}
	if err := os.Remove(p.ConfigPath); err != nil {
		t.Fatalf("remove config: %v", err)
	}
	if err := os.WriteFile(p.LegacyMetadataFallbackFile, []byte(`{}`), 0o644); err != nil {
		t.Fatalf("write legacy: %v", err)
	}
	if err := CheckCandidateArtifactsAbsent(p); err == nil || !strings.Contains(err.Error(), "legacy") {
		t.Fatalf("legacy metadata must be detected: %v", err)
	}
}

// TestCheckCandidateArtifactsDistinguishesPresentFromUninspectable 断言“已存在”和“无法检查”是两种事实。
//
// 把 STARTING_DATA_DIR 换成普通文件后，metadata/error 的 lstat 返回 ENOTDIR（非 ENOENT）：此时既
// 不能证明 artifact 不存在，也不能说它已存在；调用方必须能据此给出不同的 reasonCode。
func TestCheckCandidateArtifactsDistinguishesPresentFromUninspectable(t *testing.T) {
	p := newUnitPlan(t, 18899, nil)
	if err := os.MkdirAll(filepath.Dir(p.StartingDataDir), 0o700); err != nil {
		t.Fatalf("mkdir runtime root: %v", err)
	}
	if err := os.WriteFile(p.StartingDataDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("write plain file: %v", err)
	}
	err := CheckCandidateArtifactsAbsent(p)
	var inspect *ArtifactInspectError
	if !errors.As(err, &inspect) {
		t.Fatalf("error = %v, want *ArtifactInspectError", err)
	}
	if inspect.Name != "starting-metadata" {
		t.Fatalf("artifact = %q", inspect.Name)
	}
	var present *ArtifactPresentError
	if errors.As(err, &present) {
		t.Fatal("uninspectable artifact must not be reported as present")
	}
}

// TestCheckCandidateArtifactsReportsPresentArtifact 断言确实存在的 artifact 用独立类型报告。
func TestCheckCandidateArtifactsReportsPresentArtifact(t *testing.T) {
	p := newUnitPlan(t, 18899, nil)
	if err := EnsureRuntimeDirs(p); err != nil {
		t.Fatalf("EnsureRuntimeDirs: %v", err)
	}
	if err := os.WriteFile(p.MetadataFile, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write metadata: %v", err)
	}
	err := CheckCandidateArtifactsAbsent(p)
	var present *ArtifactPresentError
	if !errors.As(err, &present) || present.Name != "starting-metadata" {
		t.Fatalf("error = %v, want present starting-metadata", err)
	}
	var inspect *ArtifactInspectError
	if errors.As(err, &inspect) {
		t.Fatal("present artifact must not be reported as uninspectable")
	}
}

func TestWriteConfigExclusivePrivateFile(t *testing.T) {
	p := newUnitPlan(t, 18899, nil)
	if err := EnsureRuntimeDirs(p); err != nil {
		t.Fatalf("EnsureRuntimeDirs: %v", err)
	}
	if err := WriteConfig(p); err != nil {
		t.Fatalf("WriteConfig: %v", err)
	}
	info, err := os.Lstat(p.ConfigPath)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
	data, err := os.ReadFile(p.ConfigPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	expected, err := p.ConfigJSON()
	if err != nil {
		t.Fatalf("ConfigJSON: %v", err)
	}
	if string(data) != string(expected) {
		t.Fatalf("content mismatch: %s", data)
	}
	if err := WriteConfig(p); err == nil {
		t.Fatal("second exclusive write must fail")
	}
}

func TestReadStartingMetadataRejectsUnsafeEntries(t *testing.T) {
	p := newUnitPlan(t, 18899, nil)
	if err := EnsureRuntimeDirs(p); err != nil {
		t.Fatalf("EnsureRuntimeDirs: %v", err)
	}
	writeMetadata(t, p, p.ExpectedMain, p.Storage, 4242, 0)
	metadata, present, err := ReadStartingMetadata(p)
	if err != nil || !present || metadata.PID != 4242 || metadata.Main != p.ExpectedMain {
		t.Fatalf("metadata=%+v present=%t err=%v", metadata, present, err)
	}

	if err := os.WriteFile(p.LegacyMetadataFallbackFile, []byte(`{}`), 0o644); err != nil {
		t.Fatalf("write legacy: %v", err)
	}
	if present, err := LegacyMetadataPresent(p); err != nil || !present {
		t.Fatalf("legacy present=%t err=%v", present, err)
	}
	if err := os.Remove(p.LegacyMetadataFallbackFile); err != nil {
		t.Fatalf("remove legacy: %v", err)
	}

	// 符号链接必须被拒绝，不能跟随。
	if err := os.Remove(p.MetadataFile); err != nil {
		t.Fatalf("remove metadata: %v", err)
	}
	target := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(target, []byte(`{}`), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, p.MetadataFile); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, _, err := ReadStartingMetadata(p); err == nil {
		t.Fatal("symlink metadata must be rejected")
	}
}

func TestReadStartingMetadataRejectsMalformedSchemas(t *testing.T) {
	cases := map[string]string{
		"not json":       `{`,
		"array":          `[]`,
		"no main":        `{"options":{"storage":"s"},"pid":1}`,
		"no options":     `{"main":"m","pid":1}`,
		"no storage":     `{"main":"m","options":{},"pid":1}`,
		"no pid":         `{"main":"m","options":{"storage":"s"}}`,
		"zero pid":       `{"main":"m","options":{"storage":"s"},"pid":0}`,
		"fractional pid": `{"main":"m","options":{"storage":"s"},"pid":1.5}`,
		"duplicate key":  `{"main":"m","main":"n","options":{"storage":"s"},"pid":1}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			p := newUnitPlan(t, 18899, nil)
			if err := EnsureRuntimeDirs(p); err != nil {
				t.Fatalf("EnsureRuntimeDirs: %v", err)
			}
			if err := os.WriteFile(p.MetadataFile, []byte(content), 0o644); err != nil {
				t.Fatalf("write metadata: %v", err)
			}
			if _, present, err := ReadStartingMetadata(p); err == nil || present {
				t.Fatalf("present=%t err=%v", present, err)
			}
		})
	}
}

func TestRemoveOwnedFile(t *testing.T) {
	p := newUnitPlan(t, 18899, nil)
	if err := EnsureRuntimeDirs(p); err != nil {
		t.Fatalf("EnsureRuntimeDirs: %v", err)
	}
	if result := RemoveOwnedFile(p.ConfigPath); result.Status != RemovalAbsent {
		t.Fatalf("absent result = %+v", result)
	}
	if err := os.WriteFile(p.ConfigPath, []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if result := RemoveOwnedFile(p.ConfigPath); result.Status != RemovalRemoved {
		t.Fatalf("removed result = %+v", result)
	}
	if err := os.Mkdir(p.ConfigPath, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if result := RemoveOwnedFile(p.ConfigPath); result.Status != RemovalUnsafe {
		t.Fatalf("unsafe result = %+v", result)
	}
}

func TestCollectDescendantsOrder(t *testing.T) {
	rows := []ProcessRow{
		{PID: 10, PPID: 1},
		{PID: 20, PPID: 10},
		{PID: 21, PPID: 10},
		{PID: 30, PPID: 20},
		{PID: 40, PPID: 1},
	}
	descendants := CollectDescendants(rows, 10)
	expected := []int{30, 20, 21}
	if !reflect.DeepEqual(descendants, expected) {
		t.Fatalf("descendants = %v", descendants)
	}
	if len(CollectDescendants(rows, 999)) != 0 {
		t.Fatal("unknown root must have no descendants")
	}
}

func TestAllocatePortAndAvailability(t *testing.T) {
	port, err := AllocatePort()
	if err != nil || port < 1 || port > 65535 {
		t.Fatalf("port=%d err=%v", port, err)
	}
	available, err := IsPortAvailable(port)
	if err != nil || !available {
		t.Fatalf("available=%t err=%v", available, err)
	}
	listener, err := net.Listen("tcp4", "0.0.0.0:"+strconv.Itoa(port))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = listener.Close() }()
	available, err = IsPortAvailable(port)
	if err != nil || available {
		t.Fatalf("occupied available=%t err=%v", available, err)
	}
	if _, err := IsPortAvailable(0); err == nil {
		t.Fatal("invalid port must fail")
	}
}
