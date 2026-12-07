package skillinstall

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"w2x/internal/protocol"
	"w2x/internal/storage"
)

const globalSkillLockLimit = 8 * 1024 * 1024

// dismissFindSkillsPrompt 在交互 add 前代用户选一次 No；不接管上游的安装记录。
// 路径及 version>=3 规则来自 skills@1.7.4 的 getSkillLockPath/readSkillLock。
// 第三方文件不安全、损坏或无法写时只返回 warning，仍照常进入上游交互。
func dismissFindSkillsPrompt(env []string, cwd string) []protocol.Warning {
	values := map[string]string{}
	for _, item := range env {
		key, value, ok := strings.Cut(item, "=")
		if ok {
			values[key] = value
		}
	}
	var parent string
	if state := values["XDG_STATE_HOME"]; state != "" {
		parent = filepath.Join(state, "skills")
	} else if home := values["HOME"]; home != "" {
		parent = filepath.Join(home, ".agents")
	} else {
		// 不用宿主进程 HOME 或 passwd home 猜测注入环境中的目标。
		return promptWarning("home-unavailable")
	}
	if !filepath.IsAbs(parent) {
		parent = filepath.Join(cwd, parent)
	}
	path := filepath.Join(parent, ".skill-lock.json")
	original, err := storage.ReadConfigFileLimited(path, globalSkillLockLimit)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return promptWarning("read-failed")
	}
	if missing {
		original = []byte(`{"version":3,"skills":{},"dismissed":{}}`)
	}
	updated, changed, reason := dismissPromptJSON(original)
	if reason != "" {
		return promptWarning(reason)
	}
	if !changed {
		return nil
	}
	if missing {
		return createPromptLock(parent, path, updated)
	}
	concurrent := false
	err = storage.AtomicRewriteConfigFileGuarded(path, updated, func() error {
		current, err := storage.ReadConfigFileLimited(path, globalSkillLockLimit)
		if err != nil {
			return err
		}
		if !bytes.Equal(current, original) {
			concurrent = true
			return errors.New("global skill lock changed")
		}
		return nil
	})
	if err != nil {
		if concurrent {
			return promptWarning("changed")
		}
		var durability *storage.DurabilityError
		if errors.As(err, &durability) {
			return promptWarning("durability-unknown")
		}
		return promptWarning("write-failed")
	}
	return nil
}

// dismissPromptJSON 用 RawMessage 保留全部未知字段与数值字面量，不升级或重建已有 lock。
// 上游会丢弃 version<3/无合法 skills 的文档；这类文件只警告，不能写入一个注定无效的 dismissed。
func dismissPromptJSON(original []byte) ([]byte, bool, string) {
	var lock map[string]json.RawMessage
	if storage.DecodeStrictJSON(original, &lock) != nil || lock == nil {
		return nil, false, "invalid"
	}
	version, err := strconv.ParseFloat(string(lock["version"]), 64)
	if err != nil || version < 3 {
		return nil, false, "unsupported-version"
	}
	var skills map[string]json.RawMessage
	if json.Unmarshal(lock["skills"], &skills) != nil || skills == nil {
		return nil, false, "invalid"
	}
	dismissed := map[string]json.RawMessage{}
	if raw, ok := lock["dismissed"]; ok && string(raw) != "null" {
		if json.Unmarshal(raw, &dismissed) != nil || dismissed == nil {
			return nil, false, "invalid"
		}
	}
	if bytes.Equal(bytes.TrimSpace(dismissed["findSkillsPrompt"]), []byte("true")) {
		return nil, false, ""
	}
	dismissed["findSkillsPrompt"] = json.RawMessage("true")
	lock["dismissed"], err = json.Marshal(dismissed)
	if err != nil {
		return nil, false, "invalid"
	}
	data, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return nil, false, "invalid"
	}
	return append(data, '\n'), true, ""
}

// createPromptLock 排他发布新 lock，使用上游 writeFile 默认的 0666 & umask 权限。
// 在私有 staging 目录内完成写入与 fsync，再同文件系统 no-replace rename；并发出现目标绝不覆盖。
// 已有文件走 AtomicRewriteConfigFileGuarded，不把此创建语义用于覆盖共享配置。
func createPromptLock(parent, path string, data []byte) []protocol.Warning {
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return promptWarning("prepare-failed")
	}
	if _, err := storage.AssertDirectory(parent, "SKILL_LOCK_PARENT_INVALID"); err != nil {
		return promptWarning("prepare-failed")
	}
	dir, err := os.MkdirTemp(parent, ".skill-lock-")
	if err != nil {
		return promptWarning("prepare-failed")
	}
	defer os.RemoveAll(dir)
	temp := filepath.Join(dir, "lock.json")
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return promptWarning("write-failed")
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return promptWarning("write-failed")
	}
	if err := storage.RenameNoReplace(temp, path); err != nil {
		return promptWarning("write-failed")
	}
	if err := storage.SyncDirectory(parent); err != nil {
		return promptWarning("durability-unknown")
	}
	return nil
}

func promptWarning(reason string) []protocol.Warning {
	return []protocol.Warning{{Code: "SKILL_FIND_SKILLS_PROMPT_WARNING", Message: "The one-time find-skills prompt could not be dismissed; installation will continue and the prompt may still appear.", Details: protocol.Object{"file": ".skill-lock.json", "reason": reason}}}
}
