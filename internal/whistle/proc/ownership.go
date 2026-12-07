package proc

import (
	"context"

	"w2x/internal/process"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
)

// Ownership 是已证明的托管实例身份快照。
//
// MainStartID 是本包在证明时采集的 birth token，只用于同一调用内的 signal/exit 复核，不写入
// 任何持久化状态。
type Ownership struct {
	// MainPID 是 API 报告的 Whistle 主 PID。
	MainPID int
	// MainStartID 是主 PID 的 birth token。
	MainStartID string
	// Metadata 是 canonical starting metadata 的摘要。
	Metadata plan.StartingMetadata
	// Server 是 server-info 的已验证字段。
	Server control.ServerInfo
	// Status 是 status 的已验证字段。
	Status control.Status
}

// ProofFailure 是所有权证明失败；Reason 是稳定机器可读原因。
type ProofFailure struct {
	// Reason 是稳定原因码。
	Reason string
	// Detail 是可公开的短诊断（例如 PID），不含 nonce。
	Detail string
	// Transient 表示失败来自 control 请求超时或连接失败。
	//
	// 这类失败不能证明实例变了：宿主机高负载下 Whistle 的 control 端点会偶发单次超过
	// per-request 超时，进程、metadata 与 nonce 都可能完全正确。调用方可以据此做有界重试；
	// 身份不一致、metadata 漂移、PID 不在等结论一律不是 transient。
	Transient bool
}

// apiFailure 把一次 control 请求失败折叠成证明失败。
//
// 超时与连接失败是 transient（排队延迟或连接被挤掉），其余（HTTP 状态码、非法响应）说明端口上
// 的实例与预期不符，不属于可重试的传输失败。
func apiFailure(reason string, failure *control.Failure) *ProofFailure {
	return &ProofFailure{
		Reason:    reason,
		Transient: failure != nil && (failure.Kind == control.FailureTimeout || failure.Kind == control.FailureUnreachable),
	}
}

// ProveOwnership 证明端口上的 Whistle 与 metadata 属于本计划的实例。
//
// 证明链固定为：canonical metadata 存在且 main/storage 精确匹配 → legacy fallback 不存在 →
// status/storage/version 与 API PID/port 匹配 → identity nonce 精确读回 → metadata 中每个仍
// 存活的 PID 只能是 API PID → API PID 的 birth identity 可采集。任何一步无法确认都返回 typed
// failure，调用方不得 signal 或删除 metadata。
func (a *Adapter) ProveOwnership(ctx context.Context, p plan.Plan, client *control.Client) (Ownership, *ProofFailure) {
	if err := p.Validate(); err != nil {
		return Ownership{}, &ProofFailure{Reason: "PLAN_INVALID"}
	}
	metadata, metadataFailure := checkMetadataBinding(p)
	if metadataFailure != nil {
		return Ownership{}, metadataFailure
	}

	server, failure := client.ServerInfo(ctx)
	if failure != nil {
		return Ownership{}, apiFailure("API_SERVER_INFO_UNAVAILABLE", failure)
	}
	status, failure := client.Status(ctx)
	if failure != nil {
		return Ownership{}, apiFailure("API_STATUS_UNAVAILABLE", failure)
	}
	nonce, present, failure := client.IdentityValue(ctx, p.IdentityKey)
	if failure != nil {
		return Ownership{}, apiFailure("API_IDENTITY_UNAVAILABLE", failure)
	}
	if !present || nonce != p.IdentityNonce {
		return Ownership{}, &ProofFailure{Reason: "API_IDENTITY_MISMATCH"}
	}
	if server.Port != p.Port {
		return Ownership{}, &ProofFailure{Reason: "API_PORT_MISMATCH"}
	}
	if server.Version != p.Installation.Version {
		return Ownership{}, &ProofFailure{Reason: "API_VERSION_MISMATCH"}
	}
	if status.Storage != p.EncodedStorage {
		return Ownership{}, &ProofFailure{Reason: "API_STORAGE_MISMATCH"}
	}
	if status.Version != p.Installation.Version {
		return Ownership{}, &ProofFailure{Reason: "API_VERSION_MISMATCH"}
	}

	metadataPIDs := make([]int, 0, 2)
	if metadata.HasPID {
		metadataPIDs = append(metadataPIDs, metadata.PID)
	}
	if metadata.HasBootstrapPID && (!metadata.HasPID || metadata.BootstrapPID != metadata.PID) {
		metadataPIDs = append(metadataPIDs, metadata.BootstrapPID)
	}
	liveMatches := 0
	var mainStartID string
	seen := make(map[int]struct{}, len(metadataPIDs))
	for _, pid := range metadataPIDs {
		if _, duplicate := seen[pid]; duplicate {
			continue
		}
		seen[pid] = struct{}{}
		observation := a.observe(ctx, pid)
		switch observation.Status {
		case process.StatusMissing:
			continue
		case process.StatusLive:
		default:
			return Ownership{}, &ProofFailure{Reason: "METADATA_PID_IDENTITY_UNKNOWN", Detail: formatPID(pid)}
		}
		if pid != server.PID {
			return Ownership{}, &ProofFailure{Reason: "METADATA_PID_NOT_API_PID", Detail: formatPID(pid)}
		}
		if process.ParseProcessStartID(observation.ProcessStartID).Status != process.TokenKnown {
			return Ownership{}, &ProofFailure{Reason: "API_PID_IDENTITY_UNKNOWN", Detail: formatPID(pid)}
		}
		liveMatches++
		mainStartID = observation.ProcessStartID
	}
	if liveMatches == 0 {
		return Ownership{}, &ProofFailure{Reason: "METADATA_PID_NOT_LIVE"}
	}

	mainObservation := a.observe(ctx, server.PID)
	if mainObservation.Status != process.StatusLive {
		return Ownership{}, &ProofFailure{Reason: "API_PID_NOT_LIVE"}
	}
	if a.identity.Compare(mainStartID, mainObservation).Status != process.ComparisonSame {
		return Ownership{}, &ProofFailure{Reason: "API_PID_IDENTITY_CHANGED"}
	}
	return Ownership{
		MainPID:     server.PID,
		MainStartID: mainStartID,
		Metadata:    metadata,
		Server:      server,
		Status:      status,
	}, nil
}

// checkMetadataBinding 校验 canonical metadata 与 legacy fallback 的静态绑定。
//
// stop 在每个 destructive 步骤前都会重新调用它：proof 与 signal 之间 metadata 被替换时，
// 不能继续用旧结论 signal 或执行 storage-scoped stop。
func checkMetadataBinding(p plan.Plan) (plan.StartingMetadata, *ProofFailure) {
	legacyPresent, err := LegacyMetadataPresent(p)
	if err != nil {
		return plan.StartingMetadata{}, &ProofFailure{Reason: "LEGACY_METADATA_UNREADABLE"}
	}
	if legacyPresent {
		return plan.StartingMetadata{}, &ProofFailure{Reason: "LEGACY_METADATA_PRESENT"}
	}
	metadata, present, err := ReadStartingMetadata(p)
	if err != nil {
		return plan.StartingMetadata{}, &ProofFailure{Reason: "METADATA_UNSAFE"}
	}
	if !present {
		return plan.StartingMetadata{}, &ProofFailure{Reason: "METADATA_MISSING"}
	}
	if metadata.Main != p.ExpectedMain {
		return plan.StartingMetadata{}, &ProofFailure{Reason: "METADATA_MAIN_MISMATCH"}
	}
	if metadata.Storage != p.Storage {
		return plan.StartingMetadata{}, &ProofFailure{Reason: "METADATA_STORAGE_MISMATCH"}
	}
	return metadata, nil
}
