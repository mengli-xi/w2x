package session

import (
	"w2x/internal/config/origin"
	"w2x/internal/profile/discovery"
)

// ProfileInfo 是创建时注入文件的不可变身份；不跟踪文件后续修改。
type ProfileInfo struct {
	Level  string `json:"level"`
	Name   string `json:"name"`
	Layer  string `json:"layer"`
	Path   string `json:"path"`
	Digest string `json:"digest"`
}

// ProfileSelection 冻结显式选择、默认开关及按解析顺序选中的内容摘要。
// 正文先于 creating state 写入独立完整快照，由 operation.ProfileSnapshot 引用，不塞进 256 KiB session.json。
type ProfileSelection struct {
	Selectors []string      `json:"selectors"`
	NoDefault bool          `json:"noDefault"`
	Profiles  []ProfileInfo `json:"profiles"`
}

func (c *checker) profiles(path string, profiles []ProfileInfo) {
	seen := map[string]bool{}
	for _, p := range profiles {
		if p.Source().IsZero() || p.Source().Validate() != nil || seen[p.Selector()] {
			c.fail(path)
			return
		}
		seen[p.Selector()] = true
		c.absPath(path+".path", p.Path)
		c.digest(path+".digest", p.Digest)
	}
}

func (c *checker) profileSelection(path string, selection *ProfileSelection) {
	if selection == nil {
		return
	}
	if selection.Selectors == nil || selection.Profiles == nil {
		c.fail(path)
		return
	}

	if len(selection.Selectors) > len(selection.Profiles) {
		c.fail(path)
		return
	}
	for i, raw := range selection.Selectors {
		ref, err := discovery.ParseSelector(raw)
		if err != nil {
			c.fail(path + ".selectors")
			return
		}
		chosen := selection.Profiles[i]
		if chosen.Layer != "profile" || ref.Name != chosen.Name || (ref.Level != "" && ref.Level != chosen.Level) {
			c.fail(path + ".profiles")
			return
		}
	}
	defaults := selection.Profiles[len(selection.Selectors):]
	if selection.NoDefault && len(defaults) != 0 {
		c.fail(path + ".profiles")
		return
	}
	previous := 0
	for _, p := range defaults {
		rank := 0
		switch p.Layer {
		case "project-default":
			rank = 1
		case "global-default":
			rank = 2
		}
		if rank <= previous {
			c.fail(path + ".profiles")
			return
		}
		previous = rank
	}
	c.profiles(path+".profiles", selection.Profiles)
}

func profileInfos(selection *ProfileSelection) []ProfileInfo {
	if selection == nil {
		return nil
	}
	return append([]ProfileInfo(nil), selection.Profiles...)
}

// Source 返回可供 Rules/Values 共用的来源标签。
func (p ProfileInfo) Source() origin.Profile {
	return origin.Profile{Level: p.Level, Name: p.Name, Layer: p.Layer}
}

// Selector 返回完整文件 selector。
func (p ProfileInfo) Selector() string { return p.Level + "/" + p.Name }
