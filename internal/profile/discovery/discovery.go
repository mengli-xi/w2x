// Package discovery 负责 profile 层级/名字解析和目录查找；不读取配置正文，也不解析 Session。
// WP3 可复用同一查找合同，不必依赖编辑命令。
package discovery

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"w2x/internal/config/name"
	"w2x/internal/protocol"
	"w2x/internal/storage"
)

// Ref 是已解析的完整层级与 profile 名。
type Ref struct {
	Level string
	Name  string
}

// String 返回 CLI 使用的完整 selector。
func (r Ref) String() string { return r.Level + "/" + r.Name }

// Parse 拒绝省略层级、空串与非法名字，不做隐式补全。
func Parse(raw string) (Ref, error) {
	level, n, ok := strings.Cut(raw, "/")
	if !ok || (level != "global" && level != "project") || !name.ValidRecordName(n) {
		return Ref{}, protocol.NewError(protocol.CategoryUsage, protocol.CodeProfileNameInvalid, "Profile must be global/<name> or project/<name>", protocol.Object{"profile": raw})
	}
	return Ref{level, n}, nil
}

// ParseSelector 解析 session new 的完整或裸名 selector；编辑命令仍必须用 Parse。
func ParseSelector(raw string) (Ref, error) {
	if strings.Contains(raw, "/") {
		return Parse(raw)
	}
	if !name.ValidRecordName(raw) {
		return Ref{}, protocol.NewError(protocol.CategoryUsage, protocol.CodeProfileNameInvalid, "Profile selector is invalid", protocol.Object{"profile": raw})
	}
	return Ref{Name: raw}, nil
}

// Dirs 是一次命令固定的 realpath 目录快照；Project 为空表示直到根也没有项目目录。
type Dirs struct {
	Home    string
	CWD     string
	Global  string
	Project string
}

// Find 从 cwd 的 realpath 往上查找，跳过 HOME 本身；遇到不安全目录立即失败。
// 全局/项目的 .w2x 与 profiles 分量都不能是符号链接，不对已存在项目目录 chmod。
func Find(home, cwd string) (Dirs, error) {
	h, err := filepath.EvalSymlinks(home)
	if err != nil {
		return Dirs{}, pathError(home, err)
	}
	c, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return Dirs{}, pathError(cwd, err)
	}
	d := Dirs{Home: h, CWD: c, Global: filepath.Join(h, ".w2x", "profiles")}
	if !filepath.IsAbs(h) || !filepath.IsAbs(c) {
		return Dirs{}, pathError(c, errors.New("relative path"))
	}
	if _, err := storage.AssertDirectory(c, "CWD_NOT_DIRECTORY"); err != nil {
		return Dirs{}, pathError(c, err)
	}
	if _, err := directory(h); err != nil {
		return Dirs{}, err
	}
	for p := c; ; p = filepath.Dir(p) {
		if p != h {
			exists, err := directory(p)
			if err != nil {
				return Dirs{}, err
			}
			if exists {
				d.Project = filepath.Join(p, ".w2x", "profiles")
				break
			}
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	return d, nil
}

// directory 校验两个受管分量；缺失与不安全必须区分，不能沿坏路径继续向祖先回退。
func directory(root string) (bool, error) {
	for _, p := range []string{filepath.Join(root, ".w2x"), filepath.Join(root, ".w2x", "profiles")} {
		_, err := storage.AssertDirectory(p, "PROFILE_DIRECTORY_UNSAFE")
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, pathError(p, err)
		}
	}
	return true, nil
}

// Path 返回固定目标路径。allowCreate 只用于 create/save 的项目目录回退，不创建任何文件。
func (d Dirs) Path(r Ref, allowCreate bool) (string, error) {
	dir := d.Global
	if r.Level == "project" {
		dir = d.Project
		if dir == "" {
			dir = filepath.Join(d.CWD, ".w2x", "profiles")
			if d.CWD == d.Home {
				path := filepath.Join(dir, r.Name+".json")
				if allowCreate {
					return "", protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid, "Cannot create a project profile at HOME", protocol.Object{"level": r.Level, "name": r.Name, "path": path})
				}
				// 此路径属于 global；即使同名文件存在，也绝不能把它当作缺失的 project 读取或删除。
				return path, protocol.NewError(protocol.CategoryOperational, protocol.CodeProfileNotFound, "Project profile directory does not exist", protocol.Object{"level": r.Level, "name": r.Name, "path": path, "reasonCode": "PROJECT_DIRECTORY_NOT_FOUND"})
			}
		}
	}
	return filepath.Join(dir, r.Name+".json"), nil
}

// EnsureDirectory 创建缺失分量为 0700，保留项目中已存在目录的权限。
func (d Dirs) EnsureDirectory(path string, level string) error {
	root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	for _, p := range []string{filepath.Join(root, ".w2x"), filepath.Dir(path)} {
		err := os.Mkdir(p, storage.PrivateDirectoryMode)
		created := err == nil
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return pathError(p, err)
		}
		if _, err := storage.AssertDirectory(p, "PROFILE_DIRECTORY_UNSAFE"); err != nil {
			return pathError(p, err)
		}
		if created || level == "global" {
			if err := os.Chmod(p, storage.PrivateDirectoryMode); err != nil {
				return pathError(p, err)
			}
		}
	}
	return nil
}
func pathError(path string, err error) error {
	return protocol.Wrap(err, protocol.CategoryOperational, protocol.CodeProfileIO, "Profile directory is unavailable", protocol.Object{"path": path, "reasonCode": storage.ReasonOf(err)})
}

// ResolveSelector 在读取正文之前确定 session new 的唯一来源。
// 两级同名必须先要求写全，不能因其中一份损坏而把另一份当成已选中或建议删除配置。
func (d Dirs) ResolveSelector(raw string) (Ref, error) {
	ref, err := ParseSelector(raw)
	if err != nil || ref.Level != "" {
		return ref, err
	}
	found := []Ref{}
	for _, level := range []string{"project", "global"} {
		candidate := Ref{Level: level, Name: ref.Name}
		path, err := d.Path(candidate, false)
		if err != nil {
			if failure := protocol.FromError(err); failure != nil && failure.Code == protocol.CodeProfileNotFound {
				continue
			}
			return Ref{}, err
		}
		if _, err := os.Lstat(path); err == nil {
			found = append(found, candidate)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return Ref{}, pathError(path, err)
		}
	}
	if len(found) == 2 {
		return Ref{}, protocol.NewError(protocol.CategoryUsage, "PROFILE_SELECTOR_AMBIGUOUS", "Profile exists at both levels; specify project/<name> or global/<name>", protocol.Object{"profile": raw})
	}
	if len(found) == 1 {
		return found[0], nil
	}
	// 交给内容 reader 产生带 global 预期路径的既有 PROFILE_NOT_FOUND，不伪造空内容。
	return Ref{Level: "global", Name: ref.Name}, nil
}
