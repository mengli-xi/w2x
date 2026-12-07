package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// LockResourceKind 是 mutation 锁资源的封闭枚举。
type LockResourceKind string

const (
	// LockResourceProfile 锁按文件路径摘要标识的 profile。
	LockResourceProfile LockResourceKind = "profile"
	// LockResourceSession 锁一把 UUID Session。
	LockResourceSession LockResourceKind = "session"
	// LockResourceSessionName 锁一个可复用的 session name。
	LockResourceSessionName LockResourceKind = "session-name"
	// LockResourceAttachments 锁 attachment WAL。
	LockResourceAttachments LockResourceKind = "attachments"
	// LockResourceKillAudit 锁 kill 回执账本。
	LockResourceKillAudit LockResourceKind = "kill-audit"
	// LockResourceFeedbackBudget 锁 feedback 存储的预算检查与写入。
	//
	// 它是 personal 产物独占的本地存储锁，不携带动态段：预算（累计字节数）是全局事实，所有 feedback
	// 提交必须在同一把锁下“读当前占用 + 判定 + 写入”，否则两个并发提交会一起越过累计上限。
	LockResourceFeedbackBudget LockResourceKind = "feedback-budget"
)

var (
	uuidV4Pattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	sessionNameRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)
)

// LockResource 是一把锁的 canonical 资源身份。
//
// 它是判别 union：Kind 决定哪个动态段有效，其余字段必须为空。
// 结构体字段故意全部导出以便做等值比较，但只有 Validate 通过的实例才允许进入路径或 owner。
type LockResource struct {
	Kind      LockResourceKind
	SessionID string
	Name      string
}

// SessionLockResource 返回 UUID Session 锁资源。
func SessionLockResource(sessionID string) LockResource {
	return LockResource{Kind: LockResourceSession, SessionID: sessionID}
}

// SessionNameLockResource 返回 session name 锁资源。
func SessionNameLockResource(name string) LockResource {
	return LockResource{Kind: LockResourceSessionName, Name: name}
}

// AttachmentsLockResource 返回 attachment WAL 锁资源。
func AttachmentsLockResource() LockResource {
	return LockResource{Kind: LockResourceAttachments}
}

// KillAuditLockResource 返回 kill 回执锁资源。
func KillAuditLockResource() LockResource {
	return LockResource{Kind: LockResourceKillAudit}
}

// FeedbackBudgetLockResource 返回 feedback 预算锁资源。
func FeedbackBudgetLockResource() LockResource {
	return LockResource{Kind: LockResourceFeedbackBudget}
}

// ProfileLockResource 返回以 canonical 绝对文件路径派生的锁资源。
func ProfileLockResource(path string) LockResource {
	sum := sha256.Sum256([]byte(path))
	return LockResource{Kind: LockResourceProfile, Name: hex.EncodeToString(sum[:])}
}

// Validate 校验封闭枚举与动态段语法；错误原因不包含用户输入，避免把路径/名称带进输出。
func (r LockResource) Validate() error {
	switch r.Kind {
	case LockResourceProfile:
		if !isDigestHex(r.Name) || r.SessionID != "" {
			return errors.New("storage: invalid profile lock resource")
		}
	case LockResourceSession:
		if !IsUUIDv4(r.SessionID) || r.Name != "" {
			return errors.New("storage: invalid session lock resource")
		}
	case LockResourceSessionName:
		if !isSessionName(r.Name) || r.SessionID != "" {
			return errors.New("storage: invalid session-name lock resource")
		}
	case LockResourceAttachments, LockResourceKillAudit, LockResourceFeedbackBudget:
		if r.SessionID != "" || r.Name != "" {
			return errors.New("storage: lock resource must not carry dynamic segments")
		}
	default:
		return errors.New("storage: unknown lock resource kind")
	}
	return nil
}

// IsUUIDv4 判断字符串是否为独立 raw lowercase UUID v4。
//
// 锁 owner 的 ownerToken/operationId/sessionId 都用这个更窄的语法，避免大小写别名或版本混用。
func IsUUIDv4(value string) bool { return uuidV4Pattern.MatchString(value) }

// IsLockArtifactName 判断 artifact basename 是否为 `<uuid v4>.(pending|quarantine)`。
//
// token 段复用 IsUUIDv4，与文档声明的 artifact 命名保持一致：放宽成“任意 36 个 [0-9a-f-] 字符”会把
// 36 个连字符或版本位错误的伪 UUID 目录当成锁中间态，从而在回收或释放路径上处理不属于本次锁的资源。
func IsLockArtifactName(name string) bool {
	token, suffix, ok := strings.Cut(name, ".")
	if !ok || (suffix != "pending" && suffix != "quarantine") {
		return false
	}
	return IsUUIDv4(token)
}

// isSessionName 判断字符串是否满足公开的 session name 语法。
func isSessionName(name string) bool { return sessionNameRe.MatchString(name) }

// lockResourceWire 是 owner JSON 里 resource 的 canonical 形状；字段顺序即输出顺序。
//
// 动态段用指针而不是 string：omitempty 只能区分“非空”，无法区分 `{"kind":"attachments","sessionId":""}`
// 这种“字段出现过但为空”的冗余文档，而严格 parser 必须拒绝它。指针非 nil 即代表字段出现过。
type lockResourceWire struct {
	Kind      *string `json:"kind,omitempty"`
	SessionID *string `json:"sessionId,omitempty"`
	Name      *string `json:"name,omitempty"`
}

// MarshalJSON 输出 canonical resource JSON：kind 在前，动态段按类型出现，不输出多余字段。
func (r LockResource) MarshalJSON() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	kind := string(r.Kind)
	wire := lockResourceWire{Kind: &kind}
	switch r.Kind {
	case LockResourceSession:
		sessionID := r.SessionID
		wire.SessionID = &sessionID
	case LockResourceSessionName, LockResourceProfile:
		name := r.Name
		wire.Name = &name
	}
	return json.Marshal(wire)
}

// UnmarshalJSON 严格解析 resource：拒绝未知字段、重复 key、尾随内容和冗余动态段，并校验动态段与 kind
// 一致。
//
// 非严格解析会把 `{"kind":"attachments","sessionId":"..."}` 之类的混合文档当成合法 resource，
// 从而让 owner 与其锁路径不一致；冗余字段即使为空也必须拒绝，否则同一 resource 会同时存在多种写法，
// 反解锁路径时失去唯一解。
func (r *LockResource) UnmarshalJSON(data []byte) error {
	var wire lockResourceWire
	if err := DecodeStrictJSON(data, &wire); err != nil {
		return fmt.Errorf("storage: invalid lock resource: %w", err)
	}
	if wire.Kind == nil {
		return errors.New("storage: invalid lock resource: missing kind")
	}
	parsed := LockResource{Kind: LockResourceKind(*wire.Kind)}
	if wire.SessionID != nil {
		parsed.SessionID = *wire.SessionID
	}
	if wire.Name != nil {
		parsed.Name = *wire.Name
	}
	if err := parsed.rejectRedundantSegments(wire); err != nil {
		return err
	}
	if err := parsed.Validate(); err != nil {
		return err
	}
	*r = parsed
	return nil
}

// rejectRedundantSegments 按 kind 拒绝“出现即非法”的动态段，即使其值为空。
//
// 它与 Validate 分工不同：Validate 只看值（空串等于缺失），这里看字段是否出现，两者都必须成立。
func (r LockResource) rejectRedundantSegments(wire lockResourceWire) error {
	switch r.Kind {
	case LockResourceSession:
		if wire.Name != nil {
			return errors.New("storage: invalid lock resource: unexpected name")
		}
	case LockResourceSessionName, LockResourceProfile:
		if wire.SessionID != nil {
			return errors.New("storage: invalid lock resource: unexpected sessionId")
		}
	case LockResourceAttachments, LockResourceKillAudit, LockResourceFeedbackBudget:
		if wire.SessionID != nil || wire.Name != nil {
			return errors.New("storage: invalid lock resource: unexpected dynamic segment")
		}
	}
	return nil
}

// Equal 判断两份资源是否完全相同；owner 与锁路径的反向校验依赖它。
func (r LockResource) Equal(other LockResource) bool {
	return r.Kind == other.Kind && r.SessionID == other.SessionID && r.Name == other.Name
}

// String 只用于诊断，不参与 wire schema。
func (r LockResource) String() string {
	switch r.Kind {
	case LockResourceSession:
		return "session:" + r.SessionID
	case LockResourceProfile:
		return "profile:" + r.Name
	case LockResourceSessionName:
		return "session-name:" + r.Name
	default:
		return string(r.Kind)
	}
}
