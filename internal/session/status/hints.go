package status

import "w2x/internal/protocol"

// RunningHints 返回 running Session 的下一步建议。
//
// 只包含不含命令的说明：Agent 从 `session new`/`session start` 拿到的 hint 必须一致。这里刻意不带
// 结构化 argv——健康检查、换端口、attach 与 kill 的选择取决于调用方下一步的场景，hint 只描述
// “Session 会继续运行”和“设备代理应指向哪个地址”这两个稳定事实。
func RunningHints() []protocol.Hint {
	return []protocol.Hint{
		{
			Code: "SESSION_PERSISTS",
			Kind: protocol.HintNextStep,
			Message: "The managed Whistle keeps running after this command exits; reuse the session " +
				"across test rounds instead of creating another one.",
		},
		{
			Code: "SESSION_CONFIGURE_DEVICE_PROXY",
			Kind: protocol.HintNextStep,
			Message: "Point the device proxy at a host from session.durable.currentRun.lanUrls that the device " +
				"can reach; proxy and certificate setup belongs to the w2x skill.",
		},
	}
}

// StoppedHints 返回 stopped Session 的下一步建议。
//
// 唯一安全的下一步是 `session start`；结构化 argv 使用不可变 UUID，避免同名 Session 复用后误启动
// 另一个实例。
func StoppedHints(sessionID string) []protocol.Hint {
	return []protocol.Hint{{
		Code:    "SESSION_START",
		Kind:    protocol.HintNextStep,
		Message: "Start the session again; the stopped session keeps its storage and configuration intent.",
		Command: protocol.HintCommandOrNil([]string{"session", "start"}, sessionID),
	}}
}
