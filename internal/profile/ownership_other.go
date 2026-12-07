//go:build !unix

package profile

import "os"

// ownedByCurrentUser 在不支持的平台无法证明所有权，删除必须 fail closed。
func ownedByCurrentUser(os.FileInfo) bool { return false }
