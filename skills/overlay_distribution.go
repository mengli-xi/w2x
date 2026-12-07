//go:build !personal

package skills

// personalOverlay 在 distribution 产物里返回零值：个人覆盖层既不会被嵌入，也不会被链接进来。
//
// 这是 distribution 读不到 references/feedback.md 的唯一原因——不是运行期判断 flavor 后拒绝，
// 而是产物里根本没有这些字节，因此“读 personal 文档”与“读任意不存在的文档”得到完全相同的错误。
func personalOverlay() overlay { return overlay{} }
