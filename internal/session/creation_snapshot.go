package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"

	"w2x/internal/config/rules"
	"w2x/internal/config/values"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

const (
	// CreationSnapshotFileName 是规则配置目录下的固定创建快照名，不接受用户路径。
	CreationSnapshotFileName = "creation.json"
	// MaxCreationSnapshotBytes 容纳两个 1 MiB domain 集合及创建元数据，不扩大 session.json 限额。
	MaxCreationSnapshotBytes = 4 * 1024 * 1024
)

// CreationSnapshotRef 绑定 operation 与完整快照字节；文件位置由 Session UUID 固定派生。
type CreationSnapshotRef struct {
	Digest string `json:"digest"`
}

// CreationSnapshot 是 initial creating 发布前持久化的恢复输入，不跟随 profile 文件或后续规则编辑。
type CreationSnapshot struct {
	SchemaVersion int              `json:"schemaVersion"`
	SessionID     string           `json:"sessionId"`
	OperationID   string           `json:"operationId"`
	Name          string           `json:"name"`
	InputDigest   string           `json:"inputDigest"`
	Profiles      ProfileSelection `json:"profiles"`
	Rules         rules.Set        `json:"rules"`
	Values        values.Set       `json:"values"`
}

// EncodeCreationSnapshot 严格校验内容及来源摘要，输出稳定 UTF-8 JSON、末尾 LF 与全文摘要。
func EncodeCreationSnapshot(s CreationSnapshot) ([]byte, CreationSnapshotRef, error) {
	if err := validateCreationSnapshot(s); err != nil {
		return nil, CreationSnapshotRef{}, err
	}
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(s); err != nil {
		return nil, CreationSnapshotRef{}, err
	}
	if b.Len() > MaxCreationSnapshotBytes {
		return nil, CreationSnapshotRef{}, stateSchemaError("$.profileSnapshot", "snapshot-over-limit")
	}
	document := b.Bytes()
	return document, CreationSnapshotRef{Digest: values.Digest(string(document))}, nil
}

// DecodeCreationSnapshot 拒绝未知字段/版本、缺失字段、非法正文与不一致的每份 profile 摘要。
func DecodeCreationSnapshot(data []byte) (CreationSnapshot, error) {
	var s CreationSnapshot
	if len(data) > MaxCreationSnapshotBytes || !utf8.Valid(data) {
		return s, stateSchemaError("$.profileSnapshot", "snapshot-invalid")
	}
	if err := storage.DecodeVersionedJSON(data, &s, 1); err != nil {
		return s, stateSchemaError("$.profileSnapshot", "snapshot-invalid")
	}
	encoded, _, err := EncodeCreationSnapshot(s)
	if err != nil {
		return s, err
	}
	if !bytes.Equal(encoded, data) {
		return s, stateSchemaError("$.profileSnapshot", "snapshot-shape-invalid")
	}
	return s, nil
}

func validateCreationSnapshot(s CreationSnapshot) error {
	if s.SchemaVersion != 1 || !ValidSessionID(s.SessionID) || !ValidSessionID(s.OperationID) || !ValidSessionName(s.Name) || !ValidDigest(s.InputDigest) {
		return stateSchemaError("$.profileSnapshot", "snapshot-identity-invalid")
	}
	c := &checker{}
	c.profileSelection("$.profiles", &s.Profiles)
	if c.path != "" {
		return stateSchemaError(c.path, "snapshot-profile-invalid")
	}
	rs, err := rules.CheckLimits(s.Rules)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(rs, s.Rules) || rs.Rules == nil || rs.LastSequence != uint64(len(rs.Rules)) {
		return stateSchemaError("$.profileSnapshot.rules", "snapshot-rules-invalid")
	}
	sources := make([]values.Source, 0, len(s.Values.Values))
	for _, v := range s.Values.Values {
		sources = append(sources, values.Source{Name: v.Name, Value: v.Value, UpdatedAt: v.UpdatedAt, Origin: v.Origin})
	}
	vs, err := values.NewSet(sources)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(vs, s.Values) || vs.Values == nil {
		return stateSchemaError("$.profileSnapshot.values", "snapshot-values-invalid")
	}
	// 按来源重建文件规范内容核对 digest，不需要、也不允许打开源路径。
	type profileRule struct {
		Name     string `json:"name"`
		Value    string `json:"value"`
		Priority int    `json:"priority"`
	}
	usedRules, usedValues := 0, 0
	for _, p := range s.Profiles.Profiles {
		content := struct {
			SchemaVersion int               `json:"schemaVersion"`
			Rules         []profileRule     `json:"rules"`
			Values        map[string]string `json:"values"`
		}{1, []profileRule{}, map[string]string{}}
		ordered := []rules.Rule{}
		for _, r := range rs.Rules {
			if r.Origin == p.Source() {
				ordered = append(ordered, r)
			}
		}
		sort.Slice(ordered, func(i, j int) bool { return ordered[i].Sequence < ordered[j].Sequence })
		for _, r := range ordered {
			usedRules++
			if r.Sequence != uint64(usedRules) {
				return stateSchemaError("$.profileSnapshot.rules", "snapshot-order-invalid")
			}
			content.Rules = append(content.Rules, profileRule{strings.TrimPrefix(r.Name, p.Level+"."+p.Name+"."), r.Value, r.Priority})
		}
		for _, v := range vs.Values {
			if v.Origin == p.Source() {
				content.Values[v.Name] = v.Value
				usedValues++
			}
		}
		encoded, err := json.Marshal(content)
		if err != nil {
			return err
		}
		if values.Digest(string(encoded)) != p.Digest {
			return stateSchemaError("$.profileSnapshot.profiles", "snapshot-content-mismatch")
		}
	}
	if usedRules != len(rs.Rules) || usedValues != len(vs.Values) {
		return stateSchemaError("$.profileSnapshot", "snapshot-origin-invalid")
	}

	return nil
}

func (r *Repository) creationSnapshotPath(id string) (string, error) {
	directory, err := r.sessionDirectory(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(directory, "rules", CreationSnapshotFileName), nil
}

// ReadCreationSnapshot 只读受管快照；不存在返回 nil。调用方用 operation 引用复核全文 digest。
func (r *Repository) ReadCreationSnapshot(id string) (*CreationSnapshot, error) {
	path, err := r.creationSnapshotPath(id)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{r.paths.SessionsRoot(), filepath.Dir(filepath.Dir(path)), filepath.Dir(path)} {
		present, err := r.directoryExists(dir)
		if err != nil || !present {
			return nil, err
		}
	}
	data, err := storage.ReadPrivateFileLimited(path, MaxCreationSnapshotBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, stateIOError("read-creation-snapshot", storage.ReasonOf(err))
	}
	s, err := DecodeCreationSnapshot(data)
	if err != nil {
		return nil, err
	}
	if s.SessionID != id {
		return nil, stateSchemaError("$.profileSnapshot", "snapshot-session-mismatch")
	}
	return &s, nil
}

// prepareCreationDirectory 只认领新目录，或复用 matching reserved UUID 下尚未发布 state 的快照目录。
// 未登记的条目、符号链接及已存在 state 都拒绝，不递归删除 crash 现场。
func (r *Repository) prepareCreationDirectory(directory string, snapshot bool) error {
	err := storage.CreatePrivateDirectoryExclusive(directory)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return stateIOError("create-state", storage.ReasonOf(err))
	}
	if !snapshot {
		return conflictError("create-state", "state-exists")
	}
	if _, err := storage.AssertDirectory(directory, "SESSION_DIRECTORY_NOT_REAL"); err != nil {
		return err
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != "rules" {
			return conflictError("create-state", "state-exists")
		}
	}
	rulesDir := filepath.Join(directory, "rules")
	present, err := r.directoryExists(rulesDir)
	if err != nil || !present {
		return err
	}
	entries, err = os.ReadDir(rulesDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != CreationSnapshotFileName {
			return conflictError("create-state", "unexpected-creation-content")
		}
	}
	return nil
}

func (r *Repository) publishCreationSnapshot(h *lock.Handle, state State, s CreationSnapshot) error {
	creating, ok := state.(*CreatingState)
	if !ok {
		return stateSchemaError("$", "initial-state-not-creating")
	}
	document, ref, err := EncodeCreationSnapshot(s)
	if err != nil {
		return err
	}
	if s.SessionID != creating.ID || s.OperationID != creating.Operation.OperationID || s.Name != creating.Name || s.InputDigest != creating.Operation.NormalizedOptionsDigest || !reflect.DeepEqual(&s.Profiles, creating.Operation.Profiles) || creating.Operation.ProfileSnapshot == nil || ref != *creating.Operation.ProfileSnapshot {
		return stateSchemaError("$.profileSnapshot", "snapshot-operation-mismatch")
	}
	path, err := r.creationSnapshotPath(s.SessionID)
	if err != nil {
		return err
	}
	if err := storage.EnsurePrivateChildDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	existing, err := storage.ReadPrivateFileLimited(path, MaxCreationSnapshotBytes)
	if err == nil {
		if !bytes.Equal(existing, document) {
			return conflictError("create-snapshot", "snapshot-exists")
		}
		return r.syncCreationSnapshotParents(path, true)
	}
	if !os.IsNotExist(err) {
		return err
	}
	if err := storage.AtomicWritePrivateFileGuarded(path, document, func() error {
		if err := r.assertLock(h, storage.SessionNameLockResource(s.Name)); err != nil {
			return err
		}
		if info, err := storage.LstatIfPresent(path); err != nil {
			return err
		} else if info != nil {
			return conflictError("create-snapshot", "snapshot-exists")
		}
		return nil
	}); err != nil {
		if failure := protocol.FromError(err); failure != nil {
			return failure
		}
		return stateIOError("create-snapshot", storage.ReasonOf(err))
	}
	written, err := storage.ReadPrivateFileLimited(path, MaxCreationSnapshotBytes)
	if err != nil {
		return err
	}
	if !bytes.Equal(written, document) {
		return stateIOError("create-snapshot-readback", "SNAPSHOT_POST_WRITE_MISMATCH")
	}
	// 原子 writer 已同步 rules；fresh 只需补齐其祖先。retry 不能假设上次屏障成功。
	return r.syncCreationSnapshotParents(path, false)
}

// syncCreationSnapshotParents 确认 rules 与 UUID 目录项先于 state 引用持久化。
func (r *Repository) syncCreationSnapshotParents(path string, syncRules bool) error {
	directories := []string{filepath.Dir(filepath.Dir(path)), r.paths.SessionsRoot()}
	if syncRules {
		directories = append([]string{filepath.Dir(path)}, directories...)
	}
	for _, dir := range directories {
		if err := storage.SyncDirectory(dir); err != nil {
			return stateIOError("sync-creation-snapshot", storage.ReasonOf(err))
		}
	}
	return nil
}
