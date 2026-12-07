//go:build !darwin && !linux

package storage

// renameNoReplace 在没有内核适配的平台上拒绝发布，不以非原子操作替代。
func renameNoReplace(source, target string) error {
	return unsafeEntry("ATOMIC_NOREPLACE_UNSUPPORTED")
}
