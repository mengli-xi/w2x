package kill

import (
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
)

// processAlreadyGoneWarning 只读本次已加载 state 中的进程 residual，提示旧诊断而非本轮存活事实。
// 不附 PID/路径，不写回 state，不读取进程表；commit 前 state 与恢复 state 都可用。
func processAlreadyGoneWarning(state session.State) protocol.Warning {
	var residuals []session.Residual
	switch typed := state.(type) {
	case *session.StoppingState:
		residuals = typed.Residuals
	case *session.RecoveringStopState:
		residuals = typed.Residuals
	case *session.RecoveringNewState:
		residuals = typed.Residuals
	case *session.RecoveringStartState:
		residuals = typed.Residuals
	case *session.KillingState:
		residuals = typed.Residuals
	}
	codes := []string{}
	seen := map[string]bool{}
	for _, residual := range residuals {
		if residual.Kind == session.ResidualProcess && !seen[residual.ReasonCode] {
			codes = append(codes, residual.ReasonCode)
			seen[residual.ReasonCode] = true
		}
	}
	var details protocol.Object
	if len(codes) > 0 {
		details = protocol.Object{"previousProcessResidualReasonCodes": codes}
	}
	return warning(WarningProcessAlreadyGone, provision.ProcessAlreadyGoneMessage, details)
}
