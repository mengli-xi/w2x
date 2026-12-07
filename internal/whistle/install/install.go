package install

import (
	"context"
	"errors"
	"path/filepath"

	"w2x/internal/protocol"
)

// InstallOutcome 是一次 Install 的结果。
//
// Changed 表示本次调用是否真的把新安装放到最终目录：已装好、或并发的另一个 setup 先完成时都是 false，
// 此时 Version/Path 描述当前可用的那份安装。
type InstallOutcome struct {
	Changed bool
	Version string
	Path    string
}

// npmCIArgs 是安装参数。
//
// --ignore-scripts：当前依赖树没有安装脚本（lockfile 无 hasInstallScript、无 binding.gyp、无 *.node），
// 禁用脚本可以避免第三方包在 setup 期间执行任意命令。若将来依赖需要安装脚本，必须先核实再放开。
// 不传 --registry：让 npm 使用用户/企业自己的 registry 配置。
var npmCIArgs = []string{"ci", "--ignore-scripts", "--no-audit", "--no-fund", "--loglevel=error"}

// Install 把支持矩阵里的固定 Whistle 版本装进 w2x 私有目录。
//
// 流程：在同级临时目录写入内嵌 npm 工程 → npm ci → 校验 Whistle 版本、starting 版本与 bin.w2 →
// 原子 rename 到 <home>/.w2x/go-v1/runtime/whistle/<version>。
//
// 幂等与并发：目标目录已存在且校验通过时不做任何写操作（Changed=false）。并发安全只依赖 rename 的
// 原子性，不引入锁——两个 setup 各自在临时目录装好，先 rename 成功的那份生效，失败方校验已存在的那份
// 后清理自己的临时目录。因此目标目录要么不存在，要么是一份完整安装，不会出现半个版本目录。
func Install(ctx context.Context, deps Deps) (InstallOutcome, error) {
	d := deps.withDefaults()
	if err := requireHome(d.Home); err != nil {
		return InstallOutcome{}, err
	}
	spec := supportedVersions[0]
	target := managedRoot(d.Home, spec.Version)
	if d.Files.IsDir(target) {
		if _, err := inspectDelivery(d, spec, target); err != nil {
			return InstallOutcome{}, installFailure("verify",
				"Existing Whistle runtime failed verification; remove it and retry", err, 0)
		}
		return InstallOutcome{Version: spec.Version, Path: target}, nil
	}
	if err := ctx.Err(); err != nil {
		return InstallOutcome{}, err
	}
	parent := filepath.Dir(target)
	if err := d.Files.MkdirAll(parent); err != nil {
		return InstallOutcome{}, installFailure("prepare", "Whistle runtime directory could not be created", err, 0)
	}
	temp, err := d.Files.MkdirTemp(parent, ".whistle-"+spec.Version+"-")
	if err != nil {
		return InstallOutcome{}, installFailure("prepare", "Whistle runtime temp directory could not be created", err, 0)
	}
	// 临时目录只属于本次调用：任何失败或取消都必须清掉，否则私有目录会积累半成品残骸。
	published := false
	defer func() {
		if !published {
			_ = d.Files.RemoveAll(temp)
		}
	}()
	if err := writeRuntimePackage(d.Files, temp); err != nil {
		return InstallOutcome{}, installFailure("prepare", "Whistle npm project could not be written", err, 0)
	}
	if err := runNpmCI(ctx, d, temp); err != nil {
		return InstallOutcome{}, err
	}
	if _, err := inspectDelivery(d, spec, temp); err != nil {
		return InstallOutcome{}, installFailure("verify", "Installed Whistle runtime failed verification", err, 0)
	}
	// rename 是唯一的发布点：成功后临时目录就是目标目录，失败则目标完全不受影响。
	if err := d.Files.Rename(temp, target); err != nil {
		// 并发 setup 时对方可能刚 rename 成功，目标已存在；不引入锁，改为校验已存在的那份。
		if d.Files.IsDir(target) {
			if _, verr := inspectDelivery(d, spec, target); verr != nil {
				return InstallOutcome{}, installFailure("rename",
					"Concurrent Whistle installation is invalid", verr, 0)
			}
			return InstallOutcome{Version: spec.Version, Path: target}, nil
		}
		return InstallOutcome{}, installFailure("rename", "Whistle runtime could not be published", err, 0)
	}
	published = true
	return InstallOutcome{Changed: true, Version: spec.Version, Path: target}, nil
}

// writeRuntimePackage 把内嵌 npm 工程写进临时目录。
//
// package.json 与 package-lock.json 必须一起写：npm ci 缺任一文件都会直接失败，且 lockfile 必须与
// package.json 的依赖声明一致，否则 npm ci 会拒绝安装。
func writeRuntimePackage(f Files, dir string) error {
	if err := f.WriteFile(filepath.Join(dir, "package.json"), runtimePackageJSON); err != nil {
		return err
	}
	return f.WriteFile(filepath.Join(dir, "package-lock.json"), runtimePackageLock)
}

// runNpmCI 在 dir 里执行内嵌工程的 npm ci。
//
// 不写全局 npm prefix、不改 PATH：只把 dir 当工作目录，安装结果全部落在 dir/node_modules 下。
func runNpmCI(ctx context.Context, d Deps, dir string) error {
	npm := findExecutableOnPath(d, "npm")
	if npm == "" {
		return installFailure("npm-not-found", "npm executable was not found on PATH", nil, 0)
	}
	res, err := d.Runner.Run(ctx, Command{Path: npm, Args: npmCIArgs, Dir: dir})
	if err != nil {
		// 取消不是安装失败：保留 context 语义，让 CLI 输出 CLI_COMMAND_CANCELLED。
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return installFailure("npm-ci", "npm ci could not be started", err, 0)
	}
	if res.ExitCode != 0 {
		return installFailure("npm-ci", "npm ci failed", nil, res.ExitCode)
	}
	return nil
}

// inspectDelivery 校验安装根目录 dir 下是否正好是 spec 声明的版本组合：Whistle 版本、starting 版本和 bin.w2。
//
// Install 用它校验临时目录和已存在的目标目录。结果还不含 Node，因此不能直接对外输出。
func inspectDelivery(d Deps, spec SupportedVersion, dir string) (whistleInstall, error) {
	core, err := inspectInstallation(d.Files, filepath.Join(dir, "node_modules", "whistle"), "")
	if err != nil {
		return whistleInstall{}, err
	}
	installed, err := checkContract(core)
	if err != nil {
		return whistleInstall{}, err
	}
	if installed.Version != spec.Version {
		return whistleInstall{}, protocol.NewError(protocol.CategoryOperational, CodeVersionUnsupported,
			"Installed Whistle version does not match the version being installed",
			protocol.Object{"version": core.version, "expectedVersion": spec.Version})
	}
	return core, nil
}

// installFailure 构造 WHISTLE_INSTALL_FAILED。
//
// details 只带阶段和 npm 退出码（非子进程失败时省略）：npm 的完整输出可能包含 registry 凭据、内部镜像
// 地址和整棵依赖树，因此既不回显也不摘要；需要现场时用户可以自行复现同样的 npm ci。原始错误只用于
// 提取稳定 code（例如校验阶段的 WHISTLE_API_INCOMPATIBLE），不透露底层文本。
func installFailure(stage, message string, cause error, exitCode int) *protocol.Error {
	details := protocol.Object{"stage": stage}
	if exitCode != 0 {
		details["exitCode"] = exitCode
	}
	if cause != nil {
		if code := protocol.FromError(cause); code.Code != protocol.CodeInternal {
			details["reason"] = code.Code
		}
	}
	return protocol.NewError(protocol.CategoryOperational, CodeInstallFailed, message, details)
}
