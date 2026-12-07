package main

import (
	"context"
	"os"

	"w2x/internal/cli"
	profilecmd "w2x/internal/commands/profile"
	"w2x/internal/commands/record"
	"w2x/internal/commands/rules"
	"w2x/internal/commands/session"
	"w2x/internal/commands/setup"
	skillcmd "w2x/internal/commands/skills"
	trafficcmd "w2x/internal/commands/traffic"
	"w2x/internal/commands/values"
	"w2x/internal/protocol"
	"w2x/internal/skillinstall"
	"w2x/internal/storage"
	"w2x/internal/whistle/install"
)

// prepareStateRoot 在诊断和业务访问前校验现有状态根；不创建目录，skills 不访问状态根。
func prepareStateRoot(_ context.Context, path []string) error {
	if path[0] == "skills" {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	paths, err := storage.NewPaths(home)
	if err != nil {
		return err
	}
	if _, err := storage.SecureStateRoot(paths.Root()); err != nil && !os.IsNotExist(err) {
		return protocol.NewError(protocol.CategoryOperational, "STATE_ROOT_UNSAFE",
			"State root must be a real directory owned by the current user with owner access",
			protocol.Object{"path": paths.Root(), "reasonCode": storage.ReasonOf(err)}).WithHints(protocol.Hint{
			Code: "STATE_ROOT_RECOVERY", Kind: protocol.HintRecovery,
			Message: "Inspect the state root type, owner and owner permissions. Do not replace it with a symlink or change another user's directory; group/other permissions are tightened automatically on owned directories.",
		})
	}
	return nil
}

// spec 组装两种 flavor 共有的命令。personal 专属命令在 spec_personal.go 里追加。
func spec() cli.Spec {
	modules := []cli.Module{
		// setup 装 w2x 私有的 Whistle 运行时；依赖在装配时注入，命令本身不读全局状态。
		setup.Module(install.DefaultDeps()),
	}
	// 每个命令组的 leaf 列表由各自的 Modules 唯一维护，集成测试共用同一份。
	modules = append(modules, session.Modules(session.DefaultDeps())...)
	// rules/values/record 的定义命令共用同一套生产装配（configdeps）。
	modules = append(modules, rules.Modules(rules.DefaultDeps())...)
	modules = append(modules, values.Modules(values.DefaultDeps())...)
	modules = append(modules, profilecmd.Modules(profilecmd.DefaultDeps())...)
	modules = append(modules, record.Modules(record.DefaultDeps())...)
	// traffic 命令读 Whistle 保留缓存；目标解析与健康探测复用同一套生产装配（trafficdeps）。
	// search/detail/replay 由 traffic.Modules 一次性注册，命令组不重复挂载。
	//
	// 依赖先过 flavorTrafficDeps：personal 在检查点 5 追加正则专项统计 observer，distribution
	// 原样返回。钩子只改装配，不改命令面，因此两种产物的 help 与命令树保持一致。
	modules = append(modules, trafficcmd.Modules(flavorTrafficDeps(trafficcmd.DefaultDeps()))...)
	// skills 两种 flavor 都注册；install 只装发现入口，完整指南仍从当前二进制读取。
	modules = append(modules, skillcmd.Module(skillcmd.DefaultDeps()), skillcmd.InstallModule(skillinstall.DefaultDeps()))
	return withFlavorModules(cli.Spec{
		BeforeCommand: prepareStateRoot,
		Modules:       modules,
		Groups: []cli.Group{
			session.Group(),
			rules.Group(),
			values.Group(),
			record.Group(),
			profilecmd.Group(),
			skillcmd.Group(),
			trafficcmd.Group(),
		},
		// Session 命令诊断日志两版都有（ADR 0020 R36）。personal 通过 flavorDiagnostics 追加
		// 诊断写完后的 Whistle 资源采样钩子，distribution 原样使用 diagnostics.Default()。
		Diagnostics: flavorDiagnostics(),
	})
}
