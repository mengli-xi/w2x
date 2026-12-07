package skillinstall

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"w2x/internal/protocol"
	"w2x/internal/storage"
	bundled "w2x/skills"
)

// 项目 lock 是第三方持久文件；限制读取量，超限或不安全时仅警告，不猜测重建。
const projectLockLimit = 8 * 1024 * 1024

// cleanProjectLock 只清掉本次临时源的 use-w2x 记录，不接管其余 lock 生命周期。
// 上游 removeSkillFromLocalLock 删除最后一条时仍 writeLocalLock，因此保留空 skills 文件。
func cleanProjectLock(cwd, source string) []protocol.Warning {
	path := filepath.Join(cwd, "skills-lock.json")
	original, err := storage.ReadConfigFileLimited(path, projectLockLimit)
	if err != nil {
		reason := "read-failed"
		if errors.Is(err, os.ErrNotExist) {
			reason = "missing"
		}
		return lockWarning(reason)
	}
	updated, reason := pruneProjectLock(original, cwd, source)
	if reason != "" {
		return lockWarning(reason)
	}
	// 不用整段覆盖掩盖其他安装器的变更；在原子发布前再核对读取的原文。
	// 这不是上游不参与的跨进程事务，但能拒绝已观察到的并发改写。
	changed := false
	err = storage.AtomicRewriteConfigFileGuarded(path, updated, func() error {
		current, err := storage.ReadConfigFileLimited(path, projectLockLimit)
		if err != nil {
			return err
		}
		if !bytes.Equal(current, original) {
			changed = true
			return errors.New("project skill lock changed")
		}
		return nil
	})
	if err != nil {
		reason = "write-failed"
		if changed {
			reason = "changed"
		}
		var durability *storage.DurabilityError
		if errors.As(err, &durability) {
			reason = "durability-unknown"
		}
		return lockWarning(reason)
	}
	return nil
}

// pruneProjectLock 保留未知字段和 JSON 数值字面量；只替换顶层 skills 的值。
// 原顶层字段顺序保留，skills 按上游字典序排列，统一两空格缩进和末尾换行。
func pruneProjectLock(original []byte, cwd, source string) ([]byte, string) {
	var lock map[string]json.RawMessage
	if storage.DecodeStrictJSON(original, &lock) != nil || lock == nil {
		return nil, "invalid"
	}
	var skills map[string]json.RawMessage
	if json.Unmarshal(lock["skills"], &skills) != nil || skills == nil {
		return nil, "invalid"
	}
	entryRaw, ok := skills[bundled.Name]
	if !ok {
		return nil, "entry-missing"
	}
	var entry struct {
		Source     string `json:"source"`
		SourceType string `json:"sourceType"`
	}
	if json.Unmarshal(entryRaw, &entry) != nil {
		return nil, "invalid"
	}
	if entry.SourceType != "local" || !sameSource(cwd, entry.Source, source) {
		return nil, "source-mismatch"
	}
	delete(skills, bundled.Name)
	var replacement bytes.Buffer
	encoder := json.NewEncoder(&replacement)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(skills) != nil {
		return nil, "invalid"
	}
	// 解码器给出 skills 值的精确偏移，不按子串替换，以免误改内容相同的未知字段。
	decoder := json.NewDecoder(bytes.NewReader(original))
	if _, err := decoder.Token(); err != nil {
		return nil, "invalid"
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, "invalid"
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return nil, "invalid"
		}
		if key != "skills" {
			continue
		}
		end := int(decoder.InputOffset())
		updated := append([]byte{}, original[:end-len(value)]...)
		updated = append(updated, bytes.TrimSpace(replacement.Bytes())...)
		updated = append(updated, original[end:]...)
		var formatted bytes.Buffer
		if json.Indent(&formatted, bytes.TrimSpace(updated), "", "  ") != nil {
			return nil, "invalid"
		}
		formatted.WriteByte('\n')
		return formatted.Bytes(), ""
	}
	return nil, "invalid"
}

func lockWarning(reason string) []protocol.Warning {
	return []protocol.Warning{{Code: "SKILL_PROJECT_LOCK_CLEANUP_WARNING", Message: "Project lock cleanup could not be confirmed (" + reason + "); the skill installation succeeded", Details: protocol.Object{"file": "skills-lock.json", "reason": reason}}}
}
