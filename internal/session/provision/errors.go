package provision

import (
	"errors"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// 与 Whistle 运行环境相关的稳定错误码。
const (
	// CodeRuntimePathTooLong 表示 starting 派生出的文件名超过文件系统单段上限。
	//
	// 它是环境事实（HOME 或 Whistle 安装路径太长），与 state 损坏、artifact 冲突都无关；单独成码才能
	// 让 Agent 采取正确动作（换短 HOME / 换短路径的安装），而不是去清理不存在的文件。
	CodeRuntimePathTooLong = "WHISTLE_RUNTIME_PATH_TOO_LONG"
)

// 启动计划阶段进入 details 的稳定原因码。
const (
	// reasonCandidateArtifactsPresent 表示 spawn 前某个 candidate artifact 确实已存在。
	reasonCandidateArtifactsPresent = "CANDIDATE_ARTIFACTS_PRESENT"
	// reasonArtifactUnreadable 表示 artifact 无法被检查，因此“不存在”未被证明。
	reasonArtifactUnreadable = "ARTIFACT_UNREADABLE"
)

// pathTooLongError 把 plan 层的文件名超限事实映射成 operational 错误。
//
// details 只给出稳定标签、实际字节数与上限，不回显 HOME 或安装路径：这些路径里可能含用户名等
// 本地信息，而修复动作（换短 HOME 或换短路径的 Whistle 安装）不需要看到它们。
func pathTooLongError(failure *plan.ArtifactNameTooLongError) *protocol.Error {
	artifacts := make([]any, 0, len(failure.Artifacts))
	for _, limit := range failure.Artifacts {
		artifacts = append(artifacts, protocol.Object{
			"name":       limit.Name,
			"bytes":      limit.Bytes,
			"limitBytes": limit.Limit,
		})
	}
	return protocol.NewError(protocol.CategoryOperational, CodeRuntimePathTooLong,
		"Whistle runtime file name exceeds the filesystem limit",
		protocol.Object{"artifacts": artifacts}).
		WithHints(pathTooLongHint())
}

// pathTooLongHint 说明原因与两条可行动作。
//
// 不附带结构化 command：把 HOME 改短或切换安装都不是单条 w2x 命令能完成的动作，伪造 argv 会让
// Agent 执行一条做不到该效果的指令。
func pathTooLongHint() protocol.Hint {
	return protocol.Hint{
		Code: "WHISTLE_RUNTIME_SHORTER_PATH",
		Kind: protocol.HintRecovery,
		Message: "starting 8.0.3 encodes the full Whistle package path into one metadata file name. " +
			"Use a shorter HOME, or make the Whistle 2.10.9 install that `w2` on PATH provides take effect " +
			"so the package root (and therefore the encoded name) is shorter.",
	}
}

// planBuildFailure 把 plan 层失败映射成稳定错误。
//
// 文件名超限必须保留自己的错误码；其余失败仍由调用方给出的 fallback（reasonCode 说明是哪个
// 阶段）表达，避免把不同原因合并成同一个模糊错误。
func planBuildFailure(err error, fallback *protocol.Error) error {
	var tooLong *plan.ArtifactNameTooLongError
	if errors.As(err, &tooLong) {
		return pathTooLongError(tooLong)
	}
	return fallback
}

// candidateArtifactError 把 spawn 前的 artifact 检查结果映射成稳定错误。
//
// 三种事实必须可区分：文件名超限（环境）、artifact 确实已存在（冲突）、artifact 无法检查（权限等）。
// 之前把所有 lstat 失败都报成 CANDIDATE_ARTIFACTS_PRESENT，会让 Agent 误以为现场有可清理的残留。
func candidateArtifactError(p plan.Plan, err error) error {
	var tooLong *plan.ArtifactNameTooLongError
	if errors.As(err, &tooLong) {
		return pathTooLongError(tooLong)
	}
	var present *proc.ArtifactPresentError
	if errors.As(err, &present) {
		return OperationalError(session.CodeStateIOFailed,
			"Candidate artifacts already exist before spawn",
			protocol.Object{
				"operation": "candidate-artifacts", "reasonCode": reasonCandidateArtifactsPresent,
				"artifact": present.Name, "port": p.Port,
			})
	}
	details := protocol.Object{
		"operation": "candidate-artifacts", "reasonCode": reasonArtifactUnreadable, "port": p.Port,
	}
	var inspect *proc.ArtifactInspectError
	if errors.As(err, &inspect) {
		details["artifact"] = inspect.Name
	}
	return OperationalError(session.CodeStateIOFailed,
		"Candidate artifacts could not be inspected before spawn", details)
}
