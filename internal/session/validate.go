package session

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ValidateState 校验一个 durable variant 的完整 schema。
//
// 它是编码、解码与迁移校验共用的唯一语义入口：字段语法、跨字段一致性、domain cap 都在这里判定。
// 返回的错误是 `SESSION_STATE_SCHEMA_INVALID`，只带字段路径。
func ValidateState(state State) error {
	if state == nil {
		return stateSchemaError("$", "nil-state")
	}
	c := &checker{}
	c.state(state)
	if c.path != "" {
		return stateSchemaError(c.path, "")
	}
	return nil
}

// checker 收集第一个 schema 违规路径，避免每个字段都写一遍 if err。
type checker struct {
	// path 是第一个违规字段路径；空串表示尚未失败。
	path string
}

// fail 记录第一个违规路径。
func (c *checker) fail(path string) {
	if c.path == "" {
		c.path = path
	}
}

// done 报告是否已经失败；后续检查可以直接短路，避免在损坏对象上继续求值。
func (c *checker) done() bool { return c.path != "" }

// text 校验非空有界字符串。
func (c *checker) text(path, value string, maxBytes int) {
	if c.done() {
		return
	}
	if value == "" || len(value) > maxBytes {
		c.fail(path)
	}
}

// optText 校验可选有界字符串：nil 合法，非 nil 必须有界非空。
func (c *checker) optText(path string, value *string, maxBytes int) {
	if c.done() || value == nil {
		return
	}
	c.text(path, *value, maxBytes)
}

// oneOf 校验封闭枚举。
func (c *checker) oneOf(path, value string, allowed ...string) {
	if c.done() {
		return
	}
	for _, candidate := range allowed {
		if candidate == value {
			return
		}
	}
	c.fail(path)
}

// uuid 校验 lowercase UUID v4。
func (c *checker) uuid(path, value string) {
	if c.done() {
		return
	}
	if !ValidSessionID(value) {
		c.fail(path)
	}
}

// recordName 校验 Record name 语法（单段路径 identity，UUID v4 形状被排除）。
func (c *checker) recordName(path, value string) {
	if c.done() {
		return
	}
	if !ValidRecordName(value) {
		c.fail(path)
	}
}

// name 校验 session name 语法（UUID 形状被排除）。
func (c *checker) name(path, value string) {
	if c.done() {
		return
	}
	if !ValidSessionName(value) {
		c.fail(path)
	}
}

// digest 校验小写 SHA-256 hex。
func (c *checker) digest(path, value string) {
	if c.done() {
		return
	}
	if !ValidDigest(value) {
		c.fail(path)
	}
}

// safeID 校验内部标识语法。
func (c *checker) safeID(path, value string) {
	if c.done() {
		return
	}
	if !ValidSafeID(value) {
		c.fail(path)
	}
}

// protocol 校验 protocol/plugin 名语法。
func (c *checker) protocol(path, value string) {
	if c.done() {
		return
	}
	if !ValidProtocol(value) {
		c.fail(path)
	}
}

// absPath 校验有界绝对路径。
func (c *checker) absPath(path, value string) {
	if c.done() {
		return
	}
	if !ValidAbsolutePath(value) {
		c.fail(path)
	}
}

// timestamp 校验 canonical UTC 毫秒时间串。
func (c *checker) timestamp(path, value string) {
	if c.done() {
		return
	}
	if !ValidTimestamp(value) {
		c.fail(path)
	}
}

// processStartID 校验 versioned birth token。
func (c *checker) processStartID(path, value string) {
	if c.done() {
		return
	}
	if !ValidProcessStartID(value) {
		c.fail(path)
	}
}

// positive 校验正整数。
func (c *checker) positive(path string, value int) {
	if c.done() {
		return
	}
	if value <= 0 {
		c.fail(path)
	}
}

// intRange 校验闭区间整数。
func (c *checker) intRange(path string, value, minimum, maximum int) {
	if c.done() {
		return
	}
	if value < minimum || value > maximum {
		c.fail(path)
	}
}

// port 校验 TCP 端口范围。
func (c *checker) port(path string, value int) { c.intRange(path, value, 1, 65535) }

// requireList 校验集合长度上限；required 为 true 时 nil 切片也算违规（JSON 必须是 `[]` 而不是 null）。
//
// 用泛型函数而不是接收 any 的方法：`[]T(nil)` 装进 any 之后不再是 nil，用接口判空会漏掉“缺字段被解码
// 成 nil 切片”的情况。
func requireList[T any](c *checker, path string, list []T, maximum int, required bool) {
	if c.done() {
		return
	}
	if required && list == nil {
		c.fail(path)
		return
	}
	if len(list) > maximum {
		c.fail(path)
	}
}

// state 按 variant 分派校验。
func (c *checker) state(state State) {
	switch typed := state.(type) {
	case *CreatingState:
		c.meta(&typed.Meta)
		c.oneOf("$.status", string(typed.Lifecycle()), string(StatusCreating))
		c.creatingStage("$.stage", typed.Stage)
		c.creatingOperation("$.operation", typed.Operation)
		if !slices.Equal(typed.Profiles, profileInfos(typed.Operation.Profiles)) {
			c.fail("$.profiles")
		}
		c.creatingOperationIdentity("$.operation", typed.CreationOperationID, typed.Operation)
		c.candidatePair("$", typed.Stage, typed.Candidate)
		c.retiredCandidates("$.retiredCandidates", typed.RetiredCandidates)
		c.failureAudit("$.failureAudit", typed.FailureAudit)
	case *StartingState:
		c.meta(&typed.Meta)
		c.oneOf("$.status", string(typed.Lifecycle()), string(StatusStarting))
		c.storage("$.storage", typed.Storage)
		c.lastRun("$.lastRun", typed.LastRun)
		c.startOperation("$.operation", typed.Operation)
		c.candidate("$.candidate", &typed.Candidate)
		c.startupStageMatch("$.candidate.stage", typed.Operation.Stage, typed.Candidate.Stage)
		c.retiredCandidates("$.retiredCandidates", typed.RetiredCandidates)
		c.failureAudit("$.failureAudit", typed.FailureAudit)
	case *RunningState:
		c.meta(&typed.Meta)
		c.oneOf("$.status", string(typed.Lifecycle()), string(StatusRunning))
		c.storage("$.storage", typed.Storage)
		c.currentRun("$.currentRun", typed.CurrentRun)
		if !c.done() && typed.CurrentRun.Storage != typed.Storage {
			c.fail("$.currentRun.storage")
		}
		if typed.CreationCommit != nil {
			c.creationCommit("$.creationCommit", *typed.CreationCommit, typed.CreationOperationID)
		}
		c.activeRound("$.activeRound", typed.ActiveRound)
		c.failureAudit("$.failureAudit", typed.FailureAudit)
	case *StoppingState:
		c.meta(&typed.Meta)
		c.oneOf("$.status", string(typed.Lifecycle()), string(StatusStopping))
		c.storage("$.storage", typed.Storage)
		c.stopOperation("$.operation", typed.Operation)
		if !c.done() && typed.Operation.TargetRun.Storage != typed.Storage {
			c.fail("$.operation.targetRun.storage")
		}
		c.residuals("$.residuals", typed.Residuals)
		c.failureAudit("$.failureAudit", typed.FailureAudit)
	case *StoppedState:
		c.meta(&typed.Meta)
		c.oneOf("$.status", string(typed.Lifecycle()), string(StatusStopped))
		c.storage("$.storage", typed.Storage)
		c.lastRun("$.lastRun", typed.LastRun)
		c.stoppedResources("$.resources", typed.Resources)
		if !c.done() && typed.LastRun.Storage != typed.Storage.LogicalStorage {
			c.fail("$.lastRun.storage")
		}
		// stopped 不保留任何 open Round 指针：Round 必须先收敛到终态并清指针，才能发布 stopped。
		if typed.ActiveRound != nil {
			c.fail("$.activeRound")
		}
		c.failureAudit("$.failureAudit", typed.FailureAudit)
	case *KillingState:
		c.meta(&typed.Meta)
		c.oneOf("$.status", string(typed.Lifecycle()), string(StatusKilling))
		c.killOperation("$.operation", typed.Operation)
		c.residuals("$.residuals", typed.Residuals)
		c.failureAudit("$.failureAudit", typed.FailureAudit)
	case *RecoveringNewState:
		c.meta(&typed.Meta)
		c.oneOf("$.status", string(typed.Lifecycle()), string(StatusNeedsRecovery))
		c.oneOf("$.origin", string(typed.Origin), string(RecoveryOriginNew))
		c.creatingOperation("$.operation", typed.Operation)
		if !slices.Equal(typed.Profiles, profileInfos(typed.Operation.Profiles)) {
			c.fail("$.profiles")
		}
		c.creatingOperationIdentity("$.operation", typed.CreationOperationID, typed.Operation)
		c.creatingStage("$.stage", typed.Stage)
		c.candidatePair("$", typed.Stage, typed.Candidate)
		c.retiredCandidates("$.retiredCandidates", typed.RetiredCandidates)
		c.priorError("$.priorError", typed.PriorError)
		c.residuals("$.residuals", typed.Residuals)
		c.failureAudit("$.failureAudit", typed.FailureAudit)
	case *RecoveringStartState:
		c.meta(&typed.Meta)
		c.oneOf("$.status", string(typed.Lifecycle()), string(StatusNeedsRecovery))
		c.oneOf("$.origin", string(typed.Origin), string(RecoveryOriginStart))
		c.storage("$.storage", typed.Storage)
		c.lastRun("$.lastRun", typed.LastRun)
		c.startOperation("$.operation", typed.Operation)
		c.candidate("$.candidate", &typed.Candidate)
		c.startupStageMatch("$.candidate.stage", typed.Operation.Stage, typed.Candidate.Stage)
		c.retiredCandidates("$.retiredCandidates", typed.RetiredCandidates)
		c.priorError("$.priorError", typed.PriorError)
		c.residuals("$.residuals", typed.Residuals)
		c.failureAudit("$.failureAudit", typed.FailureAudit)
	case *RecoveringStopState:
		c.meta(&typed.Meta)
		c.oneOf("$.status", string(typed.Lifecycle()), string(StatusNeedsRecovery))
		c.oneOf("$.origin", string(typed.Origin), string(RecoveryOriginStop))
		c.storage("$.storage", typed.Storage)
		c.stopOperation("$.operation", typed.Operation)
		if !c.done() && typed.Operation.TargetRun.Storage != typed.Storage {
			c.fail("$.operation.targetRun.storage")
		}
		c.priorError("$.priorError", typed.PriorError)
		c.residuals("$.residuals", typed.Residuals)
		c.failureAudit("$.failureAudit", typed.FailureAudit)
	default:
		c.fail("$.status")
	}
}

// meta 校验共享身份字段。
func (c *checker) meta(m *Meta) {
	if c.done() {
		return
	}
	if m.SchemaVersion != StateSchemaVersion {
		c.fail("$.schemaVersion")
		return
	}
	c.positive("$.revision", m.Revision)
	c.uuid("$.id", m.ID)
	c.name("$.name", m.Name)
	c.oneOf("$.kind", m.Kind, KindManaged)
	c.uuid("$.creationOperationId", m.CreationOperationID)
	c.launchIntent("$.launchIntent", m.LaunchIntent)
	c.profiles("$.profiles", m.Profiles)
	c.attachments("$.attachments", m.Attachments)
	c.timestamp("$.createdAt", m.CreatedAt)
	c.timestamp("$.updatedAt", m.UpdatedAt)
	if c.done() {
		return
	}
	// canonical 时间串可以直接按字典序比较，updatedAt 不允许回退到 createdAt 之前。
	if m.UpdatedAt < m.CreatedAt {
		c.fail("$.updatedAt")
	}
}

// launchIntent 校验冻结的启动意图。
func (c *checker) launchIntent(path string, v LaunchIntent) {
	if c.done() {
		return
	}
	c.intRange(path+".requestCache.size", v.RequestCache.Size, MinRequestCacheSize, MaxRequestCacheSize)
	c.oneOf(path+".requestCache.source", string(v.RequestCache.Source), string(SourceDefault), string(SourceCLI))
	c.oneOf(path+".plugins.mode", string(v.Plugins.Mode),
		string(PluginModeDefault), string(PluginModeAllowlist), string(PluginModeDisabled))
	if c.done() {
		return
	}
	requireList(c, path+".plugins.requested", v.Plugins.Requested, MaxRequestedPlugins, v.Plugins.Mode == PluginModeAllowlist)
	if c.done() {
		return
	}
	if v.Plugins.Mode != PluginModeAllowlist && len(v.Plugins.Requested) != 0 {
		c.fail(path + ".plugins.requested")
		return
	}
	for index, requested := range v.Plugins.Requested {
		itemPath := indexedPath(path+".plugins.requested", index)
		c.protocol(itemPath+".protocol", requested.Protocol)
		c.optText(itemPath+".packageName", requested.PackageName, MaxStringBytes)
	}
}

// attachments 校验 workspace 反向索引集合。
func (c *checker) attachments(path string, list []Attachment) {
	requireList(c, path, list, MaxRecoveryAttachments, true)
	if c.done() {
		return
	}
	bindingIDs := make(map[string]struct{}, len(list))
	workspaceHashes := make(map[string]struct{}, len(list))
	for index, attachment := range list {
		itemPath := indexedPath(path, index)
		c.uuid(itemPath+".bindingId", attachment.BindingID)
		c.absPath(itemPath+".workspacePath", attachment.WorkspacePath)
		c.digest(itemPath+".workspaceHash", attachment.WorkspaceHash)
		c.timestamp(itemPath+".attachedAt", attachment.AttachedAt)
		if _, duplicate := bindingIDs[attachment.BindingID]; duplicate {
			c.fail(itemPath + ".bindingId")
			return
		}
		if _, duplicate := workspaceHashes[attachment.WorkspaceHash]; duplicate {
			c.fail(itemPath + ".workspaceHash")
			return
		}
		bindingIDs[attachment.BindingID] = struct{}{}
		workspaceHashes[attachment.WorkspaceHash] = struct{}{}
	}
}

// storage 校验 ManagedStorage。
func (c *checker) storage(path string, v ManagedStorage) {
	c.text(path+".logicalStorage", v.LogicalStorage, MaxStringBytes)
	c.absPath(path+".storageDir", v.StorageDir)
	c.absPath(path+".whistleDataBase", v.WhistleDataBase)
	c.absPath(path+".whistleDataRoot", v.WhistleDataRoot)
	c.absPath(path+".customDirsRoot", v.CustomDirsRoot)
}

// installation 校验冻结的安装证据。
func (c *checker) installation(path string, v Installation) {
	c.text(path+".version", v.Version, MaxStringBytes)
	c.text(path+".startingVersion", v.StartingVersion, MaxStringBytes)
	c.absPath(path+".packageRoot", v.PackageRoot)
	c.absPath(path+".cliEntry", v.CliEntry)
	c.absPath(path+".mainEntry", v.MainEntry)
	c.absPath(path+".nodeExecutable", v.NodeExecutable)
	c.absPath(path+".whistleDataBase", v.WhistleDataBase)
	c.absPath(path+".whistleDataRoot", v.WhistleDataRoot)
	c.absPath(path+".customDirsRoot", v.CustomDirsRoot)
}

// childEnvironment 校验子进程环境策略。
func (c *checker) childEnvironment(path string, v ChildEnvironment) {
	c.intRange(path+".version", v.Version, 1, 1)
	c.absPath(path+".nodeExecutable", v.NodeExecutable)
	c.absPath(path+".whistleCliEntry", v.WhistleCliEntry)
	c.absPath(path+".startingDataDirEnv", v.StartingDataDirEnv)
	c.absPath(path+".startingExecPath", v.StartingExecPath)
	c.absPath(path+".whistleDataBase", v.WhistleDataBase)
	c.stringSet(path+".clearedKeys", v.ClearedKeys)
	c.stringSet(path+".clearedPrefixes", v.ClearedPrefixes)
}

// stringSet 校验去重的有界字符串集合。
func (c *checker) stringSet(path string, list []string) {
	requireList(c, path, list, MaxEnvPolicyEntries, true)
	if c.done() {
		return
	}
	seen := make(map[string]struct{}, len(list))
	for index, value := range list {
		itemPath := indexedPath(path, index)
		c.text(itemPath, value, MaxPathBytes)
		if _, duplicate := seen[value]; duplicate {
			c.fail(itemPath)
			return
		}
		seen[value] = struct{}{}
	}
}

// startingMetadata 校验 Starting metadata 摘要。
func (c *checker) startingMetadata(path string, v StartingMetadata) {
	c.absPath(path+".main", v.Main)
	c.text(path+".storage", v.Storage, MaxStringBytes)
	if v.PID != nil {
		c.positive(path+".pid", *v.PID)
	}
	if v.BootstrapPID != nil {
		c.positive(path+".bootstrapPid", *v.BootstrapPID)
	}
}

// proxy 校验 listener 地址快照。
func (c *checker) proxy(path string, v ProxyAddress) {
	c.oneOf(path+".bindHost", v.BindHost, BindHost)
	c.port(path+".port", v.Port)
	c.text(path+".controlUrl", v.ControlURL, MaxStringBytes)
	c.stringSetLimited(path+".lanUrls", v.LanURLs, MaxLanURLs)
	c.timestamp(path+".observedAt", v.ObservedAt)
}

// stringSetLimited 校验去重字符串集合，上限由调用方指定。
func (c *checker) stringSetLimited(path string, list []string, maximum int) {
	requireList(c, path, list, maximum, true)
	if c.done() {
		return
	}
	seen := make(map[string]struct{}, len(list))
	for index, value := range list {
		itemPath := indexedPath(path, index)
		c.text(itemPath, value, MaxPathBytes)
		if _, duplicate := seen[value]; duplicate {
			c.fail(itemPath)
			return
		}
		seen[value] = struct{}{}
	}
}

// preflight 校验已验证的 preflight 证据。
func (c *checker) preflight(path string, v VerifiedPreflight) {
	c.text(path+".version", v.Version, MaxStringBytes)
	c.positive(path+".apiPid", v.APIPID)
	c.processStartID(path+".processStartId", v.ProcessStartID)
	c.startingMetadata(path+".metadata", v.Metadata)
	requireList(c, path+".discovered", v.Discovered, MaxPluginInventory, true)
	if c.done() {
		return
	}
	for index, plugin := range v.Discovered {
		itemPath := indexedPath(path+".discovered", index)
		c.protocol(itemPath+".name", plugin.Name)
		c.text(itemPath+".moduleName", plugin.ModuleName, MaxStringBytes)
		c.text(itemPath+".version", plugin.Version, MaxStringBytes)
		c.absPath(itemPath+".path", plugin.Path)
	}
	if v.DisabledPlugins == nil {
		c.fail(path + ".disabledPlugins")
		return
	}
	if len(v.DisabledPlugins) > MaxDisabledPlugins {
		c.fail(path + ".disabledPlugins")
		return
	}
	for name := range v.DisabledPlugins {
		if !ValidProtocol(name) {
			c.fail(path + ".disabledPlugins")
			return
		}
	}
	c.timestamp(path+".observedAt", v.ObservedAt)
}

// repair 校验启动期能力修复 checkpoint。
func (c *checker) repair(path string, v ControlRepair) {
	c.oneOf(path+".key.kind", string(v.Key.Kind),
		string(RepairHTTPSCapture), string(RepairMultipleChoice), string(RepairRulesEnabled),
		string(RepairGlobalPluginsEnabled), string(RepairPluginEnabled))
	if v.Key.Kind == RepairPluginEnabled {
		c.protocol(path+".key.protocol", v.Key.Protocol)
	} else if v.Key.Protocol != "" {
		c.fail(path + ".key.protocol")
	}
	c.oneOf(path+".expected.kind", v.Expected.Kind, "boolean")
	if !v.Expected.Value {
		c.fail(path + ".expected.value")
	}
	c.uuid(path+".operationId", v.OperationID)
	c.oneOf(path+".stage", string(v.Stage), string(RepairStarted), string(RepairVerified))
}

// candidatePlan 校验 candidate 的 ownership 与路径计划。
func (c *checker) candidatePlan(path string, v CandidatePlan) {
	c.safeID(path+".candidateId", v.CandidateID)
	c.intRange(path+".index", v.Index, 0, MaxCandidateCount-1)
	c.port(path+".port", v.Port)
	c.text(path+".storage", v.Storage, MaxStringBytes)
	c.oneOf(path+".identityKey", v.IdentityKey, IdentityKey)
	c.text(path+".identityNonce", v.IdentityNonce, MaxNonceBytes)
	c.absPath(path+".configPath", v.ConfigPath)
	c.absPath(path+".expectedMain", v.ExpectedMain)
	c.absPath(path+".metadataFile", v.MetadataFile)
	c.absPath(path+".errorFile", v.ErrorFile)
	c.absPath(path+".storageDir", v.StorageDir)
	c.installation(path+".installation", v.Installation)
	c.childEnvironment(path+".childEnvironment", v.ChildEnvironment)
}

// candidate 校验 candidate 证据，包括 stage 与字段集合的对应关系。
func (c *checker) candidate(path string, v *CandidateAttempt) {
	if c.done() {
		return
	}
	if v == nil {
		c.fail(path)
		return
	}
	c.oneOf(path+".stage", string(v.Stage),
		string(CandidateStagePlanned), string(CandidateStageSpawnStarted),
		string(CandidateStageSpawnObserved), string(CandidateStagePreflight))
	c.candidatePlan(path+".plan", v.Plan)
	c.timestamp(path+".preparedAt", v.PreparedAt)

	// 每个 stage 只允许自己该有的证据；多余字段说明写入方混用了两个阶段。
	expectSpawned := v.Stage != CandidateStagePlanned
	expectObserved := v.Stage == CandidateStageSpawnObserved
	expectPreflight := v.Stage == CandidateStagePreflight
	if expectSpawned != (v.SpawnedAt != nil) {
		c.fail(path + ".spawnedAt")
	}
	if expectSpawned && v.SpawnedAt != nil {
		c.timestamp(path+".spawnedAt", *v.SpawnedAt)
	}
	if expectObserved != (v.Metadata != nil) || expectObserved != (v.APIPID != nil) || expectObserved != (v.ProcessStartID != nil) {
		c.fail(path + ".metadata")
	}
	if v.Metadata != nil {
		c.startingMetadata(path+".metadata", *v.Metadata)
	}
	if v.APIPID != nil {
		c.positive(path+".apiPid", *v.APIPID)
	}
	if v.ProcessStartID != nil {
		c.processStartID(path+".processStartId", *v.ProcessStartID)
	}
	if expectPreflight != (v.Preflight != nil) {
		c.fail(path + ".preflight")
	}
	if v.Preflight != nil {
		c.preflight(path+".preflight", *v.Preflight)
	}
	if v.Repair != nil {
		c.repair(path+".repair", *v.Repair)
	}
	c.cleanupSteps(path+".cleanup", v.Cleanup)
}

// cleanupSteps 校验回滚 cleanup 证据的顺序与去重。
//
// 顺序由 CandidateCleanupSteps 固定：只允许按该顺序追加，不能重排或跳级写入依赖后置步骤。
func (c *checker) cleanupSteps(path string, steps []CandidateCleanupStep) {
	if c.done() || steps == nil {
		return
	}
	if len(steps) == 0 || len(steps) > len(CandidateCleanupSteps) {
		c.fail(path)
		return
	}
	last := -1
	for index, step := range steps {
		rank := cleanupStepRank(step)
		if rank < 0 || rank <= last {
			c.fail(indexedPath(path, index))
			return
		}
		last = rank
	}
}

// cleanupStepRank 返回步骤在固定顺序里的位置；未知步骤返回 -1。
func cleanupStepRank(step CandidateCleanupStep) int {
	for index, candidate := range CandidateCleanupSteps {
		if candidate == step {
			return index
		}
	}
	return -1
}

// candidatePair 校验 creating 系 variant 的 stage 与 candidate 配对关系。
func (c *checker) candidatePair(path string, stage CreationStage, candidate *CandidateAttempt) {
	if c.done() {
		return
	}
	if stage == StageReserved {
		if candidate != nil {
			c.fail(path + ".candidate")
		}
		return
	}
	if candidate == nil {
		c.fail(path + ".candidate")
		return
	}
	c.candidate(path+".candidate", candidate)
	// publishing-running 是“即将发布 running”，此时 candidate 必须是已验证的 preflight。
	expected := CandidateStage(stage)
	if stage == StagePublishingRunning {
		expected = CandidateStagePreflight
	}
	if candidate.Stage != expected {
		c.fail(path + ".candidate.stage")
	}
}

// creatingStage 校验创建阶段枚举。
func (c *checker) creatingStage(path string, stage CreationStage) {
	c.oneOf(path, string(stage), string(StageReserved), string(StageCandidatePlanned), string(StageSpawnStarted),
		string(StageSpawnObserved), string(StagePreflight), string(StagePublishingRunning))
}

// startupStageMatch 校验 start operation 阶段与 candidate 阶段一致。
func (c *checker) startupStageMatch(path string, operationStage CreationStage, candidateStage CandidateStage) {
	if c.done() {
		return
	}
	expected := CandidateStage(operationStage)
	if operationStage == StagePublishingRunning {
		expected = CandidateStagePreflight
	}
	if candidateStage != expected {
		c.fail(path)
	}
}

// creatingOperation 校验 `session.new` 的 operation 证据。
func (c *checker) creatingOperation(path string, v CreatingOperation) {
	c.profileSelection(path+".profiles", v.Profiles)
	if v.ProfileSnapshot != nil {
		c.digest(path+".profileSnapshot.digest", v.ProfileSnapshot.Digest)
		if v.Profiles == nil {
			c.fail(path + ".profileSnapshot")
		}
	}
	c.oneOf(path+".kind", v.Kind, "new")
	c.uuid(path+".operationId", v.OperationID)
	c.uuid(path+".incarnationId", v.IncarnationID)
	c.digest(path+".normalizedOptionsDigest", v.NormalizedOptionsDigest)
	if v.RequestedPort != nil {
		c.port(path+".requestedPort", *v.RequestedPort)
	}
	c.autoAttachPlan(path+".autoAttachPlan", v.AutoAttachPlan)
}

// creatingOperationIdentity 校验创建 operation 与 state 共享的创建身份一致。
//
// 三处 operationId 必须相同：state.creationOperationId、operation.operationId 与
// operation.autoAttachPlan.operationId。不一致会让 name reservation、state 与 workspace 计划指向
// 不同的一次创建尝试，crash 重试时无法判断输入是否同一份。
func (c *checker) creatingOperationIdentity(path, creationOperationID string, v CreatingOperation) {
	if c.done() {
		return
	}
	if v.OperationID != creationOperationID || v.AutoAttachPlan.OperationID != creationOperationID {
		c.fail(path + ".operationId")
	}
}

// autoAttachPlan 校验冻结的 workspace 计划。
func (c *checker) autoAttachPlan(path string, v AutoAttachPlan) {
	c.uuid(path+".operationId", v.OperationID)
	c.uuid(path+".bindingId", v.BindingID)
	c.absPath(path+".cwd", v.Cwd)
	c.absPath(path+".bindingRoot", v.BindingRoot)
	c.digest(path+".workspaceHash", v.WorkspaceHash)
	if v.ExpectedBindingDigest != nil {
		c.digest(path+".expectedBindingDigest", *v.ExpectedBindingDigest)
	}
	if c.done() {
		return
	}
	// 计划必须自洽：路径已 clean，且 cwd 位于 bindingRoot 之内，否则 attachment 阶段会写出绑定不到的目录。
	if filepath.Clean(v.Cwd) != v.Cwd || filepath.Clean(v.BindingRoot) != v.BindingRoot {
		c.fail(path)
		return
	}
	relative, err := filepath.Rel(v.BindingRoot, v.Cwd)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		c.fail(path + ".bindingRoot")
	}
}

// startOperation 校验 `session.start` 的 operation 证据。
func (c *checker) startOperation(path string, v StartOperation) {
	c.oneOf(path+".kind", v.Kind, "start")
	c.uuid(path+".operationId", v.OperationID)
	c.uuid(path+".incarnationId", v.IncarnationID)
	c.oneOf(path+".stage", string(v.Stage),
		string(StageCandidatePlanned), string(StageSpawnStarted), string(StageSpawnObserved),
		string(StagePreflight), string(StagePublishingRunning))
}

// stopOperation 校验 `session.stop` 的 operation 证据与检查点序列。
func (c *checker) stopOperation(path string, v StopOperation) {
	c.oneOf(path+".kind", v.Kind, "stop")
	c.uuid(path+".operationId", v.OperationID)
	c.oneOf(path+".stage", string(v.Stage), stoppingStageStrings()...)
	c.currentRun(path+".targetRun", v.TargetRun)
	requireList(c, path+".checkpoints", v.Checkpoints, len(StoppingStages()), true)
	if c.done() {
		return
	}
	if len(v.Checkpoints) == 0 {
		c.fail(path + ".checkpoints")
		return
	}
	first := v.Checkpoints[0]
	if first != StopProofVerified {
		// 没有本机所有权证明就不允许记录任何后续动作。
		c.fail(indexedPath(path+".checkpoints", 0))
		return
	}
	seen := make(map[StoppingStage]struct{}, len(v.Checkpoints))
	for index, checkpoint := range v.Checkpoints {
		itemPath := indexedPath(path+".checkpoints", index)
		if !ValidStoppingStage(checkpoint) {
			c.fail(itemPath)
			return
		}
		if _, duplicate := seen[checkpoint]; duplicate {
			c.fail(itemPath)
			return
		}
		seen[checkpoint] = struct{}{}
	}
	if v.Checkpoints[len(v.Checkpoints)-1] != v.Stage {
		c.fail(path + ".stage")
	}
}

// StoppingStages 返回 stop 检查点的封闭有序集合。
func StoppingStages() []StoppingStage {
	return []StoppingStage{
		StopProofVerified,
		StopSidecarsStopped,
		StopProcessStopInvoked,
		StopProcessGone,
		StopIdentityGone,
		StopArtifactsCleaned,
		StopPublishingStopped,
	}
}

// stoppingStageStrings 返回检查点枚举的字符串形式。
func stoppingStageStrings() []string {
	stages := StoppingStages()
	out := make([]string, len(stages))
	for index, stage := range stages {
		out[index] = string(stage)
	}
	return out
}

// ValidStoppingStage 判断检查点是否属于封闭集合。
func ValidStoppingStage(stage StoppingStage) bool {
	for _, candidate := range StoppingStages() {
		if candidate == stage {
			return true
		}
	}
	return false
}

// currentRun 校验运行身份证据。
func (c *checker) currentRun(path string, v CurrentRun) {
	c.uuid(path+".incarnationId", v.IncarnationID)
	c.safeID(path+".attemptId", v.AttemptID)
	c.safeID(path+".candidateId", v.CandidateID)
	if v.RequestedPort != nil {
		c.port(path+".requestedPort", *v.RequestedPort)
	}
	c.storage(path+".storage", v.Storage)
	c.installation(path+".installation", v.Installation)
	c.childEnvironment(path+".childEnvironment", v.ChildEnvironment)
	c.absPath(path+".expectedMain", v.ExpectedMain)
	c.absPath(path+".metadataFile", v.MetadataFile)
	c.absPath(path+".errorFile", v.ErrorFile)
	c.oneOf(path+".identityKey", v.IdentityKey, IdentityKey)
	c.text(path+".identityNonce", v.IdentityNonce, MaxNonceBytes)
	c.startingMetadata(path+".metadata", v.Metadata)
	c.positive(path+".apiPid", v.APIPID)
	c.processStartID(path+".processStartId", v.ProcessStartID)
	c.text(path+".whistleVersion", v.WhistleVersion, MaxStringBytes)
	c.proxy(path+".proxy", v.Proxy)
	c.timestamp(path+".startedAt", v.StartedAt)
}

// lastRun 校验上次运行摘要。
func (c *checker) lastRun(path string, v LastRun) {
	c.uuid(path+".incarnationId", v.IncarnationID)
	c.text(path+".storage", v.Storage, MaxStringBytes)
	c.text(path+".whistleVersion", v.WhistleVersion, MaxStringBytes)
	c.oneOf(path+".bindHost", v.BindHost, BindHost)
	c.port(path+".port", v.Port)
	c.stringSetLimited(path+".lanUrls", v.LanURLs, MaxLanURLs)
	c.timestamp(path+".startedAt", v.StartedAt)
	c.timestamp(path+".stoppedAt", v.StoppedAt)
	if c.done() {
		return
	}
	if v.StoppedAt < v.StartedAt {
		c.fail(path + ".stoppedAt")
	}
}

// stoppedResources 校验 stopped 状态的路径模板。
func (c *checker) stoppedResources(path string, v StoppedResources) {
	c.safeID(path+".attemptId", v.AttemptID)
	c.safeID(path+".candidateId", v.CandidateID)
	c.installation(path+".installation", v.Installation)
	c.childEnvironment(path+".childEnvironment", v.ChildEnvironment)
	c.absPath(path+".expectedMain", v.ExpectedMain)
	c.absPath(path+".metadataFile", v.MetadataFile)
	c.absPath(path+".errorFile", v.ErrorFile)
}

// creationCommit 校验 `session.new` 收尾证据。
func (c *checker) creationCommit(path string, v CreationCommit, creationOperationID string) {
	c.uuid(path+".operationId", v.OperationID)
	c.oneOf(path+".phase", v.Phase, "auto-attach-pending", "attachment-verified-name-pending")
	c.autoAttachPlan(path+".autoAttachPlan", v.AutoAttachPlan)
	if c.done() {
		return
	}
	if v.OperationID != creationOperationID || v.AutoAttachPlan.OperationID != v.OperationID {
		c.fail(path + ".operationId")
	}
}

// killOperation 校验 killing operation 证据。
func (c *checker) killOperation(path string, v KillOperation) {
	c.oneOf(path+".kind", v.Kind, "kill")
	c.uuid(path+".operationId", v.OperationID)
	c.uuid(path+".receiptId", v.ReceiptID)
	c.oneOf(path+".stage", string(v.Stage), string(KillCommitted), string(KillCleaning), string(KillResourcesDeleted))
	c.killTarget(path+".target", v.Target)
	// kill commit 只能冻结 nil（Round 已按 normal terminal 收敛）或 aborting fence；其他 phase 说明
	// 写入方绕过了「先完成 completing、其余 phase 一并 fence 成 aborting」的 commit 规则。
	if v.ActiveRound != nil {
		c.activeRound(path+".activeRound", v.ActiveRound)
		if !c.done() && v.ActiveRound.Phase != RoundPhaseAborting {
			c.fail(path + ".activeRound.phase")
		}
	}
	c.killResources(path+".resources", v.Resources)
}

// killTarget 校验 kill 目标证据。
func (c *checker) killTarget(path string, v KillingTarget) {
	c.oneOf(path+".kind", string(v.Kind),
		string(KillTargetUnallocated), string(KillTargetCandidate), string(KillTargetAllocated))
	if c.done() {
		return
	}
	switch v.Kind {
	case KillTargetUnallocated:
		if v.Candidate != nil || v.Storage != nil || v.Run != nil || v.StoppedResources != nil {
			c.fail(path)
		}
	case KillTargetCandidate:
		if v.Candidate == nil || v.Storage != nil || v.Run != nil || v.StoppedResources != nil {
			c.fail(path)
			return
		}
		c.candidate(path+".candidate", v.Candidate)
	case KillTargetAllocated:
		if v.Storage == nil || v.Candidate != nil {
			c.fail(path)
			return
		}
		c.storage(path+".storage", *v.Storage)
		if (v.Run == nil) == (v.StoppedResources == nil) {
			c.fail(path)
			return
		}
		if v.Run != nil {
			c.currentRun(path+".run", *v.Run)
			if c.done() {
				return
			}
			if v.Run.Storage != *v.Storage {
				c.fail(path + ".run.storage")
			}
		}
		if v.StoppedResources != nil {
			c.stoppedResources(path+".stoppedResources", *v.StoppedResources)
		}
	}
}

// killResources 校验各资源类别状态。
//
// 用有序切片而不是 map 迭代：同一份损坏文档必须总是得到同一个字段路径，否则错误不稳定。
func (c *checker) killResources(path string, v KillResources) {
	entries := []struct {
		name   string
		status KillResourceStatus
	}{
		{"process", v.Process},
		{"sidecars", v.Sidecars},
		{"storage", v.Storage},
		{"runtime", v.Runtime},
		{"operations", v.Operations},
		{"config", v.Config},
		{"state", v.State},
		{"workspaceBindings", v.WorkspaceBindings},
	}
	for _, entry := range entries {
		c.oneOf(path+"."+entry.name, string(entry.status),
			string(KillResourcePending), string(KillResourceVerifiedAbsent), string(KillResourceDeleted))
	}
}

// priorError 校验保留的稳定错误。
func (c *checker) priorError(path string, v PriorError) {
	c.oneOf(path+".category", v.Category, "usage", "operational", "internal", "output")
	c.text(path+".code", v.Code, MaxStringBytes)
	c.text(path+".message", v.Message, MaxMessageBytes)
	if v.Details == nil {
		c.fail(path + ".details")
	}
}

// residuals 校验有界残留集合。
func (c *checker) residuals(path string, list []Residual) {
	requireList(c, path, list, MaxResiduals, true)
	if c.done() {
		return
	}
	for index, residual := range list {
		itemPath := indexedPath(path, index)
		c.oneOf(itemPath+".kind", string(residual.Kind),
			string(ResidualProcess), string(ResidualSidecar), string(ResidualConfig),
			string(ResidualStartingError), string(ResidualStartingMetadata),
			string(ResidualWhistleStorage), string(ResidualState), string(ResidualWorkspaceBinding))
		c.text(itemPath+".reasonCode", residual.ReasonCode, MaxStringBytes)
		c.optText(itemPath+".path", residual.Path, MaxPathBytes)
		if residual.Path != nil && !ValidAbsolutePath(*residual.Path) {
			c.fail(itemPath + ".path")
		}
		if residual.PID != nil {
			c.positive(itemPath+".pid", *residual.PID)
		}
	}
}

// retiredCandidates 校验被退休候选摘要集合。
func (c *checker) retiredCandidates(path string, list []RetiredCandidate) {
	requireList(c, path, list, MaxRetiredCandidates, true)
	if c.done() {
		return
	}
	for index, retired := range list {
		itemPath := indexedPath(path, index)
		c.safeID(itemPath+".candidateId", retired.CandidateID)
		c.intRange(itemPath+".index", retired.Index, 0, MaxCandidateCount-1)
		c.port(itemPath+".port", retired.Port)
		c.text(itemPath+".storage", retired.Storage, MaxStringBytes)
		c.text(itemPath+".reasonCode", retired.ReasonCode, MaxStringBytes)
		c.timestamp(itemPath+".retiredAt", retired.RetiredAt)
	}
}

// failureAudit 校验失败审计的条数与序列化字节上限。
func (c *checker) failureAudit(path string, list []FailureAuditEntry) {
	requireList(c, path, list, MaxFailureAuditEntries, true)
	if c.done() {
		return
	}
	for index, entry := range list {
		itemPath := indexedPath(path, index)
		c.text(itemPath+".code", entry.Code, MaxStringBytes)
		c.text(itemPath+".stage", entry.Stage, MaxStringBytes)
		c.timestamp(itemPath+".occurredAt", entry.OccurredAt)
	}
	if c.done() {
		return
	}
	// 条数上限之外还要限序列化大小：32 条超长字符串也可能撑爆 state。
	if encoded, err := json.Marshal(list); err != nil || len(encoded) > MaxFailureAuditBytes {
		c.fail(path)
	}
}

// activeRound 校验 Round 指针的 phase 判别形状。
//
// 公共字段是 Round 身份；附加字段必须与该 phase 恰好一一对应。多一个或少一个都代表写入方混用了两个
// phase，按 schema 损坏处理而不是挑一个解释继续。
func (c *checker) activeRound(path string, round *ActiveRound) {
	if c.done() || round == nil {
		return
	}
	c.uuid(path+".roundId", round.RoundID)
	c.recordName(path+".recordName", round.RecordName)
	c.intRange(path+".generation", round.Generation, 1, MaxRoundGeneration)
	c.oneOf(path+".phase", string(round.Phase),
		string(RoundPhaseRegistering), string(RoundPhaseActive),
		string(RoundPhaseCompleting), string(RoundPhaseAborting))
	if c.done() {
		return
	}
	expectStart := round.Phase == RoundPhaseRegistering
	if expectStart != (round.StartOperationID != nil) {
		c.fail(path + ".startOperationId")
		return
	}
	if round.StartOperationID != nil {
		c.uuid(path+".startOperationId", *round.StartOperationID)
	}
	expectCheckpoint := round.Phase == RoundPhaseCompleting
	if expectCheckpoint != (round.CompletionCheckpoint != nil) {
		c.fail(path + ".completionCheckpoint")
		return
	}
	if round.CompletionCheckpoint != nil {
		c.text(path+".completionCheckpoint", *round.CompletionCheckpoint, MaxStringBytes)
	}
	expectOwner := round.Phase == RoundPhaseAborting
	if expectOwner != (round.AbortOwner != nil) {
		c.fail(path + ".abortOwner")
		return
	}
	if round.AbortOwner != nil {
		c.uuid(path+".abortOwner", *round.AbortOwner)
	}
}

// indexedPath 生成 `path[index]` 形式的字段路径。
func indexedPath(path string, index int) string {
	return path + "[" + strconv.Itoa(index) + "]"
}
