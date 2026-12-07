package session

import "errors"

// Meta 是所有 lifecycle variant 共享的不可变身份与 revision。
//
// 字段顺序即 JSON 输出顺序。`id`、`name`、`kind`、
// `creationOperationId`、`launchIntent` 与 `createdAt` 在创建后永不改变；`revision` 每次 CAS 写入
// 恰好 +1。
type Meta struct {
	// Profiles 是创建时注入文件的快照身份，之后永不改变；旧会话为空。
	Profiles []ProfileInfo `json:"profiles,omitempty"`
	// SchemaVersion 是当前 state schema 版本（写出恒为 StateSchemaVersion）。
	SchemaVersion int `json:"schemaVersion"`
	// Revision 是单调递增的 durable revision。
	Revision int `json:"revision"`
	// ID 是创建时生成的不可变 UUID v4；state 路径只由它定位。
	ID string `json:"id"`
	// Name 是 user-facing 可复用别名；与 name 索引交叉校验。
	Name string `json:"name"`
	// Kind 固定为 managed。
	Kind string `json:"kind"`
	// CreationOperationID 是产生该 Session 的 `session.new` 操作 ID。
	CreationOperationID string `json:"creationOperationId"`
	// LaunchIntent 是冻结的启动意图。
	LaunchIntent LaunchIntent `json:"launchIntent"`
	// Attachments 是 workspace 反向索引；只有 attachment transaction 可以修改。
	Attachments []Attachment `json:"attachments"`
	// CreatedAt 是 state 首次落盘时间。
	CreatedAt string `json:"createdAt"`
	// UpdatedAt 是本次 revision 的写入时间。
	UpdatedAt string `json:"updatedAt"`
}

// State 是当前 schemaVersion 的 lifecycle discriminated union。
//
// 封闭性由未导出方法保证：只有本包定义的 variant 能实现它，外部代码无法把自定义结构塞进仓库。
// 每个 variant 只携带自己该有的证据，不用一个大对象加一堆可选字段。
type State interface {
	// Lifecycle 返回 durable lifecycle status。
	//
	// 方法名不能叫 Status：各 variant 都有一个同名的 JSON 字段。
	Lifecycle() Status
	// Identity 返回共享的不可变身份与 revision。
	Identity() *Meta
	// isState 封闭 union。
	isState()
}

// CreatingState 只属于 initial `session.new`。
//
// reserved 阶段没有 storage/port；后续阶段必须携带一个精确 candidate。
type CreatingState struct {
	Meta
	// Status 固定为 creating。
	Status Status `json:"status"`
	// Stage 是创建阶段。
	Stage CreationStage `json:"stage"`
	// Operation 是冻结的创建 operation 证据。
	Operation CreatingOperation `json:"operation"`
	// Candidate 在 reserved 阶段为 null。
	Candidate *CandidateAttempt `json:"candidate"`
	// RetiredCandidates 是被退休候选的有界摘要。
	RetiredCandidates []RetiredCandidate `json:"retiredCandidates"`
	// FailureAudit 是有界失败审计。
	FailureAudit []FailureAuditEntry `json:"failureAudit"`
}

// Lifecycle 返回 creating。
func (s *CreatingState) Lifecycle() Status { return StatusCreating }

// Identity 返回共享身份。
func (s *CreatingState) Identity() *Meta { return &s.Meta }

func (s *CreatingState) isState() {}

// StartingState 只属于 stopped→running 的 `session.start`。
type StartingState struct {
	Meta
	// Status 固定为 starting。
	Status Status `json:"status"`
	// Storage 是不可变 storage 快照。
	Storage ManagedStorage `json:"storage"`
	// LastRun 是上一次运行的摘要，重启时用于校验 generation 推进。
	LastRun LastRun `json:"lastRun"`
	// Operation 是本次启动 operation 证据。
	Operation StartOperation `json:"operation"`
	// Candidate 是本次启动 candidate 证据。
	Candidate CandidateAttempt `json:"candidate"`
	// RetiredCandidates 是被退休候选的有界摘要。
	RetiredCandidates []RetiredCandidate `json:"retiredCandidates"`
	// FailureAudit 是有界失败审计。
	FailureAudit []FailureAuditEntry `json:"failureAudit"`
}

// Lifecycle 返回 starting。
func (s *StartingState) Lifecycle() Status { return StatusStarting }

// Identity 返回共享身份。
func (s *StartingState) Identity() *Meta { return &s.Meta }

func (s *StartingState) isState() {}

// RunningState 保存已验证的 live ownership。
type RunningState struct {
	Meta
	// Status 固定为 running。
	Status Status `json:"status"`
	// Storage 是不可变 storage 快照。
	Storage ManagedStorage `json:"storage"`
	// CurrentRun 是唯一可授权的运行身份。
	CurrentRun CurrentRun `json:"currentRun"`
	// CreationCommit 是 `session.new` 收尾阶段的可空证据。
	CreationCommit *CreationCommit `json:"creationCommit"`
	// ActiveRound 是唯一 open Round 的指针；没有进行中的 Round 时为 null。
	ActiveRound *ActiveRound `json:"activeRound"`
	// FailureAudit 是有界失败审计。
	FailureAudit []FailureAuditEntry `json:"failureAudit"`
}

// Lifecycle 返回 running。
func (s *RunningState) Lifecycle() Status { return StatusRunning }

// Identity 返回共享身份。
func (s *RunningState) Identity() *Meta { return &s.Meta }

func (s *RunningState) isState() {}

// StoppingState 保存 stop 的目标与追加式检查点。
type StoppingState struct {
	Meta
	// Status 固定为 stopping。
	Status Status `json:"status"`
	// Storage 是不可变 storage 快照。
	Storage ManagedStorage `json:"storage"`
	// Operation 是本次停止 operation 证据。
	Operation StopOperation `json:"operation"`
	// Residuals 是有界残留。
	Residuals []Residual `json:"residuals"`
	// FailureAudit 是有界失败审计。
	FailureAudit []FailureAuditEntry `json:"failureAudit"`
}

// Lifecycle 返回 stopping。
func (s *StoppingState) Lifecycle() Status { return StatusStopping }

// Identity 返回共享身份。
func (s *StoppingState) Identity() *Meta { return &s.Meta }

func (s *StoppingState) isState() {}

// StoppedState 是已收敛的停止状态，不包含任何 live nonce/PID。
type StoppedState struct {
	Meta
	// Status 固定为 stopped。
	Status Status `json:"status"`
	// Storage 是不可变 storage 快照。
	Storage ManagedStorage `json:"storage"`
	// LastRun 是上次运行摘要。
	LastRun LastRun `json:"lastRun"`
	// Resources 是再启动与安全删除所需的路径模板。
	Resources StoppedResources `json:"resources"`
	// ActiveRound 在 stopped 必须是 null：stopped 不保留任何 open Round 指针。
	ActiveRound *ActiveRound `json:"activeRound"`
	// FailureAudit 是有界失败审计。
	FailureAudit []FailureAuditEntry `json:"failureAudit"`
}

// Lifecycle 返回 stopped。
func (s *StoppedState) Lifecycle() Status { return StatusStopped }

// Identity 返回共享身份。
func (s *StoppedState) Identity() *Meta { return &s.Meta }

func (s *StoppedState) isState() {}

// KillingState 保存显式永久销毁的进度。
type KillingState struct {
	Meta
	// Status 固定为 killing。
	Status Status `json:"status"`
	// Operation 是本次 kill operation 证据。
	Operation KillOperation `json:"operation"`
	// Residuals 是有界残留。
	Residuals []Residual `json:"residuals"`
	// FailureAudit 是有界失败审计。
	FailureAudit []FailureAuditEntry `json:"failureAudit"`
}

// Lifecycle 返回 killing。
func (s *KillingState) Lifecycle() Status { return StatusKilling }

// Identity 返回共享身份。
func (s *KillingState) Identity() *Meta { return &s.Meta }

func (s *KillingState) isState() {}

// RecoveringNewState 是 origin=new 的 needs-recovery。
type RecoveringNewState struct {
	Meta
	// Status 固定为 needs-recovery。
	Status Status `json:"status"`
	// Origin 固定为 new。
	Origin RecoveryOrigin `json:"origin"`
	// Operation 是中断的创建 operation。
	Operation CreatingOperation `json:"operation"`
	// Stage 是中断时的创建阶段。
	Stage CreationStage `json:"stage"`
	// Candidate 在 reserved 中断时为 null。
	Candidate *CandidateAttempt `json:"candidate"`
	// RetiredCandidates 是被退休候选的有界摘要。
	RetiredCandidates []RetiredCandidate `json:"retiredCandidates"`
	// PriorError 是进入恢复前保留的稳定错误。
	PriorError PriorError `json:"priorError"`
	// Residuals 是有界残留。
	Residuals []Residual `json:"residuals"`
	// FailureAudit 是有界失败审计。
	FailureAudit []FailureAuditEntry `json:"failureAudit"`
}

// Lifecycle 返回 needs-recovery。
func (s *RecoveringNewState) Lifecycle() Status { return StatusNeedsRecovery }

// Identity 返回共享身份。
func (s *RecoveringNewState) Identity() *Meta { return &s.Meta }

func (s *RecoveringNewState) isState() {}

// RecoveringStartState 是 origin=start 的 needs-recovery。
type RecoveringStartState struct {
	Meta
	// Status 固定为 needs-recovery。
	Status Status `json:"status"`
	// Origin 固定为 start。
	Origin RecoveryOrigin `json:"origin"`
	// Storage 是不可变 storage 快照。
	Storage ManagedStorage `json:"storage"`
	// LastRun 是上一次运行摘要。
	LastRun LastRun `json:"lastRun"`
	// Operation 是中断的启动 operation。
	Operation StartOperation `json:"operation"`
	// Candidate 是中断时的 candidate 证据。
	Candidate CandidateAttempt `json:"candidate"`
	// RetiredCandidates 是被退休候选的有界摘要。
	RetiredCandidates []RetiredCandidate `json:"retiredCandidates"`
	// PriorError 是进入恢复前保留的稳定错误。
	PriorError PriorError `json:"priorError"`
	// Residuals 是有界残留。
	Residuals []Residual `json:"residuals"`
	// FailureAudit 是有界失败审计。
	FailureAudit []FailureAuditEntry `json:"failureAudit"`
}

// Lifecycle 返回 needs-recovery。
func (s *RecoveringStartState) Lifecycle() Status { return StatusNeedsRecovery }

// Identity 返回共享身份。
func (s *RecoveringStartState) Identity() *Meta { return &s.Meta }

func (s *RecoveringStartState) isState() {}

// RecoveringStopState 是 origin=stop 的 needs-recovery。
type RecoveringStopState struct {
	Meta
	// Status 固定为 needs-recovery。
	Status Status `json:"status"`
	// Origin 固定为 stop。
	Origin RecoveryOrigin `json:"origin"`
	// Storage 是不可变 storage 快照。
	Storage ManagedStorage `json:"storage"`
	// Operation 是中断的停止 operation。
	Operation StopOperation `json:"operation"`
	// PriorError 是进入恢复前保留的稳定错误。
	PriorError PriorError `json:"priorError"`
	// Residuals 是有界残留。
	Residuals []Residual `json:"residuals"`
	// FailureAudit 是有界失败审计。
	FailureAudit []FailureAuditEntry `json:"failureAudit"`
}

// Lifecycle 返回 needs-recovery。
func (s *RecoveringStopState) Lifecycle() Status { return StatusNeedsRecovery }

// Identity 返回共享身份。
func (s *RecoveringStopState) Identity() *Meta { return &s.Meta }

func (s *RecoveringStopState) isState() {}

// NewCreatingInput 是 `session.new` 首次 durable 写入的输入。
type NewCreatingInput struct {
	// ID 是本次创建生成的不可变 UUID v4。
	ID string
	// Name 是校验过的 session name。
	Name string
	// Operation 是冻结的创建 operation 证据。
	Operation CreatingOperation
	// LaunchIntent 是规范化后的启动意图。
	LaunchIntent LaunchIntent
	// Clock 提供本次写入时间；必须注入，包内不读系统时间。
	Clock Clock
}

// NewCreatingState 构造 revision=1 的 reserved creating state。
//
// 该对象不含 storage/port/candidate；只有 state create 成功并重新读回后，调用方才允许开始任何外部
// side effect。构造时立即校验，让调用方尽早发现非法输入，而不是等到写盘后才失败。
func NewCreatingState(input NewCreatingInput) (*CreatingState, error) {
	if input.Clock == nil {
		return nil, stateSchemaError("$", "clock-required")
	}
	stamp := FormatTimestamp(input.Clock.Now())
	state := &CreatingState{
		Meta: Meta{
			SchemaVersion:       StateSchemaVersion,
			Revision:            1,
			ID:                  input.ID,
			Name:                input.Name,
			Kind:                KindManaged,
			CreationOperationID: input.Operation.OperationID,
			LaunchIntent:        input.LaunchIntent,
			Profiles:            profileInfos(input.Operation.Profiles),
			Attachments:         []Attachment{},
			CreatedAt:           stamp,
			UpdatedAt:           stamp,
		},
		Status:            StatusCreating,
		Stage:             StageReserved,
		Operation:         input.Operation,
		Candidate:         nil,
		RetiredCandidates: []RetiredCandidate{},
		FailureAudit:      []FailureAuditEntry{},
	}
	if err := ValidateState(state); err != nil {
		return nil, err
	}
	return state, nil
}

// ErrNilState 表示调用方传入了 nil State。
var ErrNilState = errors.New("session: state is nil")
