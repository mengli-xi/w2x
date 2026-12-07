package storage

import "os"

// SecureStateRoot 校验现有状态根的类型与当前用户归属，并只移除 group/other 权限位。
//
// 不创建目录、不增加 owner 权限；符号链接和属主不符明确拒绝。chmod 落在 O_NOFOLLOW
// 打开的同一目录 fd 上，避免路径在检查后被替换时改到另一目录；返回值表示是否实际收紧权限。
func SecureStateRoot(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if err := checkStateRoot(info); err != nil {
		return false, err
	}
	file, err := os.OpenFile(path, stateRootOpenFlags, 0)
	if err != nil {
		return false, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return false, err
	}
	if !os.SameFile(info, opened) {
		return false, unsafeEntry("STATE_ROOT_CHANGED")
	}
	if err := checkStateRoot(opened); err != nil {
		return false, err
	}
	if opened.Mode().Perm()&0o077 == 0 {
		return false, nil
	}
	// 保留 owner 和特殊位，只收紧 group/other；不能把原本缺少的 owner 权限补出来。
	mode := opened.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
	if err := file.Chmod(mode &^ 0o077); err != nil {
		return false, err
	}
	if err := file.Sync(); err != nil {
		return true, err
	}
	return true, nil
}

func checkStateRoot(info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return unsafeEntry("STATE_ROOT_SYMLINK")
	}
	if !info.IsDir() {
		return unsafeEntry("STATE_ROOT_NOT_DIRECTORY")
	}
	if err := checkStateRootOwner(info); err != nil {
		return err
	}
	if info.Mode().Perm()&0o700 != 0o700 {
		return unsafeEntry("STATE_ROOT_OWNER_PERMISSIONS_REQUIRED")
	}
	return nil
}
