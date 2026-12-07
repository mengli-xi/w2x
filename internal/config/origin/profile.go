// Package origin 定义注入快照的来源标签，不负责文件查找或规则排序。
package origin

import (
	"fmt"
	"w2x/internal/config/name"
	"w2x/internal/storage"
)

// Profile 是注入项的来源；零值表示所属 Session/Record 自己的内容。
// Layer 是排序层，Level 是文件层级，两者不能混用（显式 default 也是具名层）。
type Profile struct {
	Level string `json:"level"`
	Name  string `json:"name"`
	Layer string `json:"layer"`
}

// IsZero 报告是否为自有内容；编码时省略零来源，保持旧内容的 canonical 字节。
func (p Profile) IsZero() bool { return p == (Profile{}) }

// Validate 拒绝部分来源和不可能的默认层组合，不根据规则名字猜来源。
func (p Profile) Validate() error {
	if p.IsZero() {
		return nil
	}
	if (p.Level != "global" && p.Level != "project") || !name.ValidRecordName(p.Name) {
		return fmt.Errorf("origin: invalid profile")
	}
	switch p.Layer {
	case "profile":
		return nil
	case "project-default", "global-default":
		if p.Name == "default" && p.Layer == p.Level+"-default" {
			return nil
		}
	}
	return fmt.Errorf("origin: invalid layer")
}

// Selector 返回来源文件的完整 selector；自有内容返回空串。
func (p Profile) Selector() string {
	if p.IsZero() {
		return ""
	}
	return p.Level + "/" + p.Name
}

// UnmarshalJSON 在持久状态边界拒绝 null、空来源和未知字段；缺失字段才表示自有内容。
func (p *Profile) UnmarshalJSON(data []byte) error {
	type wire Profile
	var v wire
	if err := storage.DecodeStrictJSON(data, &v); err != nil {
		return err
	}
	parsed := Profile(v)
	if parsed.IsZero() {
		return fmt.Errorf("origin: empty explicit profile")
	}
	if err := parsed.Validate(); err != nil {
		return err
	}
	*p = parsed
	return nil
}
