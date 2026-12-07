package plan

import (
	"errors"
	"path/filepath"
	"sort"
	"strings"
)

// clearedEnvKeys 是必须从子进程环境删除的 execution/plugin-path knobs。
//
// 它们会让托管实例继承调用方指定的 daemon/plugin worker executable、预加载模块或 inline/bind
// mode；managed session 必须只使用冻结的 Node/CLI 与显式 config。
var clearedEnvKeys = map[string]struct{}{
	"WHISTLE_MODE":             {},
	"WHISTLE_PLUGIN_EXEC_PATH": {},
	"WHISTLE_PLUGINS_PATH":     {},
	"NODE_OPTIONS":             {},
	"NODE_PATH":                {},
}

// clearedEnvPrefixes 是必须整族删除的 prefix。
//
// STARTING_* 决定 starting 的 data 目录与 exec path；PFORK_* 决定 Whistle 派生 worker 的
// executable/header size。保留调用方值会让 stop/recovery 重建的 policy 与实际实例不一致。
var clearedEnvPrefixes = []string{"STARTING_", "PFORK_"}

// EnvironmentPolicy 是 managed 子进程必须固定的三个值。
type EnvironmentPolicy struct {
	// NodeExecutable 是可信 absolute Node executable，同时作为 STARTING_EXEC_PATH。
	NodeExecutable string
	// StartingDataDir 是固定的 absolute STARTING_DATA_DIR。
	StartingDataDir string
	// WhistleDataBase 是已解析的 absolute WHISTLE_PATH。
	WhistleDataBase string
}

// BuildEnv 从调用方环境副本生成清洗后的完整子进程环境。
//
// 先删除全部继承的 STARTING_*/PFORK_* 与 execution-control keys，再显式设置
// STARTING_DATA_DIR、STARTING_EXEC_PATH、WHISTLE_PATH。其余普通变量保持原顺序；w2x 不把
// 完整环境持久化到任何 state。
func BuildEnv(source []string, policy EnvironmentPolicy) ([]string, error) {
	if !filepath.IsAbs(policy.NodeExecutable) || filepath.Clean(policy.NodeExecutable) != policy.NodeExecutable {
		return nil, errors.New("plan: STARTING_EXEC_PATH must be a clean absolute path")
	}
	if !filepath.IsAbs(policy.StartingDataDir) || filepath.Clean(policy.StartingDataDir) != policy.StartingDataDir {
		return nil, errors.New("plan: STARTING_DATA_DIR must be a clean absolute path")
	}
	if !filepath.IsAbs(policy.WhistleDataBase) || filepath.Clean(policy.WhistleDataBase) != policy.WhistleDataBase {
		return nil, errors.New("plan: WHISTLE_PATH must be a clean absolute path")
	}

	env := make([]string, 0, len(source)+3)
	seen := make(map[string]struct{}, len(source)+3)
	for _, entry := range source {
		index := strings.IndexByte(entry, '=')
		if index <= 0 {
			return nil, errors.New("plan: source environment entry is malformed")
		}
		key := entry[:index]
		if isClearedEnvKey(key) {
			continue
		}
		// 固定 key 只允许后面显式设置的值，调用方副本里的同名项一律丢弃。
		if key == "STARTING_DATA_DIR" || key == "STARTING_EXEC_PATH" || key == "WHISTLE_PATH" {
			continue
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, errors.New("plan: source environment contains duplicate key " + key)
		}
		seen[key] = struct{}{}
		env = append(env, entry)
	}
	env = append(env,
		"STARTING_DATA_DIR="+policy.StartingDataDir,
		"STARTING_EXEC_PATH="+policy.NodeExecutable,
		"WHISTLE_PATH="+policy.WhistleDataBase,
	)
	return env, nil
}

// ClearedEnvironmentKeys 返回生成子进程环境时整 key 删除的清单（ASCII 升序）。
//
// Session state 需要把同一份清洗策略随运行身份持久化，stop/recovery 才能重建与 spawn 时一致的
// sanitized policy；顺序固定让持久化字段可逐字比较，不依赖 map 迭代顺序。
func ClearedEnvironmentKeys() []string {
	keys := make([]string, 0, len(clearedEnvKeys))
	for key := range clearedEnvKeys {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// ClearedEnvironmentPrefixes 返回生成子进程环境时整族删除的 prefix（ASCII 升序）。
func ClearedEnvironmentPrefixes() []string {
	prefixes := append([]string(nil), clearedEnvPrefixes...)
	sort.Strings(prefixes)
	return prefixes
}

// isClearedEnvKey 判断 key 是否属于删除清单。
func isClearedEnvKey(key string) bool {
	if _, cleared := clearedEnvKeys[key]; cleared {
		return true
	}
	for _, prefix := range clearedEnvPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// validateEnv 校验计划里的环境确实符合清洗策略。
func (p Plan) validateEnv() error {
	expected := map[string]string{
		"STARTING_DATA_DIR":  p.StartingDataDir,
		"STARTING_EXEC_PATH": p.Installation.NodeExecutable,
		"WHISTLE_PATH":       p.Installation.WhistleDataBase,
	}
	actual := make(map[string]string, len(p.Env))
	for _, entry := range p.Env {
		index := strings.IndexByte(entry, '=')
		if index <= 0 {
			return errors.New("plan: child environment entry is malformed")
		}
		key := entry[:index]
		if _, duplicate := actual[key]; duplicate {
			return errors.New("plan: child environment contains duplicate key " + key)
		}
		actual[key] = entry[index+1:]
		if _, fixed := expected[key]; !fixed && isClearedEnvKey(key) {
			return errors.New("plan: child environment retains a cleared key " + key)
		}
	}
	for key, value := range expected {
		if actual[key] != value {
			return errors.New("plan: child environment does not fix " + key)
		}
	}
	if p.Installation.NodeExecutable == "" || p.Installation.WhistleDataBase == "" {
		return errors.New("plan: installation environment sources are missing")
	}
	return nil
}
