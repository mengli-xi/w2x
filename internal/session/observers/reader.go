package observers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"w2x/internal/process"
	"w2x/internal/storage"
)

// Status 是观察者条目的封闭状态。
type Status string

const (
	// StatusAlive 表示状态文件可信且写它的进程仍是当初那个进程（birth token 相同）。
	StatusAlive Status = "alive"
	// StatusGone 表示状态文件可信，但写它的进程已经不在或被复用。
	//
	// 身份无法证明时（`internal/process` 返回 unknown）也归入 gone：stats 不声称一个无法证明的存活，
	// 具体原因放在 Reason 里供诊断。
	StatusGone Status = "gone"
	// StatusCorrupt 表示这个文件本身不可信，不能从中读出任何观察事实。
	StatusCorrupt Status = "corrupt"
)

// Reason 是 gone/corrupt 条目的稳定原因码。
//
// 取值是封闭集合：alive 条目为空串，corrupt 条目指出哪一层校验失败，gone 条目指出身份比较结果。
type Reason string

const (
	// ReasonProcessMissing 表示观察者 PID 已不存在。
	ReasonProcessMissing Reason = "PROCESS_MISSING"
	// ReasonProcessReused 表示观察者 PID 已被别的进程复用（birth token 不同）。
	ReasonProcessReused Reason = "PROCESS_REUSED"
	// ReasonProcessIdentityUnknown 表示无法证明观察者进程身份（ps 不可用、权限不足、跨平台 token）。
	ReasonProcessIdentityUnknown Reason = "PROCESS_IDENTITY_UNKNOWN"
	// ReasonFileNameInvalid 表示文件名不是 `<uuid v4>.json`。
	ReasonFileNameInvalid Reason = "FILE_NAME_INVALID"
	// ReasonFileUnreadable 表示文件无法按 owned 私有文件规则读取（超限、类型、权限等）。
	//
	// 具体原因在 details 之外由 storage.ReasonOf 的码值补充（见 Entry.StorageReason）。
	ReasonFileUnreadable Reason = "FILE_UNREADABLE"
	// ReasonFileNotRegular 表示条目不是非符号链接的普通文件。
	ReasonFileNotRegular Reason = "FILE_NOT_REGULAR"
	// ReasonFileModeInvalid 表示文件权限不是 0600。
	ReasonFileModeInvalid Reason = "FILE_MODE_INVALID"
	// ReasonFileTooLarge 表示文件超过 4 KiB 上限。
	ReasonFileTooLarge Reason = "FILE_TOO_LARGE"
	// ReasonSchemaUnsupported 表示 schemaVersion 缺失或不是本版本支持的版本。
	ReasonSchemaUnsupported Reason = "SCHEMA_VERSION_UNSUPPORTED"
	// ReasonDocumentInvalid 表示文档不是合法的严格 JSON 或字段集合不符。
	ReasonDocumentInvalid Reason = "DOCUMENT_INVALID"
	// ReasonSessionIDMismatch 表示文档里的 sessionId 与目录所属 Session 不同。
	ReasonSessionIDMismatch Reason = "SESSION_ID_MISMATCH"
	// ReasonObservationIDMismatch 表示文档里的 observationId 与文件名不同。
	ReasonObservationIDMismatch Reason = "OBSERVATION_ID_MISMATCH"
)

// Entry 是一个观察者状态文件的事实。
type Entry struct {
	// ObservationID 是文件名里的观察 ID；文件名不合法时为空串。
	ObservationID string
	// Status 是 alive/gone/corrupt。
	Status Status
	// Reason 是 gone/corrupt 的稳定原因；alive 时为空串。
	Reason Reason
	// StorageReason 是 corrupt 条目的底层文件原因码（storage.ReasonOf），没有则为空串。
	StorageReason string
	// State 是解析成功的文档内容；corrupt 时为 nil。
	State *State
}

// ReaderDeps 是 Reader 的依赖。
type ReaderDeps struct {
	// Paths 是 go-v1 状态布局。
	Paths storage.Paths
	// Identity 是进程身份端口，用来判断观察者是否还活着；必填。
	Identity process.Identity
	// MaxEntries 覆盖单次枚举上限；0 表示 MaxDirectoryEntries。
	MaxEntries int
}

// Reader 枚举某 Session 的观察者状态文件并分类。
//
// 它只读：不删除任何文件（gone 的文件留给 `session kill` 的 runtime 批次），不修复目录，不获取锁。
type Reader struct {
	deps ReaderDeps
}

// NewReader 校验依赖并构造 reader。
func NewReader(deps ReaderDeps) (*Reader, error) {
	if deps.Paths.Root() == "" {
		return nil, errors.New("observers: state paths are required")
	}
	if deps.Identity == nil {
		return nil, errors.New("observers: process identity is required")
	}
	if deps.MaxEntries <= 0 {
		deps.MaxEntries = MaxDirectoryEntries
	}
	return &Reader{deps: deps}, nil
}

// Read 返回某 Session 的全部观察者条目，按文件名升序。
//
// 目录不存在是空结果（这是每个 Session 的常态）。目录存在但不是真实目录、或条目数超过上限时报错：
// 这两种情况都不能用“跳过”掩盖，否则 stats 会把无法解释的目录当成没有观察者。
//
// 单个文件的问题不失败整个查询：损坏文件被如实标成 corrupt，不跳过也不删除。
func (r *Reader) Read(sessionID string) ([]Entry, error) {
	directory, err := r.deps.Paths.ObserversDirectory(sessionID)
	if err != nil {
		return nil, err
	}
	info, err := storage.LstatIfPresent(directory)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return []Entry{}, nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, ErrDirectoryInvalid
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	if len(entries) > r.deps.MaxEntries {
		return nil, ErrDirectoryLimitExceeded
	}
	result := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		classified, present, err := r.readEntry(directory, entry.Name(), sessionID)
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		result = append(result, classified)
	}
	return result, nil
}

// readEntry 读取并分类一个目录条目。
//
// present=false 表示文件在 ReadDir 与读取之间被正常关闭的观察者删掉了：那条观察已经结束，把它报成
// corrupt 会让 stats 输出在并发关闭时忽真忽假。这一条 ENOENT 是唯一的跳过例外。
func (r *Reader) readEntry(directory, name, sessionID string) (Entry, bool, error) {
	observationID, validName := observationIDFromFileName(name)
	if !validName {
		return Entry{Status: StatusCorrupt, Reason: ReasonFileNameInvalid}, true, nil
	}
	path, err := r.deps.Paths.ObserversFile(sessionID, observationID)
	if err != nil {
		return Entry{}, false, err
	}
	if filepath.Dir(path) != directory {
		// 双保险：ObserversFile 与 Read 必须落到同一个目录，否则下面的读取离开本次枚举的范围。
		return Entry{}, false, errors.New("observers: state path does not match the enumerated directory")
	}
	data, err := storage.ReadPrivateFileLimited(path, MaxStateBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Entry{}, false, nil
		}
		return Entry{
			ObservationID: observationID,
			Status:        StatusCorrupt,
			Reason:        fileReason(err),
			StorageReason: storage.ReasonOf(err),
		}, true, nil
	}
	state, err := decodeState(data)
	if err != nil {
		reason := ReasonDocumentInvalid
		if errors.Is(err, storage.ErrUnknownSchemaVersion) {
			reason = ReasonSchemaUnsupported
		}
		return Entry{ObservationID: observationID, Status: StatusCorrupt, Reason: reason}, true, nil
	}
	if err := validateState(state); err != nil {
		return Entry{ObservationID: observationID, Status: StatusCorrupt, Reason: ReasonDocumentInvalid}, true, nil
	}
	// 身份交叉校验失败时不带出内容：这份文档描述的可能是另一个 Session 的观察，把它当成“本 Session
	// 的观察者数据”展示会泄漏也会误导。
	if state.SessionID != sessionID {
		return Entry{ObservationID: observationID, Status: StatusCorrupt, Reason: ReasonSessionIDMismatch}, true, nil
	}
	if state.ObservationID != observationID {
		return Entry{ObservationID: observationID, Status: StatusCorrupt, Reason: ReasonObservationIDMismatch}, true, nil
	}
	status, reason := r.liveness(state.Process)
	return Entry{ObservationID: observationID, Status: status, Reason: reason, State: &state}, true, nil
}

// liveness 用 birth token 判断观察者进程是否仍是当初那个进程。
//
// 只有“同一进程”算 alive：missing/reused 与未知身份都不证明存活。unknown 不折叠成 reused 语义
// （那会伪造“PID 被复用”的事实），但 status 仍是 gone，原因单独给出。
func (r *Reader) liveness(identity ProcessIdentity) (Status, Reason) {
	comparison := r.deps.Identity.Compare(identity.ProcessStartID, r.deps.Identity.Observe(identity.PID))
	switch comparison.Status {
	case process.ComparisonSame:
		return StatusAlive, ""
	case process.ComparisonMissing:
		return StatusGone, ReasonProcessMissing
	case process.ComparisonReused:
		return StatusGone, ReasonProcessReused
	default:
		return StatusGone, ReasonProcessIdentityUnknown
	}
}

// observationIDFromFileName 从 `<uuid v4>.json` 反解 observationId。
func observationIDFromFileName(name string) (string, bool) {
	const suffix = ".json"
	if !strings.HasSuffix(name, suffix) {
		return "", false
	}
	stem := strings.TrimSuffix(name, suffix)
	if !storage.IsUUIDv4(stem) {
		return "", false
	}
	return stem, true
}

// fileReason 把 owned 私有文件的读取失败折算成 corrupt 原因。
func fileReason(err error) Reason {
	switch storage.ReasonOf(err) {
	case "FILE_NOT_REGULAR":
		return ReasonFileNotRegular
	case "FILE_MODE_INVALID":
		return ReasonFileModeInvalid
	case "FILE_TOO_LARGE":
		return ReasonFileTooLarge
	default:
		return ReasonFileUnreadable
	}
}
