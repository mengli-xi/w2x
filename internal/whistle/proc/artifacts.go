// Package proc 实现托管 Whistle 的进程适配器：spawn、启动握手、所有权证明、安全 stop 和端口探测。
//
// 它不定义 session 状态、不创建 session.json，也不在缺少所有权证明时发送任何 signal。所有
// destructive 步骤都以 plan.Plan 的精确路径与 internal/process 的 PID birth identity 为前提；
// 无法确认的目标只进入 residual 清单，绝不猜测后清理。
package proc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"w2x/internal/storage"
	"w2x/internal/whistle/plan"
)

const maxArtifactBytes = 64 * 1024

// RemovalStatus 是单个 owned artifact 删除结果的封闭状态。
type RemovalStatus string

const (
	// RemovalRemoved 表示本次删除了目标文件。
	RemovalRemoved RemovalStatus = "removed"
	// RemovalAbsent 表示目标本来就不存在。
	RemovalAbsent RemovalStatus = "absent"
	// RemovalUnsafe 表示目标类型不安全（符号链接/非普通文件），未删除。
	RemovalUnsafe RemovalStatus = "unsafe"
	// RemovalFailed 表示删除动作失败。
	RemovalFailed RemovalStatus = "failed"
)

// Removal 是一次 artifact 删除结果。
type Removal struct {
	// Status 是封闭状态。
	Status RemovalStatus
	// Reason 是稳定原因码，只在 unsafe/failed 时有效。
	Reason string
}

// EnsureRuntimeDirs 创建并校验 runtime/starting 与 runtime/configs。
//
// 只创建这两级固定目录；父级 <HOME>/.w2x/go-v1 必须已经由 storage 初始化。已存在的分量若
// 是符号链接或普通文件立即失败，避免把 config/metadata 写到链接指向的外部目录。
func EnsureRuntimeDirs(p plan.Plan) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if err := p.Paths.EnsureRoot(); err != nil {
		return err
	}
	if err := storage.EnsurePrivateChildDirectory(p.Paths.RuntimeRoot()); err != nil {
		return err
	}
	for _, directory := range []string{p.StartingDataDir, filepath.Join(p.StartingDataDir, ".startingAppData"), p.ConfigsRoot} {
		if err := storage.EnsurePrivateChildDirectory(directory); err != nil {
			return err
		}
	}
	return nil
}

// ArtifactPresentError 表示 spawn 之前的 owned artifact 确实已经存在。
//
// 它是明确的冲突事实：同一 candidate 的路径已被别的实例或上一次未完成的 incarnation 占用，
// 调用方应把它报成 CANDIDATE_ARTIFACTS_PRESENT 并拒绝 spawn。
type ArtifactPresentError struct {
	// Name 是稳定标签（config / starting-metadata / legacy-metadata / starting-error / whistle-storage）。
	Name string
	// Path 是精确路径，只用于进程内诊断，不进入对外输出。
	Path string
}

// Error 返回稳定诊断文本。
func (e *ArtifactPresentError) Error() string {
	return fmt.Sprintf("proc: %s already exists before spawn: %s", e.Name, e.Path)
}

// ArtifactInspectError 表示 lstat 无法完成，因此“不存在”无法被证明。
//
// 它与 ArtifactPresentError 是两种不同事实：权限不足、路径过长等因素说明当前环境无法检查，
// 把它折叠成“文件已存在”会让 Agent 去清理根本不存在的 artifact。
type ArtifactInspectError struct {
	// Name 是稳定标签，与 ArtifactPresentError 一致。
	Name string
	// Err 是底层文件系统错误，只用于 errors.Is/As 与进程内诊断。
	Err error
}

// Error 返回稳定诊断文本（含底层原因，便于本地排障）。
func (e *ArtifactInspectError) Error() string {
	return fmt.Sprintf("proc: %s could not be inspected before spawn: %v", e.Name, e.Err)
}

// Unwrap 保留底层错误的 errors.Is/As 语义。
func (e *ArtifactInspectError) Unwrap() error { return e.Err }

// candidateArtifactChecks 按固定顺序返回 spawn 前必须证明不存在的候选 artifact。
//
// 顺序固定（config、canonical metadata、legacy metadata、error file、storage 目录）是为了让
// reasonCode/artifact 标签可复现，不依赖 map 迭代顺序。
func candidateArtifactChecks(p plan.Plan) []artifactRef {
	return []artifactRef{
		{name: "config", path: p.ConfigPath},
		{name: "starting-metadata", path: p.MetadataFile},
		{name: "legacy-metadata", path: p.LegacyMetadataFallbackFile},
		{name: "starting-error", path: p.ErrorFile},
		{name: "whistle-storage", path: p.StorageDir},
	}
}

// CheckCandidateArtifactsAbsent 证明 spawn 前的 candidate artifacts 全部不存在。
//
// 它检查 config、canonical metadata、legacy metadata fallback、error file 与 storage 目录。
// legacy fallback 必须显式证明不存在，否则 stop 可能读到别的实例的 metadata。
// 返回值区分两类失败：*ArtifactPresentError（确实已存在）与 *ArtifactInspectError（无法检查）。
func CheckCandidateArtifactsAbsent(p plan.Plan) error {
	if err := p.Validate(); err != nil {
		return err
	}
	for _, artifact := range candidateArtifactChecks(p) {
		info, err := storage.LstatIfPresent(artifact.path)
		if err != nil {
			return &ArtifactInspectError{Name: artifact.name, Err: err}
		}
		if info != nil {
			return &ArtifactPresentError{Name: artifact.name, Path: artifact.path}
		}
	}
	return nil
}

// WriteConfig 以 0600 独占创建 generated config。
//
// O_EXCL 同时保证“完整写完才 spawn”和“不覆盖竞争者文件”；任何错误都会删除自己创建的文件，
// 不留下包含 identity nonce 的半截 config。它只是 Node 的启动输入，不是恢复 authority：
// 完整写入并 close 后才 spawn，不要求 fsync。系统崩溃后根据 durable spawn-started fence 清理，
// 不以 config 是否存活或完整判断能否重复 spawn。
func WriteConfig(p plan.Plan) error {
	if err := p.Validate(); err != nil {
		return err
	}
	content, err := p.ConfigJSON()
	if err != nil {
		return err
	}
	file, err := os.OpenFile(p.ConfigPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, storage.PrivateFileMode)
	if err != nil {
		return err
	}
	removeOnFailure := true
	defer func() {
		if removeOnFailure {
			_ = os.Remove(p.ConfigPath)
		}
	}()
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	removeOnFailure = false
	return nil
}

// ReadStartingMetadata 读取并解析 canonical starting metadata。
//
// 不存在返回 (zero, false, nil)；符号链接、非普通文件、超限或 JSON/schema 非法都返回 error，
// 调用方必须把它当作“不能证明所有权”，不能折叠成 missing。
func ReadStartingMetadata(p plan.Plan) (plan.StartingMetadata, bool, error) {
	if err := p.Validate(); err != nil {
		return plan.StartingMetadata{}, false, err
	}
	data, present, err := readRegularFileLimited(p.MetadataFile, maxArtifactBytes)
	if err != nil {
		return plan.StartingMetadata{}, false, err
	}
	if !present {
		return plan.StartingMetadata{}, false, nil
	}
	return parseStartingMetadata(data)
}

// LegacyMetadataPresent 判断 legacy metadata fallback 是否存在。
//
// 任何存在（包括符号链接）都必须让调用方拒绝 signal；这个文件只允许保持 absent。
func LegacyMetadataPresent(p plan.Plan) (bool, error) {
	if err := p.Validate(); err != nil {
		return false, err
	}
	info, err := storage.LstatIfPresent(p.LegacyMetadataFallbackFile)
	if err != nil {
		return false, err
	}
	return info != nil, nil
}

// parseStartingMetadata 解析 starting 8.0.3 metadata 中与所有权相关的字段。
//
// 使用严格 JSON（拒绝重复 key）。main/options.storage 必须是非空字符串，pid/_pid 必须至少
// 存在一个且是正整数；其他字段（options 的其余键、version 等）忽略。
func parseStartingMetadata(data []byte) (plan.StartingMetadata, bool, error) {
	var root map[string]any
	if err := storage.DecodeStrictJSON(data, &root); err != nil || root == nil {
		return plan.StartingMetadata{}, false, errors.New("proc: starting metadata is malformed")
	}
	main, okMain := root["main"].(string)
	if !okMain || main == "" {
		return plan.StartingMetadata{}, false, errors.New("proc: starting metadata main is missing")
	}
	options, okOptions := root["options"].(map[string]any)
	if !okOptions {
		return plan.StartingMetadata{}, false, errors.New("proc: starting metadata options are missing")
	}
	logicalStorage, okStorage := options["storage"].(string)
	if !okStorage || logicalStorage == "" {
		return plan.StartingMetadata{}, false, errors.New("proc: starting metadata storage is missing")
	}
	metadata := plan.StartingMetadata{Main: main, Storage: logicalStorage}
	if raw, present := root["pid"]; present {
		pid, ok := positiveInt(raw)
		if !ok {
			return plan.StartingMetadata{}, false, errors.New("proc: starting metadata pid is invalid")
		}
		metadata.PID = pid
		metadata.HasPID = true
	}
	if raw, present := root["_pid"]; present {
		pid, ok := positiveInt(raw)
		if !ok {
			return plan.StartingMetadata{}, false, errors.New("proc: starting metadata _pid is invalid")
		}
		metadata.BootstrapPID = pid
		metadata.HasBootstrapPID = true
	}
	if !metadata.HasPID && !metadata.HasBootstrapPID {
		return plan.StartingMetadata{}, false, errors.New("proc: starting metadata has no process ownership fields")
	}
	return metadata, true, nil
}

// positiveInt 接受 JSON number 表示的正整数。
func positiveInt(value any) (int, bool) {
	number, ok := value.(float64)
	if !ok || number < 1 || number > 1<<53 {
		return 0, false
	}
	converted := int(number)
	if float64(converted) != number {
		return 0, false
	}
	return converted, true
}

// readRegularFileLimited 读取一个非符号链接的普通文件，上限之外失败。
//
// lstat 只做路径预检；真正打开后必须用 fstat 和 SameFile 复核，防止 lstat 与 open 之间被换成
// 链接或另一个文件。
func readRegularFileLimited(path string, maximumBytes int64) ([]byte, bool, error) {
	before, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() {
		return nil, false, errors.New("proc: owned artifact is not a regular file")
	}
	if before.Size() > maximumBytes {
		return nil, false, errors.New("proc: owned artifact exceeds size limit")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = file.Close() }()
	after, err := file.Stat()
	if err != nil {
		return nil, false, err
	}
	if after.Mode()&os.ModeSymlink != 0 || !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return nil, false, errors.New("proc: owned artifact changed while reading")
	}
	data, err := io.ReadAll(io.LimitReader(file, maximumBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > maximumBytes {
		return nil, false, errors.New("proc: owned artifact exceeds size limit")
	}
	return data, true, nil
}

// RemoveOwnedFile 删除一个精确的 owned 文件。
//
// 只删除非符号链接的普通文件，不删除父目录或额外文件；返回 Removed/Absent 前同步现存父目录。
// 返回 typed 状态，调用方把删除或同步失败转成 residual；同批文件应改用 RemoveOwnedFiles 共用屏障。
func RemoveOwnedFile(path string) Removal {
	return RemoveOwnedFiles(path)[0]
}

// RemoveOwnedFiles 删除同批精确 owned 文件，按输入顺序返回结果；每个父目录只同步一次。
//
// 已 absent 的条目也参加屏障，以补齐 unlink 后同步失败的重试。父目录本来不存在时无目录项可同步；
// 其他同步失败按该目录的每个成功/absent 条目返回 residual，不授权调用方发布删除 checkpoint。
func RemoveOwnedFiles(paths ...string) []Removal {
	results := make([]Removal, len(paths))
	directories := []string{}
	seen := map[string]bool{}
	for i, path := range paths {
		results[i] = removeOwnedFileDeferredSync(path)
		if results[i].Status != RemovalRemoved && results[i].Status != RemovalAbsent {
			continue
		}
		dir := filepath.Dir(path)
		if !seen[dir] {
			seen[dir] = true
			directories = append(directories, dir)
		}
	}
	for _, dir := range directories {
		err := storage.SyncDirectory(dir)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			continue
		}
		for i, path := range paths {
			if filepath.Dir(path) == dir && (results[i].Status == RemovalRemoved || results[i].Status == RemovalAbsent) {
				results[i] = Removal{Status: RemovalFailed, Reason: "ARTIFACT_DIRECTORY_SYNC_FAILED"}
			}
		}
	}
	return results
}

// removeOwnedFileDeferredSync 保留精确类型校验，父目录屏障由同批入口承担。
func removeOwnedFileDeferredSync(path string) Removal {

	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Removal{Status: RemovalAbsent}
		}
		return Removal{Status: RemovalFailed, Reason: "ARTIFACT_LSTAT_FAILED"}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return Removal{Status: RemovalUnsafe, Reason: "ARTIFACT_TYPE_UNSAFE"}
	}
	if err := os.Remove(path); err != nil {
		return Removal{Status: RemovalFailed, Reason: "ARTIFACT_REMOVE_FAILED"}
	}
	return Removal{Status: RemovalRemoved}
}

// removeCandidateArtifacts 删除 config、canonical metadata 与 error file。
//
// legacy fallback 不归 w2x 删除：它若存在就是所有权异常，必须作为 residual 保留。
func removeCandidateArtifacts(p plan.Plan) ([]string, []Residual) {
	var removed []string
	var residuals []Residual
	artifacts := candidateArtifacts(p)
	paths := make([]string, len(artifacts))
	for i, artifact := range artifacts {
		paths[i] = artifact.path
	}
	results := RemoveOwnedFiles(paths...)
	for i, artifact := range artifacts {
		result := results[i]
		switch result.Status {
		case RemovalRemoved:
			removed = append(removed, artifact.name)
		case RemovalAbsent:
		case RemovalUnsafe, RemovalFailed:
			residuals = append(residuals, Residual{Kind: ResidualArtifact, Target: artifact.name, Reason: result.Reason})
		}
	}
	return removed, residuals
}

// artifactRef 是一个 owned artifact 的稳定标签与路径。
type artifactRef struct {
	name string
	path string
}

// candidateArtifacts 按固定顺序返回 config、canonical metadata 与 error file。
//
// 顺序固定是为了让 residual/removed 输出可复现，不依赖 map 迭代顺序。
func candidateArtifacts(p plan.Plan) []artifactRef {
	return []artifactRef{
		{name: "config", path: p.ConfigPath},
		{name: "starting-metadata", path: p.MetadataFile},
		{name: "starting-error", path: p.ErrorFile},
	}
}
