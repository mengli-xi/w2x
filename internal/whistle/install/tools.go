package install

import "context"

// FindExecutable 复用 setup 的 PATH 查找规则，不解析 shell 或猜测其他 Node 安装位置。
// 未命中返回空串，由调用方选择稳定错误码。
func FindExecutable(deps Deps, name string) string {
	return findExecutableOnPath(deps.withDefaults(), name)
}

// ResolveNode 校验 PATH 上的 Node 满足 minimum（如 ">=22.20.0"），返回真实路径和版本。
// 与 setup 共用版本解析和错误语义；不安装或切换 Node。
func ResolveNode(ctx context.Context, deps Deps, minimum string) (string, string, error) {
	return resolveNode(ctx, deps.withDefaults(), minimum)
}
