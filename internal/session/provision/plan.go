package provision

import (
	"reflect"
	"strings"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
)

// BuildPlan 生成一个新 candidate 的完整启动计划。
//
// 每次 candidate 都使用新的 storage suffix、identity nonce 与 config 路径；request cache 与
// plugin 策略来自冻结的 launch intent，不重新读取命令行或环境默认值。installation 由调用方在
// 命令开始时解析一次并冻结，不能让每个 candidate 各自重新解析（同一命令内的候选必须使用同一份
// 已校验安装）。
func (d Deps) BuildPlan(
	sessionID string,
	intent session.LaunchIntent,
	installation install.Installation,
	index, port int,
) (plan.Plan, error) {
	suffix, err := d.NewStorageSuffix()
	if err != nil {
		return plan.Plan{}, operationalInternal("Storage suffix could not be generated")
	}
	candidateID, err := d.NewCandidateID()
	if err != nil {
		return plan.Plan{}, operationalInternal("Candidate ID could not be generated")
	}
	nonce, err := d.NewIdentityNonce()
	if err != nil {
		return plan.Plan{}, operationalInternal("Identity nonce could not be generated")
	}
	sentinel, err := d.sentinelFor(intent)
	if err != nil {
		return plan.Plan{}, err
	}
	built, err := plan.Build(plan.Options{
		Paths:                  d.Paths,
		Installation:           installation,
		SessionID:              sessionID,
		StorageSuffix:          suffix,
		CandidateID:            candidateID,
		Port:                   port,
		RequestCacheSize:       intent.RequestCache.Size,
		IdentityNonce:          nonce,
		Plugins:                PluginInput(intent.Plugins),
		DisabledPluginSentinel: sentinel,
		SourceEnv:              d.Environment(),
	})
	if err != nil {
		// 计划不成立说明冻结输入或调用方环境自相矛盾；不猜一个可用计划继续。
		// 派生文件名超长是环境事实，保留它自己的错误码与 details。
		return plan.Plan{}, planBuildFailure(err, OperationalError(session.CodeStateIOFailed,
			"Whistle startup plan is invalid",
			protocol.Object{"operation": "candidate-plan", "reasonCode": "CANDIDATE_PLAN_INVALID", "candidateIndex": index}))
	}
	return built, nil
}

// RebuildPlan 从持久化的 candidate 计划重建启动计划，并逐字段校验路径未被篡改。
//
// 清理与恢复必须使用由 state 自身身份重新推导的路径，而不是直接相信磁盘里的路径字符串；派生结果
// 与持久化证据不一致说明 state 不可信，按 schema 无效 fail closed。
func (d Deps) RebuildPlan(sessionID string, intent session.LaunchIntent, recorded session.CandidatePlan) (plan.Plan, error) {
	suffix, err := storageSuffixOf(sessionID, recorded.Storage)
	if err != nil {
		return plan.Plan{}, StateSchemaInvalidError("$.candidate.plan.storage", "storage-does-not-match-identity")
	}
	sentinel, err := d.sentinelFor(intent)
	if err != nil {
		return plan.Plan{}, err
	}
	built, err := plan.Build(plan.Options{
		Paths:                  d.Paths,
		Installation:           InstallFromSession(recorded.Installation),
		SessionID:              sessionID,
		StorageSuffix:          suffix,
		CandidateID:            recorded.CandidateID,
		Port:                   recorded.Port,
		RequestCacheSize:       intent.RequestCache.Size,
		IdentityNonce:          recorded.IdentityNonce,
		Plugins:                PluginInput(intent.Plugins),
		DisabledPluginSentinel: sentinel,
		SourceEnv:              d.Environment(),
	})
	if err != nil {
		return plan.Plan{}, StateSchemaInvalidError("$.candidate.plan", "plan-cannot-be-rebuilt")
	}
	if built.Port != recorded.Port ||
		built.Storage != recorded.Storage ||
		built.ConfigPath != recorded.ConfigPath ||
		built.ExpectedMain != recorded.ExpectedMain ||
		built.MetadataFile != recorded.MetadataFile ||
		built.ErrorFile != recorded.ErrorFile ||
		built.StorageDir != recorded.StorageDir ||
		built.IdentityNonce != recorded.IdentityNonce {
		return plan.Plan{}, StateSchemaInvalidError("$.candidate.plan", "plan-path-mismatch")
	}
	if InstallationFromInstall(built.Installation) != recorded.Installation {
		return plan.Plan{}, StateSchemaInvalidError("$.candidate.plan.installation", "installation-mismatch")
	}
	if !reflect.DeepEqual(ChildEnvironmentFromPlan(built), recorded.ChildEnvironment) {
		return plan.Plan{}, StateSchemaInvalidError("$.candidate.plan.childEnvironment", "environment-policy-mismatch")
	}
	return built, nil
}

// PlanFromRun 用已发布的运行身份重建“同一实例”的启动计划。
//
// stop 只能按由 state 身份重新推导出的路径与参数操作：直接把 currentRun 里的路径字符串当作清理
// 目标会让被篡改的 state 变成删除/信号授权。派生结果必须与持久化证据逐字段一致，否则 fail closed。
func (d Deps) PlanFromRun(sessionID string, intent session.LaunchIntent, run session.CurrentRun) (plan.Plan, error) {
	suffix, err := storageSuffixOf(sessionID, run.Storage.LogicalStorage)
	if err != nil {
		return plan.Plan{}, StateSchemaInvalidError("$.currentRun.storage.logicalStorage", "storage-does-not-match-identity")
	}
	sentinel, err := d.sentinelFor(intent)
	if err != nil {
		return plan.Plan{}, err
	}
	built, err := plan.Build(plan.Options{
		Paths:                  d.Paths,
		Installation:           InstallFromSession(run.Installation),
		SessionID:              sessionID,
		StorageSuffix:          suffix,
		CandidateID:            run.CandidateID,
		Port:                   run.Proxy.Port,
		RequestCacheSize:       intent.RequestCache.Size,
		IdentityNonce:          run.IdentityNonce,
		Plugins:                PluginInput(intent.Plugins),
		DisabledPluginSentinel: sentinel,
		SourceEnv:              d.Environment(),
	})
	if err != nil {
		return plan.Plan{}, StateSchemaInvalidError("$.currentRun", "plan-cannot-be-rebuilt")
	}
	if built.Storage != run.Storage.LogicalStorage ||
		built.StorageDir != run.Storage.StorageDir ||
		built.ExpectedMain != run.ExpectedMain ||
		built.MetadataFile != run.MetadataFile ||
		built.ErrorFile != run.ErrorFile ||
		built.IdentityNonce != run.IdentityNonce ||
		built.Port != run.Proxy.Port {
		return plan.Plan{}, StateSchemaInvalidError("$.currentRun", "plan-path-mismatch")
	}
	if InstallationFromInstall(built.Installation) != run.Installation {
		return plan.Plan{}, StateSchemaInvalidError("$.currentRun.installation", "installation-mismatch")
	}
	if !reflect.DeepEqual(ChildEnvironmentFromPlan(built), run.ChildEnvironment) {
		return plan.Plan{}, StateSchemaInvalidError("$.currentRun.childEnvironment", "environment-policy-mismatch")
	}
	return built, nil
}

// PlanForRestart 用 stopped 的冻结 storage 与当前安装构造重启计划。
//
// storage identity（logical storage、storage 目录与三个 data root）在同一 UUID 生命周期内不可变：
// 这里先验证当前安装解析出的 data root 与 state 冻结值一致，再派生计划；不一致说明换了一个
// Whistle data 根，必须失败而不是隐式把同一 logical storage 指向另一个物理目录。
func (d Deps) PlanForRestart(
	sessionID string,
	intent session.LaunchIntent,
	storageValue session.ManagedStorage,
	installation install.Installation,
	port int,
) (plan.Plan, error) {
	if installation.WhistleDataBase != storageValue.WhistleDataBase ||
		installation.WhistleDataRoot != storageValue.WhistleDataRoot ||
		installation.CustomDirsRoot != storageValue.CustomDirsRoot {
		return plan.Plan{}, OperationalError("WHISTLE_STORAGE_ROOT_UNAVAILABLE",
			"Current Whistle installation does not match the session's immutable storage roots",
			protocol.Object{"sessionId": sessionID})
	}
	suffix, err := storageSuffixOf(sessionID, storageValue.LogicalStorage)
	if err != nil {
		return plan.Plan{}, StateSchemaInvalidError("$.storage.logicalStorage", "storage-does-not-match-identity")
	}
	candidateID, err := d.NewCandidateID()
	if err != nil {
		return plan.Plan{}, operationalInternal("Candidate ID could not be generated")
	}
	nonce, err := d.NewIdentityNonce()
	if err != nil {
		return plan.Plan{}, operationalInternal("Identity nonce could not be generated")
	}
	sentinel, err := d.sentinelFor(intent)
	if err != nil {
		return plan.Plan{}, err
	}
	built, err := plan.Build(plan.Options{
		Paths:                  d.Paths,
		Installation:           installation,
		SessionID:              sessionID,
		StorageSuffix:          suffix,
		CandidateID:            candidateID,
		Port:                   port,
		RequestCacheSize:       intent.RequestCache.Size,
		IdentityNonce:          nonce,
		Plugins:                PluginInput(intent.Plugins),
		DisabledPluginSentinel: sentinel,
		SourceEnv:              d.Environment(),
	})
	if err != nil {
		return plan.Plan{}, planBuildFailure(err, OperationalError(session.CodeStateIOFailed,
			"Whistle startup plan is invalid",
			protocol.Object{"operation": "restart-plan", "reasonCode": "CANDIDATE_PLAN_INVALID"}))
	}
	if session.ManagedStorageFromPlan(CandidatePlanFrom(built, 0)) != storageValue {
		return plan.Plan{}, StateSchemaInvalidError("$.storage", "restart-plan-storage-mismatch")
	}
	return built, nil
}

// CheckRestartArtifactsAbsent 校验重启前只有本 Session 的 storage 目录可以存在。
//
// 与新建不同：storage 目录属于跨 stop/start 复用的不可变资源，必须保留；但 config、canonical
// metadata、legacy metadata 与 error file 都是 per-incarnation 的临时 artifact，若已存在说明
// 上一次 incarnation 的清理没有完成（或有别的实例在使用同一 storage），此时不能 spawn。
func (d Deps) CheckRestartArtifactsAbsent(p plan.Plan) error {
	if err := p.Validate(); err != nil {
		return OperationalError(session.CodeStateIOFailed,
			"Whistle startup plan is invalid",
			protocol.Object{"operation": "restart-artifacts", "reasonCode": "CANDIDATE_PLAN_INVALID"})
	}
	for name, path := range map[string]string{
		"config":            p.ConfigPath,
		"starting metadata": p.MetadataFile,
		"legacy metadata":   p.LegacyMetadataFallbackFile,
		"starting error":    p.ErrorFile,
	} {
		info, err := storage.LstatIfPresent(path)
		if err != nil {
			return OperationalError(session.CodeStateIOFailed,
				"Previous runtime artifacts could not be inspected",
				protocol.Object{"operation": "restart-artifacts", "reasonCode": "ARTIFACT_UNREADABLE", "artifact": name})
		}
		if info != nil {
			return OperationalError(session.CodeStateIOFailed,
				"A previous incarnation left runtime artifacts behind",
				protocol.Object{"operation": "restart-artifacts", "reasonCode": "CANDIDATE_ARTIFACTS_PRESENT", "artifact": name})
		}
	}
	return nil
}

// CandidatePlanFrom 把启动计划投影成持久化 candidate 证据。
func CandidatePlanFrom(p plan.Plan, index int) session.CandidatePlan {
	return session.CandidatePlan{
		CandidateID:      p.CandidateID,
		Index:            index,
		Port:             p.Port,
		Storage:          p.Storage,
		IdentityKey:      p.IdentityKey,
		IdentityNonce:    p.IdentityNonce,
		ConfigPath:       p.ConfigPath,
		ExpectedMain:     p.ExpectedMain,
		MetadataFile:     p.MetadataFile,
		ErrorFile:        p.ErrorFile,
		StorageDir:       p.StorageDir,
		Installation:     InstallationFromInstall(p.Installation),
		ChildEnvironment: ChildEnvironmentFromPlan(p),
	}
}

// InstallationFromInstall 把 install 包的类型转换成持久化形状。
func InstallationFromInstall(installation install.Installation) session.Installation {
	return session.Installation{
		Version:         installation.Version,
		StartingVersion: installation.StartingVersion,
		PackageRoot:     installation.PackageRoot,
		CliEntry:        installation.CliEntry,
		MainEntry:       installation.MainEntry,
		NodeExecutable:  installation.NodeExecutable,
		WhistleDataBase: installation.WhistleDataBase,
		WhistleDataRoot: installation.WhistleDataRoot,
		CustomDirsRoot:  installation.CustomDirsRoot,
	}
}

// InstallFromSession 把持久化安装证据还原成 plan/install 的输入类型。
//
// Source 不属于运行身份，不参与重建；所有路径与版本都必须逐字匹配持久化值。
func InstallFromSession(recorded session.Installation) install.Installation {
	return install.Installation{
		Version:         recorded.Version,
		StartingVersion: recorded.StartingVersion,
		PackageRoot:     recorded.PackageRoot,
		CliEntry:        recorded.CliEntry,
		MainEntry:       recorded.MainEntry,
		NodeExecutable:  recorded.NodeExecutable,
		WhistleDataBase: recorded.WhistleDataBase,
		WhistleDataRoot: recorded.WhistleDataRoot,
		CustomDirsRoot:  recorded.CustomDirsRoot,
	}
}

// ChildEnvironmentFromPlan 记录“如何构造 sanitized 子进程环境”，不记录完整 env。
func ChildEnvironmentFromPlan(p plan.Plan) session.ChildEnvironment {
	return session.ChildEnvironment{
		Version:            1,
		NodeExecutable:     p.Installation.NodeExecutable,
		WhistleCliEntry:    p.Installation.CliEntry,
		StartingDataDirEnv: p.StartingDataDir,
		StartingExecPath:   p.Installation.NodeExecutable,
		WhistleDataBase:    p.Installation.WhistleDataBase,
		ClearedKeys:        plan.ClearedEnvironmentKeys(),
		ClearedPrefixes:    plan.ClearedEnvironmentPrefixes(),
	}
}

// PluginInput 把持久化的 plugin 策略还原成 plan.Build 的输入。
//
// package form 优先用 packageName（约束 registry moduleName），protocol form 用 protocol；
// 两种形式在 plan.NormalizePlugins 中得到同一归并结果，因此 retry/reconcile 不会漂移。
func PluginInput(plugins session.PluginPlan) plan.PluginInput {
	input := plan.PluginInput{AllowGlobal: plugins.Mode != session.PluginModeDisabled}
	for _, requested := range plugins.Requested {
		if requested.PackageName != nil {
			input.Names = append(input.Names, *requested.PackageName)
			continue
		}
		input.Names = append(input.Names, requested.Protocol)
	}
	return input
}

// StartingMetadataFromPlan 把 proc 的 metadata 摘要转换成持久化形状。
func StartingMetadataFromPlan(metadata plan.StartingMetadata) *session.StartingMetadata {
	out := &session.StartingMetadata{Main: metadata.Main, Storage: metadata.Storage}
	if metadata.HasPID {
		pid := metadata.PID
		out.PID = &pid
	}
	if metadata.HasBootstrapPID {
		pid := metadata.BootstrapPID
		out.BootstrapPID = &pid
	}
	return out
}

// sentinelFor 按 plugin 模式生成 disabled sentinel。
//
// default/allowlist 模式不需要 sentinel；disabled 模式每次重建都生成新的随机值：它只影响生成
// 配置里的 allowPluginList（不进 argv），所以重建结果与原值不同不会改变任何已持久化路径。
func (d Deps) sentinelFor(intent session.LaunchIntent) (string, error) {
	if intent.Plugins.Mode != session.PluginModeDisabled {
		return "", nil
	}
	sentinel, err := d.NewPluginSentinel()
	if err != nil {
		return "", operationalInternal("Plugin sentinel could not be generated")
	}
	return sentinel, nil
}

// storageSuffixOf 从 logical storage 反解本次运行的 32 位 suffix。
func storageSuffixOf(sessionID, logicalStorage string) (string, error) {
	suffix, ok := strings.CutPrefix(logicalStorage, plan.StoragePrefix+sessionID+"-")
	if !ok || len(suffix) != 32 {
		return "", StateSchemaInvalidError("$.storage.logicalStorage", "storage-does-not-match-identity")
	}
	return suffix, nil
}

// operationalInternal 构造不泄露内部细节的 operational 错误。
func operationalInternal(message string) *protocol.Error {
	return protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, message, nil)
}
